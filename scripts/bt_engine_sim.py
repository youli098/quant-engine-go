#!/usr/bin/env python3
# 引擎闸门回测: 模拟实盘 scanCycle 的"每轮最多3仓 + 总仓<=5"限制
# 对比两种排序规则下的真实聚合PF:
#   A) 异常度降序 (原引擎逻辑: |dev|/ATR%)
#   B) PF降序 (方案A)
# 框架与 bt_v6_fair 完全一致: 三分类 + SL=ATR*8/12 + TP=ATR*5 + MAX_HOLD=120 + FEE=0.04
import json, os, numpy as np, lightgbm as lgb, time
from concurrent.futures import ThreadPoolExecutor, as_completed
from collections import defaultdict
from numpy.lib.stride_tricks import sliding_window_view

HERE=os.path.dirname(os.path.abspath(__file__))
CACHE=os.path.join(HERE,'.cache_5m_60d.json')
FEE_PCT=0.04; SL_S=8.0; SL_L=12.0; TP_MULT=5.0; SL_FLOOR=3.0; MAX_HOLD=120
MAX_POS=5; PER_ROUND=3

def _ema(s,p):
    s=np.asarray(s,dtype=np.float64);n=len(s);out=np.zeros(n)
    if n<p:return out
    k=2.0/(p+1);out[p-1]=np.mean(s[:p])
    for i in range(p,n):out[i]=s[i]*k+out[i-1]*(1-k)
    return out
def calc_rsi(c,p=14):
    c=np.asarray(c,float);n=len(c)
    if n<p+1:return np.full(n,50.0)
    d=np.diff(c);g=np.where(d>0,d,0.0);lo=np.where(d<0,-d,0.0)
    ag,al=np.mean(g[:14]),np.mean(lo[:14]);r=np.full(n,50.0)
    for i in range(14,n):
        ag=(ag*13+g[i-1])/14;al=(al*13+lo[i-1])/14
        r[i]=100-100/(1+ag/al) if al>0 else 100
    return r
def atr_pct(h,l,c,p=14):
    n=len(c)
    if n<p+1:return np.zeros(n)
    tr=np.zeros(n);tr[1:]=np.maximum.reduce([h[1:]-l[1:],np.abs(h[1:]-c[:-1]),np.abs(l[1:]-c[:-1])])
    a=np.zeros(n);a[p]=np.mean(tr[1:p+1])
    for i in range(p+1,n):a[i]=(a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0,a/c*100,0)
def feat35(c):
    n=len(c['ts'])
    if n<80:return None
    cl=np.array(c['c'],float);o=np.array(c['o'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
    e12=_ema(cl,12);e20=_ema(cl,20);e26=_ema(cl,26);e50=_ema(cl,50);e80=_ema(cl,80)
    r14=calc_rsi(cl,14);ap=atr_pct(h,l,cl,14);dif=e12-e26;dea=_ema(dif,9);hist=2*(dif-dea)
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
        if n>p:
            sw=sliding_window_view(logret,p)
            vol[p:]=sw.std(axis=1)*100
        f[:,23+pi]=vol
    hrs=np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26]=np.sin(2*np.pi*hrs/24);f[:,27]=np.cos(2*np.pi*hrs/24)
    return np.nan_to_num(f,0)
def gen_signals(ts,cl,h,l,feat,ap,pred,s,e,lt,st,ht):
    seg=slice(s,min(e,len(cl)-1));fs=feat[seg]
    if len(fs)==0:return []
    probs=pred(fs);idx=np.arange(s,min(e,len(cl)-1))
    lp,sp,hp=probs[:,0],probs[:,1],probs[:,2]
    sig_buy=(hp<=ht)&(lp>lt)&(lp>sp)&(lp>hp)
    sig_sell=(hp<=ht)&(sp>st)&(sp>lp)&(sp>hp)
    out=[]
    for k in range(len(idx)):
        i=idx[k]
        if sig_buy[k]:direction='buy'
        elif sig_sell[k]:direction='sell'
        else:continue
        atr_v=ap[i] if i<len(ap) else 1.0
        if direction=='buy':
            sl=max(atr_v*SL_L,SL_FLOOR);tp=max(atr_v*TP_MULT,2.0)
            slp=cl[i]*(1-sl/100);tpp=cl[i]*(1+tp/100);j_end=min(i+MAX_HOLD+1,len(cl))
            hs=np.argmax(l[i+1:j_end]<=slp) if j_end>i+1 else 0
            htp=np.argmax(h[i+1:j_end]>=tpp) if j_end>i+1 else 0
        else:
            sl=max(atr_v*SL_S,SL_FLOOR);tp=max(atr_v*TP_MULT,2.0)
            slp=cl[i]*(1+sl/100);tpp=cl[i]*(1-tp/100);j_end=min(i+MAX_HOLD+1,len(cl))
            hs=np.argmax(h[i+1:j_end]>=slp) if j_end>i+1 else 0
            htp=np.argmax(l[i+1:j_end]<=tpp) if j_end>i+1 else 0
        if hs==0 and htp==0:ep=cl[min(i+MAX_HOLD,len(cl)-1)]
        elif hs>0 and (htp==0 or hs<htp):ep=slp
        else:ep=tpp
        pnl=(ep/cl[i]-1)*100-FEE_PCT if direction=='buy' else (1-ep/cl[i])*100-FEE_PCT
        dev=feat[i,0]; atrp=ap[i]
        out.append((int(ts[i]),direction,dev,atrp,pnl))
    return out
def worker(args):
    sym,c,ts,cl,h,l,ap,lt,st,ht,pred=args
    try:
        feat=feat35(c)
        if feat is None:return sym,[]
        mask=(ts>=OOS_START)&(ts<OOS_END);vi=np.where(mask)[0]
        if len(vi)<50:return sym,[]
        sigs=gen_signals(ts,cl,h,l,feat,ap,pred,vi[0],vi[-1]+1,lt,st,ht)
        return sym,sigs
    except:return sym,[]

t0=time.time()
d=json.load(open(CACHE,encoding='utf-8'))
candles=d['candles']
G_START=min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
OOS_START=G_START;OOS_END=G_START+int(60*86400000)
for MODEL in ['model_v6','model_v6_3class']:
    print('\n'+"="*60)
    print('模型:',MODEL)
    print('='*60)
    booster=lgb.Booster(model_file='ml_v6_results/%s.txt'%MODEL)
    mdl=json.load(open('ml_v6_results/%s.json'%MODEL,encoding='utf-8'))
    LT=mdl['best_thresholds']['long'];ST=mdl['best_thresholds']['short'];HT=mdl['best_thresholds']['hold']
    pf_map={}
    if MODEL=='model_v6':
        f=json.load(open('ml_v6_results/symbols_v6_full.json',encoding='utf-8'))
        for s,v in f['pf14'].items(): pf_map[s]=v['pf']

    jobs=[]
    for sym in sorted(candles.keys()):
        c=candles[sym];n=len(c['ts'])
        if n<200:continue
        ts=np.array(c['ts']);cl=np.array(c['c'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
        ap=atr_pct(h,l,cl,14)
        jobs.append((sym,c,ts,cl,h,l,ap,LT,ST,HT,booster.predict))

    all_sigs=[]
    with ThreadPoolExecutor(max_workers=32) as ex:
        for fut in as_completed([ex.submit(worker,j) for j in jobs]):
            sym,sigs=fut.result()
            for s in sigs:
                all_sigs.append((s[0],sym,s[1],s[2],s[3],s[4],pf_map.get(sym,1.0)))

    print(f'信号生成完成: {len(all_sigs)}笔 | 耗时{time.time()-t0:.0f}s')
    all_pnl=[s[5] for s in all_sigs]
    w=[p for p in all_pnl if p>0];lo=[p for p in all_pnl if p<0]
    pf_all=abs(sum(w)/sum(lo)) if lo else 9.9
    bl=[s[5] for s in all_sigs if s[2]=='buy'];sh=[s[5] for s in all_sigs if s[2]=='sell']
    print(f'[全开理论] 交易={len(all_pnl)} PF={pf_all:.3f} WR={len(w)/len(all_pnl)*100:.1f}% 多均={np.mean(bl):.3f} 空均={np.mean(sh):.3f}')

    def simulate(order_by):
        by_ts=defaultdict(list)
        for sig in all_sigs:
            by_ts[sig[0]].append(sig)
        holding={}
        opened=[]  # (pnl, direction)
        for t in sorted(by_ts.keys()):
            for s in list(holding.keys()):
                if holding[s]<=t: del holding[s]
            cands=[c for c in by_ts[t] if c[1] not in holding]
            if not cands: continue
            if order_by=='abs':
                cands.sort(key=lambda c: abs(c[3])/(c[4] if c[4]>0 else 1), reverse=True)
            else:
                cands.sort(key=lambda c: c[6], reverse=True)
            remaining=MAX_POS-len(holding)
            if remaining<=0: continue
            k=min(PER_ROUND,remaining)
            for c in cands[:k]:
                opened.append((c[5], c[2])); holding[c[1]]=t+MAX_HOLD*60000
        return opened

    def agg(op):
        if not op: return ('无交易',0,0,0)
        pnl=[p for p,__ in op]; w=[p for p in pnl if p>0]; lo=[p for p in pnl if p<0]
        pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
        bl=[p for p,d in op if d=='buy']; sh=[p for p,d in op if d=='sell']
        mb=np.mean(bl) if bl else float('nan'); ms=np.mean(sh) if sh else float('nan')
        return (len(op), pf, len(w)/len(pnl)*100, mb, ms)

    for mode in ['abs','pf']:
        op=simulate(mode)
        n,pf,wr,mb,ms=agg(op)
        print(f'[{mode}] 交易={n} PF={pf:.3f} WR={wr:.1f}% 多均={mb:.3f} 空均={ms:.3f}')
print(f'总耗时 {time.time()-t0:.0f}s')
