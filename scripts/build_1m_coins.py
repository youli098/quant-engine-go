#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""1min 短线闭环: 训 fb=5 模型 -> OOS按币算PF -> 筛 PF>=1.4 -> 生成 symbols_1m.json + 更新 smart_coins.json
特征由 Go.ExtractMLFeatures 生成 (38维, 与实盘同源).
入口参数: --indir (Go导出目录) --out (模型输出) --name --emit_dir (前端目录)
"""
import json, os, argparse, time
import numpy as np
import lightgbm as lgb
from sklearn.metrics import classification_report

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
    ap.add_argument('--indir',default='ml_go_1m_fb5')
    ap.add_argument('--out',required=True)
    ap.add_argument('--name',default='1m_fb5')
    ap.add_argument('--emit_dir',default='.')  # 输出 symbols_1m.json 位置
    ap.add_argument('--smart_coins',default='frontend/smart_coins.json')
    a=ap.parse_args()
    t0=time.time()
    indir=os.path.join(BASE,a.indir)

    # 1. 训练
    print(f"=== [{a.name}] 训练 ===",flush=True)
    Xtr=read_feat(os.path.join(indir,'feat_train.txt'))
    ytr=read_labels(os.path.join(indir,'label_train.txt'))
    Xv=read_feat(os.path.join(indir,'feat_val.txt'))
    yv=read_labels(os.path.join(indir,'label_val.txt'))
    print(f"  训练{Xtr.shape} 验证{Xv.shape}",flush=True)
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
    export={'version':'1m_fb5','description':f'{a.name}, 1min K线 fb=5(5min持仓), Go.ExtractMLFeatures({fc}d)',
        'signal_source':'ml_binary','feature_count':fc,'feature_names':[f'f{i}' for i in range(fc)],
        'class_names':['LONG','SHORT'],'num_class':2,'trees':mj['tree_info'],'tree_count':len(mj['tree_info']),
        'best_thresholds':{'long':0.6,'short':0.6,'hold':0.0},'params':{'note':'1min features by Go'}}
    json.dump(export,open(js,'w',encoding='utf-8'),ensure_ascii=False)
    print(f"  模型: {txt} ({os.path.getsize(txt)/1024:.0f}KB)",flush=True)

    # 2. OOS 回测 (向量化, 固定最优参数: 入场>0.6 SL=1.0 TP=0.5 持仓=4根=20min? 用fb对应)
    # 注: fb=5 是5min持仓, 回测持仓取 fb 根 (5根=5min)
    print(f"=== [{a.name}] OOS按币PF ===",flush=True)
    bt=json.load(open(os.path.join(indir,'bt_data.json'),encoding='utf-8'))
    feat_bt=read_feat(os.path.join(indir,'feat_bt.txt'))
    syms=np.array(bt['syms']); close=np.array(bt['close']); high=np.array(bt['high']); low=np.array(bt['low'])
    n=len(close)
    raw=booster.predict(feat_bt,raw_score=True)
    short_p=1.0/(1.0+np.exp(-raw)); long_p=1.0-short_p
    print(f"  OOS样本: {n}",flush=True)

    ENTRY=0.6; SL=1.0; TP=0.5; HOLD=5  # fb=5 -> 持仓5根=5min
    sb=(long_p>ENTRY)&(long_p>=short_p); ss=(short_p>ENTRY)&(short_p>long_p)
    idx_buy=np.where(sb)[0]; idx_sell=np.where(ss)[0]
    stats={}
    for side,idx in [('buy',idx_buy),('sell',idx_sell)]:
        if len(idx)==0: continue
        c0=close[idx]
        ks=range(1,HOLD+1)
        seg_lo=np.minimum.reduce([low[np.minimum(idx+k,n-1)] for k in ks])
        seg_hi=np.maximum.reduce([high[np.minimum(idx+k,n-1)] for k in ks])
        if side=='buy':
            slp=c0*(1-SL/100); tpp=c0*(1+TP/100)
            sl_first=seg_lo<=slp; tp_first=seg_hi>=tpp
            ep=np.where(sl_first&~tp_first, slp, np.where(tp_first, tpp, close[np.minimum(idx+HOLD,n-1)]))
            p=(ep/c0-1)*100-0.04
        else:
            slp=c0*(1+SL/100); tpp=c0*(1-TP/100)
            sl_first=seg_hi>=slp; tp_first=seg_lo<=tpp
            ep=np.where(sl_first&~tp_first, slp, np.where(tp_first, tpp, close[np.minimum(idx+HOLD,n-1)]))
            p=(1-ep/c0)*100-0.04
        for sym_i,pi in zip(syms[idx],p):
            stats.setdefault(sym_i,[]).append(float(pi))

    # 3. 筛选 PF>=1.4
    coins=[]
    for s,pn in stats.items():
        if len(pn)<3: continue
        w=[x for x in pn if x>0]; lo=[x for x in pn if x<0]
        pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
        wr=len(w)/len(pn)*100
        if pf>=1.4:
            coins.append({'symbol':s,'pf':round(pf,3),'trades':len(pn),'wr':round(wr,1),'daily':round(sum(pn)/len(pn),3)})
    coins.sort(key=lambda x:-x['pf'])
    print(f"\n=== 入选 PF>=1.4: {len(coins)} 币 ===")
    for c in coins[:20]:
        print(f"  {c['symbol']:22s} PF={c['pf']:.3f} WR={c['wr']:.1f}% trades={c['trades']}")
    if len(coins)>20: print(f"  ... 共{len(coins)}币")

    # 4. 生成 symbols_1m.json (emit_dir 相对于 cwd 或绝对)
    emit_dir = a.emit_dir if os.path.isabs(a.emit_dir) else os.path.join(os.getcwd(), a.emit_dir)
    os.makedirs(emit_dir, exist_ok=True)
    sym_out={'pf14':[c['symbol'] for c in coins],'stable':[]}
    json.dump(sym_out,open(os.path.join(emit_dir,'symbols_1m.json'),'w',encoding='utf-8'),ensure_ascii=False,indent=2)
    print(f"\n  symbols_1m.json: {len(coins)}币 -> {os.path.join(emit_dir,'symbols_1m.json')}")

    # 5. 更新 smart_coins.json 的 ml_pf14 分类
    sc_path=os.path.join(BASE,'..',a.smart_coins) if not os.path.isabs(a.smart_coins) else a.smart_coins
    if os.path.exists(sc_path):
        sc=json.load(open(sc_path,encoding='utf-8'))
        sc['categories']['ml_pf14']={'label':'ML PF≥1.4 (1min短线fb5)','desc':f'1min K线 OOS PF≥1.4 共{len(coins)}币','count':len(coins),'coins':coins}
        sc['version']='1m_fb5'; sc['model']='model_1m.json'; sc['generated_at']=time.strftime('%Y-%m-%dT%H:%M:%S')
        sc['oos_days']=7.0
        json.dump(sc,open(sc_path,'w',encoding='utf-8'),ensure_ascii=False,indent=2)
        print(f"  已更新 {sc_path} ml_pf14 -> {len(coins)}币")

    print(f"\n[{a.name}] 总用时 {time.time()-t0:.0f}s  val_acc={vacc:.4f}")

if __name__=='__main__':
    main()
