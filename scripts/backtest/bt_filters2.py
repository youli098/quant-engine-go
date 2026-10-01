# -*- coding: utf-8 -*-
"""
LR 空头过滤器回测 — 6 臂对照, 严格对齐 quant-engine-go-v2-refactor 实盘参数
  入场: p_long < 0.30 (model_pack_mtf7b.json thresholds.short_p_long), 信号bar收盘价入场
  出场: SL% = min(SLAtr(8)×ATR14%, SLCapPct(8)) → 强平收窄 clampSLTarget(liqDist)
        TP% = TPAtr(16)×ATR14% (无上限)   [signal/lr_router.go:154-159, pack: sl_atr=8,sl_cap=8,tp_atr=16]
  强平收窄: liqDist=(1/lev−mmr)×100; SL=min(SL, max(0.95×liqDist, min(0.2,0.9×liqDist)))
        [trade/executor.go:230-276]
  超时: 72根5m = 360min 硬平 [pack execution.max_hold_min=360]
  同bar SL/TP 双触发按先SL(保守)。成本双口径: 0.10%(实测) / 0.2132%(包cost_bp=21.32)。
用法: python scripts/backtest/bt_filters2.py
路径: BT_CACHE 指向 bt_build_cache.py 产出的 mmap 缓存 (默认 <本脚本目录>/btcache)
      BT_OUT   报告输出目录 (默认 <本脚本目录>)
"""
import os
os.environ.setdefault('OPENBLAS_NUM_THREADS', '1')
os.environ.setdefault('OMP_NUM_THREADS', '1')
os.environ.setdefault('MKL_NUM_THREADS', '1')
import numpy as np, datetime, time
from concurrent.futures import ProcessPoolExecutor

_HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.environ.get('BT_CACHE', os.path.join(_HERE, 'btcache'))
OUT   = os.environ.get('BT_OUT', _HERE)

THR      = 0.30
THR_UP   = 0.15          # 双涨裁判(BTC30d 与 本币30d 双涨才收紧): p<0.15 才开, conf>0.85 严格>(不含边界)。
                         # 对齐实盘 lr_short pickThr thr_up=0.15 (configs/config.flex.json), 非单看池涨regime (2026-10-01)
SL_ATR   = 8.0
SL_CAP   = 8.0
TP_ATR   = 16.0          # exp179 预注册验证口径(TP12已否决), 2026-09-30 定版
HOLD_BARS= 72            # 360min / 5m
LEV, MMR = 10.0, 0.005   # 主口径: pack execution.lev=10; mmr 主流币 tier1≈0.5%
NIGHT    = set(range(23, 24)) | set(range(0, 6))   # 23:00-06:00 CST 禁空窗口
DAY_SESS = set(range(6, 22))                       # 昼 06:00-22:00 (报告口径)
COSTS    = {'10bp': 0.10, '21.32bp': 0.2132}

ARMS = {
    'BASE':        dict(night=False, mom_hi=None,          chase=None),
    'A_night':     dict(night=True,  mom_hi=None,          chase=None),
    'B_momhi3':    dict(night=False, mom_hi=('pre6h', .03),chase=None),
    'C_AB':        dict(night=True,  mom_hi=('pre6h', .03),chase=None),
    'D_chase':     dict(night=False, mom_hi=None,          chase=('pre6h', 0.0, 0.05)),
    'E_Dnight':    dict(night=True,  mom_hi=None,          chase=('pre6h', 0.0, 0.05)),
    'B2h_momhi3':  dict(night=False, mom_hi=('pre2h', .03),chase=None),
    'B24h_momhi3': dict(night=False, mom_hi=('pre24h', .03),chase=None),
    'D2h_chase':   dict(night=False, mom_hi=None,          chase=('pre2h', 0.0, 0.05)),
    'D_mom_only':  dict(night=False, mom_hi=None,          chase=('pre6h', 0.0, None)),
    'D_drop_only': dict(night=False, mom_hi=None,          chase=(None, None, 0.05)),
}
MAIN_ARMS = ['BASE', 'A_night', 'B_momhi3', 'C_AB', 'D_chase', 'E_Dnight']
SENS_ARMS = ['B2h_momhi3', 'B24h_momhi3', 'D2h_chase', 'D_mom_only', 'D_drop_only']
SENS_LIQ  = {'liq_mmr2': dict(lev=10.0, mmr=0.02), 'liq_lev15': dict(lev=15.0, mmr=0.01), 'liq_newcap': dict(lev=10.0, mmr=0.005, newcap=True)}
ALL_KEYS  = MAIN_ARMS + SENS_ARMS + list(SENS_LIQ)

def clamp_sl(sl, lev, mmr):
    liq = (1.0 / lev - mmr) * 100.0
    if liq <= 0:
        return 0.5
    target = liq * 0.95
    mn = min(0.2, liq * 0.9)
    if target < mn:
        target = mn
    return min(sl, target)

def clamp_sl_newcap(sl, liq, mmr):
    """镜像 trade/sl_liq_assert.go slSafetyCap: SL<=0.85x(liqDist-max(2mmr,15%liqDist)), 只收紧"""
    buf = max(mmr * 2 * 100, liq * 0.15)
    cap = 0.85 * (liq - buf)
    if cap < 0.2:
        cap = 0.2
    return min(sl, cap)

def new_stats():
    return dict(pnls=[], d=[], n22=[], n23=[], mompos=[], momneg=[],
                n23pos=[], n23neg=[],
                sl=0, tp=0, to=0, hold=0)

def run_chunk(task):
    pv_key, s0, s1, hours = task
    H  = np.load(os.path.join(CACHE, 'H.npy'), mmap_mode='r')
    L  = np.load(os.path.join(CACHE, 'L.npy'), mmap_mode='r')
    CL = np.load(os.path.join(CACHE, 'CL.npy'), mmap_mode='r')
    ATR= np.load(os.path.join(CACHE, 'ATR.npy'), mmap_mode='r')
    OK = np.load(os.path.join(CACHE, 'OK.npy'), mmap_mode='r')
    PV = np.load(os.path.join(CACHE, 'PV_lrshort.npy' if pv_key == 'lrshort' else 'PV.npy'), mmap_mode='r')
    nb = CL.shape[0]
    res = {k: new_stats() for k in ALL_KEYS}
    for s in range(s0, s1):
        c = np.asarray(CL[:, s], dtype=np.float64)
        h = np.asarray(H[:, s], dtype=np.float64)
        l = np.asarray(L[:, s], dtype=np.float64)
        a = np.asarray(ATR[:, s], dtype=np.float64)
        pv = np.asarray(PV[:, s], dtype=np.float64)
        ok = np.asarray(OK[:, s])
        if not ok.any():
            continue
        with np.errstate(divide='ignore', invalid='ignore'):
            atr_pct = np.where(c > 0, a / c * 100.0, np.nan)
            mom = {w: c / np.roll(c, w) - 1.0 for w in (24, 72, 288)}
        for w in (24, 72, 288):
            mom[w][:w] = np.nan
        valid = ok & np.isfinite(pv) & np.isfinite(c) & (c > 0)
        entries = np.where(valid & (pv < THR))[0]
        i = 0
        while i < len(entries):
            e = int(entries[i])
            m2, m6, m24 = mom[24][e], mom[72][e], mom[288][e]
            hour = int(hours[e])
            blocks = {}
            for k in ALL_KEYS:
                cfg = dict(night=False, mom_hi=None, chase=None) if k in SENS_LIQ else ARMS[k]
                skip = False
                if cfg['night'] and hour in NIGHT:
                    skip = True
                if not skip and cfg['mom_hi']:
                    w, thr = cfg['mom_hi']
                    mv = {'pre2h': m2, 'pre6h': m6, 'pre24h': m24}[w]
                    if np.isfinite(mv) and mv > thr:
                        skip = True
                if not skip and cfg['chase']:
                    w, mthr, dthr = cfg['chase']
                    if w is not None:
                        mv = {'pre2h': m2, 'pre6h': m6, 'pre24h': m24}[w]
                        if np.isfinite(mv) and mv <= mthr:
                            skip = True
                    if not skip and dthr is not None and np.isfinite(m24) and (-m24) > dthr:
                        skip = True
                blocks[k] = skip
            if all(blocks.values()):
                i += 1
                continue
            px = float(c[e]); atr_e = float(atr_pct[e])
            if not np.isfinite(atr_e) or atr_e <= 0 or px <= 0:
                i += 1
                continue
            end = min(e + HOLD_BARS, nb - 1)
            for k in ALL_KEYS:
                if blocks[k]:
                    continue
                if k in SENS_LIQ:
                    lev, mmr = SENS_LIQ[k]['lev'], SENS_LIQ[k]['mmr']
                    newcap = SENS_LIQ[k].get('newcap', False)
                else:
                    lev, mmr = LEV, MMR
                    newcap = False
                sl_pct = min(SL_ATR * atr_e, SL_CAP)
                sl_pct = clamp_sl(sl_pct, lev, mmr)
                if newcap:
                    sl_pct = clamp_sl_newcap(sl_pct, (1.0 / lev - mmr) * 100.0, mmr)
                tp_pct = TP_ATR * atr_e
                sl_px = px * (1 + sl_pct / 100.0)
                tp_px = px * (1 - tp_pct / 100.0)
                exit_bar, exit_px, reason = end, float(c[end]), 'TIMEOUT'
                for j in range(e + 1, end + 1):
                    hj, lj = h[j], l[j]
                    if np.isfinite(hj) and hj >= sl_px:   # 同bar双触发按SL(保守)
                        exit_bar, exit_px, reason = j, sl_px, 'SL'
                        break
                    if np.isfinite(lj) and lj <= tp_px:
                        exit_bar, exit_px, reason = j, tp_px, 'TP'
                        break
                if not np.isfinite(exit_px) or exit_px <= 0:
                    continue
                pnl = (px - exit_px) / px * 100.0  # 空头, 未计费(%名义)
                st = res[k]
                st['pnls'].append(pnl)
                st['hold'] += exit_bar - e
                st['sl'] += reason == 'SL'; st['tp'] += reason == 'TP'; st['to'] += reason == 'TIMEOUT'
                (st['d'] if hour in DAY_SESS else st['n22']).append(pnl)
                mpos = np.isfinite(m6) and m6 > 0
                if hour in NIGHT:
                    st['n23'].append(pnl)
                    (st['n23pos'] if mpos else st['n23neg']).append(pnl)
                (st['mompos'] if mpos else st['momneg']).append(pnl)
            while i < len(entries) and entries[i] <= end:
                i += 1
    return pv_key, res

def merge(agg, res):
    for k, st in res.items():
        t = agg.setdefault(k, new_stats())
        for f in ('pnls', 'd', 'n22', 'n23', 'mompos', 'momneg', 'n23pos', 'n23neg'):
            t[f].extend(st[f])
        for f in ('sl', 'tp', 'to', 'hold'):
            t[f] += st[f]

def net_pnl(pnls, cost):
    return sum(pnls) - len(pnls) * cost

def pf(pnls, cost):
    gp = sum(p - cost for p in pnls if p > cost)
    gn = -sum(p - cost for p in pnls if p < cost)
    return float('inf') if gn == 0 else gp / gn

def wr(pnls, cost):
    return 0.0 if not pnls else 100.0 * sum(1 for p in pnls if p > cost) / len(pnls)

def fmt_row(k, st):
    pn = st['pnls']; n = len(pn)
    if n == 0:
        return '%-14s n=0' % k
    return '%-14s %5d %6.1f%% %6.2f %+9.2f%% %+9.2f%%  %d/%d/%d  平%.1f根' % (
        k, n, wr(pn, COSTS['21.32bp']), pf(pn, COSTS['21.32bp']),
        net_pnl(pn, COSTS['10bp']), net_pnl(pn, COSTS['21.32bp']),
        st['sl'], st['tp'], st['to'], st['hold'] / max(n, 1))

def fmt_sess(k, st, cost):
    def blk(pn):
        return '%4d笔/%+7.2f%%' % (len(pn), net_pnl(pn, cost))
    return ('%-14s | 昼06-22 %s | 夜22-06 %s | 其中23-06 %s | pre6h>0 %s | pre6h<=0 %s | 23-06且pre6h>0 %s | 23-06且pre6h<=0 %s' % (
        k, blk(st['d']), blk(st['n22']), blk(st['n23']), blk(st['mompos']), blk(st['momneg']),
        blk(st['n23pos']), blk(st['n23neg'])))

def main():
    t0 = time.time()
    tl = np.load(os.path.join(CACHE, 'timeline.npy'))
    syms = np.load(os.path.join(CACHE, 'syms.npy'))
    hours = np.array([datetime.datetime.fromtimestamp(t / 1000).hour for t in tl], dtype=np.int8)
    ns = len(syms)
    lines = []
    def P(s=''):
        print(s); lines.append(s)
    P('数据窗: %s -> %s  bars=%d syms=%d' % (
        datetime.datetime.fromtimestamp(tl[0] / 1000), datetime.datetime.fromtimestamp(tl[-1] / 1000), len(tl), ns))
    P('参数: THR=%.2f SL=min(%.0f*ATR%%,%.0f) TP=%.0f*ATR%% HOLD=%dbar(360min) lev=%.0f mmr=%.1f%% 同bar双触发先SL' % (
        THR, SL_ATR, SL_CAP, TP_ATR, HOLD_BARS, LEV, MMR * 100))
    nchunk = 24
    bounds = [(i * ns // nchunk, (i + 1) * ns // nchunk) for i in range(nchunk) if (i + 1) * ns // nchunk > i * ns // nchunk]
    tasks = [(pk, a, b, hours) for pk in ('lrshort', 'mtf7b') for (a, b) in bounds]
    out = {}
    with ProcessPoolExecutor(max_workers=12) as ex:
        for pk, res in ex.map(run_chunk, tasks):
            merge(out.setdefault(pk, {}), res)
    for pk in ('lrshort', 'mtf7b'):
        P('\n================ PV 源: %s ================' % pk)
        P('【对比表】胜率/PF/净盈亏=费后21.32bp口径(净盈亏另列10bp); 全部为空单(LR只出空, 多/空=0/100%)')
        P('%-14s %5s %7s %7s %10s %10s  %-13s' % ('臂', '笔数', '胜率', 'PF', '净盈亏10bp', '净盈亏21bp', '出场SL/TP/TO'))
        for k in MAIN_ARMS:
            P(fmt_row(k, out[pk][k]))
        base = out[pk]['BASE']['pnls']
        P('-- 相比 BASE 增减 (费后21.32bp) --')
        for k in MAIN_ARMS[1:]:
            pn = out[pk][k]['pnls']
            P('%-14s dN=%+d  dNet=%+.2f%%  dWin=%+.1fpct' % (
                k, len(pn) - len(base), net_pnl(pn, COSTS['21.32bp']) - net_pnl(base, COSTS['21.32bp']),
                wr(pn, COSTS['21.32bp']) - wr(base, COSTS['21.32bp'])))
        P('-- 变体臂(对照) --')
        for k in SENS_ARMS:
            P(fmt_row(k, out[pk][k]))
        P('-- 强平收窄敏感性 (仅BASE, liq夹取变严) --')
        for k in SENS_LIQ:
            P(fmt_row(k, out[pk][k]))
        P('-- 分时段明细 (费后21.32bp; 昼06-22 / 夜22-06 / 23-06过滤窗 / pre6h动量符号) --')
        for k in MAIN_ARMS:
            P(fmt_sess(k, out[pk][k], COSTS['21.32bp']))
        P('-- BASE 出场构成 --')
        st = out[pk]['BASE']
        P('SL=%d TP=%d TIMEOUT=%d  avgHold=%.1f bars' % (st['sl'], st['tp'], st['to'], st['hold'] / max(len(st['pnls']), 1)))
    P('\ntotal %.1fs' % (time.time() - t0))
    open(os.path.join(OUT, 'bt_filters2_report.txt'), 'w', encoding='utf-8').write('\n'.join(lines))

if __name__ == '__main__':
    main()
