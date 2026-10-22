# -*- coding: utf-8 -*-
# 作用: 复盘 10-15/10-16(周末前两天)的开仓/闸门/信号数据,
#       回答"如果去掉动态空闸(short_dyn_cap), 一天能开几个仓"。
# 方法: ①开平仓时间线+ShortCount床位重演 ②闸咬合5分钟窗 vs 不咬合窗的天然对照
#       ③被闸拦的候选币, 是否在同日"闸放开时段"证明过能过全部下游闸(以实际开没开为准)
import re, collections, sys

DATES = ['2026/10/15', '2026/10/16']
LOG = 'engine.log'

opens = collections.defaultdict(list)      # date -> [(time, sym)]
closes = collections.defaultdict(list)     # date -> [(time, sym, reason)]
lr_out = collections.defaultdict(list)     # date -> [(time, sym)]
lr_near = collections.Counter()            # date -> n
gate5 = collections.defaultdict(lambda: collections.defaultdict(int))  # date -> {gate: total}
gate_win = collections.defaultdict(list)   # date -> [(time, gate, n)]
scan_sum = collections.defaultdict(list)   # date -> [(time, line)]

for raw in open(LOG, 'rb'):
    try:
        line = raw.decode('utf-8', 'replace')
    except Exception:
        continue
    d = line[:10]
    if d not in DATES:
        continue
    t = line[11:19]
    if '[开仓] ' in line and 'ordId' in line:
        sym = line.split('[开仓] ')[1].split('-')[0]
        opens[d].append((t, sym))
    elif '[平仓' in line and '原因=' in line:
        seg = line.split('] ')[-1]
        sym = seg.split('-')[0]
        reason = seg.split('原因=')[-1].strip() if '原因=' in seg else '?'
        closes[d].append((t, sym, reason[:20]))
    elif '[LR出线]' in line:
        sym = line.split('[LR出线] ')[1].split('-')[0]
        lr_out[d].append((t, sym))
    elif '[LR近线拒绝]' in line:
        lr_near[d] += 1
    m = re.search(r'\[gate\] (\S+) 闸 5分钟拦 (\d+) 个', line)
    if m:
        gate5[d][m.group(1)] += int(m.group(2))
        gate_win[d].append((line[11:16], m.group(1), int(m.group(2))))

for d in DATES:
    print('='*70)
    print(d, ' 开仓', len(opens[d]), '笔:', opens[d])
    print('  平仓', len(closes[d]), '笔:', closes[d])
    print('  LR出线', len(lr_out[d]), '次 / 去重币', len({s for _, s in lr_out[d]}), '  近线拒绝', lr_near[d])
    print('  各闸5分钟拦截合计:', dict(sorted(gate5[d].items(), key=lambda kv: -kv[1])))
    # short_dyn_cap 的 5 分钟咬合窗
    bite = [(t, n) for (t, g, n) in gate_win[d] if g == 'short_dyn_cap']
    print('  short_dyn_cap 咬合5分钟窗数:', len(bite), ' 总拦:', sum(n for _, n in bite))
    if bite:
        print('   咬合窗时段:', bite[0][0], '->', bite[-1][0])
