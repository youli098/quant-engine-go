# -*- coding: utf-8 -*-
# 作用: 上周(10/13-16)满仓 vs 现在(10/17-19)寥寥无几的差距归因表 ——
#       每天: 开仓数 / 候选池构成(美股币vs加密) / 涨跌政权(upBoth双涨占比) / 各闸拦截 / 真实并发占用
import re, collections, datetime

LOG = 'engine.log'
DAYS = ['2026/10/13', '2026/10/14', '2026/10/15', '2026/10/16', '2026/10/17', '2026/10/18', '2026/10/19']

src = open('internal/risk/gate_basic.go', encoding='utf-8').read()
m = re.search(r'stockTokenSet\s*=\s*map\[string\]bool\{(.*?)\n\}', src, re.S)
STOCK = set(re.findall(r'"([A-Z0-9]+)"', m.group(1)))

cands = collections.defaultdict(set)
up_both = collections.Counter()
up_total = collections.Counter()
gate5 = collections.defaultdict(lambda: collections.defaultdict(int))
opens = collections.defaultdict(list)
closes = collections.defaultdict(list)   # 去重后
close_seen = set()
sig5 = collections.Counter()             # 漏斗"出信号"合计(去重后放行数)

for raw in open(LOG, 'rb'):
    line = raw.decode('utf-8', 'replace')
    d = line[:10]
    if d not in DAYS:
        continue
    t = line[11:19]
    if '[LR出线]' in line:
        sym = line.split('[LR出线] ')[1].split('-')[0]
        cands[d].add(sym)
        up_total[d] += 1
        if 'upBoth=true' in line:
            up_both[d] += 1
    elif '[费率信号]' in line:
        cands[d].add(line.split('[费率信号] ')[1].split('-')[0])
    elif '[开仓] ' in line and 'ordId' in line:
        opens[d].append((t, line.split('[开仓] ')[1].split('-')[0]))
    elif '[平仓' in line and '原因=' in line:
        seg = line.split('] ')[-1]
        sym = seg.split('-')[0]
        key = (d, t, sym)               # 双行日志去重(同秒同币只算一次)
        if key not in close_seen:
            close_seen.add(key)
            closes[d].append((t, sym))
    m2 = re.search(r'\[gate\] (\S+) 闸 5分钟拦 (\d+) 个', line)
    if m2:
        gate5[d][m2.group(1)] += int(m2.group(2))
    m3 = re.search(r'出信号=(\d+)', line)
    if m3 and ('[扫描摘要]' in line or '[扫描]' in line):
        sig5[d] += int(m3.group(1))

print(f"{'日期':11s}{'开仓':>4s}{'候选币':>6s}{'其中美股':>7s}{'双涨占比':>9s}{'放行信号':>7s}{'max并发':>7s}   TOP闸")
for d in DAYS:
    cs = cands[d]
    n_stock = sum(1 for s in cs if s in STOCK)
    ub = up_both[d] / up_total[d] * 100 if up_total[d] else 0
    # 并发重演(同秒同币去重后)
    ev = [(t, 1) for t, _ in opens[d]] + [(t, -1) for t, _ in closes[d]]
    ev.sort()
    cur = mx = 0
    for _, delta in ev:
        cur += delta
        mx = max(mx, cur)
    top = sorted(gate5[d].items(), key=lambda kv: -kv[1])[:4]
    print(f"{d:11s}{len(opens[d]):>4d}{len(cs):>6d}{n_stock:>7d}{ub:>8.0f}%{sig5[d]:>7d}{mx:>7d}   {top}")
