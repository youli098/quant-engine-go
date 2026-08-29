#!/usr/bin/env python3
# 对比两个三分类模型: 旧平衡版(08-25, 612树) vs 当前(08-27, 1500树)
# 同一回测框架, 看 short PF / 多空平衡 / #14币 差异
import numpy as np, json, lightgbm as lgb, time, sys, os
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from ml_train_v3_fast import compute_features

with open('.cache_5m_60d.json', encoding='utf-8') as f:
    raw = json.load(f)
candles = raw['candles']
all_ts=[candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start=min(all_ts); train_end=g_start+50*86400000; val_end=train_end+10*86400000
cd={}
for sym in sorted(candles.keys()):
    bars=candles[sym]; ts=np.array(bars['ts']); n=len(ts)
    if n<200: continue
    mt=ts<train_end
    if mt.sum()<100: continue
    tb={k:np.array(v)[mt].tolist() for k,v in bars.items()}; ft=compute_features(tb)
    if ft is None: continue
    mo=(ts>=train_end)&(ts<val_end)
    if mo.sum()<50: continue
    ob={k:np.array(v)[mo].tolist() for k,v in bars.items()}; fo=compute_features(ob)
    if fo is None: continue
    cd[sym]={'feats':fo,'c':np.array(ob['c']),'h':np.array(ob['h']),'l':np.array(ob['l']),'ts':np.array(ob['ts']),'n':fo.shape[0]}
print(f'precompute: {len(cd)} 币')

FEE=0.08; MAX_HOLD=120
def dyn(atr,conf):
    m=12.0 if conf>0.7 else(10.0 if conf>0.55 else(8.0 if conf>0.4 else 6.0))
    sl=max(1.5,min(atr*m,12.0)); tp=max(2.0,min(sl*1.5,12.0)); return sl,tp

def sim_coin(sym, booster, LT,ST,DEV):
    seg=cd[sym]; F=seg['feats'][:seg['n']]; feat=F[:,:35] if F.shape[1]>35 else F
    try: probs=booster.predict(feat)
    except: return []
    atrs=feat[:,6]; devs=feat[:,0]; c=seg['c']; h=seg['h']; l=seg['l']; ts=seg['ts']; n=seg['n']
    pos=None; trades=[]
    for i in range(50,n):
        atr=atrs[i]
        if atr<=0: continue
        lp,sp,hp=probs[i,0],probs[i,1],probs[i,2]
        dev=abs(devs[i])
        if DEV>0 and dev<DEV: continue
        side=None; conf=0
        if lp>LT and lp>sp and lp>hp: side=0; conf=lp
        elif sp>ST and sp>lp and sp>hp: side=1; conf=sp
        if side is None: continue
        if pos is not None:
            pbi=pos[0]
            for ci in range(pbi+1,i+1):
                held=(ts[ci]-ts[pbi])/60000; close=False
                if held>=MAX_HOLD: close=True
                elif held>=30:
                    if pos[1]==0:
                        if h[ci]<=pos[3] or l[ci]>=pos[4]: close=True
                    else:
                        if h[ci]>=pos[3] or l[ci]<=pos[4]: close=True
                if close:
                    ep=pos[4] if (pos[1]==0 and l[ci]>=pos[4]) or (pos[1]==1 and l[ci]<=pos[4]) else (pos[3] if (pos[1]==0 and h[ci]<=pos[3]) or (pos[1]==1 and h[ci]>=pos[3]) else c[ci])
                    fpnl=(ep/pos[2]-1)*100-FEE if pos[1]==0 else (1-ep/pos[2])*100-FEE
                    trades.append((fpnl,pos[1])); pos=None; break
        if pos is None:
            sl_pct,tp_pct=dyn(atr,conf); price=c[i]
            if side==0: sl=price*(1-sl_pct/100); tp=price*(1+tp_pct/100)
            else: sl=price*(1+sl_pct/100); tp=price*(1-tp_pct/100)
            pos=(i,side,price,sl,tp)
    if pos is not None:
        cl=c[n-1]; fpnl=(cl/pos[2]-1)*100-FEE if pos[1]==0 else (1-cl/pos[2])*100-FEE
        trades.append((fpnl,pos[1]))
    return trades

def evaluate(booster, LT,ST,DEV, label):
    at=[]; ab=[]; as_=[]; c14=0
    for sym in cd:
        tr=sim_coin(sym,booster,LT,ST,DEV)
        if len(tr)<10: continue
        t=np.array([x[0] for x in tr]); sd=np.array([x[1] for x in tr])
        w=t[t>0]; lo=t[t<=0]; pf=w.sum()/abs(lo.sum()) if len(lo)>0 else 99
        if pf>=1.4: c14+=1
        at.extend(t); ab.extend(t[sd==0]); as_.extend(t[sd==1])
    at=np.array(at); ab=np.array(ab); as_=np.array(as_)
    wpf=at[at>0].sum()/abs(at[at<=0].sum()) if len(at[at<=0])>0 else 99
    bpf=(ab[ab>0].sum()/abs(ab[ab<=0].sum())) if len(ab[ab<=0])>0 else 99
    spf=(as_[as_>0].sum()/abs(as_[as_<=0].sum())) if len(as_[as_<=0])>0 else 99
    print(f'[{label}] LT={LT} ST={ST} DEV={DEV} | #14={c14} 全PF={wpf:.2f} 多PF={bpf:.2f} 空PF={spf:.2f}')

# 旧平衡版 08-25
b_old=lgb.Booster(model_file='ml_v6_results/model_v6_3class.txt')
print('=== 旧平衡版 model_v6_3class.txt (612树, 08-25) ===')
evaluate(b_old,0.45,0.48,0.8,'OLD')
evaluate(b_old,0.45,0.45,0.8,'OLD2')
evaluate(b_old,0.40,0.45,0.8,'OLD3')

# 当前 08-27
b_new=lgb.Booster(model_file='ml_v6_results/model_v6.txt')
print('\n=== 当前 model_v6.txt (1500树, 08-27) ===')
evaluate(b_new,0.45,0.48,0.8,'NEW')
evaluate(b_new,0.45,0.45,0.8,'NEW2')
evaluate(b_new,0.40,0.45,0.8,'NEW3')
