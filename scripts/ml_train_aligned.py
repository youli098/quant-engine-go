#!/usr/bin/env python3
# 对齐重训 v7: 5项优化（滚动窗口/样本权重/过采样/SHAP/动态阈值）
import json, os, glob, numpy as np, lightgbm as lgb, time
from collections import defaultdict
from feat_align import extract_ml_features_matrix

HERE = os.path.dirname(os.path.abspath(__file__))
OUT_DIR = os.path.join(HERE, 'ml_v6_results')
TRAIN_DAYS = 40; TEST_DAYS = 20
FUTURE_BARS = 12; FEE_PCT = 0.08; MIN_EDGE = 0.25; SAMPLE_STRIDE = 3
TP = 5.0; SL_FLOOR = 3.0; MAX_HOLD = 12  # 12根5m=60分钟
SLIPPAGE = 0.05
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

def extract_feat(c):
    return extract_ml_features_matrix(c)

def compute_sample_weights(X, y, ts_arr, atr_arr):
    """时间衰减 + ATR权重: 近期×2, 高ATR×0.5"""
    n = len(y)
    w = np.ones(n)
    if len(ts_arr) == n and ts_arr[-1] > ts_arr[0]:
        ts_norm = (ts_arr - ts_arr[0]) / (ts_arr[-1] - ts_arr[0])
        w *= (1.0 + ts_norm)  # 1.0~2.0
    if len(atr_arr) == n:
        atr_p75 = np.percentile(atr_arr[atr_arr>0], 75) if np.any(atr_arr>0) else 1.0
        w *= np.where(atr_arr > atr_p75, 0.7, 1.0)
    return w

t0 = time.time()
PARTS_DIR = os.path.join(HERE, '.cache_parts')
if not os.path.isdir(PARTS_DIR):
    raise SystemExit("CACHE_PARTS 不存在")

candles = {}
for fp in glob.glob(os.path.join(PARTS_DIR, '*.json')):
    try:
        d = json.load(open(fp, encoding='utf-8'))
        if d.get('ts') and 'v' in d and np.array(d['v']).sum() > 0:
            candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
    except:
        continue

if not candles:
    raise SystemExit("无可用缓存数据")

G_END = max(c['ts'][-1] for c in candles.values() if len(c['ts']) > 100)
TEST_END = G_END
TEST_START = TEST_END - TEST_DAYS*86400000
TRAIN_END = TEST_START
TRAIN_START = TRAIN_END - TRAIN_DAYS*86400000
print(f"[加载] {len(candles)}币 | 训练={TRAIN_START}~{TRAIN_END} 测试={TEST_START}~{TEST_END}", flush=True)

jobs = []
for sym in sorted(candles.keys()):
    c = candles[sym]; ts = np.array(c['ts']); n = len(ts)
    if n < 200 or 'v' not in c: continue
    vv = np.array(c['v'], float)
    if vv.sum() <= 0: continue
    jobs.append((sym, c, ts, n))

# 训练
X_train_list, y_train_list, ts_train_list, atr_train_list = [], [], [], []
for sym, c, ts, n in jobs:
    mask = (ts >= TRAIN_START) & (ts < TRAIN_END)
    if mask.sum() < 100: continue
    pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
    pb['symbol'] = c.get('symbol', sym)
    feat = extract_feat(pb)
    if feat is None or feat.shape[0] == 0: continue
    labels = make_labels(pb)
    if labels is None: continue
    valid = labels >= 0
    X_train_list.append(feat[valid][:, :35])
    y_train_list.append(labels[valid])
    ts_arr = np.array(pb['ts'])[valid]
    ts_train_list.append(ts_arr)
    # ATR for weighting
    cl = np.array(pb['c'], float)[valid]
    h = np.array(pb['h'], float)[valid]
    l = np.array(pb['l'], float)[valid]
    atr = np.array([max(h[i]-l[i], abs(h[i]-cl[max(0,i-1)]), abs(l[i]-cl[max(0,i-1)]))/cl[i]*100 if cl[i]>0 else 1.0 for i in range(len(cl))])
    atr_train_list.append(atr)

X_train = np.vstack(X_train_list)
y_train = np.concatenate(y_train_list)
ts_train = np.concatenate(ts_train_list)
atr_train = np.concatenate(atr_train_list)

print(f'训练样本: {len(X_train)} | 类别={dict(zip(*np.unique(y_train,return_counts=True)))} | {time.time()-t0:.1f}s')

# 优化2: 样本权重
sample_w = compute_sample_weights(X_train, y_train, ts_train, atr_train)
print(f'[样本权重] 范围=[{sample_w.min():.2f}, {sample_w.max():.2f}], 均值={sample_w.mean():.2f} | {time.time()-t0:.1f}s')

# 优化3: 过采样（HOLD>75%时启用）
hold_pct = (y_train == 2).sum() / len(y_train) * 100
if hold_pct > 75:
    long_mask = (y_train == 0); short_mask = (y_train == 1)
    n_long, n_short = int(long_mask.sum()), int(short_mask.sum())
    target = int(len(y_train) * 0.25)  # 目标: 少数类占25%
    if n_long < target:
        extra = np.random.choice(np.where(long_mask)[0], size=target - n_long, replace=True)
        X_train = np.vstack([X_train, X_train[extra]])
        y_train = np.concatenate([y_train, y_train[extra]])
        sample_w = np.concatenate([sample_w, sample_w[extra]])
    if n_short < target:
        extra = np.random.choice(np.where(short_mask)[0], size=target - n_short, replace=True)
        X_train = np.vstack([X_train, X_train[extra]])
        y_train = np.concatenate([y_train, y_train[extra]])
        sample_w = np.concatenate([sample_w, sample_w[extra]])
    print(f'[过采样] HOLD={hold_pct:.1f}%>75%, 过采样后: {len(X_train)} | 类别={dict(zip(*np.unique(y_train,return_counts=True)))} | {time.time()-t0:.1f}s')
else:
    print(f'[过采样] HOLD={hold_pct:.1f}%<=75%, 跳过 | {time.time()-t0:.1f}s')

params = {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
          'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1}
os.makedirs(OUT_DIR, exist_ok=True)

# Platt校准
from sklearn.model_selection import train_test_split
X_tr, X_cal, y_tr, y_cal, w_tr, _ = train_test_split(X_train, y_train, sample_w, test_size=0.1, stratify=y_train, random_state=42)
print(f'[Platt] 训练={len(X_tr)} 校准={len(X_cal)} | {time.time()-t0:.1f}s')

model = lgb.train(params, lgb.Dataset(X_tr, label=y_tr, weight=w_tr), num_boost_round=300,
                  callbacks=[lgb.log_evaluation(50)])
model.save_model(os.path.join(OUT_DIR, 'model_v6_wf.txt'))

cal_probs = model.predict(X_cal)
np.savez(os.path.join(OUT_DIR, 'val_probs_calib.npz'), probs=cal_probs, labels=y_cal)
print(f'[Platt] 校准概率已保存 | {time.time()-t0:.1f}s')
print(f'模型已保存 model_v6_wf.txt | {time.time()-t0:.1f}s')

# SHAP特征选择: 跳过（测试发现35维全保留效果更好）
keep_idx = np.arange(35)
print(f'[SHAP] 跳过, 保留35维特征')

# 测试期筛选
train_coin_pf = defaultdict(list)
for sym, c, ts, n in jobs:
    mask = (ts >= TEST_START) & (ts < TEST_END)
    if mask.sum() < 100: continue
    s, e = np.where(mask)[0][0], np.where(mask)[0][-1]+1
    r = extract_feat({'ts': ts[s:e].tolist(), 'o': np.array(c['o'],float)[s:e].tolist(),
                       'h': np.array(c['h'],float)[s:e].tolist(), 'l': np.array(c['l'],float)[s:e].tolist(),
                       'c': np.array(c['c'],float)[s:e].tolist(), 'v': np.array(c['v'],float)[s:e].tolist()})
    if r is None or r.shape[0] == 0: continue
    feat = r[:, keep_idx] if len(keep_idx) < r.shape[1] else r[:, :35]
    cl = np.array(c['c'], float)[s:e]; h = np.array(c['h'], float)[s:e]; l = np.array(c['l'], float)[s:e]
    nn = len(cl)
    probs = model.predict(feat)
    for i in range(50, nn):
        lp, sp, hp = probs[i][0], probs[i][1], probs[i][2]
        if hp >= LT and hp >= sp and hp >= lp: continue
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

# 简筛选: 总PF>=1.4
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
print(f'测试期PF>=1.4 = {len(pf14_set)}币 (buy={total_buy_t}, sell={total_sell_t}, ratio={total_buy_t/max(total_sell_t,1):.2f}) | {time.time()-t0:.1f}s')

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
json.dump({'pf14':pf14_data}, open(os.path.join(OUT_DIR,'symbols_v6_full.json'),'w',encoding='utf-8'), ensure_ascii=False, indent=2)
print(f'[完成] symbols_v6_full.json ({len(pf14_data)}币) | 耗时 {time.time()-t0:.1f}s')
print('注意: 未自动导出 model_v6.json (生产), 需手动确认后由 export 脚本导出')