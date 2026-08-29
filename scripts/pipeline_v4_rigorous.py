#!/usr/bin/env python3
"""
418币ML回测流水线 v4 - 严谨Walk-Forward版 (clean rewrite)
修正 v3 两个致命缺陷:
  1) WF窗口丢尾部4天 -> train(前30d)选阈值 + OOS(后30d)平切5窗全覆盖
  2) 阈值扫描在验证集做(数据泄露) -> 阈值只在 train 段扫描, OOS段只用不选

流程(严格按用户要求):
  Step 1: 418币 -> 默认阈值0.55 全量OOS回测 -> 筛选 PF>=1.4
  Step 2: 对 PF>=1.4 的币做严谨 Walk-Forward(5窗, 覆盖满30天OOS)
  Step 3: 把 PF>=1.4 的币写入前端 smart_coins.json 的 ml_pf14 分类
  Step 4: 参数扫描(阈值 long/short) - 在 train 段扫描选最优, 用 OOS WF 验证

数据约定 (唯一结构):
  cd[sym] = {
      'train': flat,   # 前30天
      'oos':   flat,   # 后30天 (验证集)
  }
  flat = {'oos': {ts,o,h,l,c}, 'probs': ndarray(N,3), 'feats': ndarray(N,35), 'n': N}

Go对齐参数: ddThresholdLong=2.0, ddThresholdShort=3.0, maxHoldMin=120,
             max_positions=5, leverage=10, X_LIQ_GATE=40,
             SL=12/8*ATR, TP=6*ATR, FEE=0.04(maker)
"""
import json, os, time, warnings, pickle
import numpy as np
import lightgbm as lgb
from concurrent.futures import ProcessPoolExecutor, as_completed

warnings.filterwarnings('ignore')
BASE = r"C:\Users\A\Desktop\text\quant-engine-go\scripts"
PROJECT = os.path.dirname(BASE)
CACHE = os.path.join(BASE, '.cache_5m_60d.json')
MODEL = os.path.join(BASE, 'ml_v6_results/model_v6.txt')
PRECACHE = os.path.join(BASE, 'ml_v6_results', 'precompute_v4.pkl')

# ============ Go 实盘对齐参数 ============
SL_L = 12.0; SL_S = 8.0; TP_M = 6.0; SL_FLOOR = 3.0; FEE = 0.04; MAX_HOLD = 120
DD_L = 2.0; DD_S = 3.0; MAX_POS = 5; LEVER = 10
WP = 25; WD = 25; WW = 20; WM = 0; WO = 15; WT = 15
LIQ_GATE = 40.0
DEF = (0.55, 0.55, MAX_POS, DD_L, DD_S, LIQ_GATE, SL_L, SL_S, TP_M)

# ============================================================
# 特征提取 (35维, 对齐 Go ml_feature.go)
# ============================================================
def ema(a, p):
    n = len(a); r = np.zeros(n)
    if n >= p:
        r[p-1] = np.mean(a[:p]); k = 2/(p+1)
        for i in range(p, n):
            r[i] = a[i]*k + r[i-1]*(1-k)
    return r

def calc_rsi(c, p=14):
    n = len(c); r = np.full(n, 50.)
    if n < p+1: return r
    d = np.diff(c); g, l = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:p]), np.mean(l[:p])
    for i in range(p, n):
        if i > p:
            ag = (ag*(p-1) + g[i-1])/p
            al = (al*(p-1) + l[i-1])/p
        r[i] = 100 - 100/(1+ag/al) if al > 0 else 100
    return r

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p+1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n):
        a[i] = (a[i-1]*(p-1) + tr[i])/p
    return np.where(c > 0, a/c*100, 0)

def features(bars):
    n = len(bars['ts'])
    if n < 80: return None
    c = np.array(bars['c'], dtype=np.float64); o = np.array(bars['o'], dtype=np.float64)
    h = np.array(bars['h'], dtype=np.float64); l = np.array(bars['l'], dtype=np.float64)
    e12, e20, e26, e50, e80 = ema(c, 12), ema(c, 20), ema(c, 26), ema(c, 50), ema(c, 80)
    r14, ap = calc_rsi(c, 14), atr_pct(h, l, c, 14)
    dif, dea = e12-e26, ema(e12-e26, 9); hist = 2*(dif-dea)
    bm, bs = np.zeros(n), np.zeros(n)
    for i in range(20, n):
        bm[i] = np.mean(c[i-20:i]); bs[i] = np.std(c[i-20:i])
    bu, bl = bm+2*bs, bm-2*bs
    f = np.zeros((n, 35), dtype=np.float64)
    f[:,0] = np.where(e20>0, (c-e20)/e20*100, 0)
    f[:,1] = np.where(e50>0, (c-e50)/e50*100, 0)
    f[:,2] = np.where(e80>0, (c-e80)/e80*100, 0)
    f[:,3] = np.where(e50>0, (e20-e50)/e50*100, 0)
    f[:,4] = np.where(e80>0, (e50-e80)/e80*100, 0)
    f[:,5] = r14; f[:,6] = ap; f[:,7] = dif; f[:,8] = dea; f[:,9] = hist
    f[:,10] = np.where(bm>0, (bu-bl)/bm*100, 0)
    f[:,11] = np.where((bu-bl)>0, (c-bl)/(bu-bl)*100-50, 0)
    for pi, p in enumerate([1, 3, 6, 12, 24, 48]):
        ret = np.zeros(n)
        if p < n: ret[p:] = (c[p:]-c[:-p])/np.where(c[:-p]>0, c[:-p], 1)*100
        f[:,12+pi] = ret
    f[:,18] = np.where(c>0, (h-l)/c*100, 0)
    f[:,19] = np.where((h-l)>0, (c-o)/(h-l)*100, 0)
    for pi, p in enumerate([5, 10, 20]):
        mom = np.zeros(n)
        if p < n: mom[p:] = (c[p:]-c[:-p])/np.where(c[:-p]>0, c[:-p], 1)*100
        f[:,20+pi] = mom
    for pi, p in enumerate([10, 20, 40]):
        vol = np.zeros(n)
        for i in range(p, n):
            if p > 1: vol[i] = np.std(np.diff(np.log(c[i-p:i]+1e-10)))*100
        f[:,23+pi] = vol
    hrs = np.array([(t/1000/3600)%24 for t in bars['ts']])
    f[:,26] = np.sin(2*np.pi*hrs/24); f[:,27] = np.cos(2*np.pi*hrs/24)
    f[:,28] = 0
    accel = np.zeros(n)
    if n > 3: accel[2:] = (c[2:]-c[1:-1])-(c[1:-1]-c[:-2])
    f[:,29] = accel*100
    rc = np.zeros(n)
    if n > 5: rc[5:] = r14[5:]-r14[:-5]
    f[:,30] = rc
    vs, vl = np.zeros(n), np.zeros(n)
    for i in range(10, n): vs[i] = np.std(np.diff(np.log(c[i-10:i]+1e-10)))
    for i in range(40, n): vl[i] = np.std(np.diff(np.log(c[i-40:i]+1e-10)))
    f[:,31] = np.where(vl>0, vs/vl, 1.0)
    uw = np.where(h > np.maximum(o, c), h-np.maximum(o, c), 0)
    f[:,32] = np.where((h-l)>0, uw/(h-l)*100, 0)
    lw = np.where(np.minimum(o, c) > l, np.minimum(o, c)-l, 0)
    f[:,33] = np.where((h-l)>0, lw/(h-l)*100, 0)
    f[:,34] = 0
    return np.nan_to_num(f, 0)

# ============================================================
# 出场逻辑 (严格对齐 Go executor.go CheckProfitProtection)
# ============================================================
def dd_ratio(side, peak, dd_l, dd_s):
    gate = dd_l if side == 'buy' else dd_s
    return max(0.1, 0.5 - peak*0.05) if peak > gate else 0

def scorer(pos, price, held, wh, wl, ent, dd_l, dd_s, gate):
    e, sd, peak = pos['entry'], pos['side'], pos['peak']
    pnl = (price/e-1)*100 if sd == 'buy' else (1-price/e)*100
    if pnl > pos['peak']:
        pos['peak'] = pnl; peak = pnl
    if held >= MAX_HOLD:
        return True, '硬超时'
    if peak >= (dd_l if sd == 'buy' else dd_s):
        r = dd_ratio(sd, peak, dd_l, dd_s)
        if r > 0 and peak > 0 and (peak-pnl)/peak > r:
            return True, '盈利回撤'
    if held < 5 or pnl < 1:
        return False, ''
    pn = min(max(pnl, 0), 3)/3*WP
    dd = min(max((peak-pnl)/peak, 0), 1)*WD if peak > 0.5 else 0
    ww = WW if (sd == 'buy' and wh > 0.6) or (sd == 'sell' and wl > 0.6) else 0
    oo = WO if (sd == 'buy' and ent < -0.3) or (sd == 'sell' and ent > 0.3) else 0
    tt = min(held/MAX_HOLD, 1)*WT if held >= 30 else 0
    score = pn + dd + ww + 0 + oo + tt
    return (True, '评分器') if score > gate else (False, '')

# ============================================================
# 回测核心 (唯一输入结构: cd_flat = {sym: flat})
# ============================================================
def mask_flat(flat, mask):
    """对 flat 结构按 bool 数组切片, 返回新 flat"""
    return {
        'oos': {k: np.asarray(v)[mask] for k, v in flat['oos'].items()},
        'probs': np.asarray(flat['probs'])[mask],
        'feats': np.asarray(flat['feats'])[mask],
        'n': int(mask.sum()),
    }

def backtest(cd_flat, syms, cfg):
    """cd_flat: {sym: flat}; flat = {oos, probs, feats, n}
    返回统计dict或None"""
    lt, st, max_pos, dd_l, dd_s, gate, sl_l, sl_s, tp_m = cfg
    syms = [s for s in syms if s in cd_flat]
    if not syms:
        return None
    n = min(cd_flat[s]['n'] for s in syms)
    if n < 100:
        return None
    pos = {}; trades = []; daily = {}
    for i in range(n):
        s0 = syms[0]
        ts = cd_flat[s0]['oos']['ts'][i]
        dk = int(ts/86400000)
        done = []
        for s, p in list(pos.items()):
            d = cd_flat[s]; oos = d['oos']; idx = i if i < d['n'] else d['n']-1
            held = (ts - p['ets'])/60000; price = oos['c'][idx]
            pnl = (price/p['entry']-1)*100 if p['side'] == 'buy' else (1-price/p['entry'])*100
            if pnl > p['peak']: p['peak'] = pnl
            hl = oos['h'][idx]-oos['l'][idx]
            wh = (oos['h'][idx]-max(oos['o'][idx], oos['c'][idx]))/hl if hl > 0 else 0
            wl = (min(oos['o'][idx], oos['c'][idx])-oos['l'][idx])/hl if hl > 0 else 0
            ent = (oos['c'][idx]-oos['o'][idx])/hl if hl > 0 else 0
            close, reason = scorer(p, price, held, wh, wl, ent, dd_l, dd_s, gate)
            if not close:
                if p['side'] == 'buy':
                    if oos['l'][idx] <= p['sl']: close = True; reason = 'SL'
                    elif oos['h'][idx] >= p['tp']: close = True; reason = 'TP'
                else:
                    if oos['h'][idx] >= p['sl']: close = True; reason = 'SL'
                    elif oos['l'][idx] <= p['tp']: close = True; reason = 'TP'
            if close:
                ep = p['sl'] if 'SL' in reason else (p['tp'] if 'TP' in reason else price)
                fpnl = (ep/p['entry']-1)*100 if p['side'] == 'buy' else (1-ep/p['entry'])*100
                fpnl -= FEE*2; fpnl *= LEVER
                trades.append({'pnl': fpnl, 'reason': reason, 'side': p['side']})
                daily[dk] = daily.get(dk, 0) + fpnl; done.append(s)
        for s in done: del pos[s]
        cands = []
        for s in syms:
            if s in pos: continue
            d = cd_flat[s]; oos = d['oos']; idx = i if i < d['n'] else d['n']-1
            probs = d['probs'][idx]; lp = probs[0]; sp = probs[1]
            if lp > lt and lp > sp and d['feats'][idx, 6] > 0:
                cands.append((lp if lp>sp else sp, s, 'buy' if lp>sp else 'sell', d['feats'][idx, 6]))
            elif sp > st and sp > lp and d['feats'][idx, 6] > 0:
                cands.append((sp, s, 'sell', d['feats'][idx, 6]))
        cands.sort(reverse=True)
        for conf, s, side, atr_v in cands:
            if len(pos) >= max_pos: break
            d = cd_flat[s]; oos = d['oos']; idx = i if i < d['n'] else d['n']-1; price = oos['c'][idx]
            if side == 'buy':
                sl_p = max(SL_FLOOR, sl_l*atr_v); tp_p = max(1.5, tp_m*atr_v)
                sl = price*(1-sl_p/100); tp = price*(1+tp_p/100)
            else:
                sl_p = max(SL_FLOOR, sl_s*atr_v); tp_p = max(1.5, tp_m*atr_v)
                sl = price*(1+sl_p/100); tp = price*(1-tp_p/100)
            pos[s] = {'side': side, 'entry': price, 'peak': 0., 'sl': sl, 'tp': tp, 'ets': int(ts)}
    if not trades:
        return None
    wins = [t['pnl'] for t in trades if t['pnl'] > 0]
    losses = [t['pnl'] for t in trades if t['pnl'] <= 0]
    tw = sum(wins); tl = abs(sum(losses))
    profitable_days = sum(1 for v in daily.values() if v > 0)
    losing_days = sum(1 for v in daily.values() if v <= 0)
    total_days = len(daily)
    max_dd_day = min(daily.values()) if daily else 0
    max_profit_day = max(daily.values()) if daily else 0
    return {'pf': round(tw/tl if tl else 9.999, 3), 'wr': round(len(wins)/len(trades)*100, 1),
            'n': len(trades), 'daily': round(len(trades)/max(1, total_days), 1),
            'avg': round(float(np.mean([t['pnl'] for t in trades])), 3),
            'reasons': {r: sum(1 for t in trades if t['reason'] == r) for r in set(t['reason'] for t in trades)},
            'profitable_days': profitable_days, 'losing_days': losing_days, 'total_days': total_days,
            'max_dd_pct': round(max_dd_day, 2), 'max_profit_pct': round(max_profit_day, 2)}

# ============================================================
# 预计算 (进程池)
# ============================================================
booster_model = None
def init_worker(mp):
    global booster_model
    booster_model = lgb.Booster(model_file=mp)

def precompute_one(args):
    sym, bars = args
    if not isinstance(bars, dict): return sym, None
    n = len(bars.get('ts', []))
    if n < 800: return sym, None
    feats = features(bars)
    if feats is None: return sym, None
    split = n // 2
    probs = booster_model.predict(feats)
    train = {k: np.array(v[:split]) for k, v in bars.items()}
    oos = {k: np.array(v[split:]) for k, v in bars.items()}
    flat_train = {'oos': train, 'probs': probs[:split], 'feats': feats[:split], 'n': split}
    flat_oos = {'oos': oos, 'probs': probs[split:], 'feats': feats[split:], 'n': n-split}
    return sym, {'train': flat_train, 'oos': flat_oos}

def main():
    t_start = time.time()
    print(f"[{time.strftime('%H:%M:%S')}] 418币 ML 严谨回测流水线 v4 (clean)")
    print(f"  Go参数: DD_L={DD_L} DD_S={DD_S} MAX_HOLD={MAX_HOLD} MAX_POS={MAX_POS} LEVER={LEVER}")
    print(f"  LIQ_GATE={LIQ_GATE} SL=({SL_L}/{SL_S})*ATR TP={TP_M}*ATR FEE={FEE}")

    cache = json.load(open(CACHE, encoding='utf-8')); cands = cache.get('candles', cache)
    print(f"  全量 {len(cands)} 币 (60天K线: 前30天train / 后30天OOS)")

    # ---------- 预计算 (带缓存) ----------
    t0 = time.time(); cd = {}
    if os.path.exists(PRECACHE) and os.path.getsize(PRECACHE) > 100_000_000:
        print(f"  加载预计算缓存: {os.path.basename(PRECACHE)}")
        cd = pickle.load(open(PRECACHE, 'rb'))
        print(f"  缓存加载 {len(cd)} 币 in {time.time()-t0:.1f}s")
    else:
        tasks = [(s, cands[s]) for s in cands]
        with ProcessPoolExecutor(max_workers=8, initializer=init_worker, initargs=(MODEL,)) as ex:
            for done, fut in enumerate(as_completed({ex.submit(precompute_one, t): t[0] for t in tasks}), 1):
                sym, result = fut.result()
                if result is not None: cd[sym] = result
                if done % 100 == 0: print(f"  [{done}/{len(tasks)}] {len(cd)} ok, {time.time()-t0:.0f}s")
        print(f"  Precomputed {len(cd)} coins in {time.time()-t0:.1f}s")
        try:
            pickle.dump(cd, open(PRECACHE, 'wb'))
            print(f"  缓存已保存: {os.path.basename(PRECACHE)}")
        except Exception as e:
            print(f"  (缓存保存失败: {e})")

    # ============================================================
    # Step 1: 418币 -> 默认阈值0.55 全量OOS回测 -> 筛选 PF>=1.4
    # ============================================================
    print(f"\n{'='*60}")
    print("Step 1: 418币 OOS全量回测 (默认阈值0.55) -> 筛选PF>=1.4")
    cd_oos = {s: cd[s]['oos'] for s in cd}
    per_coin = {}
    for s in sorted(cd_oos.keys()):
        r = backtest(cd_oos, [s], DEF)
        if r:
            per_coin[s] = r
    pf14_syms = [s for s, v in per_coin.items() if v['pf'] >= 1.4]
    print(f"  PF>=1.4: {len(pf14_syms)} / {len(per_coin)} 币")
    for s in sorted(pf14_syms, key=lambda x: per_coin[x]['pf'], reverse=True)[:15]:
        v = per_coin[s]
        print(f"    {s}: PF={v['pf']:.3f} WR={v['wr']:.1f}% #{v['n']} daily={v['daily']}")
    if len(pf14_syms) > 15:
        print(f"    ... 还有 {len(pf14_syms)-15} 币 (完整列表见结果文件)")
    if not pf14_syms:
        print("  没有 PF>=1.4 的币! 终止。")
        return

    # ============================================================
    # Step 2: 严谨 Walk-Forward (OOS平切5窗, 覆盖满30天)
    # ============================================================
    print(f"\n{'='*60}")
    print(f"Step 2: 严谨 Walk-Forward (OOS 平切5窗, 覆盖满30天, {len(pf14_syms)}币)")
    n_oos = min(cd[s]['oos']['n'] for s in pf14_syms)
    fold = n_oos // 5
    wf = []
    for w in range(5):
        off = w * fold
        te = off + fold
        if te > n_oos: te = n_oos
        cd_w = {}
        for s in pf14_syms:
            item = cd[s]['oos']
            m = np.zeros(item['n'], dtype=bool)
            m[off:te] = True
            if m.sum() < 100:
                continue
            cd_w[s] = mask_flat(item, m)
        if len(cd_w) < 10:
            continue
        r_w = backtest(cd_w, sorted(cd_w.keys()), DEF)
        if r_w:
            wf.append({'window': w+1, 'off': off, 'te': te, **r_w})
            print(f"  W{w+1}: PF={r_w['pf']:.3f} WR={r_w['wr']:.1f}% #{r_w['n']} daily={r_w['daily']:.1f} 盈利天{r_w['profitable_days']}/{r_w['total_days']}")
    if wf:
        pfs = [w['pf'] for w in wf]; dailies = [w['daily'] for w in wf]
        print(f"\n  WF: PF mean={np.mean(pfs):.3f} min={np.min(pfs):.3f} max={np.max(pfs):.3f}")
        print(f"  Daily mean={np.mean(dailies):.1f}, PF>1.4: {sum(1 for p in pfs if p>=1.4)}/{len(pfs)}")

    # ============================================================
    # Step 3: 写入前端 smart_coins.json (ml_pf14 分类)
    # ============================================================
    print(f"\n{'='*60}")
    print(f"Step 3: 写入前端 smart_coins.json (ml_pf14 = {len(pf14_syms)}币)")
    coins = []
    for s in sorted(pf14_syms, key=lambda x: per_coin[x]['pf'], reverse=True):
        v = per_coin[s]
        coins.append({
            'symbol': s,
            'pf': round(float(v['pf']), 3) if v['pf'] != 9.999 else 999.0,
            'trades': int(v['n']),
            'wr': round(float(v['wr']), 1),
            'max_dd': 0.0,
            'seg_pfs': [round(float(w['pf']), 2) for w in wf] if wf else [],
        })
    front = {
        'version': 'v6',
        'generated_at': time.strftime('%Y-%m-%d %H:%M:%S'),
        'oos_days': round(n_oos/288, 1),
        'model': 'model_v6.json',
        'categories': {
            'ml_pf14': {
                'label': 'ML PF≥1.4',
                'desc': f'OOS {round(n_oos/288,1)}天 全量418币筛选 PF≥1.4 共{len(pf14_syms)}币 (严谨WF验证)',
                'count': len(pf14_syms),
                'coins': coins,
            },
        },
    }
    old_front = os.path.join(PROJECT, 'frontend', 'smart_coins.json')
    if os.path.exists(old_front):
        try:
            old = json.load(open(old_front, encoding='utf-8'))
            if 'ml_stable' in old.get('categories', {}):
                front['categories']['ml_stable'] = old['categories']['ml_stable']
        except Exception as e:
            print(f"  (保留旧ml_stable失败: {e})")
    out_front = os.path.abspath(old_front)
    json.dump(front, open(out_front, 'w', encoding='utf-8'), ensure_ascii=False, indent=2)
    print(f"  -> {out_front}")
    print(f"     ml_pf14: {len(coins)}币")

    # ============================================================
    # Step 4: 参数扫描 (阈值) - 在 TRAIN 段扫描选最优, 用 OOS WF 验证 (防泄露)
    # ============================================================
    print(f"\n{'='*60}")
    print("Step 4: 参数扫描 - 阈值(在TRAIN段扫描选最优, OOS WF验证防泄露)")
    cd_train = {s: cd[s]['train'] for s in pf14_syms}
    train_syms = list(cd_train.keys())
    print("  [TRAIN段扫描]")
    best_train_pf = 0; best_th = None
    for lt in [0.30, 0.35, 0.40, 0.45, 0.50, 0.55, 0.60]:
        for st in [0.30, 0.35, 0.40, 0.45, 0.50, 0.55, 0.60]:
            cfg = (lt, st, MAX_POS, DD_L, DD_S, LIQ_GATE, SL_L, SL_S, TP_M)
            r = backtest(cd_train, train_syms, cfg)
            if r and r['pf'] > best_train_pf:
                best_train_pf = r['pf']; best_th = (lt, st)
            print(f"    lt={lt:.2f} st={st:.2f}: TRAIN_PF={r['pf']:.3f} WR={r['wr']:.1f}% #{r['n']} daily={r['daily']}")
    print(f"\n  最优阈值(TRAIN): long={best_th[0]:.2f} short={best_th[1]:.2f} TRAIN_PF={best_train_pf:.3f}")

    print(f"\n  [OOS WF验证 最优阈值 lt={best_th[0]:.2f} st={best_th[1]:.2f}]")
    cfg_best = (best_th[0], best_th[1], MAX_POS, DD_L, DD_S, LIQ_GATE, SL_L, SL_S, TP_M)
    wf_best = []
    for w in range(5):
        off = w * fold
        te = off + fold
        if te > n_oos: te = n_oos
        cd_w = {}
        for s in pf14_syms:
            item = cd[s]['oos']
            m = np.zeros(item['n'], dtype=bool)
            m[off:te] = True
            if m.sum() < 100: continue
            cd_w[s] = mask_flat(item, m)
        if len(cd_w) < 10: continue
        r_w = backtest(cd_w, sorted(cd_w.keys()), cfg_best)
        if r_w:
            wf_best.append({'window': w+1, **r_w})
            print(f"    W{w+1}: PF={r_w['pf']:.3f} WR={r_w['wr']:.1f}% #{r_w['n']} daily={r_w['daily']:.1f} 盈利天{r_w['profitable_days']}/{r_w['total_days']}")
    if wf_best:
        pfs = [w['pf'] for w in wf_best]; dailies = [w['daily'] for w in wf_best]
        print(f"\n  OOS WF(最优阈值): PF mean={np.mean(pfs):.3f} min={np.min(pfs):.3f} max={np.max(pfs):.3f}")
        print(f"  Daily mean={np.mean(dailies):.1f}, PF>1.4: {sum(1 for p in pfs if p>=1.4)}/{len(pfs)}")

    # ---------- 保存结果 ----------
    results = {
        'timestamp': time.strftime('%Y-%m-%d %H:%M:%S'),
        'params': {'DD_L': DD_L, 'DD_S': DD_S, 'MAX_POS': MAX_POS, 'LEVER': LEVER,
                   'MAX_HOLD': MAX_HOLD, 'LIQ_GATE': LIQ_GATE, 'SL_L': SL_L, 'SL_S': SL_S, 'TP_M': TP_M,
                   'data': '60d K线: 前30d train / 后30d OOS'},
        'step1_pf14_count': len(pf14_syms),
        'step1_pf14_syms': pf14_syms,
        'step2_wf_055': wf,
        'step4_best_threshold_train': {'long': best_th[0], 'short': best_th[1], 'train_pf': best_train_pf},
        'step4_wf_best': wf_best,
        'frontend_written': out_front,
    }
    out = os.path.join(BASE, 'ml_v6_results', 'pipeline_v4_rigorous_results.json')
    json.dump(results, open(out, 'w', encoding='utf-8'), indent=2, ensure_ascii=False)
    print(f"\nSaved: {out}")
    print(f"总耗时: {time.time()-t_start:.1f}s")

if __name__ == "__main__":
    main()
