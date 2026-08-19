# -*- coding: utf-8 -*-
"""解析 engine.log：按北京时间小时段 / 平仓原因统计，并验证 SL/TP/持仓时间/最高盈利是否被覆盖。

日志时间戳由 Go 用 Windows 本地时区打印，即北京时间，无需转换。
"""
import re, os, sys, collections, statistics

LOG = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', 'engine.log')

# 平仓行有两条（裸行 + [引擎] 前缀行），只认裸行避免重复计数
RE_CLOSE = re.compile(r'^(\d{4}/\d\d/\d\d) (\d\d):(\d\d):(\d\d) \[平仓\] (\S+) (buy|sell) 入=([\d.]+) 出=([\d.]+) 盈亏=(-?[\d.]+)% 原因=(.+)$')
RE_OPEN  = re.compile(r'^(\d{4}/\d\d/\d\d) (\d\d):(\d\d):(\d\d) \[持仓记录\] (\S+) (buy|sell) 信号价=([\d.]+) 张数=([\d.]+) SL=([\d.]+) TP=([\d.]+)$')
RE_MON   = re.compile(r'^(\d{4}/\d\d/\d\d) (\d\d):(\d\d):(\d\d) \[引擎\] \[监控\] (\S+) (buy|sell) 入([\d.]+) 现([\d.]+) 盈亏(-?[\d.]+)% 最高(-?[\d.]+)% 持仓(\d+)分 SL=([\d.]+) TP=([\d.]+)$')
RE_PIN   = re.compile(r'^(\d{4}/\d\d/\d\d) (\d\d):(\d\d):(\d\d) \[引擎\] \[插针保护\] (\S+) 急(涨|跌)([\d.]+)% 暂停止损$')

closes, opens, mons, pins = [], [], [], []
first_ts = last_ts = None
total_lines = 0

with open(LOG, encoding='utf-8', errors='replace') as f:
    for line in f:
        total_lines += 1
        if len(line) < 20 or not line[:4].isdigit():
            continue
        ts = line[:19]
        if first_ts is None:
            first_ts = ts
        last_ts = ts
        m = RE_CLOSE.match(line.rstrip('\n'))
        if m:
            closes.append(dict(date=m[1], h=int(m[2]), ts=f"{m[1]} {m[2]}:{m[3]}:{m[4]}",
                               sym=m[5], side=m[6], entry=float(m[7]), exit=float(m[8]),
                               pnl=float(m[9]), reason=m[10]))
            continue
        m = RE_OPEN.match(line.rstrip('\n'))
        if m:
            opens.append(dict(ts=f"{m[1]} {m[2]}:{m[3]}:{m[4]}", h=int(m[2]), sym=m[5], side=m[6],
                              price=float(m[7]), size=float(m[8]), sl=float(m[9]), tp=float(m[10])))
            continue
        m = RE_MON.match(line.rstrip('\n'))
        if m:
            mons.append(dict(ts=f"{m[1]} {m[2]}:{m[3]}:{m[4]}", h=int(m[2]), sym=m[5], side=m[6],
                             entry=float(m[7]), cur=float(m[8]), pnl=float(m[9]),
                             high=float(m[10]), hold=int(m[11]), sl=float(m[12]), tp=float(m[13])))
            continue
        m = RE_PIN.match(line.rstrip('\n'))
        if m:
            pins.append(dict(ts=f"{m[1]} {m[2]}:{m[3]}:{m[4]}", h=int(m[2]), sym=m[5],
                             dir=m[6], chg=float(m[7])))

P = print
P("# engine.log 解析报告\n")
P(f"日志文件: {os.path.abspath(LOG)}  ({os.path.getsize(LOG)/1048576:.1f} MB, {total_lines} 行)")
P(f"时间范围: {first_ts} → {last_ts}  （北京时间）")
P(f"解析到: 开仓 {len(opens)} 条 / 平仓 {len(closes)} 条 / 监控 {len(mons)} 条 / 插针保护 {len(pins)} 条\n")

if not closes:
    P("**日志中无 [平仓] 记录**"); sys.exit(0)

# ---------- 2. 总体 ----------
win = [c for c in closes if c['pnl'] > 0]
los = [c for c in closes if c['pnl'] <= 0]
sw = sum(c['pnl'] for c in win); sl_ = sum(c['pnl'] for c in los)
P("## 2. 平仓总体（盈亏为价格变动%，未乘杠杆）\n")
P("| 指标 | 值 |")
P("|---|---|")
P(f"| 总笔数 | {len(closes)} |")
P(f"| 盈利笔数 | {len(win)} |")
P(f"| 亏损笔数 | {len(los)} |")
P(f"| 胜率 | {len(win)/len(closes)*100:.1f}% |")
P(f"| 盈亏%总和 | {sum(c['pnl'] for c in closes):+.2f}% |")
P(f"| 平均盈利% | {(sw/len(win) if win else 0):+.2f}% |")
P(f"| 平均亏损% | {(sl_/len(los) if los else 0):+.2f}% |")
P(f"| 盈亏比(总盈/总亏) | {(sw/abs(sl_) if sl_ else float('inf')):.2f} |")

# ---------- 3. 小时段 ----------
BUCKETS = [(0,3,'00-03 深夜'),(4,7,'04-07 凌晨'),(8,11,'08-11 上午'),
           (12,15,'12-15 午后'),(16,19,'16-19 傍晚'),(20,23,'20-23 夜间')]
P("\n## 3. 按北京时间小时段（核心）\n")
P("| 时段 | 笔数 | 胜率 | 盈亏%总和 | 平均盈亏% |")
P("|---|---|---|---|---|")
for a,b,name in BUCKETS:
    g = [c for c in closes if a <= c['h'] <= b]
    if not g:
        P(f"| {name} | 0 | - | - | - |"); continue
    w = sum(1 for c in g if c['pnl'] > 0)
    s = sum(c['pnl'] for c in g)
    P(f"| {name} | {len(g)} | {w/len(g)*100:.1f}% | {s:+.2f}% | {s/len(g):+.3f}% |")

P("\n### 逐小时\n")
P("| 时 | 笔数 | 胜率 | 盈亏%总和 | 平均% |")
P("|---|---|---|---|---|")
for h in range(24):
    g = [c for c in closes if c['h'] == h]
    if not g: continue
    w = sum(1 for c in g if c['pnl'] > 0); s = sum(c['pnl'] for c in g)
    P(f"| {h:02d} | {len(g)} | {w/len(g)*100:.0f}% | {s:+.2f}% | {s/len(g):+.3f}% |")

# ---------- 4. 平仓原因 ----------
def bucket_reason(r):
    for k in ('L1止损','L1止盈','盈利回撤','移动止损','超时','信号反转','插针','强平'):
        if k in r: return k
    return '其他:' + r[:20]
P("\n## 4. 按平仓原因\n")
P("| 原因 | 笔数 | 胜率 | 盈亏%总和 | 平均% |")
P("|---|---|---|---|---|")
byr = collections.defaultdict(list)
for c in closes: byr[bucket_reason(c['reason'])].append(c)
for r, g in sorted(byr.items(), key=lambda x: sum(c['pnl'] for c in x[1])):
    w = sum(1 for c in g if c['pnl'] > 0); s = sum(c['pnl'] for c in g)
    P(f"| {r} | {len(g)} | {w/len(g)*100:.0f}% | {s:+.2f}% | {s/len(g):+.3f}% |")

# ---------- 5. SL/TP 是否被改 ----------
P("\n## 5. 验证：SL/TP 在持仓期间是否被覆盖\n")
mon_by_sym = collections.defaultdict(list)
for m in mons: mon_by_sym[m['sym']].append(m)
changed, cases = 0, []
for o in opens:
    later = [m for m in mon_by_sym.get(o['sym'], []) if m['ts'] > o['ts']]
    if not later: continue
    diff = next((m for m in later
                 if abs(m['sl']-o['sl'])/max(o['sl'],1e-12) > 0.001
                 or abs(m['tp']-o['tp'])/max(o['tp'],1e-12) > 0.001), None)
    if diff:
        changed += 1
        cases.append((o['sym'], o['ts'], o['sl'], o['tp'], diff['ts'], diff['sl'], diff['tp']))
tot_checked = sum(1 for o in opens if [m for m in mon_by_sym.get(o['sym'],[]) if m['ts']>o['ts']])
P(f"可核查的开仓（后续有监控日志）: {tot_checked} 个；其中 SL 或 TP 被改动: **{changed} 个** "
  f"({changed/tot_checked*100:.1f}%)" if tot_checked else "无可核查开仓")
if cases:
    P("\n| 币种 | 开仓时间 | 开仓SL | 开仓TP | 变化时间 | 变后SL | 变后TP |")
    P("|---|---|---|---|---|---|---|")
    for c in cases[:15]:
        P(f"| {c[0]} | {c[1][11:]} | {c[2]:.6g} | {c[3]:.6g} | {c[4][11:]} | {c[5]:.6g} | {c[6]:.6g} |")

# ---------- 6. 最高盈利归零 ----------
P("\n## 6. 验证：`最高X%` 是否被反复归零\n")
z = 0; nz = 0; detail = []
for sym, g in mon_by_sym.items():
    highs = [m['high'] for m in g]
    if all(h == 0.0 for h in highs):
        z += 1
    else:
        nz += 1
    # 检测回退：最高值本应单调不减
    drops = sum(1 for i in range(1, len(g)) if g[i]['high'] < g[i-1]['high'] - 1e-9)
    if drops: detail.append((sym, len(g), drops, max(highs)))
P(f"有监控记录的币种: {len(mon_by_sym)} 个 | 全程 `最高0.00%`: **{z} 个** | 有过非零最高值: {nz} 个")
P(f"\n`最高盈利`出现**回退**(本应单调不减)的币种: **{len(detail)} 个**")
if detail:
    P("\n| 币种 | 监控条数 | 回退次数 | 曾达到最高% |")
    P("|---|---|---|---|")
    for d in sorted(detail, key=lambda x: -x[2])[:12]:
        P(f"| {d[0]} | {d[1]} | {d[2]} | {d[3]:.2f}% |")

# ---------- 7. 持仓分钟数回退 ----------
P("\n## 7. 验证：`持仓N分` 是否被重置\n")
rb = []
for sym, g in mon_by_sym.items():
    drops = [(g[i-1]['ts'], g[i-1]['hold'], g[i]['hold']) for i in range(1, len(g))
             if g[i]['hold'] < g[i-1]['hold']]
    if drops: rb.append((sym, len(g), len(drops), max(m['hold'] for m in g), drops[0]))
P(f"持仓分钟数出现**回退**的币种: **{len(rb)} / {len(mon_by_sym)}**；"
  f"所有监控行里出现过的最大持仓分钟数: {max((m['hold'] for m in mons), default=0)} 分")
if rb:
    P("\n| 币种 | 监控条数 | 回退次数 | 该币最大持仓分 | 首次回退(时间/前→后) |")
    P("|---|---|---|---|---|")
    for r in sorted(rb, key=lambda x: -x[2])[:12]:
        P(f"| {r[0]} | {r[1]} | {r[2]} | {r[3]} | {r[4][0][11:]}  {r[4][1]}分→{r[4][2]}分 |")

# ---------- 8. 插针保护 ----------
P("\n## 8. 插针保护\n")
if not pins:
    P("日志中无 [插针保护] 记录")
else:
    P(f"总触发次数: **{len(pins)}**")
    cnt = collections.Counter(p['sym'] for p in pins)
    # 用该币种最近一条监控行的盈亏判断当时是浮盈还是浮亏
    neg = pos = unk = 0
    for p in pins:
        prev = [m for m in mon_by_sym.get(p['sym'], []) if m['ts'] <= p['ts']]
        if not prev: unk += 1
        elif prev[-1]['pnl'] < 0: neg += 1
        else: pos += 1
    P(f"触发时该仓位处于**浮亏**: **{neg}** 次 ({neg/len(pins)*100:.1f}%) | 浮盈: {pos} 次 | 无法判断: {unk} 次")
    P("\n| 币种 | 触发次数 |")
    P("|---|---|")
    for s, n in cnt.most_common(10):
        P(f"| {s} | {n} |")
