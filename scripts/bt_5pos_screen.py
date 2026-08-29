#!/usr/bin/env python3
# 用 weekly_pipeline 筛选回测的【完全相同参数】, 验证 5 仓位上限下 PF 是否仍 >=1.4
# 筛选参数: CONF=0.60, DEV=0.8, sl=atr*mult(6~12), tp=sl*1.5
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
CONF=0.60; DEV=0.8; MAX_HOLD=120; FEE=0.08
def dyn_sl_tp(atr,conf):
    m=12.0 if conf>0.7 else(10.0 if conf>0.55 else(8.0 if conf>0.4 else 6.0))
    sl=atr*m; sl=max(1.5,min(sl,12.0)); tp=sl*1.5; tp=max(2.0,min(tp,12.0))
    return sl,tp

# 生成信号 (筛选参数)
all_sig=[]
for sym in cd:
    seg=cd[sym]['oos']; F=seg['feats'][:seg['n']]; feat=F[:,:35] if F.shape[1]>35 else F
    try: probs=booster.predict(feat)
    except: continue
    atrs=feat[:,6]; devs=feat[:,0]; c=seg['c']; h=seg['h']; l=seg['l']; ts=seg['ts']
    for i in range(50,len(c)):
        atr=atrs[i]
        if atr<=0 or abs(devs[i])<DEV: continue
        p=probs[i]; lp,sp,hp=p[0],p[1],p[2]
        side=None; conf=0
        if lp>CONF and lp>sp: side=0; conf=lp
        elif sp>CONF and sp>lp: side=1; conf=sp
        if side is None: continue
        sl_pct,tp_pct=dyn_sl_tp(atr,conf)
        price=c[i]
        if side==0: sl=price*(1-sl_pct/100); tp=price*(1+tp_pct/100)
        else: sl=price*(1+sl_pct/100); tp=price*(1-tp_pct/100)
        all_sig.append({'sym':sym,'side':side,'entry':price,'sl':sl,'tp':tp,'bar_idx':i,'ts':ts[i],'eng':abs(devs[i])/atr if atr>0 else abs(devs[i]),'conf':conf})

buckets=defaultdict(list)
for s in all_sig: buckets[s['ts']].append(s)
sts=sorted(buckets.keys())
print(f'总信号: {len(all_sig)}')

# per-coin PF (无限制, 每币独立)
def per_coin_pf():
    res={}
    for sym in cd:
        seg=cd[sym]['oos']; n=seg['n']; c=seg['c']; h=seg['h']; l=seg['l']; ts=seg['ts']
        # 该币信号
        sigs=[s for s in all_sig if s['sym']==sym]
        sigs.sort(key=lambda x:x['bar_idx'])
        pos=None; trades=[]
        for s in sigs:
            bi=s['bar_idx']
            if pos is not None:
                for ci in range(pos['bi']+1, bi+1):
                    held=(ts[ci]-ts[pos['bi']])/60000
                    if held>=MAX_HOLD or (held>=30 and ((pos['side']==0 and (h[ci]<=pos['sl'] or l[ci]>=pos['tp'])) or (pos['side']==1 and (h[ci]>=pos['sl'] or l[ci]<=pos['tp'])))):
                        ep = pos['tp'] if (pos['side']==0 and l[ci]>=pos['tp']) or (pos['side']==1 and l[ci]<=pos['tp']) else (pos['sl'] if (pos['side']==0 and h[ci]<=pos['sl']) or (pos['side']==1 and h[ci]>=pos['sl']) else c[ci])
                        fpnl=(ep/pos['entry']-1)*100-FEE if pos['side']==0 else (1-ep/pos['entry'])*100-FEE
                        trades.append(fpnl); pos=None; break
            if pos is None:
                pos={'side':s['side'],'entry':s['entry'],'sl':s['sl'],'tp':s['tp'],'bi':bi}
        if trades:
            t=np.array(trades); w=t[t>0]; lo=t[t<=0]
            if len(lo)>0: res[sym]={'pf':w.sum()/abs(lo.sum()),'trades':len(t)}
    return res

print('计算 per-coin PF (无限制)...')
pc=per_coin_pf()
pf14={s:d for s,d in pc.items() if d['pf']>=1.4 and d['trades']>=10}
print(f'PF>=1.4 且 >=10笔: {len(pf14)} 币')
pf_vals=sorted([d['pf'] for d in pf14.values()], reverse=True)
print(f'  PF中位数: {np.median(pf_vals):.2f}, 均值: {np.mean(pf_vals):.2f}')

# 5仓位 (引擎序 |dev|/atr) 只在这137币里选
sel=set(pf14.keys())
buckets2=defaultdict(list)
for s in all_sig:
    if s['sym'] in sel: buckets2[s['ts']].append(s)
sts2=sorted(buckets2.keys())

def run_capped(max_pos, rank, label):
    positions={}; trades=[]; daily=defaultdict(float)
    for t in sts2:
        cands=buckets2[t]
        tc=[c for c in cands if c['sym'] not in positions]
        for psym,pos in list(positions.items()):
            pseg=cd[psym]['oos']; bi=pos['bar_idx']; cur=int(np.searchsorted(pseg['ts'],t))
            if cur>=pseg['n']: cur=pseg['n']-1
            for ci in range(bi+1,cur+1):
                held=(pseg['ts'][ci]-pseg['ts'][bi])/60000
                hi=pseg['h'][ci]; lo=pseg['l'][ci]; cl=pseg['c'][ci]; close=False; r=""
                if held>=MAX_HOLD: close=True; r="超时"
                elif held>=30:
                    if pos['side']==0:
                        if hi<=pos['sl']: close=True; r="SL"
                        elif lo>=pos['tp']: close=True; r="TP"
                    else:
                        if hi>=pos['sl']: close=True; r="SL"
                        elif lo<=pos['tp']: close=True; r="TP"
                if close:
                    fpnl=(cl/pos['entry']-1)*100-FEE if pos['side']==0 else (1-cl/pos['entry'])*100-FEE
                    trades.append(fpnl); daily[pseg['ts'][ci]//86400000]+=fpnl; del positions[psym]; break
        if tc:
            tc.sort(key=lambda x:x[rank], reverse=True)
            for c in tc:
                if len(positions)>=max_pos: break
                positions[c['sym']]={**c,'bi':c['bar_idx']}
    pnls=np.array(trades)
    if len(pnls)==0: print(f'{label}: 无交易'); return
    w=pnls[pnls>0]; lo=pnls[pnls<=0]
    pf=w.sum()/abs(lo.sum()) if len(lo)>0 else 99
    print(f'\n=== {label} (137筛选币) ===')
    print(f'总交易: {len(pnls)}, 日均: {len(pnls)//10}, PF: {pf:.2f}, 胜率: {100*len(w)/len(pnls):.1f}%')

run_capped(999999,'eng','无限制-137币')
run_capped(5,'eng','5仓位-引擎序-137币')
run_capped(10,'eng','10仓位-引擎序-137币')
run_capped(20,'eng','20仓位-引擎序-137币')
run_capped(5,'conf','5仓位-ML序-137币')
