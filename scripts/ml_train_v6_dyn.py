#!/usr/bin/env python3
"""ml_train_v6_wf.py - Walk-Forward 3分类 (动态MIN_EDGE + 时间衰减 + 类平衡)"""
import json, os, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT_DIR = os.path.join(HERE, 'ml_v6_results')
TRAIN_DAYS=40; TEST_DAYS=20
FUTURE_BARS=12; FEE_PCT=0.08; FEE=0.08; SAMPLE_STRIDE=3
# 对齐Go实盘: TP=8×ATR, SL=confidence分档, MAX_HOLD=60m(12根5m)
TP_MULT=8.0; MAX_HOLD=12; SL_FLOOR=1.5; SL_CAP=12.0
SLIPPAGE=0.05

def atr_pct(h,l,c,p=14):
    n=len(c)
    if n<p+1:return np.zeros(n)
    tr=np.zeros(n)
    for i in range(1,n):tr[i]=max(h[i]-l[i],abs(h[i]-c[i-1]),abs(l[i]-c[i-1]))
    a=np.zeros(n);a[p]=np.mean(tr[1:p+1])
    for i in range(p+1,n):a[i]=(a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0,a/c*100,0)

def dynamic_min_edge(atr_val):
    """动态MIN_EDGE: ATR×0.3, 范围[0.08, 0.40]"""
    return max(0.08, min(0.40, atr_val*0.3))

def feat35(ts,o,h,l,cl,v):
    n=len(ts)
    if n<80:return None
    f=extract_ml_features_aligned(ts,o,h,l,cl,v)
    return f[:,:35] if f is not None else None

def make_labels(bars):
    n=len(bars['ts'])
    if n<FUTURE_BARS+50:return None,None
    c=np.array(bars['c'],float);h=np.array(bars['h'],float);l=np.array(bars['l'],float)
    ap=atr_pct(h,l,c,14)
    labels=np.full(n,-1,dtype=np.int32)
    weights=np.zeros(n)
    for i in range(50,n-FUTURE_BARS,SAMPLE_STRIDE):
        if c[i]<=0:continue
        edge=dynamic_min_edge(ap[i])
        fl=(c[i+FUTURE_BARS]/c[i]-1)*100-FEE_PCT
        fs=(1-c[i+FUTURE_BARS]/c[i])*100-FEE_PCT
        if fl>edge and fl>fs:labels[i]=0
        elif fs>edge and fs>fl:labels[i]=1
        else:labels[i]=2
        age_frac=(n-i)/n
        weights[i]=np.exp(-3.0*age_frac)
    return labels,weights

def dynamic_params(conf,atr_v):
    """对齐Go: SL=confidence分档, TP=ATR×8"""
    if conf>0.7:sl=12.0
    elif conf>0.55:sl=10.0
    elif conf>0.4:sl=8.0
    else:sl=6.0
    sl=min(max(atr_v*sl,SL_FLOOR),SL_CAP)
    tp=min(max(atr_v*TP_MULT,2.0),SL_CAP)
    return sl,tp

def simulate_trades(candles,sym,s,e,booster,thr):
    c=candles[sym]
    ts=np.array(c['ts'],int)[s:e];cl=np.array(c['c'],float)[s:e]
    h=np.array(c['h'],float)[s:e];l=np.array(c['l'],float)[s:e]
    n=len(cl)
    if n<100:return[]
    feat=feat35(ts,cl,h,l,cl,v=np.zeros(n))
    if feat is None:return[]
    ap=atr_pct(h,l,cl,14)
    probs=booster.predict(feat,raw_score=True)
    mx=probs.max(axis=1,keepdims=True);ex=np.exp(probs-mx);pr=ex/ex.sum(axis=1,keepdims=True)
    trades=[]
    for k in range(len(pr)):
        lp,sp,hp=pr[k,0],pr[k,1],pr[k,2]
        if hp>0.9:continue
        longP=bool(lp>thr and lp>=sp)
        shortP=bool(sp>thr and sp>lp)
        if not longP and not shortP:continue
        i=k;d='buy' if longP else 'sell'
        atr_v=float(ap[i]) if ap[i]>0 else 1.0
        sl_pct,tp_pct=dynamic_params(max(lp,sp),atr_v)
        if d=='buy':
            entry=cl[i];tp=entry*(1+tp_pct/100);sl_val=entry*(1-sl_pct/100)
        else:
            entry=cl[i];tp=entry*(1-tp_pct/100);sl_val=entry*(1+sl_pct/100)
        je=min(i+MAX_HOLD+1,n);ep=cl[je-1]
        for j in range(i+1,je):
            if d=='buy':
                if cl[j]>=tp:ep=tp;break
                if cl[j]<=sl_val:ep=sl_val;break
            else:
                if cl[j]<=tp:ep=tp;break
                if cl[j]>=sl_val:ep=sl_val;break
        pnl=((ep/entry-1)*100-FEE if d=='buy' else(1-ep/entry)*100-FEE)
        trades.append((d,pnl))
    return trades

def pf(pnls):
    w=[p for p in pnls if p>0];lo=[p for p in pnls if p<0]
    return abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 0

t0=time.time()
d=json.load(open(CACHE,encoding='utf-8'));candles=d['candles']
all_ts=[candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start=min(all_ts);g_end=max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)
tr_s=g_start+int(10*86400000);tr_e=tr_s+int(TRAIN_DAYS*86400000)
te_s=tr_e;te_e=te_s+int(TEST_DAYS*86400000)

# 训练
X_tr,y_tr,w_tr=[],[],[]
label_dist={0:0,1:0,2:0}
for sym in candles:
    c=candles[sym]
    if len(c.get('ts',[]))<200:continue
    ts=np.array(c['ts'],int);mask=(ts<tr_e)&(ts>=tr_s)
    if mask.sum()<100:continue
    vi=np.where(mask)[0];s,e=vi[0],vi[-1]+1
    cl=np.array(c['c'],float)[s:e];h=np.array(c['h'],float)[s:e]
    l=np.array(c['l'],float)[s:e]
    feat=feat35(ts[s:e],cl,h,l,cl,np.zeros(e-s))
    if feat is None:continue
    labels,weights=make_labels({'ts':ts[s:e].tolist(),'c':cl.tolist(),'h':h.tolist(),'l':l.tolist()})
    if labels is None:continue
    valid=labels>=0
    X_tr.append(feat[valid]);y_tr.append(labels[valid]);w_tr.append(weights[valid])
    for v in labels[valid]:label_dist[v]+=1

X_tr=np.vstack(X_tr);y_tr=np.concatenate(y_tr);w_tr=np.concatenate(w_tr)
print(f'训练: {len(X_tr)}样本 分布: LONG={label_dist[0]} SHORT={label_dist[1]} HOLD={label_dist[2]}',flush=True)

params={'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
        'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1}
model=lgb.train(params,lgb.Dataset(X_tr,label=y_tr,weight=w_tr),num_boost_round=300,
               callbacks=[lgb.log_evaluation(0)])
model.save_model(os.path.join(OUT_DIR,'model_v6_dyn.txt'))
print(f'模型保存 {time.time()-t0:.0f}s',flush=True)

# 测试期对比
booster=lgb.Booster(model_file=os.path.join(OUT_DIR,'model_v6_dyn.txt'))
print(f'\n{"="*70}')
print(f'对比: 旧模型(固定MIN_EDGE=0.25) vs 新模型(动态MIN_EDGE)')
print(f'{"="*70}')
print(f'{"模型":>10}|{"阈值":>5}|{"做多":>6}{"做空":>6}{"观望":>7}|{"多空":>5}|{"buyPF":>7}{"sellPF":>7}{"totPF":>7}|{"WR%":>6}{"信号":>6}')
print("-"*90)

# 旧模型 (固定MIN_EDGE=0.25, 阈值0.50)
old_booster=lgb.Booster(model_file=os.path.join(OUT_DIR,'model_v6_wf.txt'))
for tag,boo in[('old',old_booster),('new',booster)]:
    for thr in [0.50]:
        tb=ts=0;pnls_b=[];pnls_s=[]
        for sym in list(candles.keys())[:200]:
            c=candles[sym]
            if len(c.get('ts',[]))<200:continue
            ts_arr=np.array(c['ts'],int);mask=(ts_arr>=te_s)&(ts_arr<te_e)
            if mask.sum()<50:continue
            vi=np.where(mask)[0];s,e=vi[0],vi[-1]+1
            trades=simulate_trades(candles,sym,s,e,boo,thr)
            for d,p in trades:
                if d=='buy':tb+=1;pnls_b.append(p)
                else:ts+=1;pnls_s.append(p)
        pb=np.array(pnls_b);ps=np.array(pnls_s);pnb=np.concatenate([pb,ps])
        bpf=abs(pb[pb>0].sum())/(-pb[pb<0].sum()) if len(pb[pb>0])>0 and len(pb[pb<0])>0 and pb[pb<0].sum()!=0 else 0
        spf=abs(ps[ps>0].sum())/(-ps[ps<0].sum()) if len(ps[ps>0])>0 and len(ps[ps<0])>0 and ps[ps<0].sum()!=0 else 0
        tpf=abs(pnb[pnb>0].sum())/(-pnb[pnb<0].sum()) if len(pnb[pnb>0])>0 and len(pnb[pnb<0])>0 and pnb[pnb<0].sum()!=0 else 0
        twr=np.mean(pnb>0)*100 if len(pnb)>0 else 0
        print(f'{tag:>10}|{thr:>4.2f}|{tb:>5}{ts:>5}{"":>6}|{tb/max(ts,1):>4.2f}|{bpf:>6.2f}{spf:>6.2f}{tpf:>6.2f}|{twr:>5.1f}{len(pnb):>6}')
print(f'耗时 {time.time()-t0:.0f}s')
