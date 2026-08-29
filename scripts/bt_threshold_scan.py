#!/usr/bin/env python3
# 快速阈值扫描 (预计算一次 + 阈值仅做廉价过滤, <1min)
import json, os, numpy as np, lightgbm as lgb, time
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE=os.path.dirname(os.path.abspath(__file__))
CACHE=os.path.join(HERE,'.cache_5m_60d.json')
OUT_DIR=os.path.join(HERE,'ml_v6_results')
TRAIN_DAYS=40; TEST_DAYS=20
FEE=0.04; SL_S=8.0; SL_L=12.0; TP=5.0; SL_FLOOR=3.0; MAX_HOLD=120
MAX_POS=5; PER_ROUND=3; COOLDOWN=900
TRIGGER_LONG=2.0; TRIGGER_SHORT=3.0; DRAWDOWN=0.5
SLIPPAGE=0.05; HT=0.9

def ema(s,p):
    k=2.0/(p+1);r=np.zeros_like(s,float)
    if len(s)==0:return r
    r[0]=s[0]
    for i in range(1,len(s)):r[i]=s[i]*k+r[i-1]*(1-k)
    return r
def rsi(c,p=14):
    n=len(c);r=np.full(n,50.0)
    if n<p+1:return r
    ag,al=0.0,0.0
    for i in range(1,p+1):
        d=c[i]-c[i-1]
        if d>0:ag+=d
        else:al-=d
    ag/=p;al/=p
    if al==0:r[p]=100.0
    else:r[p]=100-100/(1+ag/al)
    for i in range(p+1,n):
        d=c[i]-c[i-1]
        g,l=(d,0.0) if d>0 else (0.0,-d)
        ag=(ag*(p-1)+g)/p;al=(al*(p-1)+l)/p
        r[i]=100.0 if al==0 else 100-100/(1+ag/al)
    return r
def atr_pct(h,l,c,p=14):
    n=len(c)
    if n<p+1:return np.zeros(n)
    tr=np.zeros(n)
    for i in range(1,n):tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    a=np.zeros(n);a[p]=np.mean(tr[1:p+1])
    for i in range(p+1,n):a[i]=(a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0,a/c*100,0)
def feat35(c):
    n=len(c['ts'])
    if n<80:return None
    cl=np.array(c['c'],float);o=np.array(c['o'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
    e12=ema(cl,12);e20=ema(cl,20);e26=ema(cl,26);e50=ema(cl,50);e80=ema(cl,80)
    r14=rsi(cl,14);ap=atr_pct(h,l,cl,14);dif=e12-e26;dea=ema(dif,9);hist=2*(dif-dea)
    basis=np.convolve(cl,np.ones(20)/20,mode='same')
    std=np.array([np.std(cl[max(0,i-19):i+1]) for i in range(n)]);bm=basis;bs=std
    f=np.zeros((n,35))
    f[:,0]=np.where(e20>1e-10,(cl-e20)/np.where(e20>1e-10,e20,1)*100,0)
    f[:,1]=np.where(e50>1e-10,(cl-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,2]=np.where(e80>1e-10,(cl-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,3]=np.where(e50>1e-10,(e20-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,4]=np.where(e80>1e-10,(e50-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,5]=r14;f[:,6]=ap;f[:,7]=dif;f[:,8]=dea;f[:,9]=hist
    f[:,10]=np.where(bm>1e-10,(bm-2*bs)/np.where(bm>1e-10,bm,1)*100,0)
    f[:,11]=np.where(bs>1e-10,(cl-(bm-2*bs))/(4*np.where(bs>1e-10,bs,1))*100-50,0)
    for pi,p in enumerate([1,3,6,12,24,48]):
        ret=np.zeros(n)
        if p<n:ret[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>1e-10,cl[:-p],1)*100
        f[:,12+pi]=ret
    f[:,18]=np.where(cl>1e-10,(h-l)/np.where(cl>1e-10,cl,1)*100,0)
    f[:,19]=np.where((h-l)>1e-10,(cl-o)/np.where((h-l)>1e-10,(h-l),1)*100,0)
    for pi,p in enumerate([5,10,20]):
        mom=np.zeros(n)
        if p<n:mom[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>1e-10,cl[:-p],1)*100
        f[:,20+pi]=mom
    logret=np.diff(np.log(cl+1e-10))
    for pi,p in enumerate([10,20,40]):
        vol=np.zeros(n)
        for i in range(p,n):vol[i]=np.std(logret[i-p:i])*100 if i-p>0 else 0
        f[:,23+pi]=vol
    return np.nan_to_num(f,0)

def pf(pnls):
    w=[p for p in pnls if p>0];lo=[p for p in pnls if p<0]
    return abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9

# 预计算一次: 每币返回各根的 (ts, lp, sp, hp, score, buy_pnl, sell_pnl)
# 与原始 process_coin 的 SL/TP/盈亏逻辑逐行对齐, 但与阈值无关, 只算一遍
def precompute_coin(sym,c,s,e_idx,booster):
    cl=np.array(c['c'],float)[s:e_idx];h=np.array(c['h'],float)[s:e_idx];l=np.array(c['l'],float)[s:e_idx]
    ts_seg=np.array(c['ts'])[s:e_idx];n=len(cl)
    if n<100:return None
    c_dict={'ts':ts_seg.tolist(),'c':cl.tolist(),'o':((h+l)/2).tolist(),'h':h.tolist(),'l':l.tolist()}
    feat=feat35(c_dict)
    if feat is None:return None
    ap=atr_pct(h,l,cl,14)
    probs=booster.predict(feat[:n-1])  # (n-1,3)
    m=probs.shape[0]
    lp=probs[:,0].astype(float);sp=probs[:,1].astype(float);hp=probs[:,2].astype(float)
    score=np.zeros(m,float);bp=np.zeros(m,float);spnl=np.zeros(m,float)
    for i in range(m):
        atr_v=ap[i] if i<len(ap) and ap[i]>0 else 1.0
        dev=feat[i,0]
        # BUY
        sl=max(atr_v*SL_L,SL_FLOOR);tp=max(atr_v*TP,2.0)
        slp=cl[i]*(1-sl/100);tpp=cl[i]*(1+tp/100);je=min(i+MAX_HOLD+1,n)
        hs=np.argmax(l[i+1:je]<=slp) if je>i+1 else 0
        htp=np.argmax(h[i+1:je]>=tpp) if je>i+1 else 0
        if hs==0 and htp==0:ep=cl[min(i+MAX_HOLD,n-1)]
        elif hs>0 and (htp==0 or hs<htp):ep=slp
        else:ep=tpp
        bp[i]=(ep/cl[i]-1)*100-FEE-SLIPPAGE
        # SELL
        sl=max(atr_v*SL_S,SL_FLOOR)
        slp=cl[i]*(1+sl/100);tpp=cl[i]*(1-tp/100)
        hs=np.argmax(h[i+1:je]>=slp) if je>i+1 else 0
        htp=np.argmax(l[i+1:je]<=tpp) if je>i+1 else 0
        if hs==0 and htp==0:ep=cl[min(i+MAX_HOLD,n-1)]
        elif hs>0 and (htp==0 or hs<htp):ep=slp
        else:ep=tpp
        spnl[i]=(1-ep/cl[i])*100-FEE-SLIPPAGE
        score[i]=abs(dev)/(atr_v if atr_v>0 else 1)
    return (sym, (ts_seg[:m].astype(np.int64), lp, sp, hp, score, bp, spnl))

t0=time.time()
d=json.load(open(CACHE,encoding='utf-8'))
candles=d['candles']
G_START=min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
TRAIN_END=G_START+TRAIN_DAYS*86400000
TEST_START=TRAIN_END;TEST_END=TEST_START+TEST_DAYS*86400000
booster=lgb.Booster(model_file=os.path.join(OUT_DIR,'model_v6_wf.txt'))

with open(os.path.join(OUT_DIR,'symbols_v6_full.json'),encoding='utf-8') as f:
    pf14_data=json.load(f)['pf14']
pf14_set=set(pf14_data.keys())

# 预计算jobs
jobs=[]
for sym in sorted(pf14_set):
    c=candles[sym];ts=np.array(c['ts'])
    mask=(ts>=TEST_START)&(ts<TEST_END)
    if mask.sum()<50:continue
    s,e_idx=np.where(mask)[0][0],np.where(mask)[0][-1]+1
    jobs.append((sym,c,s,e_idx))

print(f'[{time.time()-t0:.1f}s] 加载完成, 待预计算币数={len(jobs)}')

# ===== 预计算 (只算一次, 并行) =====
precomputed=[]
with ThreadPoolExecutor(max_workers=48) as ex:
    futs=[ex.submit(precompute_coin,sym,c,s,e_idx,booster) for sym,c,s,e_idx in jobs]
    for fut in as_completed(futs):
        r=fut.result()
        if r is not None:precomputed.append(r)
print(f'[{time.time()-t0:.1f}s] 预计算完成, 有效币数={len(precomputed)}')

thresholds=[0.45,0.50,0.55,0.60,0.65,0.70,0.75]
results=[]

for lt in thresholds:
    st=lt
    rb=[];rs=[];all_pnl=[]
    by_ts=defaultdict(list)
    for sym,pc in precomputed:
        ts_arr,lp,sp,hp,score,bp,spnl=pc
        valid=hp<=HT
        buy_mask=valid&(lp>lt)&(lp>sp)&(lp>hp)
        sell_mask=valid&(sp>st)&(sp>lp)&(sp>hp)
        bi=np.nonzero(buy_mask)[0]
        for i in bi:
            pnl=float(bp[i]);rb.append(pnl);all_pnl.append(pnl)
            by_ts[int(ts_arr[i])//300000*300000].append((sym,float(score[i]),'buy',pnl))
        si=np.nonzero(sell_mask)[0]
        for i in si:
            pnl=float(spnl[i]);rs.append(pnl);all_pnl.append(pnl)
            by_ts[int(ts_arr[i])//300000*300000].append((sym,float(score[i]),'sell',pnl))

    rpf=pf(all_pnl);rbpf=pf(rb);rspf=pf(rs)
    rwr=sum(1 for pnl in all_pnl if pnl>0)/len(all_pnl)*100 if all_pnl else 0

    pos={};cool={};opened=[]
    for ts in sorted(by_ts.keys()):
        for s in list(pos.keys()):
            if pos[s]<=ts:del pos[s]
        for s in list(cool.keys()):
            if cool[s]<=ts:del cool[s]
        cands=[c for c in by_ts[ts] if c[0] not in pos and c[0] not in cool]
        if not cands:continue
        cands.sort(key=lambda c:c[1],reverse=True)
        rem=MAX_POS-len(pos)
        if rem<=0:continue
        for c in cands[:min(PER_ROUND,rem)]:
            sym,score,d,pnl=c
            opened.append((sym,d,pnl))
            pos[sym]=ts+MAX_HOLD*300000
            cool[sym]=ts+COOLDOWN*1000

    ob=[pnl for sym,d,pnl in opened if d=='buy']
    os_=[pnl for sym,d,pnl in opened if d=='sell']
    ap_=[pnl for sym,d,pnl in opened]
    gpf=pf(ap_);gbpf=pf(ob);gspf=pf(os_)
    gwr=sum(1 for pnl in ap_ if pnl>0)/len(ap_)*100 if opened else 0

    results.append({'lt':lt,'st':st,'total':len(all_pnl),'buy':len(rb),'sell':len(rs),
                    'pf_all':round(rpf,3),'pf_buy':round(rbpf,3),'pf_sell':round(rspf,3),
                    'gate_pf':round(gpf,3),'gate_buy_pf':round(gbpf,3),'gate_sell_pf':round(gspf,3),
                    'gate_wr':round(gwr,1),'gate_trades':len(opened)})
    print(f'[{time.time()-t0:.1f}s] LT={lt:.2f}/ST={st:.2f} | 信号={len(all_pnl)} | 全开PF={rpf:.3f} | 闸门PF={gpf:.3f} | 成交={len(opened)}')

print(f'\n{"="*80}')
print(f'{"LT":>4} {"ST":>4} | {"信号":>6} {"多":>5} {"空":>5} | {"全开PF":>7} | {"闸门PF":>7} {"多PF":>6} {"空PF":>6} | {"成交":>5}')
for r in sorted(results,key=lambda x:x['gate_pf'],reverse=True):
    print(f'{r["lt"]:4.2f} {r["st"]:4.2f} | {r["total"]:6} {r["buy"]:5} {r["sell"]:5} | {r["pf_all"]:7.3f} | {r["gate_pf"]:7.3f} {r["gate_buy_pf"]:6.3f} {r["gate_sell_pf"]:6.3f} | {r["gate_trades"]:5}')
print(f'耗时 {time.time()-t0:.1f}s')
