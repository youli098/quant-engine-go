#!/usr/bin/env python3
# 对当前三分类模型(model_v6.txt)做参数网格扫描, 找最佳 PF 配置
# 对齐引擎逻辑: dynamicParams(sl=atr*mult by conf, tp=sl*1.5), hold过滤, atr>1.5加阈值
# 注意: 引擎实盘 ml_engine.go 写死 holdProb>Hold 跳过(Hold默认0.9),
#       所以 use_hold=False 的组合只代表"回测理想值", 实盘需改引擎才跑得出
import numpy as np, json, lightgbm as lgb, time, sys, os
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
FEE=0.08; MAX_HOLD=120
def dyn(atr,conf):
    m=12.0 if conf>0.7 else(10.0 if conf>0.55 else(8.0 if conf>0.4 else 6.0))
    sl=max(1.5,min(atr*m,12.0)); tp=max(2.0,min(sl*1.5,12.0)); return sl,tp

print('预生成 raw signals...')
pre={}
for sym in cd:
    seg=cd[sym]; F=seg['feats'][:seg['n']]; feat=F[:,:35] if F.shape[1]>35 else F
    try: probs=booster.predict(feat)
    except: continue
    atrs=feat[:,6]; devs=feat[:,0]
    c=seg['c']; h=seg['h']; l=seg['l']; ts=seg['ts']; n=seg['n']
    sigs=[]
    for i in range(50,n):
        atr=atrs[i]
        if atr<=0: continue
        sigs.append((i, probs[i,0], probs[i,1], probs[i,2], atr, abs(devs[i])))
    pre[sym]=(sigs,c,h,l,ts,n)
print(f'预生成完成: {len(pre)} 币')

def sim_coin(sym, LT, ST, use_hold, HOLD, DEV):
    sigs,c,h,l,ts,n = pre[sym]
    pos=None; trades=[]
    for (i,lp,sp,hp,atr,dev) in sigs:
        if use_hold and hp>HOLD: continue
        lt,st=LT,ST
        if atr>1.5: lt+=0.05; st+=0.05
        side=None; conf=0
        devok=(DEV<=0 or dev>=DEV)
        if lp>lt and lp>sp and lp>hp and devok: side=0; conf=lp
        elif sp>st and sp>lp and sp>hp and devok: side=1; conf=sp
        if side is None: continue
        if pos is not None:
            pbi=pos[0]
            for ci in range(pbi+1, i+1):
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
                    trades.append((fpnl,pos[1])); pos=None; break
        if pos is None:
            sl_pct,tp_pct=dyn(atr,conf); price=c[i]
            if side==0: sl=price*(1-sl_pct/100); tp=price*(1+tp_pct/100)
            else: sl=price*(1+sl_pct/100); tp=price*(1-tp_pct/100)
            pos=(i,side,price,sl,tp)
    if pos is not None:
        cl=c[n-1]
        fpnl=(cl/pos[2]-1)*100-FEE if pos[1]==0 else (1-cl/pos[2])*100-FEE
        trades.append((fpnl,pos[1]))
    return trades

# 定向验证: 记忆参数
print('\n=== 定向验证 记忆参数 (LT=0.45,ST=0.48,no_hold,DEV=0.8) ===')
mem_trades=[]; mem_b=[]; mem_s=[]; mem14=0
for sym in pre:
    tr=sim_coin(sym,0.45,0.48,False,0.0,0.8)
    if len(tr)<10: continue
    t=np.array([x[0] for x in tr]); sd=np.array([x[1] for x in tr])
    w=t[t>0]; lo=t[t<=0]; pf=w.sum()/abs(lo.sum()) if len(lo)>0 else 99
    if pf>=1.4: mem14+=1
    mem_trades.extend(t); mem_b.extend(t[sd==0]); mem_s.extend(t[sd==1])
mt=np.array(mem_trades); mb=np.array(mem_b); ms=np.array(mem_s)
mw=mt[mt>0]; mlo=mt[mt<=0]; mwpf=mw.sum()/abs(mlo.sum()) if len(mlo)>0 else 99
print(f'过PF>=1.4币数: {mem14} | 全市场加权PF: {mwpf:.2f} | 多PF: {(mb[mb>0].sum()/abs(mb[mb<=0].sum())) if len(mb[mb<=0])>0 else 99:.2f} | 空PF: {(ms[ms>0].sum()/abs(ms[ms<=0].sum())) if len(ms[ms<=0])>0 else 99:.2f}')

# 网格
grid=[]
for LT in [0.45,0.48,0.50]:
    for ST in [0.45,0.48,0.50]:
        for use_hold in [False,True]:
            for DEV in [0.0,0.8]:
                grid.append((LT,ST,use_hold,0.9 if use_hold else 0.0,DEV))
print(f'\n网格: {len(grid)} 组, 开始扫描...')
results=[]
t0=time.time()
for gi,(LT,ST,use_hold,HOLD,DEV) in enumerate(grid):
    at=[]; ab=[]; as_=[]; c14=0
    for sym in pre:
        tr=sim_coin(sym,LT,ST,use_hold,HOLD,DEV)
        if len(tr)<10: continue
        t=np.array([x[0] for x in tr]); sd=np.array([x[1] for x in tr])
        w=t[t>0]; lo=t[t<=0]; pf=w.sum()/abs(lo.sum()) if len(lo)>0 else 99
        if pf>=1.4: c14+=1
        at.extend(t); ab.extend(t[sd==0]); as_.extend(t[sd==1])
    at=np.array(at); ab=np.array(ab); as_=np.array(as_)
    wpf=at[at>0].sum()/abs(at[at<=0].sum()) if len(at[at<=0])>0 else 99
    bpf=(ab[ab>0].sum()/abs(ab[ab<=0].sum())) if len(ab[ab<=0])>0 else 99
    spf=(as_[as_>0].sum()/abs(as_[as_<=0].sum())) if len(as_[as_<=0])>0 else 99
    results.append((LT,ST,use_hold,DEV,c14,wpf,bpf,spf))
    if (gi+1)%6==0: print(f'  ...{gi+1}/{len(grid)} 用时{time.time()-t0:.0f}s')

results.sort(key=lambda x:-x[4])
print(f'\n=== 排名(过PF>=1.4币数) 总用时{time.time()-t0:.0f}s ===')
print(f'{"LT":>5} {"ST":>5} {"hold":>5} {"DEV":>5} {"#14":>5} {"wPF":>6} {"bPF":>6} {"sPF":>6}')
for r in results[:12]:
    print(f'{r[0]:>5} {r[1]:>5} {str(r[2]):>5} {r[3]:>5} {r[4]:>5} {r[5]:>6.2f} {r[6]:>6.2f} {r[7]:>6.2f}')
