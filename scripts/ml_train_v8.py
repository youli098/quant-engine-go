#!/usr/bin/env python3
"""ml_train_v8.py — 使用feat_v20的20维特征训练模型"""
import os, sys, json, glob, time, numpy as np
from collections import defaultdict
import lightgbm as lgb
from feat_v20 import extract_feat_v20

HERE = os.path.dirname(os.path.abspath(__file__))
V6_DIR = os.path.join(HERE, 'ml_v6_results')
CACHE = os.path.join(HERE, '.cache_parts')
OUT_DIR = os.path.join(HERE, 'ml_v8_results')
FUTURE_BARS = 12; FEE_PCT = 0.08; MIN_EDGE = 0.25; SAMPLE_STRIDE = 3
MAX_HOLD = 12; SLIPPAGE = 0.05
LT = 0.5; ST = 0.5; HT = 0.9

def make_labels(bars):
    n = len(bars['ts'])
    if n < FUTURE_BARS + 50: return None
    c = np.array(bars['c'], float)
    labels = np.full(n, -1, dtype=np.int32)
    for i in range(50, n - FUTURE_BARS, SAMPLE_STRIDE):
        fl = (c[i+FUTURE_BARS]/c[i]-1)*100 - FEE_PCT
        fs = (1-c[i+FUTURE_BARS]/c[i])*100 - FEE_PCT
        if fl > MIN_EDGE and fl > fs: labels[i] = 0
        elif fs > MIN_EDGE and fs > fl: labels[i] = 1
        else: labels[i] = 2
    return labels

def compute_sample_weights(y, ts_arr):
    n = len(y)
    w = np.ones(n)
    if ts_arr is not None and len(ts_arr) == n and ts_arr[-1] > ts_arr[0]:
        ts_norm = (ts_arr - ts_arr[0]) / (ts_arr[-1] - ts_arr[0])
        w *= (1.0 + ts_norm)
    return w

t0 = time.time()
if not os.path.isdir(CACHE):
    raise SystemExit("CACHE_PARTS 不存在")

# 加载数据
candles = {}
for fp in glob.glob(os.path.join(CACHE, '*.json')):
    try:
        d = json.load(open(fp, encoding='utf-8'))
        if d.get('ts') and 'v' in d and np.array(d['v']).sum() > 0:
            candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
    except:
        continue

# 找BTC数据
btc_data = candles.get('BTC-USDT-SWAP', None)

G_END = max(c['ts'][-1] for c in candles.values() if len(c['ts']) > 100)
TEST_END = G_END
TEST_START = TEST_END - 20*86400000
TRAIN_END = TEST_START
TRAIN_START = TRAIN_END - 40*86400000

print(f"[加载] {len(candles)}币 | BTC={'YES' if btc_data else 'NO'}")
print(f"训练窗={TRAIN_START}~{TRAIN_END} 测试窗={TEST_START}~{TEST_END}")

jobs = []
for sym in sorted(candles.keys()):
    c = candles[sym]; ts = np.array(c['ts']); n = len(ts)
    if n < 200 or 'v' not in c: continue
    if np.array(c['v'], float).sum() <= 0: continue
    jobs.append((sym, c, ts, n))

# 训练
X_train_list, y_train_list, ts_train_list = [], [], []
for sym, c, ts, n in jobs:
    mask = (ts >= TRAIN_START) & (ts < TRAIN_END)
    if mask.sum() < 100: continue
    pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
    pb['symbol'] = c.get('symbol', sym)
    
    # BTC对齐：截取对应时间段的BTC数据
    btc_pb = None
    if btc_data is not None:
        btc_ts = np.array(btc_data['ts'])
        btc_mask = (btc_ts >= TRAIN_START) & (btc_ts < TRAIN_END)
        if btc_mask.sum() > 100:
            btc_pb = {k: np.array(v)[btc_mask].tolist() for k, v in btc_data.items() if k != 'symbol'}
    
    feat = extract_feat_v20(pb, btc_bars=btc_pb)
    if feat is None or feat.shape[0] == 0: continue
    labels = make_labels(pb)
    if labels is None: continue
    valid = labels >= 0
    X_train_list.append(feat[valid][:, :20])
    y_train_list.append(labels[valid])
    ts_train_list.append(np.array(pb['ts'])[valid])

X_train = np.vstack(X_train_list)
y_train = np.concatenate(y_train_list)
ts_train = np.concatenate(ts_train_list)
sample_w = compute_sample_weights(y_train, ts_train)

print(f"训练样本: {len(X_train)} | 类别={dict(zip(*np.unique(y_train,return_counts=True)))} | {time.time()-t0:.1f}s")

# Platt校准
from sklearn.model_selection import train_test_split
from sklearn.linear_model import LogisticRegression
X_tr, X_cal, y_tr, y_cal, w_tr, _ = train_test_split(X_train, y_train, sample_w, test_size=0.1, stratify=y_train, random_state=42)

lgb_params = {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
              'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1}
os.makedirs(OUT_DIR, exist_ok=True)

model = lgb.train(lgb_params, lgb.Dataset(X_tr, label=y_tr, weight=w_tr), num_boost_round=300,
                  callbacks=[lgb.log_evaluation(50)])
model.save_model(os.path.join(OUT_DIR, 'model_v8_20dim.txt'))

# Platt
cal_probs = model.predict(X_cal)
platt_A, platt_B = [], []
for cls in range(3):
    y_binary = (y_cal == cls).astype(int)
    p = cal_probs[:, cls]
    logit_raw = np.log(p/(1-p+1e-10)+1e-10)
    lr = LogisticRegression(C=1e6, solver='lbfgs')
    lr.fit(logit_raw.reshape(-1,1), y_binary)
    platt_A.append(float(lr.coef_[0][0]))
    platt_B.append(float(lr.intercept_[0]))
np.savez(os.path.join(OUT_DIR, 'val_probs_calib.npz'), probs=cal_probs, labels=y_cal)
print(f"Platt: A={platt_A}, B={platt_B}")
print(f"模型已保存 model_v8_20dim.txt | {time.time()-t0:.1f}s")

# 测试期筛选
train_coin_pf = defaultdict(list)
for sym, c, ts, n in jobs:
    mask = (ts >= TEST_START) & (ts < TEST_END)
    if mask.sum() < 100: continue
    s, e = np.where(mask)[0][0], np.where(mask)[0][-1]+1
    pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
    
    btc_pb = None
    if btc_data is not None:
        btc_ts = np.array(btc_data['ts'])
        btc_mask = (btc_ts >= TEST_START) & (btc_ts < TEST_END)
        if btc_mask.sum() > 100:
            btc_pb = {k: np.array(v)[btc_mask].tolist() for k, v in btc_data.items() if k != 'symbol'}
    
    feat = extract_feat_v20(pb, btc_bars=btc_pb)
    if feat is None or feat.shape[0] == 0: continue
    feat = feat[:, :20]
    
    cl = np.array(c['c'],float)[s:e]; h = np.array(c['h'],float)[s:e]; l = np.array(c['l'],float)[s:e]
    nn = len(cl)
    
    # Platt校准
    probs = model.predict(feat)
    for cls in range(3):
        p = probs[:, cls]
        mask_p = (p > 0) & (p < 1)
        logit = np.log(p/(1-p+1e-10)+1e-10)
        cal = 1.0/(1.0+np.exp(-(platt_A[cls]*logit+platt_B[cls])))
        probs[:, cls] = np.where(mask_p, cal, p)
    s_sum = probs.sum(axis=1, keepdims=True)
    s_sum[s_sum==0] = 1
    probs = probs / s_sum
    
    for i in range(50, nn):
        lp, sp, hp = probs[i][0], probs[i][1], probs[i][2]
        if hp >= HT and hp >= sp and hp >= lp: continue
        if lp >= sp and lp >= hp and lp >= LT: d_ = 'buy'
        elif sp >= lp and sp >= hp and sp >= ST: d_ = 'sell'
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
        pnl = (ep/cl[i]-1)*100-FEE_PCT-SLIPPAGE if d_=='buy' else (1-ep/cl[i])*100-FEE_PCT-SLIPPAGE
        train_coin_pf[sym].append((d_,pnl))

# 筛选
pf14_set = set()
total_buy_t = 0; total_sell_t = 0
for sym, trs in train_coin_pf.items():
    pn = [p for _, p in trs]
    w_ = [p for p in pn if p>0]; lo = [p for p in pn if p<0]
    if len(pn) < 10 or not lo or sum(lo) == 0: continue
    pf_val = abs(sum(w_)/sum(lo))
    if pf_val < 1.4: continue
    pf14_set.add(sym)
    total_buy_t += sum(1 for d_,p in trs if d_=="buy")
    total_sell_t += sum(1 for d_,p in trs if d_=="sell")

print(f"测试期PF>=1.4 = {len(pf14_set)}币 (buy={total_buy_t}, sell={total_sell_t}, ratio={total_buy_t/max(total_sell_t,1):.2f}) | {time.time()-t0:.1f}s")

# 保存
pf14_data = {}
for sym in pf14_set:
    trs = train_coin_pf[sym]
    pn = [p for _, p in trs]; w_ = [p for p in pn if p>0]; lo = [p for p in pn if p<0]
    pf_val = abs(sum(w_)/sum(lo)) if lo and sum(lo)!=0 else 9.9
    wr = len(w_)/len(pn)*100
    bl = [p for d_,p in trs if d_=='buy']; sh = [p for d_,p in trs if d_=='sell']
    def pf_(xs):
        ww=[x for x in xs if x>0]; ll=[x for x in xs if x<0]
        return abs(sum(ww)/sum(ll)) if ll and sum(ll)!=0 else 9.9
    pf14_data[sym] = {'pf':round(pf_val,3),'wr':round(wr,1),'t':len(trs),
                      'buy_pf':round(pf_(bl),3),'buy_t':len(bl),
                      'sell_pf':round(pf_(sh),3),'sell_t':len(sh)}
json.dump({'pf14':pf14_data}, open(os.path.join(OUT_DIR,'symbols_v8_20dim.json'),'w',encoding='utf-8'), ensure_ascii=False, indent=2)
print(f"[完成] symbols_v8_20dim.json ({len(pf14_data)}币) | 耗时 {time.time()-t0:.1f}s")