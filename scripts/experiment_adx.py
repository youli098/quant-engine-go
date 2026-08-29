#!/usr/bin/env python3
"""ADX特征实验 - 真正的独立regime信号"""
import os, sys, json, glob, time, numpy as np
from collections import defaultdict

# 内联特征提取 + ADX
def calc_adx(h, l, c, period=14):
    """计算ADX"""
    n = len(c)
    if n < period * 2: return np.zeros(n)
    tr = np.zeros(n)
    plus_dm = np.zeros(n)
    minus_dm = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
        up = h[i] - h[i-1]
        down = l[i-1] - l[i]
        plus_dm[i] = up if up > down and up > 0 else 0
        minus_dm[i] = down if down > up and down > 0 else 0
    atr = np.convolve(tr, np.ones(period)/period, mode='same')
    plus_di = np.where(atr > 0, np.convolve(plus_dm, np.ones(period)/period, 'same')/atr*100, 0)
    minus_di = np.where(atr > 0, np.convolve(minus_dm, np.ones(period)/period, 'same')/atr*100, 0)
    di_sum = plus_di + minus_di
    dx = np.where(di_sum > 0, abs(plus_di - minus_di)/di_sum*100, 0)
    adx = np.convolve(dx, np.ones(period)/period, mode='same')
    return adx

def extract_feat(c, use_adx=False):
    if not c or 'ts' not in c or len(c['ts']) < 100: return None
    n = len(c['ts'])
    o = np.array(c.get('o', [0]*n), float); h = np.array(c.get('h', [0]*n), float)
    l = np.array(c.get('l', [0]*n), float); cl = np.array(c.get('c', [0]*n), float)
    v = np.array(c.get('v', [0]*n), float)
    if n < 100: return None
    nf = 36 if use_adx else 35
    f = np.zeros((n, nf))
    e20 = np.convolve(cl, np.ones(20)/20, mode='same')
    e50 = np.convolve(cl, np.ones(50)/50, mode='same')
    e80 = np.convolve(cl, np.ones(80)/80, mode='same')
    f[:, 0] = (cl - e20) / np.maximum(e20, 1e-10) * 100
    f[:, 1] = (cl - e50) / np.maximum(e50, 1e-10) * 100
    f[:, 2] = (cl - e80) / np.maximum(e80, 1e-10) * 100
    f[:, 3] = (e20 - e50) / np.maximum(e50, 1e-10) * 100
    f[:, 4] = (e50 - e80) / np.maximum(e80, 1e-10) * 100
    rsi = np.zeros(n)
    for i in range(1, n):
        gains = max(cl[i]-cl[i-1], 0); losses = max(cl[i-1]-cl[i], 0)
        ag = gains if i<=15 else (rsi[i-1]*14+gains)/15
        al = losses if i<=15 else (rsi[i-1]*14+losses)/15
        rsi[i] = 100-100/(1+ag/max(al,1e-10)) if al>0 else 100
    f[:, 5] = rsi
    atr_pct = np.zeros(n)
    for i in range(1, n):
        tr = max(h[i]-l[i], abs(h[i]-cl[i-1]), abs(l[i]-cl[i-1]))
        atr_pct[i] = tr/cl[i]*100 if cl[i]>0 else 1.0
    f[:, 6] = atr_pct
    f[:, 7] = 0; f[:, 8] = (cl/max(cl[0],1e-10)-1)*100
    f[:, 9:35] = 0
    if use_adx:
        f[:, 35] = calc_adx(h, l, cl, 14)
    return f

import lightgbm as lgb

HERE = os.path.dirname(os.path.abspath(__file__))
V6_DIR = os.path.join(HERE, 'ml_v6_results')
CACHE = os.path.join(HERE, '.cache_parts')
FUTURE_BARS = 12; FEE_PCT = 0.08; MIN_EDGE = 0.25; MAX_HOLD = 12

def make_labels(bars):
    n = len(bars['ts'])
    if n < FUTURE_BARS + 50: return None
    c = np.array(bars['c'], float)
    labels = np.full(n, -1, dtype=np.int32)
    for i in range(50, n - FUTURE_BARS, 3):
        fl = (c[i+FUTURE_BARS]/c[i]-1)*100 - FEE_PCT
        fs = (1-c[i+FUTURE_BARS]/c[i])*100 - FEE_PCT
        if fl > MIN_EDGE and fl > fs: labels[i] = 0
        elif fs > MIN_EDGE and fs > fl: labels[i] = 1
        else: labels[i] = 2
    return labels

candles = {}
for fp in glob.glob(os.path.join(CACHE, '*.json')):
    try:
        d = json.load(open(fp, encoding='utf-8'))
        if d.get('ts') and 'v' in d and np.array(d['v']).sum() > 0:
            candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
    except:
        continue

G_END = max(c['ts'][-1] for c in candles.values() if len(c['ts']) > 100)
TEST_START = G_END - 20*86400000; TEST_END = G_END
TRAIN_START = TEST_START - 40*86400000; TRAIN_END = TEST_START

jobs = [(sym, c, np.array(c['ts']), len(c['ts'])) for sym, c in candles.items() 
        if len(c['ts']) > 200 and 'v' in c and np.array(c['v'],float).sum() > 0]
print(f"数据: {len(jobs)}币")

def build_data(use_adx=False):
    X_list, y_list = [], []
    nf = 36 if use_adx else 35
    for sym, c, ts, n in jobs:
        mask = (ts >= TRAIN_START) & (ts < TRAIN_END)
        if mask.sum() < 100: continue
        pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
        feat = extract_feat(pb, use_adx=use_adx)
        if feat is None: continue
        labels = make_labels(pb)
        if labels is None: continue
        valid = labels >= 0
        X_list.append(feat[valid][:, :nf])
        y_list.append(labels[valid])
    return np.vstack(X_list), np.concatenate(y_list)

X35, y35 = build_data(use_adx=False)
X36, y36 = build_data(use_adx=True)
print(f"35维样本: {len(X35)} | 36维样本: {len(X36)}")

lgb_params = {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
              'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1}

m35 = lgb.train(lgb_params, lgb.Dataset(X35, label=y35), num_boost_round=300, callbacks=[lgb.log_evaluation(0)])
m36 = lgb.train(lgb_params, lgb.Dataset(X36, label=y36), num_boost_round=300, callbacks=[lgb.log_evaluation(0)])

def evaluate(model, use_adx=False):
    results = defaultdict(list)
    nf = 36 if use_adx else 35
    for sym, c, ts, n in jobs:
        mask = (ts >= TEST_START) & (ts < TEST_END)
        if mask.sum() < 100: continue
        s, e = np.where(mask)[0][0], np.where(mask)[0][-1]+1
        feat = extract_feat({'ts': ts[s:e].tolist(), 'o': np.array(c['o'],float)[s:e].tolist(),
            'h': np.array(c['h'],float)[s:e].tolist(), 'l': np.array(c['l'],float)[s:e].tolist(),
            'c': np.array(c['c'],float)[s:e].tolist(), 'v': np.array(c['v'],float)[s:e].tolist()}, use_adx=use_adx)
        if feat is None: continue
        feat = feat[:, :nf]
        cl = np.array(c['c'],float)[s:e]; h = np.array(c['h'],float)[s:e]; l = np.array(c['l'],float)[s:e]
        nn = len(cl)
        probs = model.predict(feat)
        for i in range(50, nn):
            lp, sp, hp = probs[i][0], probs[i][1], probs[i][2]
            if hp >= 0.5 and hp >= sp and hp >= lp: continue
            if lp >= sp and lp >= hp and lp >= 0.5: d_ = 'buy'
            elif sp >= lp and sp >= hp and sp >= 0.5: d_ = 'sell'
            else: continue
            atr_v = (max(h[i]-l[i], abs(h[i]-cl[i-1]), abs(l[i]-cl[i-1]))/cl[i]*100) if cl[i]>0 else 1.0
            sl = max(atr_v * 8, 3.0); tp = max(atr_v * 5, 2.0)
            if d_ == 'buy':
                slp = cl[i]*(1-sl/100); tpp = cl[i]*(1+tp/100); je = min(i+MAX_HOLD+1, nn)
                hs = np.argmax(l[i+1:je] <= slp) if je>i+1 else 0
                htp = np.argmax(h[i+1:je] >= tpp) if je>i+1 else 0
            else:
                slp = cl[i]*(1+sl/100); tpp = cl[i]*(1-tp/100); je = min(i+MAX_HOLD+1, nn)
                hs = np.argmax(h[i+1:je] >= slp) if je>i+1 else 0
                htp = np.argmax(l[i+1:je] <= tpp) if je>i+1 else 0
            if hs==0 and htp==0: ep=cl[min(i+MAX_HOLD,nn-1)]
            elif hs>0 and (htp==0 or hs<htp): ep=slp
            else: ep=tpp
            pnl = (ep/cl[i]-1)*100-0.1-0.05 if d_=='buy' else (1-ep/cl[i])*100-0.1-0.05
            results[sym].append((d_,pnl))
    return results

def stats(results):
    pf14 = {}
    for sym, trs in results.items():
        pn = [p for _,p in trs]; w_ = [p for p in pn if p>0]; lo = [p for p in pn if p<0]
        if len(pn) < 10 or not lo or sum(lo) == 0: continue
        pf_val = abs(sum(w_)/sum(lo))
        if pf_val < 1.4: continue
        pf14[sym] = pf_val
    total_pnl = sum(p for trs in results.values() for _,p in trs)
    total_trades = sum(len(trs) for trs in results.values())
    win_trades = sum(1 for trs in results.values() for _,p in trs if p > 0)
    buy_t = sum(1 for trs in results.values() for d_,p in trs if d_=='buy')
    sell_t = sum(1 for trs in results.values() for d_,p in trs if d_=='sell')
    wr = win_trades / max(total_trades, 1) * 100
    return {'coins': len(pf14), 'pnl': total_pnl, 'trades': total_trades, 
            'win_rate': wr, 'buy': buy_t, 'sell': sell_t}

print("\n评估中...")
r35 = evaluate(m35, use_adx=False)
r36 = evaluate(m36, use_adx=True)

s35 = stats(r35); s36 = stats(r36)

print(f"\n{'='*60}")
print("ADX特征实验结果")
print(f"{'='*60}")
print(f"{'方案':<25} {'入选币':>6} {'交易数':>7} {'总PnL':>10} {'胜率':>6} {'多:空':>8}")
print(f"{'-'*60}")

def show(name, s):
    ratio = f"{s['buy']/max(s['sell'],1):.2f}"
    print(f"{name:<25} {s['coins']:>5} {s['trades']:>6} {s['pnl']:>9.1f} {s['win_rate']:>5.1f}% {ratio:>8}")

show("1.LGB 35维(无ADX)", s35)
show("2.LGB 36维(+ADX)", s36)

print(f"\n{'='*60}")
if s36['win_rate'] > s35['win_rate']:
    print(f"✅ ADX胜率更高 ({s36['win_rate']:.1f}% > {s35['win_rate']:.1f}%)")
elif s36['win_rate'] < s35['win_rate']:
    print(f"❌ ADX胜率更低 ({s36['win_rate']:.1f}% < {s35['win_rate']:.1f}%)")
else:
    print(f"⚖️ ADX胜率相同 ({s36['win_rate']:.1f}%)")

# SHAP看ADX重要性
print(f"\n[ADX重要性]")
import shap
explainer = shap.TreeExplainer(m36)
sv = explainer.shap_values(X36[:3000])
shap_adx = np.abs(sv[0][:, 35]).mean() + np.abs(sv[1][:, 35]).mean() + np.abs(sv[2][:, 35]).mean()
print(f"  ADX SHAP重要性: {shap_adx:.4f}")
mean_shap = np.mean([np.abs(s).mean(0) for s in sv], axis=0)
rank = np.argsort(mean_shap)[::-1]
print(f"  Top5特征维度: {rank[:5]}")
print(f"  ADX(35)排名: {np.where(rank==35)[0][0]+1 if 35 in rank else 'N/A'}/{len(rank)}")
print(f"{'='*60}")