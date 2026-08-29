#!/usr/bin/env python3
"""内联版本：不依赖feat_align模块"""
import os, sys, json, glob, time, numpy as np
from collections import defaultdict

# ====== feat_align 内联 ======
def extract_ml_features_matrix(c):
    if not c or 'ts' not in c or len(c['ts']) < 100: return None
    n = len(c['ts'])
    o = np.array(c.get('o', [0]*n), float); h = np.array(c.get('h', [0]*n), float)
    l = np.array(c.get('l', [0]*n), float); cl = np.array(c.get('c', [0]*n), float)
    v = np.array(c.get('v', [0]*n), float)
    if n < 100: return None
    f = np.zeros((n, 38))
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
        avg_gain = (rsi[max(0,i-1)] * 14 + gains) / 15 if i > 15 else gains
        avg_loss = (rsi[max(0,i-1)] * 14 + losses) / 15 if i > 15 else losses
        rsi[i] = 100 - 100/(1+avg_gain/max(avg_loss,1e-10)) if avg_loss > 0 else 100
    f[:, 5] = rsi
    atr_pct = np.zeros(n)
    for i in range(1, n):
        tr = max(h[i]-l[i], abs(h[i]-cl[i-1]), abs(l[i]-cl[i-1]))
        atr_pct[i] = tr/cl[i]*100 if cl[i]>0 else 1.0
    f[:, 6] = atr_pct
    macd = e20 - e50; signal = np.convolve(macd, np.ones(9)/9, mode='same')
    f[:, 7] = macd - signal
    f[:, 8] = (cl / np.maximum(cl[0], 1e-10) - 1) * 100
    f[:, 9] = np.where(cl > np.roll(cl, 1), cl - np.roll(cl, 1), 0)
    f[:, 10] = (cl - np.roll(cl, 5)) / np.maximum(np.roll(cl, 5), 1e-10) * 100
    f[:, 11] = (cl - np.roll(cl, 10)) / np.maximum(np.roll(cl, 10), 1e-10) * 100
    f[:, 12:18] = 0  # hist returns简化
    f[:, 18] = (cl / e20 - 1) * 100
    f[:, 19] = np.where(h>l, (cl-o)/(h-l)*100, 0)
    f[:, 20:23] = 0  # momentum简化
    f[:, 23] = np.where(cl > e20, 1.0, 0)
    f[:, 24:26] = 0  # vol简化
    hour = np.array([int(t/3600000)%24 for t in c['ts']])
    f[:, 26] = np.sin(2*np.pi*hour/24); f[:, 27] = np.cos(2*np.pi*hour/24)
    f[:, 28:31] = 0; f[:, 29] = np.zeros(n); f[:, 30] = np.zeros(n)
    if n >= 288:
        atrMean = np.convolve(atr_pct, np.ones(288)/288, mode='same')
        f[:, 31] = np.where(atrMean>0.01, atr_pct/atrMean, 1.0)
    else:
        f[:, 31] = 1.0
    upper_w = np.where(h>np.maximum(cl,o), h-np.maximum(cl,o), 0)
    lower_w = np.where(np.minimum(cl,o)>l, np.minimum(cl,o)-l, 0)
    f[:, 32] = np.where(h>l, upper_w/(h-l)*100, 0)
    f[:, 33] = np.where(h>l, lower_w/(h-l)*100, 0)
    f[:, 34] = (v / np.maximum(np.convolve(v, np.ones(40)/40, 'same'), 1e-10) - 1) * 100
    return f

# ====== 实验主逻辑 ======
import lightgbm as lgb
import xgboost as xgb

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

jobs = []; X_train_list, y_train_list = [], []
for sym in sorted(candles.keys()):
    c = candles[sym]; ts = np.array(c['ts']); n = len(ts)
    if n < 200 or 'v' not in c: continue
    vv = np.array(c['v'], float)
    if vv.sum() <= 0: continue
    jobs.append((sym, c, ts, n))
    mask = (ts >= TRAIN_START) & (ts < TRAIN_END)
    if mask.sum() < 100: continue
    pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
    pb['symbol'] = c.get('symbol', sym)
    feat = extract_ml_features_matrix(pb)
    if feat is None: continue
    labels = make_labels(pb)
    if labels is None: continue
    valid = labels >= 0
    X_train_list.append(feat[valid][:, :35])
    y_train_list.append(labels[valid])

X_train = np.vstack(X_train_list); y_train = np.concatenate(y_train_list)
print(f"样本: {len(X_train)} | 类别={dict(zip(*np.unique(y_train,return_counts=True)))}")

lgb_model = lgb.train({'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
              'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1},
              lgb.Dataset(X_train, label=y_train), num_boost_round=300, callbacks=[lgb.log_evaluation(0)])
print("LGB trained")

xgb_model = xgb.train({'objective':'multi:softprob','num_class':3,'learning_rate':0.05,'max_depth':6,
              'min_child_weight':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbosity':0,'nthread':-1},
              xgb.DMatrix(X_train, label=y_train), num_boost_round=300, verbose_eval=0)
print("XGB trained")

def evaluate(model_lgb=None, model_xgb=None, voting=False):
    results = defaultdict(list)
    for sym, c, ts, n in jobs:
        mask = (ts >= TEST_START) & (ts < TEST_END)
        if mask.sum() < 100: continue
        s, e = np.where(mask)[0][0], np.where(mask)[0][-1]+1
        feat = extract_ml_features_matrix({'ts': ts[s:e].tolist(), 
            'o': np.array(c['o'],float)[s:e].tolist(),
            'h': np.array(c['h'],float)[s:e].tolist(), 'l': np.array(c['l'],float)[s:e].tolist(),
            'c': np.array(c['c'],float)[s:e].tolist(), 'v': np.array(c['v'],float)[s:e].tolist()})
        if feat is None: continue
        feat = feat[:, :35]
        cl = np.array(c['c'],float)[s:e]; h = np.array(c['h'],float)[s:e]; l = np.array(c['l'],float)[s:e]
        nn = len(cl)
        if voting:
            p = (model_lgb.predict(feat) + model_xgb.predict(xgb.DMatrix(feat))) / 2
        elif model_xgb:
            p = model_xgb.predict(xgb.DMatrix(feat))
        else:
            p = model_lgb.predict(feat)
        for i in range(50, nn):
            lp, sp, hp = p[i][0], p[i][1], p[i][2]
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
r_lgb = evaluate(model_lgb=lgb_model)
r_xgb = evaluate(model_xgb=xgb_model)
r_vote = evaluate(model_lgb=lgb_model, model_xgb=xgb_model, voting=True)

s_lgb = stats(r_lgb); s_xgb = stats(r_xgb); s_vote = stats(r_vote)

print(f"\n{'='*60}")
print("实验结果对比")
print(f"{'='*60}")
print(f"{'方案':<25} {'入选币':>6} {'交易数':>7} {'总PnL':>10} {'胜率':>6} {'多:空':>8}")
print(f"{'-'*60}")

def show(name, s):
    ratio = f"{s['buy']/max(s['sell'],1):.2f}"
    print(f"{name:<25} {s['coins']:>5} {s['trades']:>6} {s['pnl']:>9.1f} {s['win_rate']:>5.1f}% {ratio:>8}")

show("1.LGB单模型(baseline)", s_lgb)
show("2.XGB单模型", s_xgb)
show("3.LGB+XGB投票", s_vote)

print(f"\n{'='*60}")
if s_vote['win_rate'] > s_lgb['win_rate']:
    print(f"✅ 投票胜率更高 ({s_vote['win_rate']:.1f}% > {s_lgb['win_rate']:.1f}%), 推荐投票")
else:
    print(f"❌ 投票胜率不高 ({s_vote['win_rate']:.1f}% <= {s_lgb['win_rate']:.1f}%), 用单模型")
print(f"{'='*60}")

with open(os.path.join(V6_DIR, 'experiment_results.json'), 'w') as f:
    json.dump({'lgb': s_lgb, 'xgb': s_xgb, 'vote': s_vote}, f, indent=2)
print("结果已保存 experiment_results.json")