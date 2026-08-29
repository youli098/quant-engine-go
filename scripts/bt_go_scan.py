#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""读 Go 导出的 OOS 回测数据, 训练短线模型 + 全向量化扫描 入场/SL/TP/持仓。
特征由 Go.ExtractMLFeatures 生成, 与实盘推理同源。
"""
import json, os, argparse, time
import numpy as np
import lightgbm as lgb
from sklearn.metrics import classification_report
from concurrent.futures import ThreadPoolExecutor, as_completed

BASE=os.path.dirname(os.path.abspath(__file__))

def read_feat(path):
    rows=[]
    with open(path,encoding='utf-8') as f:
        for line in f:
            line=line.strip()
            if not line: continue
            rows.append([float(x) for x in line.split()])
    return np.array(rows)

def read_labels(path):
    with open(path,encoding='utf-8') as f:
        return np.array([int(x) for x in f.read().split()])

def main():
    ap=argparse.ArgumentParser()
    ap.add_argument('--indir',default='ml_go_feat')
    ap.add_argument('--out',required=True)
    ap.add_argument('--name',default='short')
    a=ap.parse_args()
    t0=time.time()
    indir=os.path.join(BASE,a.indir)

    # 1. 训练
    print(f"=== [{a.name}] 训练 (读Go特征) ===",flush=True)
    Xtr=read_feat(os.path.join(indir,'feat_train.txt'))
    ytr=read_labels(os.path.join(indir,'label_train.txt'))
    Xv=read_feat(os.path.join(indir,'feat_val.txt'))
    yv=read_labels(os.path.join(indir,'label_val.txt'))
    print(f"  训练{Xtr.shape} 验证{Xv.shape} 维={Xtr.shape[1]}",flush=True)
    if len(Xtr)>800000:
        idx=np.random.choice(len(Xtr),800000,replace=False); Xtr,ytr=Xtr[idx],ytr[idx]
    total=len(ytr); un,co=np.unique(ytr,return_counts=True)
    cw={i:total/(2*c) for i,c in enumerate(co)}
    params={'objective':'binary','metric':'binary_logloss','n_estimators':500,'max_depth':6,
        'learning_rate':0.03,'num_leaves':63,'min_child_samples':50,'subsample':0.8,'colsample_bytree':0.8,
        'reg_alpha':0.5,'reg_lambda':2.0,'verbose':-1,'n_jobs':-1,'random_state':42,'class_weight':cw}
    model=lgb.LGBMClassifier(**params)
    model.fit(Xtr,ytr,eval_set=[(Xv,yv)],eval_metric='binary_logloss',callbacks=[lgb.early_stopping(50),lgb.log_evaluation(0)])
    pv=model.predict_proba(Xv); pv_=(pv[:,1]>0.5).astype(int)
    print(classification_report(yv,pv_,target_names=['LONG','SHORT'],digits=3))
    vacc=(model.predict(Xv)==yv).mean()
    print(f"  val_acc={vacc:.4f}",flush=True)
    booster=model.booster_
    os.makedirs(a.out,exist_ok=True)
    txt=os.path.join(a.out,'model.txt'); js=os.path.join(a.out,'model.json')
    mj=booster.dump_model(); booster.save_model(txt)
    fc=Xtr.shape[1]
    export={'version':'go-aligned','description':f'{a.name}, features from Go.ExtractMLFeatures ({fc}d)',
        'signal_source':'ml_binary','feature_count':fc,'feature_names':[f'f{i}' for i in range(fc)],
        'class_names':['LONG','SHORT'],'num_class':2,'trees':mj['tree_info'],'tree_count':len(mj['tree_info']),
        'best_thresholds':{'long':0.5,'short':0.5,'hold':0.0},'params':{'note':'features by Go signal.ExtractMLFeatures'}}
    json.dump(export,open(js,'w',encoding='utf-8'),ensure_ascii=False)
    print(f"  模型存: {txt} ({os.path.getsize(txt)/1024:.0f}KB)",flush=True)

    # 2. OOS 扫描 (全向量化)
    print(f"=== [{a.name}] OOS扫描 ===",flush=True)
    bt=json.load(open(os.path.join(indir,'bt_data.json'),encoding='utf-8'))
    feat_bt=read_feat(os.path.join(indir,'feat_bt.txt'))
    syms=np.array(bt['syms']); close=np.array(bt['close']); high=np.array(bt['high']); low=np.array(bt['low'])
    n=len(close)
    raw=booster.predict(feat_bt,raw_score=True)
    short_p=1.0/(1.0+np.exp(-raw)); long_p=1.0-short_p
    print(f"  OOS样本: {n} 预测完成",flush=True)

    ENTRY=[0.5,0.6]; SL=[1.0,1.5,2.0]; TP=[0.5,0.8,1.0]; HOLD=[4,6]

    def scan_vec(entry,sl,tp,hold):
        sb=(long_p>entry)&(long_p>=short_p); ss=(short_p>entry)&(short_p>long_p)
        idx_buy=np.where(sb)[0]; idx_sell=np.where(ss)[0]
        stats={}
        for side,idx in [('buy',idx_buy),('sell',idx_sell)]:
            if len(idx)==0: continue
            c0=close[idx]
            # [i+1, i+hold] 窗口的 seg_min/seg_max (向量化: 各 k 取 min/max 再 reduce)
            ks=range(1,hold+1)
            seg_lo=np.minimum.reduce([low[np.minimum(idx+k,n-1)] for k in ks])
            seg_hi=np.maximum.reduce([high[np.minimum(idx+k,n-1)] for k in ks])
            if side=='buy':
                slp=c0*(1-sl/100); tpp=c0*(1+tp/100)
                sl_first=seg_lo<=slp; tp_first=seg_hi>=tpp
                ep=np.where(sl_first&~tp_first, slp, np.where(tp_first, tpp, close[np.minimum(idx+hold,n-1)]))
                p=(ep/c0-1)*100-0.04
            else:
                slp=c0*(1+sl/100); tpp=c0*(1-tp/100)
                sl_first=seg_hi>=slp; tp_first=seg_lo<=tpp
                ep=np.where(sl_first&~tp_first, slp, np.where(tp_first, tpp, close[np.minimum(idx+hold,n-1)]))
                p=(1-ep/c0)*100-0.04
            for sym_i,pi in zip(syms[idx],p):
                stats.setdefault(sym_i,[]).append(float(pi))
        passed=[]
        for s,pn in stats.items():
            if len(pn)<3: continue
            w=[x for x in pn if x>0]; lo=[x for x in pn if x<0]
            pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
            if pf>=1.4: passed.append(s)
        if passed:
            pt=[x for s,pn in stats.items() if s in passed for x in pn]
            w=[x for x in pt if x>0]; lo=[x for x in pt if x<0]
            aggpf=abs(sum(w)/sum(lo)) if lo else 9.9; wr=len(w)/len(pt)*100
        else: aggpf=0; wr=0
        return (entry,sl,tp,hold,len(passed),aggpf,wr)

    grid=[(e,s,t,h) for e in ENTRY for s in SL for t in TP for h in HOLD]
    results=[]
    with ThreadPoolExecutor(max_workers=8) as ex:
        futs=[ex.submit(lambda g: scan_vec(*g), g) for g in grid]
        for f in as_completed(futs): results.append(f.result())
    results.sort(key=lambda x:(-x[4],-x[5]))
    print(f"\n=== {a.name} OOS扫描 (入场/SL/TP/持仓) ===")
    print(f"{'入场':>4} {'SL':>4} {'TP':>4} {'持仓':>4} | {'PF>=1.4':>7} {'聚合PF':>7} {'胜率%':>6}")
    for entry,sl,tp,hold,npass,aggpf,wr in results:
        print(f"{entry:>4.2f} {sl:>4.1f} {tp:>4.1f} {hold:>4} | {npass:>7} {aggpf:>7.3f} {wr:>6.1f}")
    best=results[0]
    print(f"\n>>> 最优: 入场>{best[0]} SL={best[1]} TP={best[2]} 持仓={best[3]}根 | 入选{best[4]}币 PF={best[5]:.3f} WR={best[6]:.1f}%")
    print(f"[{a.name}] 总用时 {time.time()-t0:.0f}s")

if __name__=='__main__':
    main()
