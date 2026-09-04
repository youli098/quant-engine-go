# -*- coding: utf-8 -*-
"""出场规则实验: 量化「盈利回撤(DD)提前砍赢单」在回测口径下的代价.
背景: 今日实盘均盈+0.81% vs 均亏-1.86%(赔率0.43), 赢单被盈利回撤出场在+0.8%砍掉,
而纯回测假设 TP=8xATR 才出 → 实盘PF 1.08 vs 回测6.9 的差距怀疑主要在出场行为.
方法: 同一批入场信号(与backtest_oos完全一致), 只改出场模拟, 对比4场景:
  A 纯TP/SL/超时(现回测口径, 应复现PF≈6.913)
  B 线上DD模拟: gate 多1.0/空3.0, 回吐比 max(0.10, 0.30-peak*0.05) (executor.go:2194)
  C 宽松DD: 回吐比翻倍 max(0.20, 0.60-peak*0.10), 上限0.5 — 让赢单多跑
  D 关闭DD + 关闭TP(只SL+超时) — 看 TP 上限是否也在封顶赢单
局限: 评分器(OBI/wick/mom实时因子)与移动止损无法在5m回测复现, B是近似下界.
"""
import os, json, time
import numpy as np
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime
import importlib.util

BASE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location('mlv6', os.path.join(BASE, 'ml_train_v6.py'))
mv = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mv)
import lightgbm as lgb

raw5m = json.load(open(mv.CACHE_5M, encoding='utf-8'))['candles']
c1h = {s: mv.bars_to_cols(v) for s, v in json.load(open(mv.CACHE_1H, encoding='utf-8'))['candles'].items()}
c4h = {s: mv.bars_to_cols(v) for s, v in json.load(open(mv.CACHE_4H, encoding='utf-8'))['candles'].items()}
mv.init_fund(raw5m)

TRAIN_DAYS, VAL_DAYS = mv.TRAIN_DAYS, mv.VAL_DAYS
all_ts = [raw5m[s]['ts'][0] for s in raw5m if len(raw5m[s].get('ts', [])) > 100]
g_start = min(all_ts)
OOS_START = g_start + int((TRAIN_DAYS + VAL_DAYS) * 86400000)
OOS_END = g_start + int((TRAIN_DAYS + VAL_DAYS + 10) * 86400000)
print(f"OOS 窗口: {datetime.fromtimestamp(OOS_START/1000)} -> {datetime.fromtimestamp(OOS_END/1000)}")

booster = lgb.Booster(model_file=r'C://Users//A//Desktop//text//quant-engine-go//scripts//ml_v6_results//model_v6_mom46.txt')

class Proba:
    def __init__(self, b): self.b = b
    def predict_proba(self, X):
        raw = np.asarray(self.b.predict(X, raw_score=True), dtype=float)
        raw -= raw.max(1, keepdims=True)
        e = np.exp(raw)
        return e / e.sum(1, keepdims=True)

proba = Proba(booster)

# 场景配置: (名字, dd_gate_long, dd_gate_short, dd_ratio_scale, use_tp, sl_cap)
SCEN = [
    ('W7 盈利>=1.5%',  1.0, 3.0, 2.0, True, 12.0, 3, 1.5),
    ('W8 盈利>=2.0%',  1.0, 3.0, 2.0, True, 12.0, 3, 2.0),
    ('W9 盈利>=3.0%',  1.0, 3.0, 2.0, True, 12.0, 3, 3.0),
    ('W10 盈利>=5.0%', 1.0, 3.0, 2.0, True, 12.0, 3, 5.0),
]

def dd_exit(peak, gate, scale):
    """线上 dynamicDDRatioFor 的参数化版. 返回回吐比例, 0=未激活."""
    if gate is None or peak <= gate:
        return 0.0
    r = (0.30 - peak * 0.05) * scale
    floor = 0.10 * scale
    r = max(r, floor)
    if r > 0.5:
        r = 0.5
    return r

def walk_exit(side, i, cl, h, l, slp, tpp, max_hold, gate_l, gate_s, scale, use_tp, loss_ext=0, ext_floor=0.0):
    """模拟一笔持仓的逐bar出场. 返回(exit_price, exit_bar_offset)."""
    entry = cl[i]
    peak = 0.0
    n = len(cl)
    hard = i + max_hold * (1 + loss_ext) if loss_ext else i + max_hold
    for j in range(i + 1, min(hard + 1, n)):
        # [亏损不超时规则] 到达原超时点时: 盈利→按超时平; 亏损→跳过超时继续持有(SL兜底)
        if loss_ext and j - i >= max_hold:
            cur = (cl[j] / entry - 1) * 100 if side == 'buy' else (1 - cl[j] / entry) * 100
            if cur < ext_floor:
                continue
            return cl[j], j - i
        if side == 'buy':
            # 1. SL 优先(保守: 先查止损)
            if l[j] <= slp:
                return slp, j - i
            # 2. TP
            if use_tp and h[j] >= tpp:
                return tpp, j - i
            # 3. DD: 峰值用bar内最高, 当前用收盘(近似)
            peak = max(peak, (h[j] / entry - 1) * 100)
            cur = (cl[j] / entry - 1) * 100
            gate = gate_l if gate_l is not None else None
            ratio = dd_exit(peak, gate, scale)
            if ratio > 0 and peak > 0 and (peak - cur) / peak >= ratio:
                return cl[j], j - i
        else:
            if h[j] >= slp:
                return slp, j - i
            if use_tp and l[j] <= tpp:
                return tpp, j - i
            peak = max(peak, (1 - l[j] / entry) * 100)
            cur = (1 - cl[j] / entry) * 100
            gate = gate_s if gate_s is not None else None
            ratio = dd_exit(peak, gate, scale)
            if ratio > 0 and peak > 0 and (peak - cur) / peak >= ratio:
                return cl[j], j - i
    return cl[min(i + max_hold, n - 1)], min(max_hold, n - 1 - i)

def eval_sym(sym):
    seg = raw5m.get(sym)
    if not seg:
        return []
    ts_full = np.asarray(seg['ts'], int)
    if len(ts_full) < 200:
        return []
    mask = (ts_full >= OOS_START) & (ts_full < OOS_END)
    vi = np.where(mask)[0]
    if len(vi) < 80:
        return []
    arrs = {k: np.asarray(v) for k, v in seg.items()}
    seg2 = {}
    for k, arr in arrs.items():
        if arr.ndim == 0:
            continue
        seg2[k] = arr[vi[0]:vi[-1] + 1].tolist()
    cl = np.array(seg2['c'], float); h = np.array(seg2['h'], float); l = np.array(seg2['l'], float)
    ap = mv.calc_atr_pct(h, l, cl, 14)
    mv.MOM_DIMS = 5; mv.STRUCT_DIMS = 0; mv.FUND_DIMS = 0; mv.OI_DIMS = 0
    feat = mv.feat41(seg2, c1h.get(sym), c4h.get(sym), sym=sym)
    if feat is None or len(feat) == 0:
        return []
    probs = proba.predict_proba(feat)
    ts_arr = np.asarray(seg2['ts'], int)
    out = []
    for i in range(len(cl) - 1):
        lp, sp, hp = probs[i, 0], probs[i, 1], probs[i, 2]
        thr = 0.50
        atr_v = ap[i] if i < len(ap) else 1.0
        if atr_v > 1.5:
            thr += 0.05
        if hp > 0.90:
            continue
        longP = (lp >= thr) and (lp >= sp) and (lp >= hp)
        shortP = (sp >= thr) and (sp >= lp) and (sp >= hp)
        if not longP and not shortP:
            continue
        side = 'buy' if longP else 'sell'
        conf = max(lp, sp)
        sl_mult = 12.0 if conf > 0.7 else 10.0 if conf > 0.55 else 8.0 if conf > 0.4 else 6.0
        tp_pct = min(max(atr_v * mv.TP_MULT, 2.0), mv.SL_CAP)
        if atr_v > 3.0: max_hold = 6
        elif atr_v > 2.0: max_hold = 10
        elif atr_v > 1.0: max_hold = 18
        else: max_hold = 30
        entry = cl[i]
        # 每场景独立 SL(SL_CAP 可收紧), TP 统一
        res = []
        for name, gl, gs, scale, use_tp, sl_cap, lext, efloor in SCEN:
            sl_pct_s = min(max(atr_v * sl_mult, mv.SL_FLOOR), sl_cap)
            if side == 'buy':
                slp = entry * (1 - sl_pct_s / 100); tpp = entry * (1 + tp_pct / 100)
            else:
                slp = entry * (1 + sl_pct_s / 100); tpp = entry * (1 - tp_pct / 100)
            xp, _ = walk_exit(side, i, cl, h, l, slp, tpp, max_hold, gl, gs, scale, use_tp, lext, efloor)
            pnl = (xp / entry - 1) * 100 - mv.FEE_PCT if side == 'buy' else (1 - xp / entry) * 100 - mv.FEE_PCT
            res.append(pnl)
        ets = int(ts_arr[i])
        j4 = int(np.searchsorted(np.asarray(c4h[sym]['ts'], int), ets, side='right') - 1) if sym in c4h else -1
        h4mom = (np.asarray(c4h[sym]['c'], float)[j4] / np.asarray(c4h[sym]['c'], float)[j4 - 2] - 1) * 100 if j4 >= 2 else 0.0
        out.append((sym, side, res, h4mom))
    return out

t0 = time.time()
trades = []
with ThreadPoolExecutor(max_workers=32) as ex:
    for r in ex.map(eval_sym, sorted(raw5m.keys())):
        trades.extend(r)
print(f"采样完成: {len(trades)} 笔, 耗时{time.time()-t0:.0f}s\n")

print(f"{'场景':<24}{'交易':>9}{'PF':>8}{'EV/笔':>8}{'WR%':>7}{'均盈%':>8}{'均亏%':>8}{'赔率':>7}{'总盈亏':>10}")
for si, (name, *_ ) in enumerate(SCEN):
    pn = np.array([t[2][si] for t in trades])
    w, l = pn[pn > 0], pn[pn <= 0]
    pf = w.sum() / abs(l.sum()) if l.sum() != 0 else float('inf')
    aw = w.mean() if len(w) else 0
    al = l.mean() if len(l) else 0
    ratio = abs(aw / al) if al else 0
    print(f"{name:<22}{len(pn):>9}{pf:>8.3f}{pn.mean():>8.3f}{(pn>0).mean()*100:>7.1f}{aw:>8.2f}{al:>8.2f}{ratio:>7.2f}{pn.sum():>10.0f}")

# 赢单分布: 各场景下 +2% 以上的大赢单数量 (DD 是否扼杀大赢)
print("\n大赢单保留情况(+2%以上笔数):")
for si, (name, *_ ) in enumerate(SCEN):
    pn = np.array([t[2][si] for t in trades])
    print(f"  {name:<22} {(pn>2).sum():>6} 笔")
