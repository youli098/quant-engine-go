#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v6 基线复现 — 加载生产模型，用正确参数回测
"""
import json, os
import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL_JSON = os.path.join(HERE, 'ml_v6_results', 'model_v6.json')
THRESH_JSON = os.path.join(HERE, 'ml_v6_results', 'thresholds_go.json')

# Go引擎实际参数
FEE_PCT = 0.04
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
    ag, al = np.mean(g[:14]), np.mean(l[:14])
    r = np.full(n, 50.0)
    for i in range(14, n):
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
    return np.where(c>0, a/c*100, 0)

def extract_features(c):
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
    # 修复除以零：分母为0时结果为0
    f[:,0]=np.where(e20>1e-10,(cl-e20)/np.where(e20>1e-10,e20,1)*100,0)
    f[:,1]=np.where(e50>1e-10,(cl-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,2]=np.where(e80>1e-10,(cl-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,3]=np.where(e50>1e-10,(e20-e50)/np.where(e50>1e-10,e50,1)*100,0)
    f[:,4]=np.where(e80>1e-10,(e50-e80)/np.where(e80>1e-10,e80,1)*100,0)
    f[:,5]=r14; f[:,6]=ap; f[:,7]=dif; f[:,8]=dea; f[:,9]=hist
    f[:,10]=np.where(bm>1e-10,(bm-2*bs)/np.where(bm>1e-10,bm,1)*100,0)
    f[:,11]=np.where(bs>1e-10,(cl-(bm-2*bs))/(4*np.where(bs>1e-10,bs,1))*100-50,0)
    for pi,p in enumerate([1,3,6,12,24,48]):
        ret=np.zeros(n)
        if p<n: ret[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>1e-10,cl[:-p],1)*100
        f[:,12+pi]=ret
    f[:,18]=np.where(cl>1e-10,(h-l)/np.where(cl>1e-10,cl,1)*100,0)
    f[:,19]=np.where((h-l)>1e-10,(cl-o)/np.where((h-l)>1e-10,(h-l),1)*100,0)
    for pi,p in enumerate([5,10,20]):
        mom=np.zeros(n)
        if p<n: mom[p:]=(cl[p:]-cl[:-p])/np.where(cl[:-p]>1e-10,cl[:-p],1)*100
        f[:,20+pi]=mom
    for pi,p in enumerate([10,20,40]):
        vol=np.zeros(n)
        for i in range(p,n):
            rets=np.diff(np.log(cl[i-p:i]+1e-10))
            vol[i]=np.std(rets)*100 if len(rets)>0 else 0
        f[:,23+pi]=vol
    hrs=np.array([(t/1000/3600)%24 for t in c['ts']])
    f[:,26]=np.sin(2*np.pi*hrs/24); f[:,27]=np.cos(2*np.pi*hrs/24)
    return np.nan_to_num(f,0)

def load_model(path=MODEL_JSON):
    with open(path, encoding='utf-8') as f:
        raw = json.load(f)
    trees = raw['trees']
    num_class = raw['num_class']
    tree_count = raw['tree_count']
    trees_per_class = tree_count // num_class
    
    def predict_tree(node, features):
        for _ in range(20):
            if 'leaf_value' in node and node['leaf_value'] is not None:
                return node['leaf_value']
            sf = node.get('split_feature', 0)
            thresh = node.get('threshold', 0)
            if sf >= len(features):
                node = node.get('left_child', {})
            elif features[sf] <= thresh:
                node = node.get('left_child', {})
            else:
                node = node.get('right_child', {})
            if not node: break
        return 0.0
    
    def predict(features):
        scores = [0.0] * num_class
        for cls in range(num_class):
            for j in range(trees_per_class):
                idx = cls * trees_per_class + j
                if idx < len(trees):
                    scores[cls] += predict_tree(trees[idx].get('tree_structure', {}), features)
        mx = max(scores)
        exps = [np.exp(s-mx) for s in scores]
        total = sum(exps)
        return [e/total for e in exps] if total > 0 else [0.33, 0.33, 0.34]
    
    return predict

def backtest(cl, h, l, pred_func, start_idx, end_idx, long_thr, short_thr, hold_thr):
    trades = []
    for i in range(start_idx, min(end_idx, len(cl)-1)):
        lp, sp, hp = pred_func(features[i])
        
        if hp > hold_thr: continue
        if lp > long_thr and lp > sp and lp > hp:
            direction = 'buy'
        elif sp > short_thr and sp > lp and sp > hp:
            direction = 'sell'
        else: continue
        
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
    global ap, features
    
    print("="*60)
    print("v6 基线复现 — 生产模型 + Go引擎参数")
    print("="*60)
    
    # 加载模型
    print("加载模型...")
    predict = load_model()
    
    # 加载阈值
    with open(THRESH_JSON, encoding='utf-8') as f:
        thresh = json.load(f)
    global_long = thresh['global']['long']
    global_short = thresh['global']['short']
    per_coin = thresh.get('per_coin', {})
    hold_thresh = 0.9
    
    print(f"  阈值: long>{global_long}, short>{global_short}, hold>{hold_thresh}")
    print(f"  per-coin阈值: {len(per_coin)} 币")
    
    # 加载缓存
    d = json.load(open(CACHE, encoding='utf-8'))
    candles = d['candles']
    print(f"  缓存: {len(candles)} 币")
    
    # OOS = 最后30天
    g_start = min(c['ts'][0] for c in candles.values() if len(c['ts'])>100)
    train_end = g_start + 60*86400000
    oos_start = train_end
    oos_end = oos_start + int(30*86400000)
    
    all_trades = []
    coin_stats = {}
    
    for idx, sym in enumerate(sorted(candles.keys())):
        c = candles[sym]
        n = len(c['ts'])
        if n < 200: continue
        
        ts = np.array(c['ts'])
        cl = np.array(c['c'], dtype=np.float64)
        h = np.array(c['h'], dtype=np.float64)
        l = np.array(c['l'], dtype=np.float64)
        
        ap = atr_pct(h, l, cl, 14)
        features = extract_features(c)
        if features is None: continue
        
        mask = (ts >= oos_start) & (ts < oos_end)
        vi = np.where(mask)[0]
        if len(vi) < 50: continue
        
        # per-coin阈值
        if sym in per_coin:
            lt = per_coin[sym].get('long', global_long)
            st = per_coin[sym].get('short', global_short)
        else:
            lt = global_long
            st = global_short
        
        trades = backtest(cl, h, l, predict, vi[0], vi[-1]+1, lt, st, hold_thresh)
        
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
        
        pfs = [v['pf'] for v in coin_stats.values() if v['pf'] < 100]
        if pfs:
            print(f"  PF中位数: {np.median(pfs):.3f}")
            print(f"  PF>=1.4: {sum(1 for p in pfs if p>=1.4)} 币")
            print(f"  PF>=2.0: {sum(1 for p in pfs if p>=2.0)} 币")
        
        longs = [t for t in all_trades if t['direction']=='buy']
        shorts = [t for t in all_trades if t['direction']=='sell']
        if longs: print(f"  做多: {len(longs)} 笔, 均PnL={np.mean([t['pnl_pct']for t in longs]):.3f}%")
        if shorts: print(f"  做空: {len(shorts)} 笔, 均PnL={np.mean([t['pnl_pct']for t in shorts]):.3f}%")
    
    print(f"\n完成!")

if __name__ == '__main__':
    main()
