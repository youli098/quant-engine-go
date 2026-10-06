# -*- coding: utf-8 -*-
"""根因排查: 机器223笔 vs 实盘真账逐笔配对分解
   ①配对成功: 同币+开仓时间重叠 → 对比出场结果(变形量化)
   ②机器有实盘无: 漏开的单(为什么漏: 时段/床位/闸门)
   ③实盘有机器无: 多开的单(闸门分歧)
   输出三堆的P&L贡献 = 根因排名"""
import os, sys, time, json
import numpy as np
from datetime import datetime, timezone, timedelta

os.environ.setdefault('OMP_NUM_THREADS', '1')
sys.path.insert(0, r'C:\Users\A\Desktop\text\short-opt-lab\scripts')
import mtf_feat

NPZ = 'E:/quant-cache/exp077_pool_npz/'
zmeta = np.load(NPZ + 'sig_3y_h96_1004.npz', mmap_mode='r')
TL = np.asarray(zmeta['timeline']).astype(np.int64)
SYMS = [str(s) for s in np.asarray(zmeta['syms'])]
Tg, Ng = len(TL), len(SYMS)
CUT = int(np.datetime64('2026-09-23T00:00').astype('datetime64[ms]').astype(np.int64))
i0 = int(np.searchsorted(TL, CUT))
i_end = int(np.searchsorted(TL, int(np.datetime64('2026-10-05T00:00').astype('datetime64[ms]').astype(np.int64))))
s0 = max(0, i0 - 2000); WARM = 2000
CLm = np.load(NPZ + 'CL_1004.npy', mmap_mode='r')
Hm = np.load(NPZ + 'H_1004.npy', mmap_mode='r')
Lm = np.load(NPZ + 'L_1004.npy', mmap_mode='r')
mtf_feat._mom = (np.load(NPZ + 'mom4_1004.npy', mmap_mode='r')[s0:i_end, :],
                 np.load(NPZ + 'mom24_1004.npy', mmap_mode='r')[s0:i_end, :],
                 np.load(NPZ + 'mom72_1004.npy', mmap_mode='r')[s0:i_end, :])
pack = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/models/model_pack_mtf7b.json', encoding='utf-8'))
models = pack['models']

seg_rows = i_end - i0
P = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
C = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
AT = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
MOM6 = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
Hseg = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
Lseg = np.full((seg_rows, Ng), np.nan, dtype=np.float32)
for j, sym in enumerate(SYMS):
    key = sym if sym.endswith('-USDT-SWAP') else sym + '-USDT-SWAP'
    m = models.get(key)
    c = np.asarray(CLm[s0:i_end, j], dtype=np.float64)
    h = np.asarray(Hm[s0:i_end, j], dtype=np.float64)
    l = np.asarray(Lm[s0:i_end, j], dtype=np.float64)
    if m is not None and np.isfinite(c).any():
        f = mtf_feat.features_col(c, h, l, j).astype(np.float64)
        w = np.array(m['w'], dtype=np.float64); b = float(m['b'])
        P[:, j] = (1.0/(1.0+np.exp(-(f[WARM:] @ w + b)))).astype(np.float32)
    cs = c[WARM:]; hs = h[WARM:]; ls = l[WARM:]
    C[:, j] = cs; Hseg[:, j] = hs; Lseg[:, j] = ls
    tr = np.maximum(hs[1:]-ls[1:], np.maximum(np.abs(hs[1:]-cs[:-1]), np.abs(ls[1:]-cs[:-1])))
    atr = np.full(len(cs), np.nan)
    if len(tr) >= 14:
        atr[14:] = np.convolve(tr, np.ones(14)/14.0, mode='valid')
    AT[:, j] = atr
    mm6 = np.full(len(cs), np.nan)
    if len(cs) > 72:
        with np.errstate(divide='ignore', invalid='ignore'):
            mm6[72:] = (cs[72:]/cs[:-72] - 1.0) * 100
    MOM6[:, j] = mm6

COST, LEV, STAKE = 0.2132, 10, 0.1
MAXPOS, HOLD = 5, 72
tl_seg = TL[i0:i_end]

# 机器模拟: 记录每笔
equity = 1.0
open_pos = []; held = np.zeros(Ng, bool)
mtrades = []
for ti in range(seg_rows):
    still = []
    for p in open_pos:
        j = p['j']; cl = C[ti, j]
        if not np.isfinite(cl) or ti <= p['ti']:
            still.append(p); continue
        p['bars'] += 1
        hit_sl = np.isfinite(Hseg[ti, j]) and Hseg[ti, j] >= p['sl']
        hit_tp = np.isfinite(Lseg[ti, j]) and Lseg[ti, j] <= p['tp']
        if hit_sl or hit_tp or p['bars'] >= HOLD:
            px = p['sl'] if hit_sl else (p['tp'] if hit_tp else cl)
            ret = (px/p['epx'] - 1.0)*-100.0
            pnl = (ret - COST)/100.0*LEV*STAKE
            equity *= (1+pnl)
            reason = 'SL' if hit_sl else ('TP' if hit_tp else 'TIMEOUT')
            mtrades.append(dict(sym=SYMS[p['j']].split('-')[0], ets=int(p['ts']), xts=int(tl_seg[ti]),
                                ret=ret, pnl=pnl, reason=reason, epx=p['epx'], xpx=px))
            held[j] = False
            continue
        still.append(p)
    open_pos = still
    if len(open_pos) >= MAXPOS:
        continue
    row = P[ti]
    for j in np.where(np.isfinite(row) & (row <= 0.30) & ~held)[0]:
        if len(open_pos) >= MAXPOS:
            break
        px = C[ti, j]; atr = AT[ti, j]
        if not np.isfinite(px) or not np.isfinite(atr) or px <= 0 or atr <= 0 or atr/px*100 < 0.05:
            continue
        mom6 = MOM6[ti, j]
        if np.isfinite(mom6) and mom6 > 20:
            continue
        sl_d = min(8.0*atr, px*0.08)
        open_pos.append(dict(j=int(j), epx=px, sl=px+sl_d, tp=px-12.0*atr, ti=ti, bars=0, ts=int(tl_seg[ti])))
        held[j] = True

# 机器出场结构统计
from collections import Counter
rc = Counter(t['reason'] for t in mtrades)
print(f'机器 {len(mtrades)}笔: 出场分布 {dict(rc)}')
for reason in ('TP', 'SL', 'TIMEOUT'):
    sub = [t for t in mtrades if t['reason'] == reason]
    if sub:
        print(f'  {reason}: {len(sub)}笔 均{np.mean([t["ret"] for t in sub]):+.2f}%')

# 实盘真账
import hmac, base64, urllib.request, hashlib
cfg = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/config.json', encoding='utf-8'))
ok = cfg.get('okx_real') or cfg.get('okx')
key, sec, ph = ok['api_key'], ok['secret_key'], ok['passphrase']
def get(url_path):
    ts = time.strftime('%Y-%m-%dT%H:%M:%S.000Z', time.gmtime())
    msg = ts + 'GET' + url_path
    sign = base64.b64encode(hmac.new(sec.encode(), msg.encode(), hashlib.sha256).digest()).decode()
    req = urllib.request.Request('https://www.okx.com' + url_path, headers={
        'OK-ACCESS-KEY': key, 'OK-ACCESS-SIGN': sign, 'OK-ACCESS-TIMESTAMP': ts,
        'OK-ACCESS-PASSPHRASE': ph, 'User-Agent': 'Mozilla/5.0'})
    return json.loads(urllib.request.urlopen(req, timeout=30).read())
rows = []
after = ''
for _ in range(8):
    d = get('/api/v5/account/positions-history?instType=SWAP&limit=100' + (f'&after={after}' if after else '')).get('data', [])
    rows += d
    if len(d) < 100: break
    after = d[-1]['uTime']
live = []
for r in rows:
    cts = int(r['cTime']); uts = int(r['uTime'])
    if cts < CUT or cts >= int(np.datetime64('2026-10-05T00:00').astype('datetime64[ms]').astype(np.int64)):
        continue
    pnl = float(r.get('realizedPnl') or 0) - float(r.get('fee') or 0) - float(r.get('fundingFee') or 0) + float(r.get('liqPenalty') or 0)
    live.append(dict(sym=r['instId'].replace('-USDT-SWAP',''), ets=cts, xts=uts, pnl=pnl,
                     ret=float(r.get('realizedPnl') or 0) / max(float(r.get('notionalUsd') or 1), 1) * 100))
print(f'\n实盘 {len(live)}笔(同窗口)')

# 配对: 同币 + 开仓时间差<2h
matched, only_m, only_l = [], [], []
used = set()
for t in mtrades:
    best = None
    for i, l in enumerate(live):
        if i in used or l['sym'] != t['sym']:
            continue
        if abs(l['ets'] - t['ets']) < 2*3600*1000:
            if best is None or abs(live[best]['ets'] - t['ets']) > abs(l['ets'] - t['ets']):
                best = i
    if best is not None:
        used.add(best)
        matched.append((t, live[best]))
    else:
        only_m.append(t)
only_l = [l for i, l in enumerate(live) if i not in used]
mw = sum(t['pnl'] for t, _ in matched); lw = sum(l['pnl'] for _, l in matched)
print(f'配对 {len(matched)}笔: 机器Σ{mw*100:+.1f}% 实盘Σ{lw:+.2f}U')
print(f'机器独有(实盘没开) {len(only_m)}笔 机器Σ{sum(t["pnl"] for t in only_m)*100:+.1f}%')
print(f'实盘独有(机器没开) {len(only_l)}笔 实盘Σ{sum(l["pnl"] for l in only_l):+.2f}U')
# 验尸: 92笔实盘独有单的模型分数分布 = 入场口径分歧定位
NOSCORE = []
print('\n=== 92笔实盘独有单验尸(模型p值分布) ===')
from collections import Counter
buckets = Counter()
pvals = []
for l in only_l:
    j = next((k for k, s in enumerate(SYMS) if s.split('-')[0] == l['sym']), None)
    if j is None:
        buckets['币不在网格'] += 1
        NOSCORE.append((l['sym'], l['ets'], l['pnl'], '不在网格'))
        continue
    ti = int(np.searchsorted(tl_seg, l['ets'])) - 1
    if ti < 0 or ti >= seg_rows:
        buckets['时间出界'] += 1
        continue
    p = float(P[ti, j])
    if not np.isfinite(p):
        buckets['无分数'] += 1
        NOSCORE.append((l['sym'], l['ets'], l['pnl'], '无分数'))
        continue
    pvals.append((p, l['pnl'], l['sym']))
    if p <= 0.30:
        buckets['p<=0.30(模型也要开)'] += 1
    elif p <= 0.35:
        buckets['0.30<p<=0.35(放宽档!)'] += 1
    elif p <= 0.40:
        buckets['0.35<p<=0.40'] += 1
    else:
        buckets['p>0.40(模型根本不想要)'] += 1
for k, v in buckets.most_common():
    print(f'  {k}: {v}笔')
agg = {}
for p, pnl, sym in pvals:
    k = 'p<=0.30' if p <= 0.30 else ('0.30-0.35' if p <= 0.35 else '>0.35')
    agg.setdefault(k, [0, 0.0])
    agg[k][0] += 1; agg[k][1] += pnl
print('\n=== 19笔无分数/不在网格单验明正身 ===')
from datetime import datetime as _dt, timezone as _tz, timedelta as _td
_tz8 = _tz(_td(hours=8))
for sym, ets, pnl, why in sorted(NOSCORE, key=lambda x: x[2]):
    print(f'  {sym:12s} {_dt.fromtimestamp(ets/1000, _tz8).strftime("%m-%d %H:%M")} {pnl:+7.2f}U ({why})')
print(f'  合计: {sum(x[2] for x in NOSCORE):+.2f}U')
print('\n分档盈亏:')
for k, (n, pnl) in agg.items():
    print(f'  {k}: {n}笔 Σ{pnl:+.2f}U')
# 配对内部: 出场原因 vs 实盘结果
print('\n配对样本(机器出场原因 → 双方盈亏, 前15):')
for t, l in matched[:15]:
    print(f'{t["sym"]:12s} {t["reason"]:7s} 机器{t["ret"]:+6.2f}%  实盘{l["pnl"]:+7.2f}U')
