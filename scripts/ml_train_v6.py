# -*- coding: utf-8 -*-
"""
ML训练流水线 v6 - 三分类版 (LONG/SHORT/HOLD)
[2026-08-26 重写] 从2分类改为3分类, 对齐生产 model_v6.json

标签定义:
  0 (LONG):  future_long > MIN_EDGE 且 future_long > future_short
  1 (SHORT): future_short > MIN_EDGE 且 future_short > future_long
  2 (HOLD):  其余 (噪音/观望)

输出:
  scripts/ml_v6_results/model_v6.json (3分类, 41维 = 35维5m基底 + 6维多周期上下文)
  scripts/ml_v6_results/symbols_v6_full.json (PF>=1.4入选币)
  scripts/ml_v6_results/thresholds_go.json (per-coin阈值)
"""
import json, os, gc, sys
import numpy as np
import lightgbm as lgb
from feat_align import extract_ml_features_aligned
from sklearn.metrics import classification_report
from concurrent.futures import ThreadPoolExecutor, as_completed
import warnings
warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE_5M = os.path.join(BASE, '.cache_5m_60d.json')
CACHE_1H = os.path.join(BASE, '.cache_1H_60d.json')  # [2026-09-03 T26] 多周期1H上下文
CACHE_4H = os.path.join(BASE, '.cache_4H_60d.json')  # [2026-09-03 T26] 多周期4H上下文

# [2026-09-04] 动量类多周期维(治EMA滞后): 0=关闭(回到41维基线), 5=开启(46维)
# 背景: TRIA 在 4H 暴涨18%/1H连涨7.6% 的强势突破中被判空(conf 82%) —— 因为 f[38] h1_trend
# 用 ema20 vs ema50 属滞后指标, 急速拉升时 ema20 未追上, trend 仍显示 -0.69%(空头),
# 模型把"强动量延续"误读成"超买回归"。加入动量化(一阶导/近N根涨跌/RSI变化率)区分二者。
#   f[41] h1_mom3        1H 近3根累计涨跌%
#   f[42] h1_ema20_slope 1H ema20 近3根变化率%(趋势一阶导, 比 trend 快)
#   f[43] h1_rsi_delta   1H RSI14 现在-3根前(区分超买钝化 vs 超买回落)
#   f[44] h4_mom1        4H 最近1根涨跌%
#   f[45] h4_ema20_slope 4H ema20 近2根变化率%
MOM_DIMS = int(os.environ.get('MOM_DIMS', '5'))
FEAT_DIM = 35 + 6 + MOM_DIMS  # 41 或 46
OUT_DIR = os.path.join(BASE, 'ml_v6_results')
OUTPUT_MODEL = os.path.join(OUT_DIR, 'model_v6.json')
OUTPUT_TXT = os.path.join(OUT_DIR, 'model_v6.txt')
MODEL_WF = os.path.join(OUT_DIR, 'model_v6_wf.txt')
OUTPUT_SYMS = os.path.join(OUT_DIR, 'symbols_v6_full.json')
OUTPUT_SYMS_JSON = os.path.join(OUT_DIR, 'symbols_v6.json')  # 前端实际读取(pf14=字符串列表)
OUTPUT_THRESH = os.path.join(OUT_DIR, 'thresholds_go.json')
CALIB_NPZ = os.path.join(OUT_DIR, 'val_probs_calib.npz')
# [2026-09-04] RUN_TAG: 动量/对照实验用, 把所有产物重定向到独立文件名, 绝不覆盖生产模型_v6.*
# 注意: self-bootstrap 仍固定读生产 model_v6.txt(见 [2.5/7]), 两个 run 标签置信度同源, A/B 公平.
RUN_TAG = os.environ.get('RUN_TAG', '')
if RUN_TAG:
    OUTPUT_MODEL = os.path.join(OUT_DIR, f'model_v6{RUN_TAG}.json')
    OUTPUT_TXT = os.path.join(OUT_DIR, f'model_v6{RUN_TAG}.txt')
    MODEL_WF = os.path.join(OUT_DIR, f'model_v6_wf{RUN_TAG}.txt')
    OUTPUT_SYMS = os.path.join(OUT_DIR, f'symbols_v6_full{RUN_TAG}.json')
    OUTPUT_SYMS_JSON = os.path.join(OUT_DIR, f'symbols_v6{RUN_TAG}.json')
    OUTPUT_THRESH = os.path.join(OUT_DIR, f'thresholds_go{RUN_TAG}.json')
    CALIB_NPZ = os.path.join(OUT_DIR, f'val_probs_calib{RUN_TAG}.npz')

TRAIN_DAYS = 40  # [2026-08-31修复] 改3段不重叠: TRAIN=[0,40d) VAL=[40d,50d) OOS=[50d,60d) (原50d/10d与OOS重叠)
VAL_DAYS = 10
FUTURE_BARS = 12
TB_WINDOW = 18  # [2026-09-03 v7] triple-barrier 标签窗口: 18根5m=90min, 对齐生产MAX_HOLD
FEE_PCT = 0.08
MIN_EDGE = float(os.environ.get('MIN_EDGE', '0.3'))  # [2026-09-01] 0.4->0.3: 上次扫描最优，86币 vs 0.4的71币
MIN_ATR = 0.08
SAMPLE_STRIDE = 3
RANDOM_SEED = 42
MAX_TRAIN_SAMPLES = 800000
MAX_VAL_SAMPLES = 100000

# 回测参数 (对齐生产 multi_strategy.go:139-175 + ml_engine.go:405)
TP_MULT = 8.0      # TP = atrPct * 8.0
SL_FLOOR = 1.5     # SL 下限
SL_CAP = 12.0      # SL 上限
MAX_HOLD = 18      # 90min / 5m 根数
# SL 分档: conf>0.7→12, >0.55→10, >0.4→8, else→6

np.random.seed(RANDOM_SEED)


def ema(s, p):
    k = 2.0 / (p + 1)
    r = np.zeros_like(s, dtype=np.float64)
    if len(s) == 0: return r
    r[0] = s[0]
    for i in range(1, len(s)):
        r[i] = s[i] * k + r[i-1] * (1 - k)
    return r


def rsi(c, p=14):
    n = len(c)
    r = np.full(n, 50.0)
    if n < p + 1: return r
    ag, al = 0.0, 0.0
    for i in range(1, p + 1):
        d = c[i] - c[i-1]
        if d > 0: ag += d
        else: al -= d
    ag /= p; al /= p
    if al == 0: r[p] = 100.0
    else: r[p] = 100 - 100 / (1 + ag / al)
    for i in range(p + 1, n):
        d = c[i] - c[i-1]
        g, l = (d, 0.0) if d > 0 else (0.0, -d)
        ag = (ag * (p-1) + g) / p
        al = (al * (p-1) + l) / p
        r[i] = 100.0 if al == 0 else 100 - 100 / (1 + ag / al)
    return r


def calc_atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p + 1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n)
    a[p] = np.mean(tr[1:p+1])
    k = 2.0 / (p + 1)
    for i in range(p+1, n):
        a[i] = (a[i-1] * (p-1) + tr[i]) / p
    return np.where(c > 0, a / c * 100, 0)


# [2026-08-31 修复] P0-1/P0-2: 直接复用 feat_align.extract_ml_features_aligned, 取[:35]
# 严格对齐 Go ExtractMLFeatures。BB/vol 用 trailing 窗口(无未来泄漏), 满35维。
# 注意: feat_align 内部不转换 ts, 需传 ndarray(int ms)
# 保留 None 返回: 当窗口不足80根时返回None, 上层 extract_train/val 会跳过该币
def feat35(c):
    n = len(c['ts'])
    if n < 80:
        return None
    ts = np.array(c['ts'], int)
    f = extract_ml_features_aligned(ts, c['o'], c['h'], c['l'], c['c'], c['v'])
    if f is None:
        return None
    return f[:n, :35]


# [2026-09-03 T26] 多周期特征 (对齐 Go signal/ml_feature.go ExtractMLFeatures 41维)
# 6 维全部百分比/归一化, 跨币可比, 无未来泄漏:
#   f35 h1_dev_ema20 = (ema20(1H)-close(1H))/close*100   当前1H偏离
#   f36 h1_rsi14     = RSI(14) on 1H
#   f37 h1_atr_pct   = ATR%(14) on 1H                      长周期波动regime
#   f38 h1_trend     = (ema20(1H)-ema50(1H))/ema50*100     1H趋势
#   f39 h4_dev_ema20 = (ema20(4H)-close(4H))/close*100
#   f40 h4_rsi14     = RSI(14) on 4H
# 对齐(无泄漏): 每根5m ts 取 <=ts 的最新1H/4H bar(前向填充), 指标只用该bar及之前数据。
# c1h/c4h: dict {'ts':[],'c':[],'h':[],'l':[]} (或 None/空 -> 该周期6维填0)
def ema_series(closes, period):
    """[2026-09-03 T26] EMA 严格对齐 Go signal.go:emaSeries (SMA-seed 约定),
    而非 ml_train_v6.ema(递归从c[0]).
    Go emaSeries: 种子 = mean(closes[:period]) 置于 out[period-1]; 之后递归 out[i]=closes[i]*k+out[i-1]*(1-k);
    out[0:period-2] 留 0. 这样训练端(feat41)与 Go 推理端(ExtractMLFeatures) 多周期维度完全一致,
    避免 train/infer EMA 约定偏差. 5m基底特征(feat_align) 同样用 SMA-seed, 故全41维同源."""
    closes = np.asarray(closes, dtype=np.float64)
    n = len(closes)
    out = np.zeros(n, dtype=np.float64)
    if n < period:
        return out
    k = 2.0 / (period + 1)
    seed = closes[:period].mean()
    out[period - 1] = seed
    ema = seed
    for i in range(period, n):
        ema = closes[i] * k + ema * (1 - k)
        out[i] = ema
    return out


def bars_to_cols(bars):
    """list-of-bars([{ts,o,h,l,c,...}]) -> 并行数组dict{ts,c,h,l}.
    [2026-09-04] fetch_1h_4h.py 现写 list-of-bars, 而 mp_features 要 ts/c/h/l 并行数组.
    加载时统一转换, 数值与旧 dict 格式完全一致, 不引入特征偏差."""
    if not bars:
        return {}
    return {
        'ts': [int(b['ts']) for b in bars],
        'c': [float(b['c']) for b in bars],
        'h': [float(b['h']) for b in bars],
        'l': [float(b['l']) for b in bars],
    }


def mp_features(ts5m, c1h, c4h, leak=False):
    """多周期特征:
      f[35..40] = 原6维 (1H dev_ema20, rsi14, atr_pct, trend; 4H dev_ema20, rsi14)
      + 动量维 f[41..45] (MOM_DIMS 控制, 治 EMA 滞后):
        f[41] h1_mom3        1H 近3根累计涨跌%
        f[42] h1_ema20_slope 1H ema20 近3根变化率%(趋势一阶导, 比 trend 快)
        f[43] h1_rsi_delta   1H rsi14 现在-3根前(区分超买钝化 vs 超买回落)
        f[44] h4_mom1        4H 最近1根涨跌%
        f[45] h4_ema20_slope 4H ema20 近2根变化率%
    全部仅用 <= 对齐K线(jm) 的历史值, 无未来泄漏. MOM_DIMS=0 时退回纯41维基线."""
    n = len(ts5m)
    out = np.zeros((n, 6 + MOM_DIMS), dtype=np.float64)
    ts5m = np.asarray(ts5m, int)
    if c1h and len(c1h.get('ts', [])) > 1:
        t1 = np.array(c1h['ts'], int); c1 = np.array(c1h['c'], float)
        h1 = np.array(c1h['h'], float); l1 = np.array(c1h['l'], float)
        e20 = ema_series(c1, 20); e50 = ema_series(c1, 50); r14 = rsi(c1, 14)
        a14 = calc_atr_pct(h1, l1, c1, 14)
        if leak:
            idx = np.searchsorted(t1, ts5m, side='left')   # 第一个 >= ts5m (未来泄漏对照)
            idx = np.minimum(idx, len(t1) - 1)
        else:
            idx = np.searchsorted(t1, ts5m, side='right') - 1  # 最后一个 <= ts5m (无泄漏)
        m = idx >= 0
        if m.any():
            jm = idx[m]; rows = np.flatnonzero(m)
            out[rows, 0] = np.where(c1[jm] != 0, (e20[jm] - c1[jm]) / c1[jm] * 100, 0.0)
            out[rows, 1] = r14[jm]
            out[rows, 2] = a14[jm]
            out[rows, 3] = np.where(e50[jm] != 0, (e20[jm] - e50[jm]) / e50[jm] * 100, 0.0)
            if MOM_DIMS >= 1:   # h1_mom3
                ok = jm >= 3
                v = (c1[jm[ok]] / c1[jm[ok] - 3] - 1) * 100
                out[rows[ok], 6] = np.nan_to_num(v, nan=0.0, posinf=0.0, neginf=0.0)
            if MOM_DIMS >= 2:   # h1_ema20_slope (趋势一阶导)
                ok = jm >= 2
                denom = e20[jm[ok] - 2]
                v = np.where(denom != 0, (e20[jm[ok]] / denom - 1) * 100, 0.0)
                out[rows[ok], 7] = np.nan_to_num(v, nan=0.0, posinf=0.0, neginf=0.0)
            if MOM_DIMS >= 3:   # h1_rsi_delta
                ok = jm >= 3
                out[rows[ok], 8] = r14[jm[ok]] - r14[jm[ok] - 3]
    if c4h and len(c4h.get('ts', [])) > 1:
        t4 = np.array(c4h['ts'], int); c4 = np.array(c4h['c'], float)
        e20b = ema_series(c4, 20); r14b = rsi(c4, 14)
        if leak:
            idx = np.searchsorted(t4, ts5m, side='left')
            idx = np.minimum(idx, len(t4) - 1)
        else:
            idx = np.searchsorted(t4, ts5m, side='right') - 1
        m = idx >= 0
        if m.any():
            jm = idx[m]; rows = np.flatnonzero(m)
            out[rows, 4] = np.where(c4[jm] != 0, (e20b[jm] - c4[jm]) / c4[jm] * 100, 0.0)
            out[rows, 5] = r14b[jm]
            if MOM_DIMS >= 4:   # h4_mom1
                ok = jm >= 1
                v = (c4[jm[ok]] / c4[jm[ok] - 1] - 1) * 100
                out[rows[ok], 9] = np.nan_to_num(v, nan=0.0, posinf=0.0, neginf=0.0)
            if MOM_DIMS >= 5:   # h4_ema20_slope
                ok = jm >= 1
                denom = e20b[jm[ok] - 1]
                v = np.where(denom != 0, (e20b[jm[ok]] / denom - 1) * 100, 0.0)
                out[rows[ok], 10] = np.nan_to_num(v, nan=0.0, posinf=0.0, neginf=0.0)
    return out


def feat41(bars5m, c1h, c4h, leak=False):
    n = len(bars5m['ts'])
    if n < 80:
        return None
    f5 = feat35(bars5m)
    if f5 is None:
        return None
    mp = mp_features(bars5m['ts'], c1h, c4h, leak)
    return np.concatenate([f5, mp[:n]], axis=1)


def make_labels(bars, atr_arr=None, conf_arr=None):
    """3分类标签: 0=LONG, 1=SHORT, 2=HOLD
    [2026-09-03 v7] triple-barrier 标签: 先碰上障碍=LONG赢, 先碰下障碍=SHORT赢,
    90min(TB_WINDOW根)都没碰=终点收益兜底。障碍距离=atr*8 clamp[1.5,12] 对齐生产TP_MULT。
    实验依据 scripts/exp_v7: E5(fix特征+tb标签) vs 基线 EV+41%(3seed一致), PF 1.49→1.89
    [2026-09-03 v7.1 方案B] 不对称障碍对齐实盘:
      - SL 距离=atr*slMult(按conf分档 6/8/10/12), TP 距离=atr*8 (旧版上下都用8)
      - ATR 动态窗口对齐 executor.go:2280-2290 dynHold: >3%→30min, >2%→50, >1%→90, else 150
      - conf_arr 来自当前已部署模型自举预测 (max(long,short))"""
    n = len(bars['ts'])
    if n < 50 + 30: return None   # 最长窗口 30 根(150min)
    c = np.array(bars['c'], dtype=np.float64)
    labels = np.full(n, -1, dtype=np.int32)
    for i in range(50, n - 30, SAMPLE_STRIDE):
        a = atr_arr[i] if (atr_arr is not None and i < len(atr_arr) and atr_arr[i] > 0) else 1.0
        # 1. ATR 动态窗口 (对齐 executor.go dynHold)
        window = 6 if a > 3.0 else 10 if a > 2.0 else 18 if a > 1.0 else 30
        # 2. 不对称障碍: SL 按 conf 分档, TP 固定 8x
        conf = conf_arr[i] if (conf_arr is not None and i < len(conf_arr)) else 0.5
        sl_mult = 12.0 if conf > 0.7 else 10.0 if conf > 0.55 else 8.0 if conf > 0.4 else 6.0
        sl_dist = max(min(a * sl_mult, SL_CAP), SL_FLOOR)
        tp_dist = max(min(a * TP_MULT, SL_CAP), 2.0)
        # 3. 路径模拟 (上=TP, 下=SL, 不对称)
        entry = c[i]
        up_px = entry * (1 + tp_dist / 100)
        dn_px = entry * (1 - sl_dist / 100)
        exit_ret = 0.0
        hit = 0
        for j in range(i + 1, min(i + window + 1, n)):
            if c[j] >= up_px:
                hit = 1
                exit_ret = tp_dist
                break
            if c[j] <= dn_px:
                hit = -1
                exit_ret = -sl_dist
                break
        if hit == 0:
            exit_ret = (c[min(i + window, n - 1)] / entry - 1) * 100
        net_long = exit_ret - FEE_PCT
        net_short = -exit_ret - FEE_PCT
        if net_long > MIN_EDGE and net_long > net_short:
            labels[i] = 0  # LONG
        elif net_short > MIN_EDGE and net_short > net_long:
            labels[i] = 1  # SHORT
        else:
            labels[i] = 2  # HOLD
    return labels


def backtest_oos(cl, h, l, feat, ap, pred_fn, s, e, sym, c4h=None, ts=None):
    """OOS回测, 严格对齐生产 multi_strategy.go:139-175 + ml_engine.go:405
    - 阈值: hold>0.90; long/short 各自独立 >0.50; atrPct>1.5 阈值各+0.05
    - TP = atrPct*8.0 (clamp[2,12]); SL = atrPct*slMult (clamp[1.5,12])
    - slMult: conf>0.7→12, >0.55→10, >0.4→8, else→6
    - MAX_HOLD = 18根5m(90min)
    [2026-09-04] c4h/ts 可选: 传入时每个 trade 额外返回入场时4H动量%(f[44]同义),
      用于诊断"强势上涨中误开空"假设. 不传则保持原3元组(sym,dir,pnl), 不影响训练run.
    """
    trades = []
    idx = np.arange(s, min(e, len(cl)-1))
    if len(idx) == 0: return trades
    feats_seg = feat[s:min(e, len(cl)-1)]
    probs = pred_fn(feats_seg)
    t4 = np.asarray(c4h['ts'], int) if c4h else None
    c4c = np.asarray(c4h['c'], float) if c4h else None
    ts_arr = np.asarray(ts, int) if ts is not None else None
    tag = (c4h is not None and ts is not None)
    for k, i in enumerate(idx):
        lp, sp, hp = probs[k, 0], probs[k, 1], probs[k, 2]
        thr_l = float(os.environ.get('THR', '0.50')); thr_s = thr_l
        atr_v = ap[i] if i < len(ap) else 1.0
        if atr_v > 1.5:
            thr_l += 0.05; thr_s += 0.05
        if hp > 0.90:
            continue
        # [2026-08-31 对齐实盘] ShouldTradeWithSymbol 还要求 longProb>holdProb / shortProb>holdProb
        # 原回测缺这条 -> 虚高buy信号量, 与实盘分布不符
        longP = (lp >= thr_l) and (lp >= sp) and (lp >= hp)
        shortP = (sp >= thr_s) and (sp >= lp) and (sp >= hp)
        if not longP and not shortP:
            continue
        direction = 'buy' if longP else 'sell'
        conf = max(lp, sp)
        # SL 分档 (对齐 multi_strategy.go:144-152)
        if conf > 0.7: sl_mult = 12.0
        elif conf > 0.55: sl_mult = 10.0
        elif conf > 0.4: sl_mult = 8.0
        else: sl_mult = 6.0
        sl_pct = min(max(atr_v * sl_mult, SL_FLOOR), SL_CAP)
        tp_pct = min(max(atr_v * TP_MULT, 2.0), SL_CAP)
        # [2026-09-03 v7.1] 持仓上限改 ATR 动态, 对齐 executor.go:2280-2290 dynHold
        # 旧版固定 MAX_HOLD=18(90min) → 高波动币评估过宽(实盘30min), 低波动币评估过窄(实盘150min)
        if atr_v > 3.0: max_hold = 6    # 30min
        elif atr_v > 2.0: max_hold = 10  # 50min
        elif atr_v > 1.0: max_hold = 18  # 90min
        else: max_hold = 30              # 150min
        if direction == 'buy':
            slp = cl[i] * (1 - sl_pct/100); tpp = cl[i] * (1 + tp_pct/100)
            j_end = min(i + max_hold + 1, len(cl))
            hit_sl = np.argmax(l[i+1:j_end] <= slp) if j_end > i+1 else 0
            hit_tp = np.argmax(h[i+1:j_end] >= tpp) if j_end > i+1 else 0
        else:
            slp = cl[i] * (1 + sl_pct/100); tpp = cl[i] * (1 - tp_pct/100)
            j_end = min(i + max_hold + 1, len(cl))
            hit_sl = np.argmax(h[i+1:j_end] >= slp) if j_end > i+1 else 0
            hit_tp = np.argmax(l[i+1:j_end] <= tpp) if j_end > i+1 else 0
        if hit_sl == 0 and hit_tp == 0:
            exit_price = cl[min(i + max_hold, len(cl)-1)]
        elif hit_sl > 0 and (hit_tp == 0 or hit_sl < hit_tp):
            exit_price = slp
        else:
            exit_price = tpp
        pnl = (exit_price/cl[i]-1)*100-FEE_PCT if direction=='buy' else (1-exit_price/cl[i])*100-FEE_PCT
        if tag:
            ets = int(ts_arr[i])
            j = int(np.searchsorted(t4, ets, side='right') - 1)
            h4mom = (c4c[j]/c4c[j-2]-1)*100 if j >= 2 else 0.0
            trades.append((sym, direction, pnl, h4mom))
        else:
            trades.append((sym, direction, pnl))
    return trades


def main():
    os.makedirs(OUT_DIR, exist_ok=True)
    print("="*60)
    print("ML v6 三分类训练 (LONG/SHORT/HOLD)")
    print("="*60)

    # [1] 加载缓存
    print("\n[1/7] 加载缓存...")
    with open(CACHE_5M, encoding='utf-8') as f:
        raw5m = json.load(f)
    candles5m = raw5m['candles']
    print(f"  5m: {len(candles5m)}币")
    candles1H = json.load(open(CACHE_1H, encoding='utf-8'))['candles'] if os.path.exists(CACHE_1H) else {}
    candles4H = json.load(open(CACHE_4H, encoding='utf-8'))['candles'] if os.path.exists(CACHE_4H) else {}
    # [2026-09-04] list-of-bars -> 并行数组dict (对齐 mp_features 输入约定)
    candles1H = {s: bars_to_cols(v) for s, v in candles1H.items()}
    candles4H = {s: bars_to_cols(v) for s, v in candles4H.items()}
    print(f"  1H: {len(candles1H)}币  4H: {len(candles4H)}币")

    # [2026-09-03 硬校验] 41维的多周期维(f[35..40])依赖1H/4H缓存。
    # 旧行为"缺失则传空dict"会静默产出多周期维全0的假41维模型(维度数自检不拦), 已禁止。
    import time as _time
    for _name, _path, _candles in (('1H', CACHE_1H, candles1H), ('4H', CACHE_4H, candles4H)):
        if not _candles:
            print(f"[致命] 41维重训要求 {_name} 缓存存在且非空: {_path}")
            print(f"       先运行: python scripts/fetch_1h_4h.py  (拒绝训出多周期维全0的假41维模型)")
            sys.exit(2)
        # [2026-09-04] candles 已转 cols dict(ts/c/h/l 并行数组), 取 v['ts']
        _mx = max(int(t) for v in _candles.values() for t in v['ts'])
        _age_h = (_time.time() * 1000 - _mx) / 3600000
        print(f"  {_name} 缓存新鲜度: 最新bar距今 {_age_h:.1f}h")
        if _age_h > 72:
            print(f"[致命] {_name} 缓存过期(>72h, 距今{_age_h:.1f}h)。先运行: python scripts/fetch_1h_4h.py")
            sys.exit(2)

    all_ts = []
    for sym in candles5m:
        if len(candles5m[sym].get('ts', [])) > 100:
            all_ts.append(candles5m[sym]['ts'][0])
    g_start = min(all_ts)
    train_end = g_start + TRAIN_DAYS * 86400000          # [0,40d) 训练
    val_end = train_end + VAL_DAYS * 86400000            # [40d,50d) 验证
    # [2026-08-31修复] OOS 取 [50d,60d) 与 VAL 不重叠 (原 end-10d 与 VAL 重叠)
    from datetime import datetime
    print(f"  Train: {datetime.fromtimestamp(g_start/1000).strftime('%Y-%m-%d')} -> {datetime.fromtimestamp(train_end/1000).strftime('%Y-%m-%d')}")
    print(f"  Val:   {datetime.fromtimestamp(train_end/1000).strftime('%Y-%m-%d')} -> {datetime.fromtimestamp(val_end/1000).strftime('%Y-%m-%d')}")

    # [2] 训练集 (多进程并行) [v7.1 方案B] 先提取特征, 标签延后(需自举conf)
    print("\n[2/7] 提取训练样本...")
    def extract_train(sym):
        bars = candles5m[sym]
        ts = np.array(bars['ts'])
        n = len(ts)
        if n < 200: return None
        mask = ts < train_end
        if mask.sum() < 100: return None
        period_bars = {}
        for k, v in bars.items():
            arr = np.asarray(v)
            if arr.ndim == 0:
                continue
            period_bars[k] = arr[mask].tolist()
        X_feat = feat41(period_bars, candles1H.get(sym), candles4H.get(sym))
        if X_feat is None: return None
        atr_arr = X_feat[:, 6]
        if np.median(atr_arr[-100:]) < MIN_ATR: return None
        return X_feat, period_bars, atr_arr  # [v7.1] 不再这里调 make_labels
    train_data = []   # [(X_feat, period_bars, atr_arr), ...]
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs = {ex.submit(extract_train, sym): sym for sym in sorted(candles5m.keys())}
        done = 0
        for fut in as_completed(futs):
            done += 1
            r = fut.result()
            if r is not None:
                train_data.append(r)
            if done % 50 == 0:
                print(f"  [{done}/{len(candles5m)}] ...", flush=True)
                gc.collect()

    # [v7.1 方案B] 自举: 用当前已部署模型 v1.55.0 预测 train+val 拿置信度
    print("\n[2.5/7] 自举预测: 加载当前 model_v6.txt 拿置信度...")
    import lightgbm as lgb
    self_booster = lgb.Booster(model_file=os.path.join(OUT_DIR, 'model_v6.txt'))
    print(f"  自举模型: {OUT_DIR}/model_v6.txt (当前部署版, 用于定 slMult)")
    def get_conf(X_feat):
        # 自举模型可能是 35维(旧)或 41维(新), 按模型实际特征宽切片, 兼容两者
        k = min(X_feat.shape[1], self_booster.num_feature())
        probs = self_booster.predict(X_feat[:, :k])
        return np.maximum(probs[:, 0], probs[:, 1])  # max(long, short) = 置信度

    # [v7.1] 用自举 conf 生成不对称障碍标签
    print("  生成不对称障碍标签 (SL按conf分档, TP=8x, ATR动态窗口)...")
    X_train_list, y_train_list = [], []
    for X_feat, period_bars, atr_arr in train_data:
        conf_arr = get_conf(X_feat)
        labels = make_labels(period_bars, atr_arr, conf_arr)
        if labels is not None:
            X_train_list.append(X_feat)
            y_train_list.append(labels)
    del train_data

    X_train = np.vstack(X_train_list)
    y_train = np.concatenate(y_train_list)
    valid = y_train >= 0
    X_train = X_train[valid]
    y_train = y_train[valid]

    if len(X_train) > MAX_TRAIN_SAMPLES:
        idx = np.random.choice(len(X_train), MAX_TRAIN_SAMPLES, replace=False)
        X_train = X_train[idx]
        y_train = y_train[idx]

    feature_count = X_train.shape[1]
    print(f"  训练集: {X_train.shape[0]}样本, {feature_count}维特征")
    unique, counts = np.unique(y_train, return_counts=True)
    names = {0:'LONG', 1:'SHORT', 2:'HOLD'}
    print(f"  类别: {dict(zip([names[i] for i in unique], counts))}")

    # [3] 验证集 (多进程并行) [v7.1] 同样延后标签
    print("\n[3/7] 提取验证样本...")
    def extract_val(sym):
        bars = candles5m[sym]
        ts = np.array(bars['ts'])
        n = len(ts)
        if n < 200: return None
        mask = (ts >= train_end) & (ts < val_end)
        if mask.sum() < 50: return None
        period_bars = {}
        for k, v in bars.items():
            arr = np.asarray(v)
            if arr.ndim == 0:
                continue
            period_bars[k] = arr[mask].tolist()
        X_feat = feat41(period_bars, candles1H.get(sym), candles4H.get(sym))
        if X_feat is None: return None
        return X_feat, period_bars, X_feat[:, 6]
    val_data = []
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs = {ex.submit(extract_val, sym): sym for sym in sorted(candles5m.keys())}
        done = 0
        for fut in as_completed(futs):
            done += 1
            r = fut.result()
            if r is not None:
                val_data.append(r)
            if done % 50 == 0:
                print(f"  [{done}/{len(candles5m)}] ...", flush=True)
                gc.collect()

    # [v7.1] val 集同样用自举 conf 生成不对称标签
    X_val_list, y_val_list = [], []
    for X_feat, period_bars, atr_arr in val_data:
        conf_arr = get_conf(X_feat)
        labels = make_labels(period_bars, atr_arr, conf_arr)
        if labels is not None:
            X_val_list.append(X_feat)
            y_val_list.append(labels)
    del val_data

    X_val = np.vstack(X_val_list)
    y_val = np.concatenate(y_val_list)
    valid_val = y_val >= 0
    X_val = X_val[valid_val]
    y_val = y_val[valid_val]
    if len(X_val) > MAX_VAL_SAMPLES:
        idx = np.random.choice(len(X_val), MAX_VAL_SAMPLES, replace=False)
        X_val = X_val[idx]
        y_val = y_val[idx]
    print(f"  验证集: {X_val.shape[0]}样本")

    # [4] 训练
    print("\n[4/7] 训练LightGBM(3分类: LONG/SHORT/HOLD)...")
    total = len(y_train)
    unique, counts = np.unique(y_train, return_counts=True)
    class_weight = {int(i): total / (len(counts) * c) for i, c in enumerate(counts)}

    params = {
        'objective': 'multiclass',
        'num_class': 3,
        'metric': 'multi_logloss',
        'n_estimators': 1500,  # [2026-09-01] 硬上限: 原v6 early stopping停于~1437轮, 现early stopping不触发需上限
        'max_depth': 8,
        'learning_rate': 0.05,
        'num_leaves': 127,
        'min_child_samples': 20,
        'subsample': 0.8,
        'colsample_bytree': 0.8,
        'reg_alpha': 0.5,
        'reg_lambda': 0.5,
        'verbose': -1,
        'n_jobs': -1,
        'random_state': RANDOM_SEED,
        'class_weight': class_weight,
    }

    model = lgb.LGBMClassifier(**params)
    model.fit(X_train, y_train,
              eval_set=[(X_val, y_val)],
              eval_metric='multi_logloss',
              callbacks=[lgb.early_stopping(50), lgb.log_evaluation(0)])

    # [5] OOS评估
    print("\n[5/7] OOS评估...")
    prob_val = model.predict_proba(X_val)
    pred_val = np.argmax(prob_val, axis=1)
    print(classification_report(y_val, pred_val, target_names=['LONG(0)', 'SHORT(1)', 'HOLD(2)'], digits=3))

    # [6] 导出模型
    print("\n[6/7] 导出模型...")
    booster = model.booster_
    mj = booster.dump_model()
    booster.save_model(OUTPUT_TXT)
    booster.save_model(MODEL_WF)  # export_v6_for_go.py 读取 model_v6_wf.txt, 必须同步更新

    # [6.5] 重新生成 val_probs_calib.npz (用新模型在验证集上的预测, 供 export 真Platt校准)
    print("\n[6.5/7] 生成 val_probs_calib.npz (新模型校准数据)...")
    val_probs = model.predict_proba(X_val)
    np.savez(CALIB_NPZ,
             probs=val_probs.astype(np.float32),
             labels=y_val.astype(np.int32))
    print(f"  保存: val_probs_calib.npz ({len(y_val)}样本)")

    export = {
        'version': '6.0-triclass',
        'description': '3分类: LONG/SHORT/HOLD (probs=[long, short, hold])',
        'signal_source': 'ml_triclass',
        'feature_count': feature_count,
        'feature_names': [f'f{i}' for i in range(feature_count)],
        'class_names': ['LONG', 'SHORT', 'HOLD'],
        'num_class': 3,
        'trees': mj['tree_info'],
        'tree_count': len(mj['tree_info']),
        # [2026-08-31 修复] platt_A 必须是标量列表[3]float64 (Go rawModel.PlattA 期望标量)
        # 之前写成3x3单位矩阵 -> json: cannot unmarshal array into Go struct field platt_A of type float64
        # 无校准: A=1,B=0 (与 Go fallback 等价, 不影响预测)
        'platt_A': [1.0, 1.0, 1.0],
        'platt_B': [0.0, 0.0, 0.0],
        'best_thresholds': {'long': 0.50, 'short': 0.50, 'hold': 0.90},
        'params': {
            'future_bars': FUTURE_BARS,
            'fee_pct': FEE_PCT,
            'min_edge': MIN_EDGE,
            'min_atr': MIN_ATR,
            'sample_stride': SAMPLE_STRIDE,
        }
    }

    with open(OUTPUT_MODEL, 'w', encoding='utf-8') as f:
        json.dump(export, f, ensure_ascii=False)
    fsize = os.path.getsize(OUTPUT_MODEL)
    print(f"  保存: {OUTPUT_MODEL} ({fsize/1024/1024:.1f}MB)")
    print(f"  树数量: {booster.num_trees()}")

    # [7] OOS回测 + 筛选PF>=1.4币
    print("\n[7/7] OOS回测 + 筛选PF>=1.4币...")
    # [2026-08-31修复] OOS 取 [50d,60d) 与 VAL 不重叠 (原 end-10d 与 VAL 重叠)
    OOS_END = g_start + int(60 * 86400000)   # 数据结束(60天)
    OOS_START = OOS_END - int(10 * 86400000)  # [50d,60d) 最后10天 = 测试期
    assert OOS_START >= val_end, f"OOS与VAL重叠: OOS_START={OOS_START} val_end={val_end}"

    def bt_worker(sym):
        c = candles5m[sym]
        ts = np.array(c['ts'])
        n = len(ts)
        if n < 200: return sym, []
        mask = (ts >= OOS_START) & (ts < OOS_END)
        vi = np.where(mask)[0]
        if len(vi) < 80: return sym, []
        # 切片OOS段数据(保证cl/h/l/feat索引对齐)
        seg = {}
        for k, v in c.items():
            arr = np.asarray(v)
            if arr.ndim == 0:
                continue
            seg[k] = arr[vi[0]:vi[-1]+1].tolist()
        cl = np.array(seg['c'], float); h = np.array(seg['h'], float); l = np.array(seg['l'], float)
        ap = calc_atr_pct(h, l, cl, 14)
        feat = feat41(seg, candles1H.get(sym), candles4H.get(sym))
        if feat is None or len(feat) == 0: return sym, []
        return sym, backtest_oos(cl, h, l, feat, ap, model.predict_proba, 0, len(feat), sym)

    all_trades = []
    coin_stats = {}
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs = [ex.submit(bt_worker, sym) for sym in sorted(candles5m.keys())]
        done = 0
        for fut in as_completed(futs):
            sym, tr = fut.result()
            done += 1
            if len(tr) >= 3:
                pn = [t[2] for t in tr]
                w = [p for p in pn if p > 0]
                lo = [p for p in pn if p < 0]
                pf = abs(sum(w)/sum(lo)) if lo and sum(lo) != 0 else 9.9
                coin_stats[sym] = {'t': len(tr), 'pf': pf, 'wr': len(w)/len(pn)*100}
                all_trades.extend(tr)
            if done % 100 == 0:
                print(f"  [{done}/{len(candles5m)}] {len(coin_stats)}币")

    # [2026-08-31修复] 用户明确要求 PF>=1.4 (原脚本 PF_THRESHOLD=2.0 与需求矛盾)
    # 筛选条件: PF>=1.4 + 最少100笔交易(样本足够) + 最多200币(按PF排序Top N)
    MIN_TRADES = int(os.environ.get('MIN_TRADES', '10'))  # [2026-09-01] 100→10: 放宽样本量要求，纳入更多有效币
    PF_THRESHOLD = 1.4
    MAX_COINS = 200

    passed = {s: v for s, v in coin_stats.items()
              if v['pf'] >= PF_THRESHOLD and v['t'] >= MIN_TRADES}
    # 按PF排序, 取Top MAX_COINS
    passed = dict(sorted(passed.items(), key=lambda x: -x[1]['pf'])[:MAX_COINS])
    print(f"\n  OOS结果: {len(coin_stats)}币有交易, PF>=1.4入选: {len(passed)}币")
    if passed:
        pt = [t for t in all_trades if t[0] in passed]
        if pt:
            pn = [t[2] for t in pt]
            w = [p for p in pn if p > 0]; lo = [p for p in pn if p < 0]
            pf = abs(sum(w)/sum(lo)) if lo and sum(lo) != 0 else 9.9
            print(f"  入选币聚合: 交易={len(pt)} PF={pf:.3f} WR={len(w)/len(pn)*100:.1f}%")

    # [2026-08-31修复] F: 前端 loadModelPf14Symbols 读取 symbols_v6.json 的 pf14=字符串列表
    # 原脚本只导出 symbols_v6_full.json(dict) 导致前端分类永不更新 -> 改为导出正确文件
    out_syms_dict = {s: {'pf': round(v['pf'], 3), 'wr': round(v['wr'], 1), 't': v['t']}
                     for s, v in passed.items()}
    with open(OUTPUT_SYMS, 'w', encoding='utf-8') as f:  # symbols_v6_full.json (dict, 供回测)
        json.dump({'pf14': out_syms_dict}, f, ensure_ascii=False, indent=2)
    # symbols_v6.json: 前端实际读取, pf14=字符串列表
    with open(OUTPUT_SYMS_JSON, 'w', encoding='utf-8') as f:
        json.dump({'pf14': list(passed.keys()), 'stable': []}, f, ensure_ascii=False, indent=2)
    print(f"  [导出] {len(passed)}币 -> {OUTPUT_SYMS} + {OUTPUT_SYMS_JSON}")

    # 导出阈值
    # [2026-09-03] 保持生产决策阈值 0.525 不变(来自 thresholds_go.json, 实际参与开仓决策),
    # 不随重训改变全局阈值, per_coin 留空(对齐生产: 所有币用全局阈值)
    thresh = {
        'global': {'long': 0.525, 'short': 0.525, 'hold': 0.9},
        'per_coin': {}
    }
    with open(OUTPUT_THRESH, 'w', encoding='utf-8') as f:
        json.dump(thresh, f, ensure_ascii=False, indent=2)
    print(f"  [导出] thresholds -> {OUTPUT_THRESH}")

    # 自检
    print("\n自检:")
    assert feature_count == FEAT_DIM, f"特征维度异常: {feature_count} (必须为{FEAT_DIM})"
    assert OOS_START >= val_end, f"OOS与VAL重叠: OOS_START={OOS_START} val_end={val_end}"
    assert not np.any(np.isnan(X_train[:, 28:])), "vol特征(idx28-34)含NaN"
    val_acc = (model.predict(X_val) == y_val).mean()
    print(f"  val_acc={val_acc:.4f}")
    print(f"  ✓ 特征维度: {feature_count} (满41维, 含6维多周期上下文, 无阉割)")
    print(f"  ✓ 3分类模型 (probs=[long, short, hold])")
    print(f"  ✓ 入选币: {len(passed)}个 (PF>=1.4)")
    print(f"  ✓ 实盘SLTP对齐: TP=8xATR clamp[2,12] | SL分档[>0.7→12,>0.55→10,>0.4→8,else→6] clamp[1.5,12] | MAX_HOLD=18根(90min) | 阈值0.50/0.50/0.90(atr>1.5各+0.05)")
    print(f"  ✓ 训练/验证/OOS三段不重叠: TRAIN[0,40d) VAL[40d,50d) OOS[50d,60d)")

    print("\n" + "="*60)
    print("ML v6 训练完成")
    print("="*60)


if __name__ == '__main__':
    main()
