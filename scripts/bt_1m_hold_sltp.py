#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""1min短线: 扫描 持仓根数(HOLD) × SL × TP, 找最优组合.
特征 Go.ExtractMLFeatures 38维, 入场>0.6, maker费率0.04%.
"""
import json, os, argparse, time
import numpy as np
import lightgbm as lgb

BASE=os.path.dirname(os.path.abspath(__file__))

def read_feat(path):
    rows=[]
    with open(path,encoding='utf-8') as f:
        for line in f:
            line=line.strip()
            if line: rows.append([float(x) for x in line.split()])
    return np.array(rows)

def read_labels(path):
    with open(path,encoding='utf-8') as f:
        return np.array([int(x) for x in f.read().split()])

def main():
    ap=argparse.ArgumentParser()
    ap.add_argument('--indir',default='ml_go_1m_fb5')
    ap.add_argument('--name',default='1m_hold_sltp')
    a=ap.parse_args()
    t0=time.time()
    indir=os.path.join(BASE,a.indir)

    print("=== 训练 ===",flush=True)
    Xtr=read_feat(os.path.join(indir,'feat_train.txt')); ytr=read_labels(os.path.join(indir,'label_train.txt'))
    Xv=read_feat(os.path.join(indir,'feat_val.txt')); yv=read_labels(os.path.join(indir,'label_val.txt'))
    total=len(ytr); un,co=np.unique(ytr,return_counts=True); cw={i:total/(2*c) for i,c in enumerate(co)}
    model=lgb.LGBMClassifier(objective='binary',n_estimators=500,max_depth=6,learning_rate=0.03,num_leaves=63,min_child_samples=50,subsample=0.8,colsample_bytree=0.8,reg_alpha=0.5,reg_lambda=2.0,verbose=-1,n_jobs=-1,random_state=42,class_weight=cw)
    model.fit(Xtr,ytr,eval_set=[(Xv,yv)],callbacks=[lgb.early_stopping(50),lgb.log_evaluation(0)])
    booster=model.booster_
    vacc=(model.predict(Xv)==yv).mean()
    print(f"  val_acc={vacc:.4f}",flush=True)

    bt=json.load(open(os.path.join(indir,'bt_data.json'),encoding='utf-8'))
    feat_bt=read_feat(os.path.join(indir,'feat_bt.txt'))
    syms=np.array(bt['syms']); close=np.array(bt['close']); high=np.array(bt['high']); low=np.array(bt['low'])
    n=len(close)
    raw=booster.predict(feat_bt,raw_score=True); short_p=1.0/(1.0+np.exp(-raw)); long_p=1.0-short_p
    ENTRY=0.6
    sb=(long_p>ENTRY)&(long_p>=short_p); ss=(short_p>ENTRY)&(short_p>long_p)
    idx_buy=np.where(sb)[0]; idx_sell=np.where(ss)[0]
    print(f"  OOS buy={len(idx_buy)} sell={len(idx_sell)}",flush=True)

    holds=[3,4,5,6,8,10]
    sl_list=[0.3,0.4,0.5]
    tp_ratio_list=[0.8,1.0,1.2,1.5]
    print(f"\n=== 持仓×SL×TP扫描 ===")
    print(f"{'HOLD':>5} {'SL%':>6} {'TP%':>6} {'PF':>8} {'WR%':>7} {'交易':>7}")
    best=None
    for HOLD in holds:
        for sl in sl_list:
            for r in tp_ratio_list:
                tp=round(sl*r,3)
                if tp<=0: continue
                stats={}
                for side,idx in [('buy',idx_buy),('sell',idx_sell)]:
                    for i in idx:
                        if i+HOLD>=n: continue
                        c0=close[i]
                        ks=range(1,HOLD+1)
                        seg_lo=np.minimum.reduce([low[np.minimum(i+k,n-1)] for k in ks])
                        seg_hi=np.maximum.reduce([high[np.minimum(i+k,n-1)] for k in ks])
                        if side=='buy':
                            slp=c0*(1-sl/100); tpp=c0*(1+tp/100)
                            sl_f=seg_lo<=slp; tp_f=seg_hi>=tpp
                            ep=np.where(sl_f&~tp_f,slp,np.where(tp_f,tpp,close[min(i+HOLD,n-1)]))
                            p=(ep/c0-1)*100-0.04
                        else:
                            slp=c0*(1+sl/100); tpp=c0*(1-tp/100)
                            sl_f=seg_hi>=slp; tp_f=seg_lo<=tpp
                            ep=np.where(sl_f&~tp_f,slp,np.where(tp_f,tpp,close[min(i+HOLD,n-1)]))
                            p=(1-ep/c0)*100-0.04
                        stats.setdefault(syms[i],[]).append(float(p))
                allp=[x for v in stats.values() for x in v]
                w=[x for x in allp if x>0]; lo=[x for x in allp if x<0]
                pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
                wr=len(w)/len(allp)*100 if allp else 0
                tag=''
                if best is None or pf>best[0]:
                    best=(pf,HOLD,sl,tp,wr,len(allp)); tag=' *'
                print(f"{HOLD:>5} {sl:>6.1f} {tp:>6.2f} {pf:>8.3f} {wr:>7.1f} {len(allp):>7}{tag}")
    print(f"\n最优: HOLD={best[1]}根 SL={best[2]}% TP={best[3]:.2f}% PF={best[0]:.3f} WR={best[4]:.1f}% 交易={best[5]}")
    print(f"[{a.name}] 用时{time.time()-t0:.0f}s")

if __name__=='__main__':
    main()
