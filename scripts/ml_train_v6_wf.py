#!/usr/bin/env python3
# 用 feat35 (对齐生产) 重训 Walk-Forward 模型
import json, os, numpy as np, lightgbm as lgb, time
from collections import defaultdict
from datetime import datetime
from concurrent.futures import ThreadPoolExecutor, as_completed

HERE=os.path.dirname(os.path.abspath(__file__))
CACHE=os.path.join(HERE,'.cache_5m_60d.json')
OUT_DIR=os.path.join(HERE,'ml_v6_results')
TRAIN_DAYS=40; TEST_DAYS=20
FUTURE_BARS=12; FEE_PCT=0.08; MIN_EDGE=0.25; SAMPLE_STRIDE=3
SL_S=8.0; SL_L=12.0; TP=5.0; SL_FLOOR=3.0; MAX_HOLD=120
SLIPPAGE=0.05
LT=0.5;ST=0.5;HT=0.9
TRIGGER_LONG=2.0; TRIGGER_SHORT=3.0; DRAWDOWN=0.5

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
    """生产对齐的 feat35 (含当前bar信息)"""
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
def make_labels(bars):
    n=len(bars['ts'])
    if n<FUTURE_BARS+50:return None
    c=np.array(bars['c'],float)
    labels=np.full(n,-1,dtype=np.int32)
    for i in range(50,n-FUTURE_BARS,SAMPLE_STRIDE):
        fl=(c[i+FUTURE_BARS]/c[i]-1)*100-FEE_PCT
        fs=(1-c[i+FUTURE_BARS]/c[i])*100-FEE_PCT
        if fl>MIN_EDGE and fl>fs:labels[i]=0
        elif fs>MIN_EDGE and fs>fl:labels[i]=1
        else:labels[i]=2
    return labels

def run_period(candles, sym, s, e, booster):
    c = candles[sym]
    ts = np.array(c['ts'])[s:e]
    cl = np.array(c['c'], float)[s:e]
    h = np.array(c['h'], float)[s:e]
    l = np.array(c['l'], float)[s:e]
    n = len(cl)
    if n < 100: return []
    c_dict = {'ts': ts.tolist(), 'c': cl.tolist(), 'o': ((h+l)/2).tolist(),
              'h': h.tolist(), 'l': l.tolist()}
    feat = feat35(c_dict)
    if feat is None: return []
    ap = atr_pct(h, l, cl, 14)
    probs = booster.predict(feat[:n-1])
    out = []
    for k in range(len(probs)):
        lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
        if hp > HT: continue
        if lp > LT and lp > sp and lp > hp: d = 'buy'
        elif sp > ST and sp > lp and sp > hp: d = 'sell'
        else: continue
        i = k
        atr_v = ap[i] if i < len(ap) and ap[i] > 0 else 1.0
        if d == 'buy':
            sl = max(atr_v * SL_L, SL_FLOOR); tp = max(atr_v * TP, 2.0)
            slp = cl[i] * (1 - sl / 100); tpp = cl[i] * (1 + tp / 100)
            je = min(i + MAX_HOLD + 1, n)
            hs = np.argmax(l[i+1:je] <= slp) if je > i+1 else 0
            htp = np.argmax(h[i+1:je] >= tpp) if je > i+1 else 0
            trigger = TRIGGER_LONG
        else:
            sl = max(atr_v * SL_S, SL_FLOOR); tp = max(atr_v * TP, 2.0)
            slp = cl[i] * (1 + sl / 100); tpp = cl[i] * (1 - tp / 100)
            je = min(i + MAX_HOLD + 1, n)
            hs = np.argmax(h[i+1:je] >= slp) if je > i+1 else 0
            htp = np.argmax(l[i+1:je] <= tpp) if je > i+1 else 0
            trigger = TRIGGER_SHORT
        dd_bars = -1
        if je > i+1:
            window = cl[i+1:je]
            if d == 'buy':
                run_max = np.maximum.accumulate(window)
                pnl_run = (run_max / cl[i] - 1) * 100; pnl_cur = (window / cl[i] - 1) * 100
            else:
                run_min = np.minimum.accumulate(window)
                pnl_run = (1 - run_min / cl[i]) * 100; pnl_cur = (1 - window / cl[i]) * 100
            with np.errstate(divide='ignore', invalid='ignore'):
                dd_mask = (pnl_run >= trigger) & ((pnl_run - pnl_cur) / np.where(pnl_run > 0, pnl_run, 1) >= DRAWDOWN)
            if dd_mask.any(): dd_bars = np.argmax(dd_mask) + 1
        if dd_bars > 0 and (hs == 0 or dd_bars < hs) and (htp == 0 or dd_bars < htp):
            ep = cl[i + dd_bars]; pnl = (ep / cl[i] - 1) * 100 - FEE - SLIPPAGE if d == 'buy' else (1 - ep / cl[i]) * 100 - FEE - SLIPPAGE; bars = dd_bars
        elif hs == 0 and htp == 0:
            ep = cl[min(i + MAX_HOLD, n - 1)]; bars = MAX_HOLD
            pnl = (ep / cl[i] - 1) * 100 - FEE - SLIPPAGE if d == 'buy' else (1 - ep / cl[i]) * 100 - FEE - SLIPPAGE
        elif hs > 0 and (htp == 0 or hs < htp):
            ep = slp; pnl = (ep / cl[i] - 1) * 100 - FEE - SLIPPAGE if d == 'buy' else (1 - ep / cl[i]) * 100 - FEE - SLIPPAGE; bars = hs
        else:
            ep = tpp; pnl = (ep / cl[i] - 1) * 100 - FEE - SLIPPAGE if d == 'buy' else (1 - ep / cl[i]) * 100 - FEE - SLIPPAGE; bars = htp
        out.append((int(ts[i]), d, pnl, bars))
    return out

def pf(pnls):
    w = [p for p in pnls if p > 0]; lo = [p for p in pnls if p < 0]
    return abs(sum(w) / sum(lo)) if lo and sum(lo) != 0 else 9.9

t0 = time.time()
d = json.load(open(CACHE, encoding='utf-8'))
candles = d['candles']
G_START = min(c['ts'][0] for c in candles.values() if len(c['ts']) > 100)
TRAIN_END = G_START + TRAIN_DAYS * 86400000
TEST_START = TRAIN_END; TEST_END = TEST_START + TEST_DAYS * 86400000

jobs=[]
for sym in sorted(candles.keys()):
    c=candles[sym];ts=np.array(c['ts']);n=len(ts)
    if n<200:continue
    cl=np.array(c['c'],float);h=np.array(c['h'],float);l=np.array(c['l'],float)
    jobs.append((sym,c,ts,cl,h,l))

# 训练
X_train,y_train=[],[]
for sym,c,ts,cl,h,l in jobs:
    mask=ts<TRAIN_END
    if mask.sum()<100:continue
    pb={k:np.array(v)[mask].tolist() for k,v in c.items()}
    feat=feat35(pb)
    if feat is None:continue
    labels=make_labels(pb)
    if labels is None:continue
    valid=labels>=0
    X_train.append(feat[valid]);y_train.append(labels[valid])

X_train=np.vstack(X_train);y_train=np.concatenate(y_train)
print(f'训练样本: {len(X_train)} | {time.time()-t0:.1f}s')

params={'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
        'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1}
model=lgb.train(params,lgb.Dataset(X_train,label=y_train),num_boost_round=300,
                callbacks=[lgb.log_evaluation(50)])
model.save_model(os.path.join(OUT_DIR,'model_v6_wf.txt'))
print(f'模型已保存 | {time.time()-t0:.1f}s')

# 训练期筛选
train_coin_pf = defaultdict(list)
for sym,c,ts,cl,h,l in jobs:
    mask=ts<TRAIN_END
    if mask.sum()<100:continue
    s,e=np.where(mask)[0][0],np.where(mask)[0][-1]+1
    trades=run_period(candles,sym,s,e,model)
    for ts_,d,pnl,bars in trades:train_coin_pf[sym].append((d,pnl))

pf14_set=set()
for sym,trs in train_coin_pf.items():
    pn=[p for _,p in trs];w=[p for p in pn if p>0];lo=[p for p in pn if p<0]
    if lo and sum(lo)!=0 and abs(sum(w)/sum(lo))>=1.4:pf14_set.add(sym)
print(f'训练期({TRAIN_DAYS}天): PF>=1.4 = {len(pf14_set)}币 | {time.time()-t0:.1f}s')

# 测试期
test_sigs=[]
for sym in sorted(pf14_set):
    c=candles[sym];ts=np.array(c['ts'])
    mask=(ts>=TEST_START)&(ts<TEST_END)
    if mask.sum()<50:continue
    s,e=np.where(mask)[0][0],np.where(mask)[0][-1]+1
    trades=run_period(candles,sym,s,e,model)
    for ts_,d,pnl,bars in trades:test_sigs.append((sym,d,pnl,bars))

print(f'测试期({TEST_DAYS}天): {len(test_sigs)}笔 | {time.time()-t0:.1f}s')

rb=[pnl for sym,d,pnl,bars in test_sigs if d=='buy']
rs=[pnl for sym,d,pnl,bars in test_sigs if d=='sell']
all_pnl=[pnl for sym,d,pnl,bars in test_sigs]
rpf=pf(all_pnl);rbpf=pf(rb);rspf=pf(rs)
rwr=sum(1 for pnl in all_pnl if pnl>0)/len(all_pnl)*100 if all_pnl else 0

# 闸门模拟
by_ts=defaultdict(list)
for sym,d,pnl,bars in test_sigs:by_ts[sym].append((d,pnl,bars))
pos={};cool={};opened=[]
for sym in sorted(by_ts.keys()):
    cands=[c for c in by_ts[sym] if sym not in pos and sym not in cool]
    if not cands:continue
    cands.sort(key=lambda c:abs(c[1]),reverse=True)
    rem=MAX_POS-len(pos)
    if rem<=0:continue
    for c in cands[:min(PER_ROUND,rem)]:
        d,pnl,bars=c
        opened.append((sym,d,pnl))
        pos[sym]=1
        cool[sym]=1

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
print(f'Walk-Forward (训练{TRAIN_DAYS}天+测试{TEST_DAYS}天, feat35对齐生产)')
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

# 保存
pf14_data={}
for sym in pf14_set:
    trs=train_coin_pf[sym]
    pn=[p for _,p in trs];w=[p for p in pn if p>0];lo=[p for p in pn if p<0]
    pf_val=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
    wr=len(w)/len(pn)*100
    bl=[p for d,p in trs if d=='buy'];sh=[p for d,p in trs if d=='sell']
    pf14_data[sym]={'pf':round(pf_val,3),'wr':round(wr,1),'t':len(trs),
                    'buy_pf':round(pf(bl),3),'buy_t':len(bl),
                    'sell_pf':round(pf(sh),3),'sell_t':len(sh)}
json.dump({'pf14':pf14_data},open(os.path.join(OUT_DIR,'symbols_v6_full.json'),'w',encoding='utf-8'),ensure_ascii=False,indent=2)
print(f'[前端] symbols_v6_full.json 已更新 ({len(pf14_data)}币)')
