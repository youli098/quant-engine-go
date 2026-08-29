#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
短线模型回测 - 20分钟周期
参数: FUTURE_BARS=4, SL=1.5%, TP=2.0%, MAX_HOLD=30min, FEE=0.08%
"""
import json, os
import numpy as np
import lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(HERE, '.cache_5m_60d.json')
CACHE_FUNDING = os.path.join(HERE, '.cache_funding_60d.json')
OUT = os.path.join(HERE, 'ml_shortterm_results')
os.makedirs(OUT, exist_ok=True)

FEE_PCT = 0.08
FUTURE_BARS = 4  # 20min
SL_PCT = 1.5
TP_PCT = 2.0
MAX_HOLD_BARS = 30  # 30min = 6根5m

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
        vm=np.mean(np.abs(c[max(0,i-20):i+1]-np.mean(c[max(0,i-20):i+1])))
        obi[i]=direction*vm*10
    f=np.zeros((n,n_dim))
    f[:,0]=np.where(ema20>0,(c-ema20)/ema20*100,0)
    f[:,1]=np.where(ema50>0,(c-ema50)/ema50*100,0)
    f[:,2]=np.where(ema80>0,(c-ema80)/ema80*100,0)
    f[:,3]=np.where(ema50>0,(ema20-ema50)/ema50*100,0)
    f[:,4]=np.where(ema80>0,(ema50-ema80)/ema80*100,0)
    f[:,5]=rsi; f[:,6]=ap; f[:,7]=macd_dif; f[:,8]=macd_dea; f[:,9]=2*(macd_dif-macd_dea)
    f[:,10]=bb_width; f[:,11]=bb_pos
    for pi,p in enumerate([1,3,6,12,24,48]):
        if p<n: mask=c[:-p]>0; vals=np.zeros(n-p); vals[mask]=(c[p:][mask]-c[:-p][mask])/c[:-p][mask]*100; f[p:,12+pi]=vals
    f[:,18]=np.where(c>0,(h-l)/c*100,0); f[:,19]=np.where(h>l,(c-o)/(h-l)*100,0)
    for pi,p in enumerate([5,10,20]):
        if p<n: mask=c[:-p]>0; vals=np.zeros(n-p); vals[mask]=(c[p:][mask]-c[:-p][mask])/c[:-p][mask]*100; f[p:,20+pi]=vals
    for pi,vp in enumerate([10,20,40]):
        for i in range(vp,n): rets=np.diff(c[i-vp:i+1])/c[i-vp:i]; f[i,23+pi]=np.std(rets)*100 if len(rets)>0 else 0
    hour=(np.array(bars['ts'])/1000/3600)%24; f[:,26]=np.sin(2*np.pi*hour/24); f[:,27]=np.cos(2*np.pi*hour/24)
    f[:,28]=0
    accel=np.zeros(n)
    for i in range(2,n): accel[i]=((c[i]-c[i-1])-(c[i-1]-c[i-2]))*100
    f[:,29]=accel; f[5:,30]=rsi[5:]-rsi[:-5]; f[:,31]=1.0
    f[:,32]=np.where(h>l,(h-np.maximum(c,o))/(h-l)*100,0); f[:,33]=np.where(h>l,(np.minimum(c,o)-l)/(h-l)*100,0); f[:,34]=0
    if n_dim>=38: f[:,35]=fund_rate; f[:,36]=fund_change; f[:,37]=obi
    return np.nan_to_num(f,0)

def make_labels_short(c, h, l, future_bars=FUTURE_BARS, sl_pct=SL_PCT, tp_pct=TP_PCT):
    """短线标签: 20分钟后是否盈利"""
    n = len(c)
    if n < future_bars + 80: return None
    labels = np.full(n, 2, dtype=np.int32)
    for i in range(80, n-future_bars):
        fh = max(h[i+1:i+future_bars+1])
        fl = min(l[i+1:i+future_bars+1])
        long_pnl = (fh/c[i]-1)*100-FEE_PCT if (fh/c[i]-1)*100 >= tp_pct else -sl_pct-FEE_PCT
        short_pnl = (1-fl/c[i])*100-FEE_PCT if (1-fl/c[i])*100 >= tp_pct else -sl_pct-FEE_PCT
        if long_pnl > 0 and long_pnl > short_pnl: labels[i] = 0
        elif short_pnl > 0: labels[i] = 1
    return labels

def backtest_short(model, feat, c, h, l, future_bars=FUTURE_BARS, sl_pct=SL_PCT, tp_pct=TP_PCT, max_hold=MAX_HOLD_BARS):
    """短线回测: 固定SL/TP+超时平仓"""
    n = len(c)
    if n < 80 or feat is None: return None
    positions = []
    for i in range(80, n-future_bars):
        proba = model.predict_proba(feat[i].reshape(1,-1))[0]
        long_p, short_p, hold_p = proba[0], proba[1], proba[2]
        if hold_p > 0.4: continue
        if long_p > 0.5 and long_p > short_p:
            entry = c[i]
            tp_price = entry * (1 + tp_pct/100)
            sl_price = entry * (1 - sl_pct/100)
            # 模拟持仓到TP/SL/超时
            exited = False
            for j in range(1, min(max_hold+1, n-i)):
                if h[i+j] >= tp_price: positions.append(tp_pct-FEE_PCT); exited = True; break
                if l[i+j] <= sl_price: positions.append(-sl_pct-FEE_PCT); exited = True; break
            if not exited:
                positions.append((c[min(i+max_hold,n-1)]/entry-1)*100-FEE_PCT)
        elif short_p > 0.5 and short_p > long_p:
            entry = c[i]
            tp_price = entry * (1 - tp_pct/100)
            sl_price = entry * (1 + sl_pct/100)
            exited = False
            for j in range(1, min(max_hold+1, n-i)):
                if l[i+j] <= tp_price: positions.append(tp_pct-FEE_PCT); exited = True; break
                if h[i+j] >= sl_price: positions.append(-sl_pct-FEE_PCT); exited = True; break
            if not exited:
                positions.append((1-c[min(i+max_hold,n-1)]/entry)*100-FEE_PCT)
    if not positions: return None
    wins=[p for p in positions if p>0]; losses=[p for p in positions if p<0]
    tw=sum(wins) if wins else 0; tl=abs(sum(losses)) if losses else 1
    return {'pf': tw/tl if tl>0 else 0, 'wr': len(wins)/len(positions)*100, 'n': len(positions), 'avg': sum(positions)/len(positions)}

# === 主流程 ===
print("Loading data...")
with open(CACHE_5M,'r') as f: data_5m=json.load(f)['candles']
with open(CACHE_FUNDING,'r') as f: funding_data=json.load(f)
coins=[c for c in data_5m.keys() if c in funding_data]
print(f"Coins: {len(coins)}")

# Walk-Forward: 5窗口
window_size = len(coins) // 5
all_results = []

for wf in range(5):
    print(f"\n=== Walk-Forward {wf+1}/5 ===")
    test_start = wf * window_size
    test_end = test_start + window_size
    train_coins = coins[:test_start] + coins[test_end:]
    test_coins = coins[test_start:test_end]
    
    X_list, y_list = [], []
    for coin in train_coins:
        bars=data_5m[coin]; fund=funding_data.get(coin,[])
        feat=compute_features(bars,fund)
        c=np.array(bars['c'],dtype=np.float64); h=np.array(bars['h'],dtype=np.float64); l=np.array(bars['l'],dtype=np.float64)
        lab=make_labels_short(c,h,l)
        if feat is not None and lab is not None:
            end=len(feat)-FUTURE_BARS; X_list.append(feat[80:end]); y_list.append(lab[80:end])
    X=np.vstack(X_list); y=np.concatenate(y_list)
    split=int(len(X)*0.8); X_tr,X_val=X[:split],X[split:]; y_tr,y_val=y[:split],y[split:]
    model=lgb.LGBMClassifier(n_estimators=300,max_depth=6,num_leaves=63,learning_rate=0.05,
                            num_class=3,objective='multiclass',verbose=-1,random_state=42)
    model.fit(X_tr,y_tr,eval_set=[(X_val,y_val)],callbacks=[lgb.early_stopping(30,verbose=False)])
    print(f"Train acc: {model.score(X_tr,y_tr):.4f}, Val acc: {model.score(X_val,y_val):.4f}")
    
    bt_results = []
    for coin in test_coins:
        bars=data_5m[coin]; fund=funding_data.get(coin,[])
        feat=compute_features(bars,fund)
        c=np.array(bars['c'],dtype=np.float64); h=np.array(bars['h'],dtype=np.float64); l=np.array(bars['l'],dtype=np.float64)
        r=backtest_short(model,feat,c,h,l)
        if r: bt_results.append(r)
    if bt_results:
        avg_pf=np.mean([r['pf'] for r in bt_results]); avg_wr=np.mean([r['wr'] for r in bt_results])
        total_n=sum([r['n'] for r in bt_results]); avg_avg=np.mean([r['avg'] for r in bt_results])
        print(f"Test: PF={avg_pf:.3f}, WR={avg_wr:.1f}%, N={total_n}, Avg={avg_avg:.3f}%")
        all_results.append({'pf':float(avg_pf),'wr':float(avg_wr),'n':int(total_n),'avg':float(avg_avg)})

if all_results:
    print(f"\n=== Walk-Forward Summary ===")
    for i,r in enumerate(all_results):
        print(f"  WF{i+1}: PF={r['pf']:.3f}, WR={r['wr']:.1f}%, N={r['n']}")
    avg_pf=np.mean([r['pf'] for r in all_results])
    avg_wr=np.mean([r['wr'] for r in all_results])
    total_n=sum([r['n'] for r in all_results])
    print(f"  Average: PF={avg_pf:.3f}, WR={avg_wr:.1f}%, Total N={total_n}")
    
    with open(os.path.join(OUT,'wf_results.json'),'w') as f:
        json.dump({'windows':all_results,'average':{'pf':avg_pf,'wr':avg_wr,'n':total_n}},f,indent=2)
    print(f"Saved to {OUT}/wf_results.json")
