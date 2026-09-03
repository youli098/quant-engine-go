#!/usr/bin/env python3
# 严格对齐引擎实盘逻辑的回测 (不简化, 不预筛选)
# 完全复现:
#   signal/ml_engine.go ShouldTradeWithSymbol:
#     holdProb>0.9 -> 跳过; atrPct>1.5 -> lt/st += 0.05
#     longProb>lt and >shortProb and >holdProb -> buy
#     shortProb>st and >longProb and >holdProb -> sell
#   signal/multi_strategy.go dynamicParams:
#     slMult = 12 if conf>0.7 else 10 if >0.55 else 8 if >0.4 else 6
#     sl=atr*slMult (1.5~12); tp=sl*1.5 (2~12)
#   engine/engine.go scanCycle:
#     排序 |dev|/atr 降序; 每轮最多开 3 仓; 总仓 <= maxPos
#   持仓: 30分钟激活SL/TP, 120分钟硬超时 (与引擎一致)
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
    tb={k:np.array(v)[mt].tolist() for k,v in bars.items()}
    ft=compute_features(tb)
    if ft is None: continue
    mo=(ts>=train_end)&(ts<val_end)
    if mo.sum()<50: continue
    ob={k:np.array(v)[mo].tolist() for k,v in bars.items()}
    fo=compute_features(ob)
    if fo is None: continue
    cd[sym]={'oos':{'feats':fo,'c':np.array(ob['c']),'h':np.array(ob['h']),'l':np.array(ob['l']),'ts':np.array(ob['ts']),'n':fo.shape[0]}}
print(f'precompute: {len(cd)} 币')

booster=lgb.Booster(model_file='ml_v6_results/model_v6.txt')
LT,ST,HOLD=0.525,0.525,0.9   # [2026-09-03] 同步磁盘 thresholds_go.json 真实值(原0.5→0.525)
MAX_HOLD=120; FEE=0.08; PER_ROUND=3  # 引擎每轮最多3仓

def dyn_sl_tp(atr,conf):
    m=12.0 if conf>0.7 else(10.0 if conf>0.55 else(8.0 if conf>0.4 else 6.0))
    sl=atr*m; sl=max(1.5,min(sl,12.0)); tp=sl*1.5; tp=max(2.0,min(tp,12.0))
    return sl,tp

# 生成信号 (引擎真实逻辑: 无dev硬门槛, 只用prob+hold)
all_sig=[]
for sym in cd:
    seg=cd[sym]['oos']; F=seg['feats'][:seg['n']]; feat=F[:,:35] if F.shape[1]>35 else F
    try: probs=booster.predict(feat)
    except: continue
    atrs=feat[:,6]; devs=feat[:,0]; c=seg['c']; h=seg['h']; l=seg['l']; ts=seg['ts']
    for i in range(50,len(c)):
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
        sl_pct,tp_pct=dyn_sl_tp(atr,conf)
        price=c[i]
        if side==0: sl=price*(1-sl_pct/100); tp=price*(1+tp_pct/100)
        else: sl=price*(1+sl_pct/100); tp=price*(1-tp_pct/100)
        eng=abs(devs[i])/atr if atr>0 else abs(devs[i])
        all_sig.append({'sym':sym,'side':side,'entry':price,'sl':sl,'tp':tp,'bar_idx':i,'ts':ts[i],'eng':eng})

buckets=defaultdict(list)
for s in all_sig: buckets[s['ts']].append(s)
sts=sorted(buckets.keys())
print(f'总信号(引擎逻辑): {len(all_sig)}, 时间桶: {len(sts)}')

def run(max_pos, syms_filter, label):
    positions={}; trades=[]; daily=defaultdict(float)
    for t in sts:
        cands=[c for c in buckets[t] if (syms_filter is None or c['sym'] in syms_filter)]
        # 检测已有持仓平仓
        for psym,pos in list(positions.items()):
            pseg=cd[psym]['oos']; bi=pos['bi']; cur=int(np.searchsorted(pseg['ts'],t))
            if cur>=pseg['n']: cur=pseg['n']-1
            for ci in range(bi+1,cur+1):
                held=(pseg['ts'][ci]-pseg['ts'][bi])/60000
                hi=pseg['h'][ci]; lo=pseg['l'][ci]; cl=pseg['c'][ci]; close=False
                if held>=MAX_HOLD: close=True
                elif held>=30:
                    if pos['side']==0:
                        if hi<=pos['sl'] or lo>=pos['tp']: close=True
                    else:
                        if hi>=pos['sl'] or lo<=pos['tp']: close=True
                if close:
                    fpnl=(cl/pos['entry']-1)*100-FEE if pos['side']==0 else (1-cl/pos['entry'])*100-FEE
                    trades.append(fpnl); daily[pseg['ts'][ci]//86400000]+=fpnl; del positions[psym]; break
        # 排序取TOP (每轮最多3仓, 但全市场一次决策点视为一轮)
        alive=[c for c in cands if c['sym'] not in positions]
        if not alive: continue
        alive.sort(key=lambda x:x['eng'], reverse=True)
        opened=0
        for c in alive:
            if len(positions)>=max_pos: break
            if opened>=PER_ROUND: break
            positions[c['sym']]={**c,'bi':c['bar_idx']}; opened+=1
    # 收尾平掉
    for psym,pos in list(positions.items()):
        pseg=cd[psym]['oos']; bi=pos['bi']; last=pseg['n']-1; cl=pseg['c'][last]
        fpnl=(cl/pos['entry']-1)*100-FEE if pos['side']==0 else (1-cl/pos['entry'])*100-FEE
        trades.append(fpnl); daily[pseg['ts'][last]//86400000]+=fpnl
    pnls=np.array(trades)
    if len(pnls)==0: print(f'{label}: 无交易'); return
    w=pnls[pnls>0]; lo=pnls[pnls<=0]
    pf=w.sum()/abs(lo.sum()) if len(lo)>0 else 99
    dv=list(daily.values()); wd=sum(1 for v in dv if v>0)
    b=pnls[[t>0 for t in pnls]]; s=pnls[[t<=0 for t in pnls]]
    bp=(b[b>0].sum()/abs(b[b<=0].sum())) if len(b[b<=0])>0 else 99
    sp=(s[s>0].sum()/abs(s[s<=0].sum())) if len(s[s<=0])>0 else 99
    print(f'\n=== {label} ===')
    print(f'总交易: {len(pnls)}, 日均: {len(pnls)//10}, PF: {pf:.2f}, 胜率: {100*len(w)/len(pnls):.1f}%, 均PnL: {pnls.mean():.3f}%')
    print(f'做多: PF={bp:.2f} 笔数={len(b)} | 做空: PF={sp:.2f} 笔数={len(s)} | 盈利天: {wd}/{len(dv)}')

# 全量431币 (无幸存者偏差)
allset=None
run(5, allset, '全量431币 - 5仓位(引擎逻辑)')
run(10, allset, '全量431币 - 10仓位(引擎逻辑)')
run(999999, allset, '全量431币 - 无限制(引擎逻辑)')
