#!/usr/bin/env python3
# 快速Walk-Forward: 训练期筛选+测试期回测 (向量化, <60s)
import json, os, numpy as np, lightgbm as lgb, time
from collections import defaultdict
from datetime import datetime

HERE=os.path.dirname(os.path.abspath(__file__))
CACHE=os.path.join(HERE,'.cache_5m_60d.json')
FEE=0.04; SL_S=8.0; SL_L=12.0; TP=5.0; SL_FLOOR=3.0; MAX_HOLD=120
MAX_POS=5; PER_ROUND=3; COOLDOWN=900
EQUITY=113.0; LEVERAGE=10
TRAIN_DAYS=40; TEST_DAYS=20
TRIGGER_LONG=2.0; TRIGGER_SHORT=3.0; DRAWDOWN=0.5
SLIPPAGE=0.05
LT=0.5;ST=0.5;HT=0.9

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
def feat35_fast(c):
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
def rolling_mean(s,w):
    n=len(s);out=np.zeros(n)
    cs=np.cumsum(s);cs=np.insert(cs,0,0)
    for i in range(n):
        lo=max(0,i-w+1);n_=i-lo+1
        out[i]=(cs[i+1]-cs[lo])/n_
    return out

def pf(pnls):
    w=[p for p in pnls if p>0];lo=[p for p in pnls if p<0]
    return abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9

def run_period(candles,sym,ts,cl,h,l,booster,pred_fn,s,e):
    pb={k:np.array(v)[s:e].tolist() for k,v in candles[sym].items()}
    feat=feat35_fast(pb)
    if feat is None:return[]
    ap=calc_atr_pct(np.array(pb['h']),np.array(pb['l']),np.array(pb['c']),14)
    fs=feat[:len(pb['c'])-1]
    if len(fs)==0:return[]
    probs=pred_fn(fs)
    out=[]
    for k in range(len(probs)):
        i=k
        lp,sp,hp=probs[k,0],probs[k,1],probs[k,2]
        if hp>HT:continue
        if lp>LT and lp>sp and lp>hp:d='buy'
        elif sp>ST and sp>lp and sp>hp:d='sell'
        else:continue
        atr_v=ap[i] if i<len(ap) and ap[i]>0 else 1.0
        if d=='buy':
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
            if d=='buy':
                run_max=np.maximum.accumulate(window)
                pnl_run=(run_max/cl[i]-1)*100;pnl_cur=(window/cl[i]-1)*100
            else:
                run_min=np.minimum.accumulate(window)
                pnl_run=(1-run_min/cl[i])*100;pnl_cur=(1-window/cl[i])*100
            with np.errstate(divide='ignore',invalid='ignore'):
                dd_mask=(pnl_run>=trigger)&((pnl_run-pnl_cur)/np.where(pnl_run>0,pnl_run,1)>=DRAWDOWN)
            if dd_mask.any():dd_bars=np.argmax(dd_mask)+1
        if dd_bars>0 and (hs==0 or dd_bars<hs) and (htp==0 or dd_bars<htp):
            ep=cl[i+dd_bars];pnl=(ep/cl[i]-1)*100-FEE-SLIPPAGE if d=='buy' else (1-ep/cl[i])*100-FEE-SLIPPAGE;bars=dd_bars
        elif hs==0 and htp==0:
            ep=cl[min(i+MAX_HOLD,len(cl)-1)];bars=MAX_HOLD
            pnl=(ep/cl[i]-1)*100-FEE-SLIPPAGE if d=='buy' else (1-ep/cl[i])*100-FEE-SLIPPAGE
        elif hs>0 and (htp==0 or hs<htp):
            ep=slp;pnl=(ep/cl[i]-1)*100-FEE-SLIPPAGE if d=='buy' else (1-ep/cl[i])*100-FEE-SLIPPAGE;bars=hs
        else:
            ep=tpp;pnl=(ep/cl[i]-1)*100-FEE-SLIPPAGE if d=='buy' else (1-ep/cl[i])*100-FEE-SLIPPAGE;bars=htp
        out.append((d,pnl,bars))
    return out

t0=time.time()
d=json.load(open(CACHE,encoding='utf-8'))
candles=d['candles']
G_START=min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
TRAIN_END=G_START+TRAIN_DAYS*86400000
TEST_START=TRAIN_END;TEST_END=TEST_START+TEST_DAYS*86400000
booster=lgb.Booster(model_file='ml_v6_results/model_v6_wf.txt')

# 训练期筛选
train_coin_pf=defaultdict(list)
for sym in sorted(candles.keys()):
    c=candles[sym];ts=np.array(c['ts']);n=len(ts)
    if n<200:continue
    mask=ts<TRAIN_END
    if mask.sum()<100:continue
    cl=np.array(c['c'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
    trades=run_period(candles,sym,ts,cl,h,l,booster,booster.predict,np.where(mask)[0][0],np.where(mask)[0][-1]+1)
    for d,pnl,bars in trades:train_coin_pf[sym].append((d,pnl))

pf14_set=set()
for sym,trs in train_coin_pf.items():
    pn=[p for _,p in trs];w=[p for p in pn if p>0];lo=[p for p in pn if p<0]
    if lo and sum(lo)!=0 and abs(sum(w)/sum(lo))>=1.4:pf14_set.add(sym)
print(f'训练期({TRAIN_DAYS}天): PF>=1.4 = {len(pf14_set)}币 | {time.time()-t0:.1f}s')

# 测试期
test_sigs=[]
for sym in sorted(pf14_set):
    c=candles[sym];ts=np.array(c['ts']);n=len(ts)
    if n<200:continue
    mask=(ts>=TEST_START)&(ts<TEST_END)
    if mask.sum()<50:continue
    cl=np.array(c['c'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
    trades=run_period(candles,sym,ts,cl,h,l,booster,booster.predict,np.where(mask)[0][0],np.where(mask)[0][-1]+1)
    for d,pnl,bars in trades:test_sigs.append((sym,d,pnl,bars,cl,h))

print(f'测试期({TEST_DAYS}天): {len(test_sigs)}笔 | {time.time()-t0:.1f}s')

rb=[pnl for sym,d,pnl,bars,cl,h in test_sigs if d=='buy']
rs=[pnl for sym,d,pnl,bars,cl,h in test_sigs if d=='sell']
all_pnl=[pnl for sym,d,pnl,bars,cl,h in test_sigs]
rpf=pf(all_pnl);rbpf=pf(rb);rspf=pf(rs)
rwr=sum(1 for pnl in all_pnl if pnl>0)/len(all_pnl)*100 if all_pnl else 0

# 闸门模拟
by_ts=defaultdict(list)
for sym,d,pnl,bars,cl,h in test_sigs:
    by_ts[int(sym.split('-')[0].__hash__() % 1000000)].append((sym,d,pnl,bars))
pos={};cool={};opened=[]
for ts_key in sorted(by_ts.keys()):
    for s in list(pos.keys()):
        if pos[s]<=ts_key:del pos[s]
    for s in list(cool.keys()):
        if cool[s]<=ts_key:del cool[s]
    cands=[c for c in by_ts[ts_key] if c[0] not in pos and c[0] not in cool]
    if not cands:continue
    cands.sort(key=lambda c:abs(c[2]),reverse=True)
    rem=MAX_POS-len(pos)
    if rem<=0:continue
    for c in cands[:min(PER_ROUND,rem)]:
        sym,d,pnl,bars=c
        opened.append((sym,d,pnl))
        pos[sym]=ts_key+bars*300000
        cool[sym]=ts_key+COOLDOWN*1000

ob=[pnl for sym,d,pnl in opened if d=='buy']
os_=[pnl for sym,d,pnl in opened if d=='sell']
ap_=[pnl for sym,d,pnl in opened]
gpf=pf(ap_);gbpf=pf(ob);gspf=pf(os_)
gwr=sum(1 for pnl in ap_ if pnl>0)/len(ap_)*100 if opened else 0

daily_dollar=defaultdict(float)
for sym,d,pnl in opened:
    daily_dollar['day']+=pnl/100*(EQUITY/MAX_POS)*LEVERAGE
dv=list(daily_dollar.values())
ret_mean=np.mean(dv)/EQUITY*100 if dv else 0
ret_std=np.std(dv)/EQUITY*100 if dv else 0
sharpe=(ret_mean/ret_std*np.sqrt(252)) if ret_std>0 else 0
eq=[EQUITY]
for v in dv:eq.append(eq[-1]+v)
eq=np.array(eq)
dd=(np.maximum.accumulate(eq)-eq)/np.maximum.accumulate(eq)*100
max_dd=np.max(dd) if len(dd)>0 else 0

print(f'\n{"="*60}')
print(f'Walk-Forward (训练{TRAIN_DAYS}天+测试{TEST_DAYS}天, 含盈利回撤+滑点)')
print(f'{"="*60}')
print(f'筛选币: {len(pf14_set)}个')
print(f'[测试期全开] PF={rpf:.3f} WR={rwr:.1f}% | 多={rbpf:.3f}(n{len(rb)}) 空={rspf:.3f}(n{len(rs)})')
print(f'[测试期闸门] PF={gpf:.3f} WR={gwr:.1f}% | 多={gbpf:.3f}(n{len(ob)}) 空={gspf:.3f}(n{len(os_)})')
print(f'  总交易={len(opened)} | 日均={len(opened)/TEST_DAYS:.0f}笔')
print(f'[风险] 日均PnL=${np.mean(dv):.2f} | 日均收益率={ret_mean:.2f}% | 日标准差={ret_std:.2f}%')
print(f'  年化夏普={sharpe:.2f} | x{LEVERAGE}最大回撤={max_dd:.1f}%')
print(f'[信号量] 原始={len(test_sigs)/TEST_DAYS:.0f}/天 | 闸门={len(opened)/TEST_DAYS:.0f}/天')
print(f'{"="*60}')
print(f'耗时 {time.time()-t0:.1f}s')
