#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""读 Go 导出的38维特征 (feat_export 生成), 训练2分类短线模型, 导出Go格式。
特征完全由 Go.ExtractMLFeatures 计算 -> 训练/推理同源, 无维度错配。
"""
import json, os, sys, argparse
import numpy as np
import lightgbm as lgb
from sklearn.metrics import classification_report

BASE=os.path.dirname(os.path.abspath(__file__))

def read_features(path):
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
    ap.add_argument('--indir',required=True)
    ap.add_argument('--out',required=True)
    ap.add_argument('--name',default='short')
    a=ap.parse_args()
    os.makedirs(a.out,exist_ok=True)
    print(f"=== 训练短线模型 ({a.name}) ===")
    Xtr=read_features(os.path.join(a.indir,'feat_train.npz'))
    ytr=read_labels(os.path.join(a.indir,'label_train.npz'))
    Xv=read_features(os.path.join(a.indir,'feat_val.npz'))
    yv=read_labels(os.path.join(a.indir,'label_val.npz'))
    print(f"训练: {Xtr.shape}  验证: {Xv.shape}  特征维: {Xtr.shape[1]}")
    # 采样防内存爆炸
    if len(Xtr)>800000:
        idx=np.random.choice(len(Xtr),800000,replace=False)
        Xtr,ytr=Xtr[idx],ytr[idx]
    total=len(ytr); un,co=np.unique(ytr,return_counts=True)
    cw={i:total/(2*c) for i,c in enumerate(co)}
    params={'objective':'binary','metric':'binary_logloss','n_estimators':500,'max_depth':6,
        'learning_rate':0.03,'num_leaves':63,'min_child_samples':50,'subsample':0.8,'colsample_bytree':0.8,
        'reg_alpha':0.5,'reg_lambda':2.0,'verbose':-1,'n_jobs':-1,'random_state':42,'class_weight':cw}
    model=lgb.LGBMClassifier(**params)
    model.fit(Xtr,ytr,eval_set=[(Xv,yv)],eval_metric='binary_logloss',callbacks=[lgb.early_stopping(50),lgb.log_evaluation(0)])
    pv=model.predict_proba(Xv); pv_=(pv[:,1]>0.5).astype(int)
    print(classification_report(yv,pv_,target_names=['LONG','SHORT'],digits=3))
    acc=(model.predict(Xtr[:50000])==ytr[:50000]).mean()
    vacc=(model.predict(Xv)==yv).mean()
    print(f"train_acc={acc:.4f} val_acc={vacc:.4f} gap={acc-vacc:.4f}")
    booster=model.booster_
    txt=os.path.join(a.out,'model.txt'); js=os.path.join(a.out,'model.json')
    mj=booster.dump_model(); booster.save_model(txt)
    fc=Xtr.shape[1]
    export={'version':'go-aligned','description':f'short model, features from Go.ExtractMLFeatures ({fc}d)',
        'signal_source':'ml_binary','feature_count':fc,'feature_names':[f'f{i}' for i in range(fc)],
        'class_names':['LONG','SHORT'],'num_class':2,'trees':mj['tree_info'],'tree_count':len(mj['tree_info']),
        'best_thresholds':{'long':0.5,'short':0.5,'hold':0.0},
        'params':{'note':'features computed by Go signal.ExtractMLFeatures, identical to live inference'}}
    json.dump(export,open(js,'w',encoding='utf-8'),ensure_ascii=False)
    print(f"保存: {txt} ({os.path.getsize(txt)/1024:.0f}KB)")
    print("完成!")

if __name__=='__main__':
    main()
