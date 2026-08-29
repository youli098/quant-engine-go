#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v6 基线复现 — 使用生产模型 + 正确参数
模型: scripts/ml_v6_results/model_v6.json (Go端实际加载的)
OOS: 30天
阈值: long=0.5, short=0.5, hold=0.9
SL: 做空ATR*8, 做多ATR*12, SL_FLOOR=3%
TP: ATR*5
手续费: 0.04%
最大持仓: 120根5m
"""
import json, os, pickle
import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_JSON = os.path.join(HERE, 'ml_v6_results', 'model_v6.json')
OUT = os.path.join(HERE, 'ml_v6_baseline')
os.makedirs(OUT, exist_ok=True)

# Go引擎实际参数
FEE_PCT = 0.04
SL_MULT_SHORT = 8.0
SL_MULT_LONG = 12.0
TP_MULT = 5.0
SL_FLOOR = 3.0
MAX_HOLD = 120

# Go端阈值 (来自 model_v6.json best_thresholds)
THRESH_LONG = 0.5
THRESH_SHORT = 0.5
THRESH_HOLD = 0.9

# OOS天数 (v6原始用30天)
OOS_DAYS = 30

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
        ag = (ag*(p-1)+g[i-1])/p; al = (al*(p-1)+l[i-1])/p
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
    return np.where(c > 0, a/c*100, 0)

def extract_v6_features(c):
    """提取与Go端ExtractMLFeatures一致的35维特征"""
    n = len(c['ts'])
    if n < 80: return None
    cl = np.array(c['c'], dtype=np.float64)
    o = np.array(c['o'], dtype=np.float64)
    h = np.array(c['h'], dtype=np.float64)
    l = np.array(c['l'], dtype=np.float64)
    
    e12 = ema(cl, 12); e20 = ema(cl, 20); e26 = ema(cl, 26); e50 = ema(cl, 50); e80 = ema(cl, 80)
    r14 = calc_rsi(cl, 14); ap = atr_pct(h, l, cl, 14)
    dif = e12 - e26; dea = ema(dif, 9); hist = 2*(dif - dea)
    
    bm = np.zeros(n); bs = np.zeros(n)
    for i in range(20, n):
        bm[i] = np.mean(cl[i-20:i]); bs[i] = np.std(cl[i-20:i])
    bu = bm + 2*bs; bl = bm - 2*bs
    
    f = np.zeros((n, 35), dtype=np.float64)
    f[:,0] = np.where(e20>0, (cl-e20)/e20*100, 0)
    f[:,1] = np.where(e50>0, (cl-e50)/e50*100, 0)
    f[:,2] = np.where(e80>0, (cl-e80)/e80*100, 0)
    f[:,3] = np.where(e50>0, (e20-e50)/e50*100, 0)
    f[:,4] = np.where(e80>0, (e50-e80)/e80*100, 0)
    f[:,5] = r14; f[:,6] = ap; f[:,7] = dif; f[:,8] = dea; f[:,9] = hist
    f[:,10] = np.where(bm>0, (bu-bl)/bm*100, 0)
    f[:,11] = np.where((bu-bl)>0, (cl-bl)/(bu-bl)*100-50, 0)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p]>0, cl[:-p], 1)*100
        f[:,12+pi] = ret
    f[:,18] = np.where(cl>0, (h-l)/cl*100, 0)
    f[:,19] = np.where((h-l)>0, (cl-o)/(h-l)*100, 0)
    for pi, p in enumerate([5, 10, 20]):
        mom = np.zeros(n)
        if p < n: mom[p:] = (cl[p:]-cl[:-p])/np.where(cl[:-p]>0, cl[:-p], 1)*100
        f[:,20+pi] = mom
    for pi, p in enumerate([10, 20, 40]):
        vol = np.zeros(n)
        for i in range(p, n):
            rets = np.diff(np.log(cl[i-p:i]+1e-10))
            vol[i] = np.std(rets)*100 if len(rets) > 0 else 0
        f[:,23+pi] = vol
    hrs = np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26] = np.sin(2*np.pi*hrs/24); f[:,27] = np.cos(2*np.pi*hrs/24)
    f[:,28] = 0; f[:,34] = 0
    accel = np.zeros(n)
    if n > 3: accel[2:] = (cl[2:]-cl[1:-1])-(cl[1:-1]-cl[:-2])
    f[:,29] = accel*100
    rc = np.zeros(n)
    if n > 5: rc[5:] = r14[5:]-r14[:-5]
    f[:,30] = rc
    vs = np.zeros(n); vl = np.zeros(n)
    for i in range(10, n): vs[i] = np.std(np.diff(np.log(cl[i-10:i]+1e-10)))
    for i in range(40, n): vl[i] = np.std(np.diff(np.log(cl[i-40:i]+1e-10)))
    f[:,31] = np.where(vl>0, vs/vl, 1.0)
    uw = np.where(h > np.maximum(o, cl), h-np.maximum(o, cl), 0)
    f[:,32] = np.where((h-l)>0, uw/(h-l)*100, 0)
    lw = np.where(np.minimum(o, cl) > l, np.minimum(o, cl)-l, 0)
    f[:,33] = np.where((h-l)>0, lw/(h-l)*100, 0)
    
    return np.nan_to_num(f, 0)

def load_v6_model(path=MODEL_JSON):
    """加载v6 JSON模型，返回树结构"""
    with open(path, encoding='utf-8') as f:
        model_data = json.load(f)
    
    trees = model_data.get('trees', [])
    num_class = model_data.get('num_class', 3)
    
    def predict_tree(tree, features):
        """单棵树预测"""
        if 'leaf_value' in tree and tree['leaf_value'] is not None:
            return tree['leaf_value']
        
        split_feature = tree.get('split_feature', 0)
        threshold = tree.get('threshold', 0)
        
        if split_feature >= len(features):
            # 特征越界，走默认方向
            if tree.get('default_left', True):
                return predict_tree(tree.get('left_child', {}), features)
            else:
                return predict_tree(tree.get('right_child', {}), features)
        
        if features[split_feature] <= threshold:
            return predict_tree(tree.get('left_child', {}), features)
        else:
            return predict_tree(tree.get('right_child', {}), features)
    
    def predict(features):
        """多棵树投票"""
        scores = [0.0] * num_class
        for tree in trees:
            pred = predict_tree(tree, features)
            if isinstance(pred, list):
                for c in range(min(len(pred), num_class)):
                    scores[c] += pred[c]
            elif isinstance(pred, (int, float)):
                # 二分类或回归输出
                cls = int(pred) if pred < num_class else 0
                if cls < num_class:
                    scores[cls] += 1
        
        # softmax
        max_score = max(scores)
        exp_scores = [np.exp(s - max_score) for s in scores]
        total = sum(exp_scores)
        return [s / total for s in exp_scores]
    
    return predict

def backtest_coin(cl, h, l, pred_func, start_idx, end_idx):
    """回测单个币"""
    trades = []
    for i in range(start_idx, min(end_idx, len(cl) - 1)):
        feat = features[i]
        lp, sp, hp = pred_func(feat)
        
        # Go端逻辑
        if hp > THRESH_HOLD:
            continue
        
        if lp > THRESH_LONG and lp > sp and lp > hp:
            direction = 'buy'
        elif sp > THRESH_SHORT and sp > lp and sp > hp:
            direction = 'sell'
        else:
            continue
        
        entry = cl[i]
        atr_val = ap[i] if i < len(ap) else 1.0
        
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
    print("="*60)
    print("v6 基线复现 — 生产模型 + 正确参数")
    print(f"  模型: {MODEL_JSON}")
    print(f"  OOS: {OOS_DAYS}天")
    print(f"  阈值: long>{THRESH_LONG}, short>{THRESH_SHORT}, hold>{THRESH_HOLD}")
    print(f"  SL: 做空ATR*{SL_MULT_SHORT}, 做多ATR*{SL_MULT_LONG}, floor={SL_FLOOR}%")
    print(f"  TP: ATR*{TP_MULT}, FEE={FEE_PCT}%, MAX_HOLD={MAX_HOLD}")
    print("="*60)
    
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    print(f"\n缓存: {len(candles)} 币")
    
    # 加载v6模型
    print("加载v6模型...")
    model_data = json.load(open(MODEL_JSON, encoding='utf-8'))
    trees = model_data['trees']
    num_class = model_data['num_class']
    
    def predict_single(features):
        scores = [0.0] * num_class
        for tree in trees:
            node = tree
            while 'leaf_value' not in node or node['leaf_value'] is None:
                split_f = node.get('split_feature', 0)
                thresh = node.get('threshold', 0)
                if split_f >= len(features):
                    # 默认走左
                    node = node.get('left_child', {})
                elif features[split_f] <= thresh:
                    node = node.get('left_child', {})
                else:
                    node = node.get('right_child', {})
                if not node:
                    break
            if node and 'leaf_value' in node and node['leaf_value'] is not None:
                lv = node['leaf_value']
                if isinstance(lv, list):
                    for c in range(min(len(lv), num_class)):
                        scores[c] += lv[c]
                elif isinstance(lv, (int, float)):
                    c = int(lv) if lv < num_class else 0
                    scores[c] += 1
        
        # softmax
        mx = max(scores)
        exps = [np.exp(s-mx) for s in scores]
        total = sum(exps)
        return [e/total for e in exps]
    
    # OOS时间范围
    g_start = min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
    train_end = g_start + 60*86400000
    oos_start = train_end
    oos_end = oos_start + int(OOS_DAYS * 86400000)
    
    print(f"OOS: {OOS_DAYS}天")
    
    all_trades = []
    coin_stats = {}
    global ap, features
    
    for idx, sym in enumerate(sorted(candles.keys())):
        c = candles[sym]
        n = len(c['ts'])
        if n < 200: continue
        
        ts = np.array(c['ts'])
        cl = np.array(c['c'], dtype=np.float64)
        h = np.array(c['h'], dtype=np.float64)
        l = np.array(c['l'], dtype=np.float64)
        
        ap = atr_pct(h, l, cl, 14)
        features = extract_v6_features(c)
        if features is None: continue
        
        mask_oos = (ts >= oos_start) & (ts < oos_end)
        vi = np.where(mask_oos)[0]
        if len(vi) < 50: continue
        
        trades = backtest_coin(cl, h, l, predict_single, vi[0], vi[-1]+1)
        
        if len(trades) >= 3:
            pnls = [t['pnl_pct'] for t in trades]
            wins = [p for p in pnls if p > 0]
            losses = [p for p in pnls if p < 0]
            pf = abs(sum(wins)/sum(losses)) if losses and sum(losses)!=0 else 9.9
            
            coin_stats[sym] = {'trades':len(trades),'pf':pf,'wr':len(wins)/len(pnls)*100,
                               'longs':sum(1 for t in trades if t['direction']=='buy'),
                               'shorts':sum(1 for t in trades if t['direction']=='sell')}
            all_trades.extend(trades)
        
        if idx % 100 == 0:
            print(f"  [{idx}/{len(candles)}] {len(coin_stats)} coins")
    
    # 汇总
    print(f"\n{'='*60}")
    print(f"v6 基线复现结果:")
    print(f"  回测币: {len(coin_stats)}, 总交易: {len(all_trades)}")
    
    if all_trades:
        pnls = [t['pnl_pct'] for t in all_trades]
        wins = [p for p in pnls if p > 0]
        losses = [p for p in pnls if p < 0]
        pf = abs(sum(wins)/sum(losses)) if losses and sum(losses)!=0 else 9.9
        
        print(f"  PF: {pf:.3f}")
        print(f"  WR: {len(wins)/len(pnls)*100:.1f}%")
        print(f"  均PnL: {np.mean(pnls):.3f}%")
        
        pfs = [v['pf'] for v in coin_stats.values() if v['pf'] < 100]
        if pfs:
            print(f"  PF中位数: {np.median(pfs):.3f}")
            print(f"  PF>=1.4: {sum(1 for p in pfs if p>=1.4)} 币")
            print(f"  PF>=2.0: {sum(1 for p in pfs if p>=2.0)} 币")
        
        longs = [t for t in all_trades if t['direction']=='buy']
        shorts = [t for t in all_trades if t['direction']=='sell']
        if longs: print(f"  做多: {len(longs)} 笔, 均PnL={np.mean([t['pnl_pct']for t in longs]):.3f}%")
        if shorts: print(f"  做空: {len(shorts)} 笔, 均PnL={np.mean([t['pnl_pct']for t in shorts]):.3f}%")
    
    with open(os.path.join(OUT, 'baseline_v6.pkl'), 'wb') as f:
        pickle.dump(coin_stats, f)
    
    print(f"\n完成!")

if __name__ == '__main__':
    main()
