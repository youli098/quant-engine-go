# -*- coding: utf-8 -*-
# 作用: 全周开仓/闸门总览 + 并发床位重演 —— 先钉死"哪两天每天只开2个仓",
#       再看 short_dyn_cap(动态空闸, cap=2)在那两天咬不咬合, 回答"去掉后一天能开几个"。
# 输出: 每天 开仓数/去重币/各闸拦截/short_dyn_cap咬合窗数/最大并发持仓数
import re, collections

LOG = 'engine.log'
DAYS = ['2026/10/13', '2026/10/14', '2026/10/15', '2026/10/16', '2026/10/17', '2026/10/18', '2026/10/19']

opens = collections.defaultdict(list)
closes = collections.defaultdict(list)
gate5 = collections.defaultdict(lambda: collections.defaultdict(int))
bite = collections.defaultdict(list)
lr_out = collections.defaultdict(set)

for raw in open(LOG, 'rb'):
    line = raw.decode('utf-8', 'replace')
    d = line[:10]
    if d not in DAYS:
        continue
    t = line[11:19]
    if '[开仓] ' in line and 'ordId' in line:
        opens[d].append((t, line.split('[开仓] ')[1].split('-')[0]))
    elif '[平仓' in line and '原因=' in line:
        seg = line.split('] ')[-1]
        closes[d].append((t, seg.split('-')[0]))
    elif '[LR出线]' in line:
        lr_out[d].add(line.split('[LR出线] ')[1].split('-')[0])
    m = re.search(r'\[gate\] (\S+) 闸 5分钟拦 (\d+) 个', line)
    if m:
        gate5[d][m.group(1)] += int(m.group(2))
        if m.group(1) == 'short_dyn_cap':
            bite[d].append(line[11:16])

print(f"{'日期':12s} 开仓 去重币 最大并发  dyn咬合窗  dyn拦  各闸拦截TOP3")
for d in DAYS:
    o = opens[d]
    # 并发重演: 按时间线 +1开 -1平(平仓时间可早于当日开仓, 全部事件排序)
    ev = [(t, 1) for t, _ in o] + [(t, -1) for t, _ in closes[d]]
    ev.sort()
    cur = mx = 0
    for t, delta in ev:
        cur += delta
        mx = max(mx, cur)
    top3 = sorted(gate5[d].items(), key=lambda kv: -kv[1])[:3]
    print(f"{d:12s} {len(o):3d}  {len(lr_out[d]):4d}  {mx:5d}  {len(bite[d]):8d}  {gate5[d].get('short_dyn_cap', 0):5d}   {top3}")
    print(f"             开仓明细: {[(t,s) for t,s in o]}")
    if bite[d]:
        print(f"             dyn咬合时段: {bite[d][0]}~{bite[d][-1]}")
