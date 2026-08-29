#!/usr/bin/env python3
# 26币详细回测 (含盈利回撤保护 + 风险指标)
import json, os, numpy as np, lightgbm as lgb, time
from collections import defaultdict
from datetime import datetime
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE=os.path.dirname(os.path.abspath(__file__))
CACHE=os.path.join(HERE,'.cache_5m_60d.json')
FEE=0.04; SL_S=8.0; SL_L=12.0; TP=5.0; SL_FLOOR=3.0; MAX_HOLD=120
MAX_POS=5; PER_ROUND=3; COOLDOWN=900
EQUITY=113.0; LEVERAGE=10
TRIGGER_LONG=2.0; TRIGGER_SHORT=3.0; DRAWDOWN=0.5
SLIPPAGE=0.05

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
def calc_atr_pct(h,l,c,p=14):
    n=len(c)
    if n<p+1:return np.zeros(n)
    tr=np.zeros(n)
    for i in range(1,n):tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    a=np.zeros(n);a[p]=np.mean(tr[1:p+1])
    for i in range(p+1,n):a[i]=(a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0,a/c*100,0)
def rolling_std(s,w):
    n=len(s);out=np.zeros(n)
    cs=np.cumsum(s);cs2=np.cumsum(s**2);cs=np.insert(cs,0,0);cs2=np.insert(cs2,0,0)
    for i in range(n):
        lo=max(0,i-w+1);n_=i-lo+1
        if n_>1:
            sum_=cs[i+1]-cs[lo];sum2=cs2[i+1]-cs2[lo]
            out[i]=np.sqrt(max(0,sum2/n_-(sum_/n_)**2))
    return out
def rolling_mean(s,w):
    n=len(s);out=np.zeros(n)
    cs=np.cumsum(s);cs=np.insert(cs,0,0)
    for i in range(n):
        lo=max(0,i-w+1);n_=i-lo+1
        out[i]=(cs[i+1]-cs[lo])/n_
    return out
def feat35_strict(c):
    n=len(c['ts'])
    if n<80:return None
    cl=np.array(c['c'],float);o=np.array(c['o'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
    e12=ema(cl,12);e20=ema(cl,20);e26=ema(cl,26);e50=ema(cl,50);e80=ema(cl,80)
    r14=rsi(cl,14);ap=calc_atr_pct(h,l,cl,14)
    dif=e12-e26;dea=ema(dif,9);hist=2*(dif-dea)
    bm=rolling_mean(cl,20);bs=rolling_std(cl,20)
    lr=np.diff(np.log(cl+1e-10));lr=np.insert(lr,0,0)
    vol10=rolling_std(lr,10)*100;vol20=rolling_std(lr,20)*100;vol40=rolling_std(lr,40)*100
    ret1=np.zeros(n);ret1[1:]=(cl[1:]-cl[:-1])/np.where(cl[:-1]>1e-10,cl[:-1],1)*100
    ret3=np.zeros(n);ret3[3:]=(cl[3:]-cl[:-3])/np.where(cl[:-3]>1e-10,cl[:-3],1)*100
    ret6=np.zeros(n);ret6[6:]=(cl[6:]-cl[:-6])/np.where(cl[:-6]>1e-10,cl[:-6],1)*100
    ret12=np.zeros(n);ret12[12:]=(cl[12:]-cl[:-12])/np.where(cl[:-12]>1e-10,cl[:-12],1)*100
    ret24=np.zeros(n);ret24[24:]=(cl[24:]-cl[:-24])/np.where(cl[:-24]>1e-10,cl[:-24],1)*100
    ret48=np.zeros(n);ret48[48:]=(cl[48:]-cl[:-48])/np.where(cl[:-48]>1e-10,cl[:-48],1)*100
    mom5=np.zeros(n);mom5[5:]=(cl[5:]-cl[:-5])/np.where(cl[:-5]>1e-10,cl[:-5],1)*100
    mom10=np.zeros(n);mom10[10:]=(cl[10:]-cl[:-10])/np.where(cl[:-10]>1e-10,cl[:-10],1)*100
    mom20=np.zeros(n);mom20[20:]=(cl[20:]-cl[:-20])/np.where(cl[:-20]>1e-10,cl[:-20],1)*100
    f=np.zeros((n,35))
    f[:,0]=np.where(e20>1e-10,(cl-e20)/e20*100,0)
    f[:,1]=np.where(e50>1e-10,(cl-e50)/e50*100,0)
    f[:,2]=np.where(e80>1e-10,(cl-e80)/e80*100,0)
    f[:,3]=np.where(e50>1e-10,(e20-e50)/e50*100,0)
    f[:,4]=np.where(e80>1e-10,(e50-e80)/e80*100,0)
    f[:,5]=r14;f[:,6]=ap;f[:,7]=dif;f[:,8]=dea;f[:,9]=hist
    f[:,10]=np.where(bm>1e-10,(bm-2*bs)/bm*100,0)
    f[:,11]=np.where(bs>1e-10,(cl-(bm-2*bs))/(4*bs)*100-50,0)
    f[:,12]=ret1;f[:,13]=ret3;f[:,14]=ret6;f[:,15]=ret12;f[:,16]=ret24;f[:,17]=ret48
    f[:,18]=np.where(cl>1e-10,(h-l)/cl*100,0)
    f[:,19]=np.where((h-l)>1e-10,(cl-o)/(h-l)*100,0)
    f[:,20]=mom5;f[:,21]=mom10;f[:,22]=mom20
    f[:,23]=vol10;f[:,24]=vol20;f[:,25]=vol40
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
        feat=feat35_strict(c)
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
TRAIN_END=G_START+30*86400000
TEST_START=TRAIN_END;TEST_END=TEST_START+30*86400000

booster=lgb.Booster(model_file='ml_v6_results/model_v6_wf.txt')
mdl=json.load(open('ml_v6_results/model_v6_wf.json',encoding='utf-8')) if os.path.exists('ml_v6_results/model_v6_wf.json') else {'best_thresholds':{'long':0.5,'short':0.5,'hold':0.9}}
LT,ST,HT=mdl['best_thresholds'].values()

with open('ml_v6_results/symbols_v6_wf.json',encoding='utf-8') as f:
    pf14_data=json.load(f)['pf14']
selected_coins=list(pf14_data.keys())
print(f'筛选币: {len(selected_coins)}个')

jobs=[]
for sym in sorted(candles.keys()):
    if sym not in selected_coins:continue
    c=candles[sym];n=len(c['ts'])
    if n<200:continue
    ts=np.array(c['ts']);cl=np.array(c['c'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
    ap=calc_atr_pct(h,l,cl,14)
    jobs.append((sym,c,ts,cl,h,l,ap,LT,ST,HT,booster.predict))

OOS_START=TEST_START;OOS_END=TEST_END
all_sigs=[]
with ThreadPoolExecutor(max_workers=48) as ex:
    for fut in as_completed([ex.submit(worker,j) for j in jobs]):
        all_sigs.extend(fut.result()[1])

print(f'信号: {len(all_sigs)}笔 | {time.time()-t0:.1f}s')

rb=[pnl for ts,d,dev,atrp,pnl,bars in all_sigs if d=='buy']
rs=[pnl for ts,d,dev,atrp,pnl,bars in all_sigs if d=='sell']
all_pnl=[pnl for ts,d,dev,atrp,pnl,bars in all_sigs]
rpf=pf(all_pnl);rbpf=pf(rb);rspf=pf(rs)
rwr=sum(1 for pnl in all_pnl if pnl>0)/len(all_pnl)*100 if all_pnl else 0

by_ts=defaultdict(list)
for ts,d,dev,atrp,pnl,bars in all_sigs:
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
for ts,d,dev,atrp,pnl,bars in all_sigs:
    rd[datetime.utcfromtimestamp(ts/1000).strftime('%Y-%m-%d')]+=1
od=defaultdict(int)
for ts,d,pnl in opened:
    od[datetime.utcfromtimestamp(ts/1000).strftime('%Y-%m-%d')]+=1

print(f'\n{"="*60}')
print(f'26币详细回测 (测试期30天, 含盈利回撤+滑点)')
print(f'{"="*60}')
print(f'[全开理论] PF={rpf:.3f} WR={rwr:.1f}% | 多={rbpf:.3f}(n{len(rb)}) 空={rspf:.3f}(n{len(rs)})')
print(f'[闸门5/3]  PF={gpf:.3f} WR={gwr:.1f}% | 多={gbpf:.3f}(n{len(ob)}) 空={gspf:.3f}(n{len(os_)})')
print(f'  总交易={len(opened)} | 日均={len(opened)/30:.0f}笔')
print(f'[风险] 日均PnL=${np.mean(dv):.2f} | 日均收益率={ret_mean:.2f}% | 日标准差={ret_std:.2f}%')
print(f'  年化夏普={sharpe:.2f} | x{LEVERAGE}最大回撤={max_dd:.1f}%')
print(f'[信号量] 原始={sum(rd.values())/len(rd):.0f}/天 | 闸门={sum(od.values())/len(od):.0f}/天')
print(f'{"="*60}')
print(f'耗时 {time.time()-t0:.1f}s')

json.dump({'pf14':pf14_data},open('ml_v6_results/symbols_v6_full.json','w',encoding='utf-8'),ensure_ascii=False,indent=2)
print(f'[前端] symbols_v6_full.json 已更新 ({len(pf14_data)}币)')
try:
    old=json.load(open('ml_v6_results/symbols_v6.json',encoding='utf-8'))
    old['pf14']=list(pf14_data.keys())
    json.dump(old,open('ml_v6_results/symbols_v6.json','w',encoding='utf-8'),ensure_ascii=False,indent=2)
    print(f'[前端] symbols_v6.json 已更新 ({len(pf14_data)}币)')
except Exception as e:
    print('[前端] symbols_v6.json 更新跳过:',e)
