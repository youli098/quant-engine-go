#!/usr/bin/env python3
# 对齐重训: 用 feat_align (Go ExtractMLFeatures[:35]) 重训3分类模型
# Walk-Forward: 训练40天 / 测试20天
import json, os, glob, numpy as np, lightgbm as lgb, time
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor, as_completed
from feat_align import extract_ml_features_aligned, extract_ml_features_matrix

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
OUT_DIR = os.path.join(HERE, 'ml_v6_results')
TRAIN_DAYS = 40; TEST_DAYS = 20
FUTURE_BARS = 12; FEE_PCT = 0.08; MIN_EDGE = 0.25; SAMPLE_STRIDE = 3
SL_S = 8.0; SL_L = 12.0; TP = 5.0; SL_FLOOR = 3.0; MAX_HOLD = 24  # 24根5m=2小时, 对齐实盘config mr_max_hold_min=120
SLIPPAGE = 0.05
LT = 0.5; ST = 0.5; HT = 0.9
TRIGGER_LONG = 2.0; TRIGGER_SHORT = 3.0; DRAWDOWN = 0.5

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

def run_period(candles, sym, s, e):
    c = candles[sym]
    ts = np.array(c['ts'])[s:e]; cl = np.array(c['c'], float)[s:e]
    h = np.array(c['h'], float)[s:e]; l = np.array(c['l'], float)[s:e]
    v = np.array(c.get('v', [0.0]*len(ts)), float)[s:e]
    n = len(cl)
    if n < 100: return []
    feat = extract_ml_features_matrix({'ts': ts.tolist(), 'o': np.array(c['o'], float)[s:e].tolist(),
                                       'h': h.tolist(), 'l': l.tolist(), 'c': cl.tolist(), 'v': v.tolist()})
    if feat is None or feat.shape[0] == 0: return []
    return feat, cl, h, l, ts, n

t0 = time.time()
PARTS_DIR = os.path.join(HERE, '.cache_parts')
if not os.path.isdir(PARTS_DIR):
    raise SystemExit("CACHE_PARTS 不存在")
candles = {}
for fp in glob.glob(os.path.join(PARTS_DIR, '*.json')):
    try:
        d = json.load(open(fp, encoding='utf-8'))
        if d.get('ts'):
            candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
    except:
        continue
if not candles:
    raise SystemExit("无可用缓存数据")
G_START = min(c['ts'][0] for c in candles.values() if len(c['ts']) > 100 and 'v' in c)
TRAIN_END = G_START + TRAIN_DAYS*86400000
TEST_START = TRAIN_END; TEST_END = TEST_START + TEST_DAYS*86400000
print(f"[加载] {len(candles)}币 | G_START={G_START}", flush=True)

jobs = []
for sym in sorted(candles.keys()):
    c = candles[sym]; ts = np.array(c['ts']); n = len(ts)
    if n < 200 or 'v' not in c: continue
    vv = np.array(c['v'], float)
    if vv.sum() <= 0: continue  # B2: 只训真vol币, vol全0的跳过
    jobs.append((sym, c, ts, n))

# 训练
X_train, y_train = [], []
for sym, c, ts, n in jobs:
    mask = ts < TRAIN_END
    if mask.sum() < 100: continue
    pb = {k: np.array(v)[mask].tolist() for k, v in c.items() if k != 'symbol'}
    pb['symbol'] = c.get('symbol', sym)
    feat = extract_ml_features_matrix(pb)
    if feat is None or feat.shape[0] == 0: continue
    labels = make_labels(pb)
    if labels is None: continue
    valid = labels >= 0
    X_train.append(feat[valid][:, :35]); y_train.append(labels[valid])

X_train = np.vstack(X_train); y_train = np.concatenate(y_train)
print(f'训练样本: {len(X_train)} | {time.time()-t0:.1f}s')

params = {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
          'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1}
model = lgb.train(params, lgb.Dataset(X_train, label=y_train), num_boost_round=300,
                  callbacks=[lgb.log_evaluation(50)])
os.makedirs(OUT_DIR, exist_ok=True)
model.save_model(os.path.join(OUT_DIR, 'model_v6_wf.txt'))
print(f'模型已保存 model_v6_wf.txt | {time.time()-t0:.1f}s')

# 训练期筛选
train_coin_pf = defaultdict(list)
for sym, c, ts, n in jobs:
    mask = ts < TRAIN_END
    if mask.sum() < 100: continue
    s, e = np.where(mask)[0][0], np.where(mask)[0][-1]+1
    r = run_period(candles, sym, s, e)
    if not r: continue
    feat, cl, h, l, ts_seg, nn = r
    probs = model.predict(feat[:, :35])  # 整段逐根预测
    for i in range(50, nn):
        lp, sp, hp = probs[i][0], probs[i][1], probs[i][2]
        if hp >= LT and hp >= sp and hp >= lp: continue
        if lp >= sp and lp >= hp and lp >= LT: d_ = 'buy'
        elif sp >= lp and sp >= hp and sp >= ST: d_ = 'sell'
        else: continue
        atr_v = (max(h[i]-l[i], abs(h[i]-cl[i-1]), abs(l[i]-cl[i-1]))/cl[i]*100) if i < nn and cl[i]>0 else 1.0
        if d_ == 'buy':
            sl = max(atr_v*SL_L, SL_FLOOR); tp = max(atr_v*TP, 2.0)
            slp = cl[i]*(1-sl/100); tpp = cl[i]*(1+tp/100); je = min(i+MAX_HOLD+1, nn)
            hs = np.argmax(l[i+1:je] <= slp) if je > i+1 else 0
            htp = np.argmax(h[i+1:je] >= tpp) if je > i+1 else 0
        else:
            sl = max(atr_v*SL_S, SL_FLOOR); tp = max(atr_v*TP, 2.0)
            slp = cl[i]*(1+sl/100); tpp = cl[i]*(1-tp/100); je = min(i+MAX_HOLD+1, nn)
            hs = np.argmax(h[i+1:je] >= slp) if je > i+1 else 0
            htp = np.argmax(l[i+1:je] <= tpp) if je > i+1 else 0
        if hs == 0 and htp == 0: ep = cl[min(i+MAX_HOLD, nn-1)]
        elif hs > 0 and (htp == 0 or hs < htp): ep = slp
        else: ep = tpp
        pnl = (ep/cl[i]-1)*100-FEE_PCT-SLIPPAGE if d_=='buy' else (1-ep/cl[i])*100-FEE_PCT-SLIPPAGE
        train_coin_pf[sym].append((d_, pnl))

pf14_set = set()
for sym, trs in train_coin_pf.items():
    pn = [p for _, p in trs]; w = [p for p in pn if p>0]; lo = [p for p in pn if p<0]
    if lo and sum(lo)!=0 and abs(sum(w)/sum(lo)) >= 1.4: pf14_set.add(sym)
print(f'训练期 PF>=1.4 = {len(pf14_set)}币 | {time.time()-t0:.1f}s')

# 保存 symbols_v6_full.json (供阈值扫描)
pf14_data = {}
for sym in pf14_set:
    trs = train_coin_pf[sym]
    pn = [p for _, p in trs]; w = [p for p in pn if p>0]; lo = [p for p in pn if p<0]
    pf_val = abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
    wr = len(w)/len(pn)*100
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
