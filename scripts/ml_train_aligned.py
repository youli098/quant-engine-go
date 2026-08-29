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
FUTURE_BARS = 12; FEE_PCT = 0.08; MIN_EDGE = 0.50; SAMPLE_STRIDE = 3
TP = 5.0; SL_FLOOR = 3.0; MAX_HOLD = 24  # 24根5m=2小时, 对齐实盘config mr_max_hold_min=120
SLIPPAGE = 0.05
LT = 0.5; ST = 0.5; HT = 0.9
TRIGGER_LONG = 2.0; TRIGGER_SHORT = 3.0; DRAWDOWN = 0.5

def dynamic_params_atr(confidence, atr_pct):
    """对齐Go端 multi_strategy.go dynamicParams() L132-167"""
    if confidence > 0.7:
        slMult = 12.0
    elif confidence > 0.55:
        slMult = 10.0
    elif confidence > 0.4:
        slMult = 8.0
    else:
        slMult = 6.0
    sl = atr_pct * slMult
    sl = max(1.5, min(sl, 12.0))
    tp = atr_pct * 5.0
    tp = max(2.0, min(tp, 12.0))
    return sl, tp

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
# 滚动窗口: 训练=最近40天, 测试=最近20天(最新鲜数据), 避免每周重训用固定旧窗口
G_END = max(c['ts'][-1] for c in candles.values() if len(c['ts']) > 100 and 'v' in c)
TEST_END = G_END
TEST_START = TEST_END - TEST_DAYS*86400000
TRAIN_END = TEST_START
TRAIN_START = TRAIN_END - TRAIN_DAYS*86400000
print(f"[加载] {len(candles)}币 | 训练窗={TRAIN_START}~{TRAIN_END} 测试窗={TEST_START}~{TEST_END}", flush=True)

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
    mask = (ts >= TRAIN_START) & (ts < TRAIN_END)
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
print(f'训练样本: {len(X_train)} | 类别分布={dict(zip(*np.unique(y_train,return_counts=True)))} | {time.time()-t0:.1f}s')

# === Step 4a: 方向平衡过采样 (解决做空偏多) ===
long_mask = (y_train == 0); short_mask = (y_train == 1)
n_long, n_short = int(long_mask.sum()), int(short_mask.sum())
if n_long > 0 and n_short > 0 and max(n_long, n_short) / min(n_long, n_short) > 1.5:
    target = max(n_long, n_short)
    if n_long < target:
        extra = np.random.choice(np.where(long_mask)[0], size=target - n_long, replace=True)
        X_train = np.vstack([X_train, X_train[extra]]); y_train = np.concatenate([y_train, y_train[extra]])
    elif n_short < target:
        extra = np.random.choice(np.where(short_mask)[0], size=target - n_short, replace=True)
        X_train = np.vstack([X_train, X_train[extra]]); y_train = np.concatenate([y_train, y_train[extra]])
    print(f'[方向平衡] 过采样后: {len(X_train)} | 类别={dict(zip(*np.unique(y_train,return_counts=True)))} | ratio={n_long/max(n_short,1):.2f}→1.00')

params = {'objective':'multiclass','num_class':3,'learning_rate':0.05,'num_leaves':63,
          'min_child_samples':50,'reg_alpha':0.1,'reg_lambda':0.1,'verbose':-1,'n_jobs':-1}
os.makedirs(OUT_DIR, exist_ok=True)

# === Step 5a: 拆分校准集做Platt Scaling ===
from sklearn.model_selection import train_test_split
X_tr, X_cal, y_tr, y_cal = train_test_split(X_train, y_train, test_size=0.1, stratify=y_train, random_state=42)
print(f'[Platt] 训练={len(X_tr)} 校准={len(X_cal)} | {time.time()-t0:.1f}s')

model = lgb.train(params, lgb.Dataset(X_tr, label=y_tr), num_boost_round=300,
                  callbacks=[lgb.log_evaluation(50)])
model.save_model(os.path.join(OUT_DIR, 'model_v6_wf.txt'))

# 保存校准概率供export脚本做Platt
cal_probs = model.predict(X_cal)
np.savez(os.path.join(OUT_DIR, 'val_probs_calib.npz'), probs=cal_probs, labels=y_cal)
print(f'[Platt] 校准概率已保存 val_probs_calib.npz | {time.time()-t0:.1f}s')
print(f'模型已保存 model_v6_wf.txt | {time.time()-t0:.1f}s')

# 训练期筛选
train_coin_pf = defaultdict(list)
# 测试期筛选(Walk-Forward 真实样本外): 用 TEST 窗口评估, 不用训练窗
for sym, c, ts, n in jobs:
    mask = (ts >= TEST_START) & (ts < TEST_END)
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
        # SL/TP动态对齐Go端dynamicParams(): 按ML置信度分档, 不再区分多空固定slMult
        conf = max(lp, sp)
        sl, tp = dynamic_params_atr(conf, atr_v)
        if d_ == 'buy':
            slp = cl[i]*(1-sl/100); tpp = cl[i]*(1+tp/100); je = min(i+MAX_HOLD+1, nn)
            hs = np.argmax(l[i+1:je] <= slp) if je > i+1 else 0
            htp = np.argmax(h[i+1:je] >= tpp) if je > i+1 else 0
        else:
            slp = cl[i]*(1+sl/100); tpp = cl[i]*(1-tp/100); je = min(i+MAX_HOLD+1, nn)
            hs = np.argmax(h[i+1:je] >= slp) if je > i+1 else 0
            htp = np.argmax(l[i+1:je] <= tpp) if je > i+1 else 0
        if hs == 0 and htp == 0: ep = cl[min(i+MAX_HOLD, nn-1)]
        elif hs > 0 and (htp == 0 or hs < htp): ep = slp
        else: ep = tpp
        pnl = (ep/cl[i]-1)*100-FEE_PCT-SLIPPAGE if d_=='buy' else (1-ep/cl[i])*100-FEE_PCT-SLIPPAGE
        train_coin_pf[sym].append((d_, pnl))

# 方向平衡筛选: 总PF>=1.4 + 多空各>=5笔 + 单方向PF>=1.2 + 方向比<3:1
pf14_set = set()
direction_stats = {'buy_t': 0, 'sell_t': 0, 'excluded': []}
for sym, trs in train_coin_pf.items():
    pn = [p for _, p in trs]
    w = [p for p in pn if p>0]; lo = [p for p in pn if p<0]
    if len(pn) < 10 or not lo or sum(lo) == 0: continue
    pf_val = abs(sum(w)/sum(lo))
    if pf_val < 1.4: continue
    bl = [p for d_,p in trs if d_=='buy']
    sh = [p for d_,p in trs if d_=='sell']
    bw = [p for p in bl if p>0]; bl_loss = [p for p in bl if p<0]
    sw = [p for p in sh if p>0]; sh_loss = [p for p in sh if p<0]
    buy_pf = abs(sum(bw)/sum(bl_loss)) if bl_loss and sum(bl_loss)!=0 else 0
    sell_pf = abs(sum(sw)/sum(sh_loss)) if sh_loss and sum(sh_loss)!=0 else 0
    dir_ratio = max(len(bl),len(sh)) / max(min(len(bl),len(sh)),1)
    if len(bl)>=5 and len(sh)>=5 and buy_pf>=1.2 and sell_pf>=1.2 and dir_ratio<3.0:
        pf14_set.add(sym)
        direction_stats['buy_t'] += len(bl)
        direction_stats['sell_t'] += len(sh)
    else:
        direction_stats['excluded'].append((sym, len(bl), len(sh), buy_pf, sell_pf, dir_ratio))
print(f'测试期PF>=1.4+方向平衡 = {len(pf14_set)}币 (buy={direction_stats["buy_t"]}, sell={direction_stats["sell_t"]}, ratio={direction_stats["buy_t"]/max(direction_stats["sell_t"],1):.2f}) | {time.time()-t0:.1f}s')

# Save excluded coins for frontend
excluded_data = {sym: {'buy_t': bt, 'sell_t': st, 'buy_pf': bp, 'sell_pf': spr, 'dir_ratio': dr} for sym, bt, st, bp, spr, dr in direction_stats['excluded']}
json.dump(excluded_data, open(os.path.join(OUT_DIR, 'excluded_coins.json'), 'w', encoding='utf-8'), ensure_ascii=False, indent=2)
print(f'排除币已保存 excluded_coins.json ({len(excluded_data)}币) | {time.time()-t0:.1f}s')
print(f'  方向排除: {len(direction_stats["excluded"])}币 (样本)') 
for sym,bt,st,bp,spr,dr in direction_stats['excluded'][:5]:
    print(f'    {sym}: buy_t={bt} sell_t={st} buy_pf={bp:.2f} sell_pf={spr:.2f} ratio={dr:.1f}')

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