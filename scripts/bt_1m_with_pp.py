#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""1min 短线 + 盈利回撤保护 回测对比.
模拟 legacyProfitProtect: 持仓期间逐根更新峰值, 峰值>gate激活后回吐>ratio平.
对比三种盈利回撤参数 + 无保护.
特征由 Go.ExtractMLFeatures 生成 (38维, 与实盘同源).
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

def dynamic_dd_ratio(peak, gate):
    if peak <= gate: return 0.0
    r = 0.50 - peak*0.05
    return max(r, 0.10)

def backtest_with_pp(close, high, low, entry_idx, side, ENTRY_SL, ENTRY_TP, HOLD, dd_gate, fee=0.04):
    """逐根模拟持仓, 含盈利回撤保护. 返回 (pnl, exit_reason)."""
    c0 = close[entry_idx]
    peak = 0.0
    for k in range(1, HOLD+1):
        j = entry_idx + k
        if j >= len(close): break
        c = close[j]; hi = high[j]; lo = low[j]
        # 实时pnl
        if side == 'buy':
            pnl = (c/c0 - 1)*100 - fee
            peak = max(peak, (hi/c0-1)*100 - fee)
        else:
            pnl = (1-c/c0)*100 - fee
            peak = max(peak, (1-lo/c0)*100 - fee)
        # 固定SL/TP (OCO)
        if side == 'buy':
            if lo <= c0*(1-ENTRY_SL/100): return (1-c0*(1-ENTRY_SL/100)/c0)*100-fee, 'SL'
            if hi >= c0*(1+ENTRY_TP/100): return (c0*(1+ENTRY_TP/100)/c0-1)*100-fee, 'TP'
        else:
            if hi >= c0*(1+ENTRY_SL/100): return (1-c0*(1+ENTRY_SL/100)/c0)*100-fee, 'SL'
            if lo <= c0*(1-ENTRY_TP/100): return (1-c0*(1-ENTRY_TP/100)/c0)*100-fee, 'TP'
        # 盈利回撤保护
        if peak > dd_gate and pnl > 0:
            ratio = dynamic_dd_ratio(peak, dd_gate)
            if peak - pnl > peak*ratio:
                return pnl, 'PP'
    # 到期
    c_end = close[min(entry_idx+HOLD, len(close)-1)]
    if side == 'buy':
        return (c_end/c0-1)*100-fee, 'HOLD'
    else:
        return (1-c_end/c0)*100-fee, 'HOLD'

def main():
    ap=argparse.ArgumentParser()
    ap.add_argument('--indir',default='ml_go_1m_fb5')
    ap.add_argument('--name',default='1m_pp')
    a=ap.parse_args()
    t0=time.time()
    indir=os.path.join(BASE,a.indir)

    # 训练 (复用fb5模型)
    print("=== 训练 ===",flush=True)
    Xtr=read_feat(os.path.join(indir,'feat_train.txt')); ytr=read_labels(os.path.join(indir,'label_train.txt'))
    Xv=read_feat(os.path.join(indir,'feat_val.txt')); yv=read_labels(os.path.join(indir,'label_val.txt'))
    total=len(ytr); un,co=np.unique(ytr,return_counts=True); cw={i:total/(2*c) for i,c in enumerate(co)}
    model=lgb.LGBMClassifier(objective='binary',n_estimators=500,max_depth=6,learning_rate=0.03,num_leaves=63,min_child_samples=50,subsample=0.8,colsample_bytree=0.8,reg_alpha=0.5,reg_lambda=2.0,verbose=-1,n_jobs=-1,random_state=42,class_weight=cw)
    model.fit(Xtr,ytr,eval_set=[(Xv,yv)],callbacks=[lgb.early_stopping(50),lgb.log_evaluation(0)])
    booster=model.booster_
    vacc=(model.predict(Xv)==yv).mean()
    print(f"  val_acc={vacc:.4f}",flush=True)

    # OOS
    bt=json.load(open(os.path.join(indir,'bt_data.json'),encoding='utf-8'))
    feat_bt=read_feat(os.path.join(indir,'feat_bt.txt'))
    syms=np.array(bt['syms']); close=np.array(bt['close']); high=np.array(bt['high']); low=np.array(bt['low'])
    n=len(close)
    raw=booster.predict(feat_bt,raw_score=True); short_p=1.0/(1.0+np.exp(-raw)); long_p=1.0-short_p
    ENTRY=0.6; SL=0.4; TP=0.48; HOLD=5  # fb=5 -> 5根=5min, 回测最优紧SL/TP
    sb=(long_p>ENTRY)&(long_p>=short_p); ss=(short_p>ENTRY)&(short_p>long_p)
    idx_buy=np.where(sb)[0]; idx_sell=np.where(ss)[0]
    print(f"  OOS样本: {n} buy={len(idx_buy)} sell={len(idx_sell)}",flush=True)

    configs={
        '无盈利回撤(裸SL/TP)': None,
        '长线参数(dd=2/3)': 2.0,  # short用3.0, 这里简化用2.0统一近似
        '短线参数A(dd=0.5)': 0.5,
        '短线参数B(dd=0.8)': 0.8,
    }
    print(f"\n=== 对比 (ENTRY={ENTRY} SL={SL}% TP={TP}% HOLD={HOLD}根) ===")
    for name,ddg in configs.items():
        stats={}
        for side,idx in [('buy',idx_buy),('sell',idx_sell)]:
            for i in idx:
                if i+HOLD>=n: continue
                if ddg is None:
                    # 裸SL/TP
                    c0=close[i]
                    ks=range(1,HOLD+1)
                    seg_lo=np.minimum.reduce([low[np.minimum(i+k,n-1)] for k in ks])
                    seg_hi=np.maximum.reduce([high[np.minimum(i+k,n-1)] for k in ks])
                    if side=='buy':
                        slp=c0*(1-SL/100); tpp=c0*(1+TP/100)
                        sl_f=seg_lo<=slp; tp_f=seg_hi>=tpp
                        ep=np.where(sl_f&~tp_f,slp,np.where(tp_f,tpp,close[np.minimum(i+HOLD,n-1)]))
                        p=(ep/c0-1)*100-0.04
                    else:
                        slp=c0*(1+SL/100); tpp=c0*(1-TP/100)
                        sl_f=seg_hi>=slp; tp_f=seg_lo<=tpp
                        ep=np.where(sl_f&~tp_f,slp,np.where(tp_f,tpp,close[np.minimum(i+HOLD,n-1)]))
                        p=(1-ep/c0)*100-0.04
                    stats.setdefault(syms[i],[]).append(float(p))
                else:
                    p,reason=backtest_with_pp(close,high,low,i,side,SL,TP,HOLD,ddg)
                    stats.setdefault(syms[i],[]).append(float(p))
        # 聚合
        allp=[x for v in stats.values() for x in v]
        w=[x for x in allp if x>0]; lo=[x for x in allp if x<0]
        pf=abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
        wr=len(w)/len(allp)*100
        print(f"  {name:20s} PF={pf:.3f} 胜率={wr:.1f}% 交易={len(allp)}")

    print(f"\n[{a.name}] 用时 {time.time()-t0:.0f}s val_acc={vacc:.4f}")

if __name__=='__main__':
    main()
