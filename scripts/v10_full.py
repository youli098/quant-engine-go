#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v10 — 完整流程：训练 + 导出Go JSON + 回测
对齐v6基线参数，确保可对比
"""
import json, os, pickle
import numpy as np
import lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT = os.path.join(HERE, 'ml_v10_results')
os.makedirs(OUT, exist_ok=True)

# v6原始参数
TRAIN_DAYS = 60
OOS_DAYS = 30
FUTURE_BARS = 12
FEE_PCT = 0.04
MAX_SAMPLES = 800000

# Go引擎SL/TP
SL_MULT_SHORT = 8.0
SL_MULT_LONG = 12.0
TP_MULT = 5.0
SL_FLOOR = 3.0
MAX_HOLD = 120

def ema(s, p):
    n = len(s)
    if n < p: return np.zeros(n)
    k = 2.0 / (p + 1)
    out = np.zeros(n)
    out[p-1] = np.mean(s[:p])
    for i in range(p, n):
        out[i] = s[i] * k + out[i-1] * (1 - k)
    return out

def calc_rsi(c, p=14):
    n = len(c)
    if n < p+1: return np.full(n, 50.0)
    d = np.diff(c); g, l = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:p]), np.mean(l[:p])
    r = np.full(n, 50.0)
    for i in range(p, n):
        ag = (ag*(p-1)+g[i-1])/p
        al = (al*(p-1)+l[i-1])/p
        r[i] = 100-100/(1+ag/al) if al > 0 else 100
    return r

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p+1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n):
        a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0, a/c*100, 0)

def compute_features(c):
    n = len(c['ts'])
    if n < 80: return None
    cl = np.array(c['c'], dtype=np.float64)
    o = np.array(c['o'], dtype=np.float64)
    h = np.array(c['h'], dtype=np.float64)
    l = np.array(c['l'], dtype=np.float64)
    e12=ema(cl,12); e20=ema(cl,20); e26=ema(cl,26); e50=ema(cl,50); e80=ema(cl,80)
    r14=calc_rsi(cl,14); ap=atr_pct(h,l,cl,14)
    dif=e12-e26; dea=ema(dif,9); hist=2*(dif-dea)
    bm=np.zeros(n); bs=np.zeros(n)
    for i in range(20,n): bm[i]=np.mean(cl[i-20:i]); bs[i]=np.std(cl[i-20:i])
    f=np.zeros((n,35),dtype=np.float64)
    f[:,0]=np.where(e20>0,(cl-e20)/e20*100,0)
    f[:,1]=np.where(e50>0,(cl-e50)/e50*100,0)
    f[:,2]=np.where(e80>0,(cl-e80)/e80*100,0)
    f[:,5]=r14; f[:,6]=ap; f[:,7]=dif; f[:,8]=dea; f[:,9]=hist
    f[:,10]=np.where(bm>0,(bm-2*bs)/bm*100,0)
    for pi,p in enumerate([1,3,6,12,24,48]):
        ret=np.zeros(n)
        if p<n: ret[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>0,cl[:-p],1)*100
        f[:,12+pi]=ret
    return np.nan_to_num(f,0)

def make_labels(cl, fb=FUTURE_BARS, fee=FEE_PCT):
    n = len(cl)
    if n < fb+80: return None
    labels = np.full(n, 2, dtype=np.int32)
    for i in range(80, n-fb):
        fl = (cl[i+fb]/cl[i]-1)*100 - fee
        fs = (1-cl[i+fb]/cl[i])*100 - fee
        if fl > 0.25 and fl > fs: labels[i] = 0
        elif fs > 0.25 and fs > fl: labels[i] = 1
    return labels

def backtest_coin(cl, h, l, probs, start_idx, end_idx):
    trades = []
    for i in range(start_idx, min(end_idx, len(cl)-1)):
        idx = i - start_idx
        if idx >= len(probs): break
        lp, sp, hp = probs[idx]
        
        if hp > 0.9: continue  # v6 hold阈值=0.9
        if lp > 0.5 and lp > sp and lp > hp:
            direction = 'buy'
        elif sp > 0.5 and sp > lp and sp > hp:
            direction = 'sell'
        else: continue
        
        entry = cl[i]
        atr_val = ap_global[i] if i < len(ap_global) else 1.0
        
        if direction == 'buy':
            sl_pct = max(atr_val * SL_MULT_LONG, SL_FLOOR)
            tp_pct = max(atr_val * TP_MULT, 2.0)
            sl = entry * (1 - sl_pct/100)
            tp = entry * (1 + tp_pct/100)
        else:
            sl_pct = max(atr_val * SL_MULT_SHORT, SL_FLOOR)
            tp_pct = max(atr_val * TP_MULT, 2.0)
            sl = entry * (1 + sl_pct/100)
            tp = entry * (1 - tp_pct/100)
        
        exit_price = None
        for j in range(i+1, min(i+MAX_HOLD+1, len(cl))):
            if direction == 'buy':
                if l[j] <= sl: exit_price = sl; break
                if h[j] >= tp: exit_price = tp; break
            else:
                if h[j] >= sl: exit_price = sl; break
                if l[j] <= tp: exit_price = tp; break
        
        if exit_price is None:
            exit_price = cl[min(i+MAX_HOLD, len(cl)-1)]
        
        if direction == 'buy':
            pnl = (exit_price/entry-1)*100 - FEE_PCT
        else:
            pnl = (1-exit_price/entry)*100 - FEE_PCT
        
        trades.append({'direction': direction, 'pnl_pct': pnl})
    return trades

def main():
    global ap_global
    
    print("="*60)
    print("v10 — 完整流程：训练 + 导出 + 回测")
    print("="*60)
    
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    print(f"缓存: {len(candles)} 币")
    
    g_start = min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
    train_end = g_start + TRAIN_DAYS*86400000
    oos_start = train_end
    oos_end = oos_start + int(OOS_DAYS*86400000)
    
    # 训练
    print(f"\n[1/3] 训练...")
    X_tr, y_tr = [], []
    syms = []
    
    for idx, sym in enumerate(sorted(candles.keys())):
        c = candles[sym]
        n = len(c['ts'])
        if n < 200: continue
        
        ts = np.array(c['ts'])
        cl = np.array(c['c'], dtype=np.float64)
        
        feat = compute_features(c)
        if feat is None: continue
        lab = make_labels(cl)
        if lab is None: continue
        
        mt = ts < train_end
        if mt.sum() < 100: continue
        
        X_tr.append(feat[mt])
        y_tr.append(lab[mt])
        syms.append(sym)
    
    X_train = np.vstack(X_tr).astype(np.float32)
    y_train = np.concatenate(y_tr)
    
    if X_train.shape[0] > MAX_SAMPLES:
        idx = np.random.choice(X_train.shape[0], MAX_SAMPLES, replace=False)
        X_train = X_train[idx]; y_train = y_train[idx]
    
    print(f"  有效币: {len(syms)}, 训练样本: {X_train.shape[0]}")
    n = len(y_train)
    print(f"  标签: long={np.sum(y_train==0)}({np.sum(y_train==0)/n*100:.1f}%) short={np.sum(y_train==1)}({np.sum(y_train==1)/n*100:.1f}%) hold={np.sum(y_train==2)}({np.sum(y_train==2)/n*100:.1f}%)")
    
    params = {'n_estimators':612,'learning_rate':0.05,'max_depth':6,'num_leaves':63,
              'min_child_samples':20,'subsample':0.8,'colsample_bytree':0.8,
              'reg_alpha':0.1,'reg_lambda':1.0,'random_state':42,'verbose':-1}
    
    model = lgb.LGBMClassifier(objective='multiclass', num_class=3, **params)
    model.fit(X_train, y_train)
    
    # 导出JSON
    print(f"\n[2/3] 导出JSON...")
    booster = model.booster_
    dump = booster.dump_model()
    
    def convert_node(node):
        if 'leaf_value' in node:
            return {'leaf_value': float(node['leaf_value'])}
        out = {
            'split_feature': int(node['split_feature']),
            'threshold': float(node['threshold']),
            'decision_type': node.get('decision_type', '<='),
            'default_left': bool(node.get('default_left', True)),
        }
        if 'left_child' in node:
            out['left_child'] = convert_node(node['left_child'])
        if 'right_child' in node:
            out['right_child'] = convert_node(node['right_child'])
        return out
    
    trees_out = []
    for t in dump['tree_info']:
        trees_out.append({'tree_structure': convert_node(t['tree_structure'])})
    
    model_json = {
        'version': 'v10',
        'num_class': 3,
        'feature_count': 35,
        'tree_count': len(trees_out),
        'feature_names': [f'f{i}' for i in range(35)],
        'trees': trees_out,
        'best_thresholds': {'long': 0.5, 'short': 0.5, 'hold': 0.9}
    }
    
    out_json = os.path.join(OUT, 'model_v10.json')
    with open(out_json, 'w', encoding='utf-8') as f:
        json.dump(model_json, f, ensure_ascii=False)
    print(f"  保存: {out_json} ({os.path.getsize(out_json)/1024/1024:.1f}MB)")
    
    # 回测
    print(f"\n[3/3] 回测 (OOS {OOS_DAYS}天)...")
    all_trades = []
    coin_stats = {}
    
    for idx, sym in enumerate(syms):
        c = candles[sym]
        ts = np.array(c['ts'])
        cl = np.array(c['c'], dtype=np.float64)
        h = np.array(c['h'], dtype=np.float64)
        l = np.array(c['l'], dtype=np.float64)
        
        ap_global = atr_pct(h, l, cl, 14)
        
        feat = compute_features(c)
        if feat is None: continue
        mv = (ts >= oos_start) & (ts < oos_end)
        vi = np.where(mv)[0]
        if len(vi) < 50: continue
        
        probs = model.predict_proba(feat[mv])
        trades = backtest_coin(cl, h, l, probs, vi[0], vi[-1]+1)
        
        if len(trades) >= 3:
            pnls = [t['pnl_pct'] for t in trades]
            wins = [p for p in pnls if p > 0]
            losses = [p for p in pnls if p < 0]
            pf = abs(sum(wins)/sum(losses)) if losses and sum(losses)!=0 else 9.9
            
            coin_stats[sym] = {'trades':len(trades),'pf':pf,'wr':len(wins)/len(pnls)*100,
                               'longs':sum(1 for t in trades if t['direction']=='buy'),
                               'shorts':sum(1 for t in trades if t['direction']=='sell')}
            all_trades.extend(trades)
    
    print(f"\n{'='*60}")
    print(f"v10 结果:")
    print(f"  回测币: {len(coin_stats)}, 总交易: {len(all_trades)}")
    
    if all_trades:
        pnls = [t['pnl_pct'] for t in all_trades]
        wins = [p for p in pnls if p > 0]
        losses = [p for p in pnls if p < 0]
        pf = abs(sum(wins)/sum(losses)) if losses and sum(losses)!=0 else 9.9
        
        print(f"  PF: {pf:.3f}")
        print(f"  WR: {len(wins)/len(pnls)*100:.1f}%")
        
        pfs = [v['pf'] for v in coin_stats.values() if v['pf'] < 100]
        if pfs:
            print(f"  PF中位数: {np.median(pfs):.3f}")
            print(f"  PF>=1.4: {sum(1 for p in pfs if p>=1.4)} 币")
            print(f"  PF>=2.0: {sum(1 for p in pfs if p>=2.0)} 币")
        
        longs = [t for t in all_trades if t['direction']=='buy']
        shorts = [t for t in all_trades if t['direction']=='sell']
        if longs: print(f"  做多: {len(longs)} 笔, 均PnL={np.mean([t['pnl_pct']for t in longs]):.3f}%")
        if shorts: print(f"  做空: {len(shorts)} 笔, 均PnL={np.mean([t['pnl_pct']for t in shorts]):.3f}%")
    
    with open(os.path.join(OUT, 'backtest_v10.pkl'), 'wb') as f:
        pickle.dump(coin_stats, f)
    
    print(f"\n完成!")

if __name__ == '__main__':
    main()
