#!/usr/bin/env python3
"""短线模型回测 - 批量预测版"""
import json, os
import numpy as np
import lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(HERE, '.cache_5m_60d.json')
CACHE_FUNDING = os.path.join(HERE, '.cache_funding_60d.json')
OUT = os.path.join(HERE, 'ml_shortterm_results')
os.makedirs(OUT, exist_ok=True)

FEE_PCT = 0.08
FUTURE_SHORT = 4
FUTURE_MID = 12

def ema(s, p):
    n = len(s)
    if n < p: return np.zeros(n)
    k = 2.0/(p+1); out = np.zeros(n); out[p-1] = np.mean(s[:p])
    for i in range(p,n): out[i] = s[i]*k + out[i-1]*(1-k)
    return out

def compute_features(bars, fund_rates=None, n_dim=38):
    n = len(bars['ts'])
    if n < 80: return None
    c = np.array(bars['c'],dtype=np.float64); o = np.array(bars['o'],dtype=np.float64)
    h = np.array(bars['h'],dtype=np.float64); l = np.array(bars['l'],dtype=np.float64)
    ema20=ema(c,20); ema50=ema(c,50); ema80=ema(c,80)
    d=np.diff(c); g,lo=np.where(d>0,d,0),np.where(d<0,-d,0)
    ag,al=np.mean(g[:14]),np.mean(lo[:14]); rsi=np.full(n,50.0)
    for i in range(14,n): ag=(ag*13+g[i-1])/14; al=(al*13+lo[i-1])/14; rsi[i]=100-100/(1+ag/al) if al>0 else 100
    tr=np.zeros(n)
    for i in range(1,n): tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    atr=np.zeros(n); atr[14]=np.mean(tr[1:15])
    for i in range(15,n): atr[i]=(atr[i-1]*13+tr[i])/14
    ap=np.where(c>0,atr/c*100,0)
    ema12=ema(c,12); ema26=ema(c,26); macd_dif=ema12-ema26; macd_dea=ema(macd_dif,9)
    bb_width=np.zeros(n); bb_pos=np.zeros(n)
    for i in range(19,n):
        basis=np.mean(c[i-19:i+1]); std=np.std(c[i-19:i+1])
        upper,lower=basis+2*std,basis-2*std
        if basis>0: bb_width[i]=(upper-lower)/basis*100
        if upper>lower: bb_pos[i]=(c[i]-lower)/(upper-lower)*100-50
    fund_rate=np.zeros(n); fund_change=np.zeros(n)
    if fund_rates:
        fund_ts=np.array([x[0] for x in fund_rates]); fund_val=np.array([x[1] for x in fund_rates])
        for i in range(n):
            idx=np.searchsorted(fund_ts,bars['ts'][i])-1
            if idx>=0:
                fund_rate[i]=fund_val[idx]*100
                if idx>=1: fund_change[i]=(fund_val[idx]-fund_val[idx-1])*100
    obi=np.zeros(n)
    for i in range(1,n):
        direction=1.0 if c[i]>=o[i] else -1.0
        vol_mean=np.mean(np.abs(c[max(0,i-20):i+1]-np.mean(c[max(0,i-20):i+1])))
        obi[i]=direction*vol_mean*10
    f=np.zeros((n,n_dim))
    f[:,0]=np.where(ema20>0,(c-ema20)/ema20*100,0); f[:,1]=np.where(ema50>0,(c-ema50)/ema50*100,0)
    f[:,2]=np.where(ema80>0,(c-ema80)/ema80*100,0); f[:,3]=np.where(ema50>0,(ema20-ema50)/ema50*100,0)
    f[:,4]=np.where(ema80>0,(ema50-ema80)/ema80*100,0); f[:,5]=rsi; f[:,6]=ap
    f[:,7]=macd_dif; f[:,8]=macd_dea; f[:,9]=2*(macd_dif-macd_dea); f[:,10]=bb_width; f[:,11]=bb_pos
    for pi,p in enumerate([1,3,6,12,24,48]):
        if p<n:
            mask=c[:-p]>0; vals=np.zeros(n-p); vals[mask]=(c[p:][mask]-c[:-p][mask])/c[:-p][mask]*100; f[p:,12+pi]=vals
    f[:,18]=np.where(c>0,(h-l)/c*100,0); f[:,19]=np.where(h>l,(c-o)/(h-l)*100,0)
    for pi,p in enumerate([5,10,20]):
        if p<n:
            mask=c[:-p]>0; vals=np.zeros(n-p); vals[mask]=(c[p:][mask]-c[:-p][mask])/c[:-p][mask]*100; f[p:,20+pi]=vals
    for pi,vp in enumerate([10,20,40]):
        for i in range(vp,n):
            rets=np.diff(c[i-vp:i+1])/c[i-vp:i]; f[i,23+pi]=np.std(rets)*100 if len(rets)>0 else 0
    hour=(np.array(bars['ts'])/1000/3600)%24; f[:,26]=np.sin(2*np.pi*hour/24); f[:,27]=np.cos(2*np.pi*hour/24)
    f[:,28]=0
    accel=np.zeros(n)
    for i in range(2,n): accel[i]=((c[i]-c[i-1])-(c[i-1]-c[i-2]))*100
    f[:,29]=accel; f[5:,30]=rsi[5:]-rsi[:-5]; f[:,31]=1.0
    f[:,32]=np.where(h>l,(h-np.maximum(c,o))/(h-l)*100,0); f[:,33]=np.where(h>l,(np.minimum(c,o)-l)/(h-l)*100,0); f[:,34]=0
    if n_dim>=38: f[:,35]=fund_rate; f[:,36]=fund_change; f[:,37]=obi
    return np.nan_to_num(f,0)

def make_labels(c,h,l,future_bars):
    n=len(c)
    if n<future_bars+80: return None
    labels=np.full(n,2,dtype=np.int32)
    tr=np.zeros(n)
    for i in range(1,n): tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    atr=np.zeros(n); atr[14]=np.mean(tr[1:15])
    for i in range(15,n): atr[i]=(atr[i-1]*13+tr[i])/14
    ap=np.where(c>0,atr/c*100,0)
    for i in range(80,n-future_bars):
        fh=max(h[i+1:i+future_bars+1]); fl=min(l[i+1:i+future_bars+1])
        sl=max(ap[i]*6,1.5); tp=max(ap[i]*8,2.0)
        long_pnl=(fh/c[i]-1)*100-FEE_PCT if (fh/c[i]-1)*100>=tp else -sl-FEE_PCT
        short_pnl=(1-fl/c[i])*100-FEE_PCT if (1-fl/c[i])*100>=tp else -sl-FEE_PCT
        if long_pnl>0 and long_pnl>short_pnl: labels[i]=0
        elif short_pnl>0: labels[i]=1
    return labels

def backtest_batch(model, feat, c, h, l, future_bars):
    """批量预测回测"""
    n=len(c)
    if n<80 or feat is None: return None
    tr=np.zeros(n)
    for i in range(1,n): tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    atr=np.zeros(n); atr[14]=np.mean(tr[1:15])
    for i in range(15,n): atr[i]=(atr[i-1]*13+tr[i])/14
    ap=np.where(c>0,atr/c*100,0)
    
    # 批量预测所有bar
    X_all = feat[80:n-future_bars]
    if len(X_all) == 0: return None
    probas = model.predict_proba(X_all)
    
    positions = []
    for idx in range(len(X_all)):
        i = idx + 80
        long_p, short_p, hold_p = probas[idx][0], probas[idx][1], probas[idx][2]
        if hold_p > 0.4: continue
        sl=max(ap[i]*6,1.5); tp=max(ap[i]*8,2.0)
        fh=max(h[i+1:i+future_bars+1]); fl=min(l[i+1:i+future_bars+1])
        if long_p>0.5 and long_p>short_p:
            if fh>=c[i]*(1+tp/100): positions.append(tp-FEE_PCT)
            elif fl<=c[i]*(1-sl/100): positions.append(-sl-FEE_PCT)
            else: positions.append((c[i+future_bars]/c[i]-1)*100-FEE_PCT)
        elif short_p>0.5 and short_p>long_p:
            if fl<=c[i]*(1-tp/100): positions.append(tp-FEE_PCT)
            elif fh>=c[i]*(1+sl/100): positions.append(-sl-FEE_PCT)
            else: positions.append((1-c[i+future_bars]/c[i])*100-FEE_PCT)
    if not positions: return None
    wins=[p for p in positions if p>0]; losses=[p for p in positions if p<0]
    tw=sum(wins) if wins else 0; tl=abs(sum(losses)) if losses else 1
    return {'pf': tw/tl if tl>0 else 0, 'wr': len(wins)/len(positions)*100, 'n': len(positions)}

print("Loading data...")
with open(CACHE_5M,'r') as f: data_5m=json.load(f)['candles']
with open(CACHE_FUNDING,'r') as f: funding_data=json.load(f)
coins=[c for c in data_5m.keys() if c in funding_data]
print(f"Overlap: {len(coins)}")

results={}
for name, future_bars, n_dim, use_fund in [
    ("short_38d_20min", FUTURE_SHORT, 38, True),
    ("mid_38d_60min", FUTURE_MID, 38, True),
    ("v6_35d_60min", FUTURE_MID, 35, False),
]:
    print(f"\n=== {name} ===")
    X_list,y_list=[],[]
    for coin in coins[:70]:
        bars=data_5m[coin]; fund=funding_data.get(coin,[]) if use_fund else None
        feat=compute_features(bars,fund,n_dim)
        c=np.array(bars['c'],dtype=np.float64); h=np.array(bars['h'],dtype=np.float64); l=np.array(bars['l'],dtype=np.float64)
        lab=make_labels(c,h,l,future_bars)
        if feat is not None and lab is not None:
            end=len(feat)-future_bars; X_list.append(feat[80:end]); y_list.append(lab[80:end])
    X=np.vstack(X_list); y=np.concatenate(y_list); split=int(len(X)*0.8)
    X_tr,X_val=X[:split],X[split:]; y_tr,y_val=y[:split],y[split:]
    model=lgb.LGBMClassifier(n_estimators=300,max_depth=6,num_leaves=63,learning_rate=0.05,
                            num_class=3,objective='multiclass',verbose=-1,random_state=42)
    model.fit(X_tr,y_tr,eval_set=[(X_val,y_val)],callbacks=[lgb.early_stopping(30,verbose=False)])
    print(f"Train acc: {model.score(X_tr,y_tr):.4f}, Val acc: {model.score(X_val,y_val):.4f}")
    bt_results=[]
    for coin in coins[70:100]:
        bars=data_5m[coin]; fund=funding_data.get(coin,[]) if use_fund else None
        feat=compute_features(bars,fund,n_dim)
        c=np.array(bars['c'],dtype=np.float64); h=np.array(bars['h'],dtype=np.float64); l=np.array(bars['l'],dtype=np.float64)
        r=backtest_batch(model,feat,c,h,l,future_bars)
        if r: bt_results.append(r)
    if bt_results:
        avg_pf=np.mean([r['pf'] for r in bt_results]); avg_wr=np.mean([r['wr'] for r in bt_results]); total_n=sum([r['n'] for r in bt_results])
        results[name]={'pf':float(avg_pf),'wr':float(avg_wr),'n':int(total_n)}
        print(f"Backtest: PF={avg_pf:.3f}, WR={avg_wr:.1f}%, N={total_n}")

with open(os.path.join(OUT,'comparison.json'),'w') as f: json.dump(results,f,indent=2)
print(f"\nDone! Results saved to {OUT}/comparison.json")
