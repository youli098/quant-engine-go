# -*- coding: utf-8 -*-
# 作用: 反事实推演 —— 10/17、10/18(周末两天)若无动态空闸(short_dyn_cap, cap=2), 一天能开几个仓。
# 原理: short_dyn_cap 在 pipeline 第2位, 被它拦的信号根本没机会见后面的闸;
#       用"同一天闸放开时段"做同日对照: 候选币在非咬合时段有没有开成 = 它过不过得了下游闸的铁证。
# 输出: 每个咬合窗候选币的三类判定 [已证明可开 / 已证明被其它闸拦 / 未知] + 床位推演
import re, collections

LOG = 'engine.log'
DAYS = ['2026/10/17', '2026/10/18']

# 美股代币清单(周末全天禁, 被 us_open_stock_block 无条件拦 → 反事实里也不开)
STOCK = set()
try:
    for s in open('scratch/stock_tokens.txt').read().split():
        STOCK.add(s.split('-')[0])
except Exception:
    pass

for day in DAYS:
    events = []       # (time, kind, sym)
    bite_windows = []
    tmp = []
    for raw in open(LOG, 'rb'):
        line = raw.decode('utf-8', 'replace')
        if not line.startswith(day):
            continue
        t = line[11:19]
        if '[LR出线]' in line:
            events.append((t, 'sig', line.split('[LR出线] ')[1].split('-')[0]))
        elif '[费率信号]' in line:
            events.append((t, 'sig', line.split('[费率信号] ')[1].split('-')[0]))
        elif '[开仓] ' in line and 'ordId' in line:
            events.append((t, 'open', line.split('[开仓] ')[1].split('-')[0]))
        elif '[平仓' in line and '原因=' in line:
            seg = line.split('] ')[-1]
            events.append((t, 'close', seg.split('-')[0]))
        m = re.search(r'\[gate\] short_dyn_cap 闸 5分钟拦', line)
        if m:
            tmp.append(t)
    # 咬合窗: 含 short_dyn_cap 拦截日志的连续时段(取首末+每5分钟粒度)
    if tmp:
        # 连续段切分: 相邻日志间隔>15min 认为断开
        seg_start = tmp[0]
        prev = tmp[0]
        for cur in tmp[1:] + ['23:59:59']:
            if (int(cur[:2])*3600+int(cur[3:5])*60+int(cur[6:8])) - (int(prev[:2])*3600+int(prev[3:5])*60+int(prev[6:8])) > 900:
                bite_windows.append((seg_start, prev))
                seg_start = cur
            prev = cur
    print('=' * 72)
    print(day, ' dyn咬合窗:', bite_windows)

    def in_bite(t):
        return any(a <= t <= b for a, b in bite_windows)

    opened_syms = {s for _, k, s in events if k == 'open'}
    held = set()
    bite_cands = collections.Counter()
    for t, k, s in events:
        if k == 'close':
            held.discard(s)
        elif k == 'open':
            held.add(s)
        elif k == 'sig':
            if in_bite(t) and s not in held:
                bite_cands[s] += 1
    print('  当日实际开仓币:', sorted(opened_syms))
    print(f'  咬合窗内被闸拦的候选币(去重, 排除持仓中): {len(bite_cands)}')
    # 三类判定
    proven_open, proven_block, unknown = [], [], []
    for s, n in bite_cands.items():
        if s in opened_syms:
            proven_open.append((s, n))          # 当天开成过 → 证明能过下游闸
        else:
            # 在非咬合时段有出线却没开成 = 被下游闸拦的铁证
            outside = sum(1 for t, k, ss in events if k == 'sig' and ss == s and not in_bite(t))
            if outside > 0:
                proven_block.append((s, n, outside))
            else:
                unknown.append((s, n))
    print(f'  [A] 当天已开成(可开): {sorted(proven_open)}')
    lbl = [(s, '咬合窗%d次/非咬合%d次' % (a, b)) for s, a, b in proven_block]
    print('  [B] 非咬合时段出线却没开成(被其它闸拦):', lbl)
    print(f'  [C] 仅咬合窗出线(未知, 需看贴顶): {sorted(unknown)}')
    n_stock = sum(1 for s in list(bite_cands) if s in STOCK)
    print(f'  其中美股代币(周末全天禁, 反事实也不开): {n_stock} 个')
