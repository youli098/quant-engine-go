# -*- coding: utf-8 -*-
"""严谨验证：实盘/模拟盘混用到底对【实盘资金】有没有影响。

三条可能的影响路径，逐条用数据检验：
  路径1 价差污染：实盘时段 WS(实盘) 与下单(实盘) 是否一致 → 看信号价 vs 真实成交价偏差
  路径2 切换窗口：切到实盘后 SyncFromOKX(每5分钟) 之前，本地持仓仍是上一账户的
                 → 该窗口内若触发平仓，会拿模拟盘的 SL/TP 去操作实盘仓位
  路径3 幽灵占位：切换后残留的旧账户持仓记录占用 maxPositions 名额 → 实盘少开仓
"""
import json, os, re, datetime, collections, bisect

BASE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
LOG = os.path.join(BASE, 'engine.log')
bills = json.load(open(os.path.join(BASE, 'scripts', 'bills_raw.json'), encoding='utf-8'))

# ---------- 1. 从日志重建模式时间轴 ----------
RE_SWITCH = re.compile(r'^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) \[(?:启动|模式切换)\] 切换到(实盘|模拟盘)')
RE_OPEN = re.compile(r'^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) \[持仓记录\] (\S+) (buy|sell) 信号价=([\d.]+) 张数=([\d.]+) SL=([\d.]+) TP=([\d.]+)')
RE_CLOSE = re.compile(r'^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) \[平仓\] (\S+) (buy|sell) 入=([\d.]+) 出=([\d.]+) 盈亏=(-?[\d.]+)% 原因=(.+)')
RE_SYNC = re.compile(r'^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) \[同步\] 从OKX同步(\d+)个持仓')
RE_GHOST = re.compile(r'^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) \[同步\] 清除幽灵持仓: (\S+)')

switches, opens, closes, syncs, ghosts = [], [], [], [], []
with open(LOG, encoding='utf-8', errors='replace') as f:
    for line in f:
        s = line.rstrip('\n')
        m = RE_SWITCH.match(s)
        if m:
            switches.append((datetime.datetime.strptime(m[1], '%Y/%m/%d %H:%M:%S'),
                             'live' if m[2] == '实盘' else 'demo')); continue
        m = RE_OPEN.match(s)
        if m:
            opens.append(dict(t=datetime.datetime.strptime(m[1], '%Y/%m/%d %H:%M:%S'),
                              sym=m[2], side=m[3], px=float(m[4]), sz=float(m[5]),
                              sl=float(m[6]), tp=float(m[7]))); continue
        m = RE_CLOSE.match(s)
        if m:
            closes.append(dict(t=datetime.datetime.strptime(m[1], '%Y/%m/%d %H:%M:%S'),
                               sym=m[2], side=m[3], entry=float(m[4]), exit=float(m[5]),
                               pnl=float(m[6]), reason=m[7])); continue
        m = RE_SYNC.match(s)
        if m:
            syncs.append((datetime.datetime.strptime(m[1], '%Y/%m/%d %H:%M:%S'), int(m[2]))); continue
        m = RE_GHOST.match(s)
        if m:
            ghosts.append((datetime.datetime.strptime(m[1], '%Y/%m/%d %H:%M:%S'), m[2]))

print('# 实盘/模拟盘混用对实盘的影响（数据检验）\n')
print(f'日志内模式切换次数: **{len(switches)}** | 开仓记录 {len(opens)} | 平仓记录 {len(closes)}')

live_cnt = sum(1 for _, m in switches if m == 'live')
print(f'其中切到实盘 {live_cnt} 次 / 切到模拟盘 {len(switches)-live_cnt} 次\n')

sw_times = [t for t, _ in switches]
sw_modes = [m for _, m in switches]


def mode_at(t):
    """某时刻引擎处于哪个模式（取最近一次切换）"""
    i = bisect.bisect_right(sw_times, t) - 1
    return sw_modes[i] if i >= 0 else 'unknown'


# ---------- 实盘时段列表 ----------
live_windows = []
for i, (t, m) in enumerate(switches):
    if m != 'live':
        continue
    end = switches[i + 1][0] if i + 1 < len(switches) else datetime.datetime.now()
    live_windows.append((t, end))
merged = []
for s, e in sorted(live_windows):
    if merged and s <= merged[-1][1]:
        merged[-1] = (merged[-1][0], max(merged[-1][1], e))
    else:
        merged.append((s, e))
total_live_h = sum((e - s).total_seconds() for s, e in merged) / 3600
print(f'实盘运行时段: {len(merged)} 段，合计 **{total_live_h:.1f} 小时**')
print('\n| # | 开始 | 结束 | 时长 |')
print('|---|---|---|---|')
for i, (s, e) in enumerate(merged, 1):
    print(f'| {i} | {s:%m-%d %H:%M} | {e:%m-%d %H:%M} | {(e-s).total_seconds()/3600:.1f}h |')

# ---------- 路径1: 价差污染 ----------
print('\n## 路径1：实盘时段有没有价差污染\n')
# 用账单里的真实成交价 vs 日志里的信号价对比
bill_by_sym = collections.defaultdict(list)
for r in bills:
    if r['type'] != '2':
        continue
    try:
        px = float(r['px'] or 0)
    except ValueError:
        continue
    if px <= 0:
        continue
    bill_by_sym[r['instId']].append((datetime.datetime.fromtimestamp(int(r['ts']) / 1000), px))
for v in bill_by_sym.values():
    v.sort()

rows = []
for o in opens:
    if mode_at(o['t']) != 'live':
        continue
    cands = [(abs((bt - o['t']).total_seconds()), bt, bpx)
             for bt, bpx in bill_by_sym.get(o['sym'], []) if abs((bt - o['t']).total_seconds()) <= 120]
    if not cands:
        continue
    _, bt, bpx = min(cands)
    dev = (bpx - o['px']) / o['px'] * 100
    rows.append((o['t'], o['sym'], o['px'], bpx, dev))

if not rows:
    print('实盘时段的开仓无法与账单配对（可能日志覆盖时段与账单不重叠）')
else:
    big = [r for r in rows if abs(r[4]) > 5]
    print(f'可配对的实盘开仓: **{len(rows)}** 笔（日志信号价 vs 账单真实成交价）')
    devs = sorted(abs(r[4]) for r in rows)
    print(f"偏差绝对值: 中位数 **{devs[len(devs)//2]:.3f}%** | 最大 **{devs[-1]:.3f}%** | >5%的有 **{len(big)}** 笔")
    print('\n| 时间 | 币种 | 日志信号价 | 账单成交价 | 偏差 |')
    print('|---|---|---|---|---|')
    for r in sorted(rows, key=lambda x: -abs(x[4]))[:12]:
        flag = ' ⚠️' if abs(r[4]) > 5 else ''
        print(f'| {r[0]:%m-%d %H:%M:%S} | {r[1].replace("-USDT-SWAP","")} | {r[2]:.8g} | {r[3]:.8g} | {r[4]:+.3f}%{flag} |')
    print(f"\n→ {'✅ 实盘时段无价差污染（偏差都在正常滑点范围）' if not big else '❌ 实盘时段存在大偏差，需追查'}")

# ---------- 路径2: 切换窗口 ----------
print('\n## 路径2：切到实盘后、首次同步前的危险窗口\n')
sync_times = [t for t, _ in syncs]
danger = []
for i, (t, m) in enumerate(switches):
    if m != 'live':
        continue
    j = bisect.bisect_left(sync_times, t)
    first_sync = sync_times[j] if j < len(sync_times) else None
    if first_sync is None:
        continue
    gap = (first_sync - t).total_seconds()
    # 该窗口内发生的平仓
    acts = [c for c in closes if t <= c['t'] < first_sync]
    if acts:
        danger.append((t, first_sync, gap, acts))

print(f'切到实盘共 {live_cnt} 次；其中在「首次 SyncFromOKX 之前」就发生平仓动作的: **{len(danger)}** 次')
if danger:
    print('\n| 切换时刻 | 首次同步 | 窗口秒 | 窗口内平仓 |')
    print('|---|---|---|---|')
    for t, fs, gap, acts in danger[:12]:
        names = ','.join(f"{a['sym'].replace('-USDT-SWAP','')}({a['pnl']:+.1f}%)" for a in acts[:3])
        print(f'| {t:%m-%d %H:%M:%S} | {fs:%H:%M:%S} | {gap:.0f}s | {names} |')
    print('\n→ ⚠️ 这些平仓用的是上一账户遗留的持仓记录（SL/TP 可能来自另一个市场）')
else:
    print('→ ✅ 每次切到实盘后都先完成了持仓同步才有平仓动作，无污染窗口')

# ---------- 路径3: 幽灵占位 ----------
print('\n## 路径3：幽灵持仓占用仓位名额\n')
print(f'日志中「清除幽灵持仓」共 **{len(ghosts)}** 次')
gh_live = [(t, s) for t, s in ghosts if mode_at(t) == 'live']
print(f'其中发生在实盘时段: **{len(gh_live)}** 次')
if gh_live:
    print('\n| 时间 | 币种 |')
    print('|---|---|')
    for t, s in gh_live[:12]:
        print(f'| {t:%m-%d %H:%M:%S} | {s.replace("-USDT-SWAP","")} |')
cnt = collections.Counter(s for _, s in ghosts)
print(f'\n幽灵币种 TOP8: {cnt.most_common(8)}')

# ---------- 汇总 ----------
print('\n## 结论\n')
print(f'- 实盘累计运行 {total_live_h:.1f} 小时，分 {len(merged)} 段')
if rows:
    big = [r for r in rows if abs(r[4]) > 5]
    print(f"- 价差污染：{'无' if not big else f'有 {len(big)} 笔'}（实盘时段 WS 与下单同为实盘，价格天然一致）")
print(f"- 切换窗口污染：{'无' if not danger else f'有 {len(danger)} 次'}")
print(f"- 实盘时段幽灵持仓：{len(gh_live)} 次")
