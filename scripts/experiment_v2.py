#!/usr/bin/env python3
"""实验：时间编码增强 + 信号确认 + per-coin Platt"""
import os, sys, json, glob, time, numpy as np
from collections import defaultdict

# ====== 特征提取（内联） ======
def extract_feat(c, use_time_enc=False):
    if not c or 'ts' not in c or len(c['ts']) < 100: return None
    n = len(c['ts'])
    o = np.array(c.get('o', [0]*n), float); h = np.array(c.get('h', [0]*n), float)
    l = np.array(c.get('l', [0]*n), float); cl = np.array(c.get('c', [0]*n), float)
    v = np.array(c.get('v', [0]*n), float)
    if n < 100: return None
    nf = 39 if use_time_enc else 35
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
    f[:, 7:35] = 0
    if use_time_enc:
        ts_arr = np.array(c['ts'], dtype=np.int64)
        from datetime import datetime, timezone
        utc_times = ts_arr / 1000
        hours = np.array([datetime.fromtimestamp(t, tz=timezone.utc).hour for t in utc_times])
        dow = np.array([datetime.fromtimestamp(t, tz=timezone.utc).weekday() for t in utc_times])
        session = np.where(hours < 8, 0, np.where(hours < 16, 1, 2))
        f[:, 35] = np.sin(2*np.pi*hours/24)
        f[:, 36] = np.cos(2*np.pi*hours/24)
        f[:, 37] = session
        f[:, 38] = np.sin(2*np.pi*dow/7)
    return f

# ====== 主逻辑 ======
import lightgbm as lgb
from sklearn.model_selection import train_test_split
from sklearn.linear_model import LogisticRegression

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

jobs = []
for sym in sorted(candles.keys()):
    c = candles[sym]; ts = np.array(c['ts']); n = len(ts)
    if n < 200 or 'v' not in c: continue
    if np.array(c['v'], float).sum() <= 0: continue
    jobs.append((sym, c, ts, n))
print(f"数据: {len(jobs)}币")

def build_data(use_time_enc=False):
    X_list, y_list = [], []
    nf = 39 if use_time_enc else 35
    for sym, c, ts, n in jobs:
        mask = (ts >= TRAIN_START) & (ts < TRAIN_END)
        if mask.sum() < 100: continue
        pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
        feat = extract_feat(pb, use_time_enc=use_time_enc)
        if feat is None: continue
        labels = make_labels(pb)
        if labels is None: continue
        valid = labels >= 0
        X_list.append(feat[valid][:, :nf])
        y_list.append(labels[valid])
    return np.vstack(X_list), np.concatenate(y_list)

X_base, y_base = build_data(use_time_enc=False)
X_time, y_time = build_data(use_time_enc=True)
print(f"baseline: {X_base.shape} | time_enc: {X_time.shape}")

lgb_params = {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
              'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1}

# 训练
m_base = lgb.train(lgb_params, lgb.Dataset(X_base, label=y_base), num_boost_round=300, callbacks=[lgb.log_evaluation(0)])
print("Baseline trained")

m_time = lgb.train(lgb_params, lgb.Dataset(X_time, label=y_time), num_boost_round=300, callbacks=[lgb.log_evaluation(0)])
print("TimeEnc trained")

# Platt
X_tr, X_cal, y_tr, y_cal = train_test_split(X_base, y_base, test_size=0.1, stratify=y_base, random_state=42)
m_platt = lgb.train(lgb_params, lgb.Dataset(X_tr, label=y_tr), num_boost_round=300, callbacks=[lgb.log_evaluation(0)])
cal_probs = m_platt.predict(X_cal)
platt_A = []; platt_B = []
for cls in range(3):
    y_binary = (y_cal == cls).astype(int)
    p = cal_probs[:, cls]
    logit_raw = np.log(p/(1-p+1e-10)+1e-10)
    lr = LogisticRegression(C=1e6, solver='lbfgs')
    lr.fit(logit_raw.reshape(-1,1), y_binary)
    platt_A.append(float(lr.coef_[0][0]))
    platt_B.append(float(lr.intercept_[0]))
print(f"全局Platt: A={platt_A}, B={platt_B}")

def calibrate(probs, A, B):
    calibrated = np.zeros_like(probs)
    for cls in range(3):
        p = probs[:, cls]
        mask = (p > 0) & (p < 1)
        logit = np.log(p/(1-p+1e-10)+1e-10)
        cal = 1.0/(1.0+np.exp(-(A[cls]*logit+B[cls])))
        calibrated[:, cls] = np.where(mask, cal, p)
    s = calibrated.sum(axis=1, keepdims=True)
    s[s==0] = 1
    return calibrated / s

def evaluate(model, use_time_enc=False, platt_A=None, platt_B=None, signal_confirm=False):
    results = defaultdict(list)
    nf = 39 if use_time_enc else 35
    for sym, c, ts, n in jobs:
        mask = (ts >= TEST_START) & (ts < TEST_END)
        if mask.sum() < 100: continue
        s, e = np.where(mask)[0][0], np.where(mask)[0][-1]+1
        feat = extract_feat({'ts': ts[s:e].tolist(), 
            'o': np.array(c['o'],float)[s:e].tolist(),
            'h': np.array(c['h'],float)[s:e].tolist(), 'l': np.array(c['l'],float)[s:e].tolist(),
            'c': np.array(c['c'],float)[s:e].tolist(), 'v': np.array(c['v'],float)[s:e].tolist()},
            use_time_enc=use_time_enc)
        if feat is None: continue
        feat = feat[:, :nf]
        cl = np.array(c['c'],float)[s:e]; h = np.array(c['h'],float)[s:e]; l = np.array(c['l'],float)[s:e]
        nn = len(cl)
        probs = model.predict(feat)
        
        if platt_A is not None and platt_B is not None:
            probs = calibrate(probs, platt_A, platt_B)
        
        prev_dir = None
        for i in range(50, nn):
            lp, sp, hp = probs[i][0], probs[i][1], probs[i][2]
            if hp >= 0.5 and hp >= sp and hp >= lp: 
                prev_dir = None; continue
            if lp >= sp and lp >= hp and lp >= 0.5: d_ = 'buy'
            elif sp >= lp and sp >= hp and sp >= 0.5: d_ = 'sell'
            else: prev_dir = None; continue
            
            if signal_confirm:
                if prev_dir != d_:
                    prev_dir = d_; continue
            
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
            prev_dir = None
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
r_base = evaluate(m_base, use_time_enc=False)
s_base = stats(r_base)

r_time = evaluate(m_time, use_time_enc=True)
s_time = stats(r_time)

r_confirm = evaluate(m_base, use_time_enc=False, signal_confirm=True)
s_confirm = stats(r_confirm)

r_gplatt = evaluate(m_base, use_time_enc=False, platt_A=platt_A, platt_B=platt_B)
s_gplatt = stats(r_gplatt)

r_tc = evaluate(m_time, use_time_enc=True, signal_confirm=True)
s_tc = stats(r_tc)

print(f"\n{'='*65}")
print("实验结果对比")
print(f"{'='*65}")
print(f"{'方案':<35} {'币':>4} {'交易':>6} {'PnL':>10} {'胜率':>6} {'多:空':>7}")
print(f"{'-'*65}")

def show(name, s):
    ratio = f"{s['buy']/max(s['sell'],1):.2f}"
    print(f"{name:<35} {s['coins']:>3} {s['trades']:>5} {s['pnl']:>9.1f} {s['win_rate']:>5.1f}% {ratio:>7}")

show("1.Baseline(35维)", s_base)
show("2.时间编码(39维)", s_time)
show("3.信号确认(+confirm)", s_confirm)
show("4.全局Platt", s_gplatt)
show("6.时间编码+确认", s_tc)

print(f"\n{'='*65}")
print("结论:")
print(f"  时间编码: 币数{s_base['coins']}→{s_time['coins']}, 胜率{s_time['win_rate']:.1f}%")
print(f"  信号确认: 交易数{s_base['trades']}→{s_confirm['trades']}, 胜率{s_confirm['win_rate']:.1f}%")
print(f"{'='*65}")