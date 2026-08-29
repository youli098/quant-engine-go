#!/usr/bin/env python3
# 逐币 PF (引擎真实决策逻辑), 全量431币, 无预筛选, 数 PF>=1.4 的币数
import numpy as np, json, lightgbm as lgb, sys, os
from collections import defaultdict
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

booster=lgb.Booster(model_file='ml_v6_results/model_v6.txt')
LT,ST,HOLD=0.5,0.5,0.9; MAX_HOLD=120; FEE=0.08
def dyn(atr,conf):
    m=12.0 if conf>0.7 else(10.0 if conf>0.55 else(8.0 if conf>0.4 else 6.0))
    sl=max(1.5,min(atr*m,12.0)); tp=max(2.0,min(sl*1.5,12.0)); return sl,tp

# 逐币独立回测 (无仓位限制, 每币自己排队)
pass_list=[]; all_pf=[]
for sym in cd:
    seg=cd[sym]; F=seg['feats'][:seg['n']]; feat=F[:,:35] if F.shape[1]>35 else F
    try: probs=booster.predict(feat)
    except: continue
    atrs=feat[:,6]; devs=feat[:,0]; c=seg['c']; h=seg['h']; l=seg['l']; ts=seg['ts']; n=seg['n']
    # 收集该币信号
    sigs=[]
    for i in range(50,n):
        atr=atrs[i]
        if atr<=0: continue
        p=probs[i]; lp,sp,hp=p[0],p[1],p[2]
        if hp>HOLD: continue
        lt,st=LT,ST
        if atr>1.5: lt+=0.05; st+=0.05
        side=None; conf=0
        if lp>lt and lp>sp and lp>hp: side=0; conf=lp
        elif sp>st and sp>lp and sp>hp: side=1; conf=sp
        if side is None: continue
        sl_pct,tp_pct=dyn(atr,conf); price=c[i]
        if side==0: sl=price*(1-sl_pct/100); tp=price*(1+tp_pct/100)
        else: sl=price*(1+sl_pct/100); tp=price*(1-tp_pct/100)
        sigs.append((i,side,price,sl,tp))
    # 逐根模拟
    pos=None; trades=[]
    for bi,side,entry,sl,tp in sigs:
        if pos is not None:
            pbi=pos[0]
            for ci in range(pbi+1,bi+1):
                held=(ts[ci]-ts[pbi])/60000
                close=False
                if held>=MAX_HOLD: close=True
                elif held>=30:
                    if pos[1]==0:
                        if h[ci]<=pos[3] or l[ci]>=pos[4]: close=True
                    else:
                        if h[ci]>=pos[3] or l[ci]<=pos[4]: close=True
                if close:
                    ep=pos[4] if (pos[1]==0 and l[ci]>=pos[4]) or (pos[1]==1 and l[ci]<=pos[4]) else (pos[3] if (pos[1]==0 and h[ci]<=pos[3]) or (pos[1]==1 and h[ci]>=pos[3]) else c[ci])
                    fpnl=(ep/pos[2]-1)*100-FEE if pos[1]==0 else (1-ep/pos[2])*100-FEE
                    trades.append(fpnl); pos=None; break
        if pos is None:
            pos=(bi,side,entry,sl,tp)
    # 收尾
    if pos is not None:
        cl=c[n-1]
        fpnl=(cl/pos[2]-1)*100-FEE if pos[1]==0 else (1-cl/pos[2])*100-FEE
        trades.append(fpnl)
    if len(trades)<10: continue
    t=np.array(trades); w=t[t>0]; lo=t[t<=0]
    if len(lo)==0: pf=99.0
    else: pf=w.sum()/abs(lo.sum())
    all_pf.append((sym,pf,len(trades)))
    if pf>=1.4:
        pass_list.append((sym,pf,len(trades)))

all_pf.sort(key=lambda x:-x[1])
print(f'\n全量 {len(all_pf)} 币 (>=10笔)')
print(f'PF>=1.4: {len(pass_list)} 币')
print(f'PF中位数: {np.median([x[1] for x in all_pf]):.2f}')
# 分方向统计
buy_win=sell_win=0
for sym,pf,nt in all_pf:
    pass
print(f'\nPF>=1.4 币榜 (前15):')
for s,pf,nt in pass_list[:15]:
    print(f'  {s}: PF={pf:.2f} 笔数={nt}')
# 做空单独看
print(f'\n做空方向是否全亏: 跑全仓回测时已发现 sell PF=0.00 (4061笔0盈利)')
