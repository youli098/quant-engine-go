#!/usr/bin/env python3
# Walk-Forward 严格验证 (训练40天+测试20天, 全部用feat35对齐生产)
# 训练→筛选→测试 全部同一特征函数
import json, os, numpy as np, lightgbm as lgb, time
from collections import defaultdict
from datetime import datetime
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE=os.path.dirname(os.path.abspath(__file__))
CACHE=os.path.join(HERE,'.cache_5m_60d.json')
FEE=0.04; SL_S=8.0; SL_L=12.0; TP=5.0; SL_FLOOR=3.0; MAX_HOLD=120
MAX_POS=5; PER_ROUND=3; COOLDOWN=900
EQUITY=113.0; LEVERAGE=10
TRAIN_DAYS=40; TEST_DAYS=20
TRIGGER_LONG=2.0; TRIGGER_SHORT=3.0; DRAWDOWN=0.5
SLIPPAGE=0.05

def _ema(s,p):
    s=np.asarray(s,float);n=len(s);out=np.zeros(n)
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
    """与生产对齐的feat35 (含当前bar信息)"""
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
        for i in range(p,n):vol[i]=np.std(logret[i-p:i])*100 if i-p>0 else 0
        f[:,23+pi]=vol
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
            sl=max(atr_v*SL_L,SL_FLOOR);tp=max(atr_v*TP,2.0)
            slp=cl[i]*(1-sl/100);tpp=cl[i]*(1+tp/100);je=min(i+MAX_HOLD+1,len(cl))
            hs=np.argmax(l[i+1:je]<=slp) if je>i+1 else 0
            htp=np.argmax(h[i+1:je]>=tpp) if je>i+1 else 0
            trigger=TRIGGER_LONG
        else:
            sl=max(atr_v*SL_S,SL_FLOOR);tp=max(atr_v*TP,2.0)
            slp=cl[i]*(1+sl/100);tpp=cl[i]*(1-tp/100);je=min(i+MAX_HOLD+1,len(cl))
            hs=np.argmax(h[i+1:je]>=slp) if je>i+1 else 0
            htp=np.argmax(l[i+1:je]<=tpp) if je>i+1 else 0
            trigger=TRIGGER_SHORT
        dd_bars=-1
        if je>i+1:
            window=cl[i+1:je]
            if direction=='buy':
                run_max=np.maximum.accumulate(window)
                pnl_run=(run_max/cl[i]-1)*100;pnl_cur=(window/cl[i]-1)*100
            else:
                run_min=np.minimum.accumulate(window)
                pnl_run=(1-run_min/cl[i])*100;pnl_cur=(1-window/cl[i])*100
            with np.errstate(divide='ignore',invalid='ignore'):
                dd_mask=(pnl_run>=trigger)&((pnl_run-pnl_cur)/np.where(pnl_run>0,pnl_run,1)>=DRAWDOWN)
            if dd_mask.any():dd_bars=np.argmax(dd_mask)+1
        if dd_bars>0 and (hs==0 or dd_bars<hs) and (htp==0 or dd_bars<htp):
            ep=cl[i+dd_bars];pnl=(ep/cl[i]-1)*100-FEE-SLIPPAGE if direction=='buy' else (1-ep/cl[i])*100-FEE-SLIPPAGE;bars=dd_bars
        elif hs==0 and htp==0:
            ep=cl[min(i+MAX_HOLD,len(cl)-1)];bars=MAX_HOLD
            pnl=(ep/cl[i]-1)*100-FEE-SLIPPAGE if direction=='buy' else (1-ep/cl[i])*100-FEE-SLIPPAGE
        elif hs>0 and (htp==0 or hs<htp):
            ep=slp;pnl=(ep/cl[i]-1)*100-FEE-SLIPPAGE if direction=='buy' else (1-ep/cl[i])*100-FEE-SLIPPAGE;bars=hs
        else:
            ep=tpp;pnl=(ep/cl[i]-1)*100-FEE-SLIPPAGE if direction=='buy' else (1-ep/cl[i])*100-FEE-SLIPPAGE;bars=htp
        out.append((int(ts[i]),direction,feat[i,0],ap[i],pnl,bars))
    return out

def worker(args):
    sym,c,ts,cl,h,l,ap,lt,st,ht,pred=args
    try:
        feat=feat35(c)
        if feat is None:return sym,[]
        mask=(ts>=OOS_START)&(ts<OOS_END);vi=np.where(mask)[0]
        if len(vi)<50:return sym,[]
        return sym,gen_signals(ts,cl,h,l,feat,ap,pred,vi[0],vi[-1]+1,lt,st,ht)
    except:return sym,[]

def pf(pnls):
    w=[p for p in pnls if p>0];lo=[p for p in pnls if p<0]
    return abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9

t0=time.time()
d=json.load(open(CACHE,encoding='utf-8'))
candles=d['candles']
G_START=min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
TRAIN_END=G_START+int(TRAIN_DAYS*86400000)
TEST_START=TRAIN_END;TEST_END=TEST_START+int(TEST_DAYS*86400000)
booster=lgb.Booster(model_file='ml_v6_results/model_v6_wf.txt')
LT=0.5;ST=0.5;HT=0.9

jobs=[]
for sym in sorted(candles.keys()):
    c=candles[sym];n=len(c['ts'])
    if n<200:continue
    ts=np.array(c['ts']);cl=np.array(c['c'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
    ap=atr_pct(h,l,cl,14)
    jobs.append((sym,c,ts,cl,h,l,ap,LT,ST,HT,booster.predict))

# 训练期
OOS_START=G_START;OOS_END=TRAIN_END
train_sigs=[]
with ThreadPoolExecutor(max_workers=48) as ex:
    for fut in as_completed([ex.submit(worker,j) for j in jobs]):
        sym,sigs=fut.result()
        for s in sigs:
            train_sigs.append((s[0],sym,s[1],s[2],s[3],s[4],s[5]))

coin=defaultdict(list)
for ts,sym,d,dev,atrp,pnl,bars in train_sigs:
    coin[sym].append((d,pnl))
pf14_set=set()
for sym,trs in coin.items():
    pn=[p for _,p in trs];w=[p for p in pn if p>0];lo=[p for p in pn if p<0]
    if lo and sum(lo)!=0 and abs(sum(w)/sum(lo))>=1.4:
        pf14_set.add(sym)
print(f'训练期({TRAIN_DAYS}天): {len(train_sigs)}笔 | PF>=1.4: {len(pf14_set)}币 | {time.time()-t0:.1f}s')

# 测试期
OOS_START=TEST_START;OOS_END=TEST_END
test_sigs=[]
with ThreadPoolExecutor(max_workers=48) as ex:
    for fut in as_completed([ex.submit(worker,j) for j in jobs]):
        sym,sigs=fut.result()
        if sym in pf14_set:
            for s in sigs:
                test_sigs.append(s)

print(f'测试期({TEST_DAYS}天): {len(test_sigs)}笔 | {time.time()-t0:.1f}s')

rb=[pnl for ts,d,dev,atrp,pnl,bars in test_sigs if d=='buy']
rs=[pnl for ts,d,dev,atrp,pnl,bars in test_sigs if d=='sell']
all_pnl=[pnl for ts,d,dev,atrp,pnl,bars in test_sigs]
rpf=pf(all_pnl);rbpf=pf(rb);rspf=pf(rs)
rwr=sum(1 for pnl in all_pnl if pnl>0)/len(all_pnl)*100 if all_pnl else 0

by_ts=defaultdict(list)
for ts,d,dev,atrp,pnl,bars in test_sigs:
    by_ts[ts//300000*300000].append((d,pnl,bars,dev,atrp))
pos={};cool={};opened=[]
for ts in sorted(by_ts.keys()):
    for s in list(pos.keys()):
        if pos[s]<=ts:del pos[s]
    for s in list(cool.keys()):
        if cool[s]<=ts:del cool[s]
    cands=[c for c in by_ts[ts]]
    if not cands:continue
    cands.sort(key=lambda c:abs(c[3])/c[4] if c[4]>0 else abs(c[3]),reverse=True)
    rem=MAX_POS-len(pos)
    if rem<=0:continue
    for c in cands[:min(PER_ROUND,rem)]:
        d,pnl,bars,dev,atrp=c
        opened.append((ts,d,pnl))
        pos[ts+bars*300000]=ts+bars*300000
        cool[ts+COOLDOWN*1000]=ts+COOLDOWN*1000

ob=[pnl for ts,d,pnl in opened if d=='buy']
os_=[pnl for ts,d,pnl in opened if d=='sell']
ap_=[pnl for ts,d,pnl in opened]
gpf=pf(ap_);gbpf=pf(ob);gspf=pf(os_)
gwr=sum(1 for pnl in ap_ if pnl>0)/len(ap_)*100 if opened else 0

daily_dollar=defaultdict(float)
for ts,d,pnl in opened:
    day=datetime.utcfromtimestamp(ts/1000).strftime('%Y-%m-%d')
    notional=(EQUITY/MAX_POS)*LEVERAGE
    daily_dollar[day]+=pnl/100*notional
dv=list(daily_dollar.values())
ret_mean=np.mean(dv)/EQUITY*100 if dv else 0
ret_std=np.std(dv)/EQUITY*100 if dv else 0
sharpe=(ret_mean/ret_std*np.sqrt(252)) if ret_std>0 else 0
eq=[EQUITY]
for v in dv:eq.append(eq[-1]+v)
eq=np.array(eq)
dd=(np.maximum.accumulate(eq)-eq)/np.maximum.accumulate(eq)*100
max_dd=np.max(dd) if len(dd)>0 else 0

rd=defaultdict(int)
for ts,d,dev,atrp,pnl,bars in test_sigs:
    rd[datetime.utcfromtimestamp(ts/1000).strftime('%Y-%m-%d')]+=1
od=defaultdict(int)
for ts,d,pnl in opened:
    od[datetime.utcfromtimestamp(ts/1000).strftime('%Y-%m-%d')]+=1

print(f'\n{"="*60}')
print(f'Walk-Forward (训练{TRAIN_DAYS}天+测试{TEST_DAYS}天, 全部feat35对齐)')
print(f'{"="*60}')
print(f'训练期: {TRAIN_DAYS}天 | 测试期: {TEST_DAYS}天')
print(f'筛选币: {len(pf14_set)}个')
print(f'引擎: 5仓/每轮3/冷却900s/MAX_HOLD=120min/FEE=0.04%')
print(f'回测: SL=ATR*8/12, TP=ATR×5, 阈值0.5/0.5/0.9')
print(f'滑点: {SLIPPAGE}%')
print(f'权益=${EQUITY}, 杠杆={LEVERAGE}x')
print(f'[测试期全开] PF={rpf:.3f} WR={rwr:.1f}% | 多={rbpf:.3f}(n{len(rb)}) 空={rspf:.3f}(n{len(rs)})')
print(f'[测试期闸门] PF={gpf:.3f} WR={gwr:.1f}% | 多={gbpf:.3f}(n{len(ob)}) 空={gspf:.3f}(n{len(os_)})')
print(f'  总交易={len(opened)} | 日均={len(opened)/TEST_DAYS:.0f}笔')
print(f'[风险] 日均PnL=${np.mean(dv):.2f} | 日均收益率={ret_mean:.2f}% | 日标准差={ret_std:.2f}%')
print(f'  年化夏普={sharpe:.2f} | x{LEVERAGE}最大回撤={max_dd:.1f}%')
print(f'[信号量] 原始={sum(rd.values())/len(rd):.0f}/天 | 闸门={sum(od.values())/len(od):.0f}/天')
print(f'{"="*60}')
print(f'耗时 {time.time()-t0:.1f}s')

pf14_data={}
for sym in pf14_set:
    trs=coin[sym]
    pn=[p for _,p in trs];w=[p for p in pn if p>0];lo=[p for p in pn if p<0]
    pf_val=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
    wr=len(w)/len(pn)*100
    bl=[p for d,p in trs if d=='buy'];sh=[p for d,p in trs if d=='sell']
    pf14_data[sym]={'pf':round(pf_val,3),'wr':round(wr,1),'t':len(trs),
                    'buy_pf':round(pf(bl),3),'buy_t':len(bl),
                    'sell_pf':round(pf(sh),3),'sell_t':len(sh)}
json.dump({'pf14':pf14_data},open('ml_v6_results/symbols_v6_full.json','w',encoding='utf-8'),ensure_ascii=False,indent=2)
print(f'[前端] symbols_v6_full.json 已更新 ({len(pf14_data)}币)')
try:
    old=json.load(open('ml_v6_results/symbols_v6.json',encoding='utf-8'))
    old['pf14']=list(pf14_data.keys())
    json.dump(old,open('ml_v6_results/symbols_v6.json','w',encoding='utf-8'),ensure_ascii=False,indent=2)
    print(f'[前端] symbols_v6.json 已更新 ({len(pf14_data)}币)')
except Exception as e:
    print('[前端] symbols_v6.json 更新跳过:',e)
