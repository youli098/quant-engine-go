# -*- coding: utf-8 -*-
# 作用: 解释"加密币为什么也不开仓" —— 把今天的信号死亡点按 币类(加密/美股) × 环节拆开:
#       ①做空侧 LR: 出线/近线拒绝的 p 分布(模型到底看不看跌加密)
#       ②做多侧 r12(rel12up): 出了多少信号、被 G1多闸 哪个理由拦、LR共识的 p_up 是多少
#       对照组 = 10/15(上周满仓日, 同配置同闸)
import re, collections

LOG = 'engine.log'
DAYS = ['2026/10/15', '2026/10/19']

src = open('internal/risk/gate_basic.go', encoding='utf-8').read()
m = re.search(r'stockTokenSet\s*=\s*map\[string\]bool\{(.*?)\n\}', src, re.S)
STOCK = set(re.findall(r'"([A-Z0-9]+)"', m.group(1)))

def is_stock(s):
    return s in STOCK

for day in DAYS:
    near_p = {'crypto': [], 'stock': []}     # 近线拒绝的 p
    out_p = {'crypto': [], 'stock': []}      # 出线的 p
    g1 = collections.Counter()               # 多头被拦理由
    g1_syms = collections.defaultdict(set)
    long_ok = 0
    for raw in open(LOG, 'rb'):
        line = raw.decode('utf-8', 'replace')
        if not line.startswith(day):
            continue
        if '[LR出线]' in line:
            sym = line.split('[LR出线] ')[1].split('-')[0]
            p = float(re.search(r'p=([0-9.]+)', line).group(1))
            out_p['stock' if is_stock(sym) else 'crypto'].append((sym, p))
        elif '[LR近线拒绝]' in line:
            sym = line.split('[LR近线拒绝] ')[1].split('-')[0]
            p = float(re.search(r'p=([0-9.]+)', line).group(1))
            near_p['stock' if is_stock(sym) else 'crypto'].append((sym, p))
        elif '[G1多闸]' in line and '拦截' in line:
            sym = line.split('[G1多闸] ')[1].split('-')[0]
            why = line.split('拦截: ')[1].strip()
            key = re.sub(r'\(.*?\)', '(...)', why)
            g1[key] += 1
            g1_syms[key].add(sym)
    print('=' * 72)
    print(day)
    for kind in ('crypto', 'stock'):
        np_ = [p for _, p in near_p[kind]]
        op = [p for _, p in out_p[kind]]
        if np_ or op:
            np_.sort()
            print(f'  [{kind}] 近线拒绝 n={len(np_)}, p分位: min={np_[0]:.3f} p25={np_[len(np_)//4]:.3f} 中位={np_[len(np_)//2]:.3f} max={np_[-1]:.3f}' if np_ else f'  [{kind}] 近线拒绝 n=0')
            if op:
                ps = sorted(op)
                syms = sorted({s for s, _ in out_p[kind]})
                print(f'           出线 n={len(op)} 去重币{len(syms)} {syms[:15]} p范围{ps[0]:.3f}-{ps[-1]:.3f}')
            if np_ and kind == 'crypto':
                top = collections.Counter(s for s, _ in near_p[kind]).most_common(8)
                print(f'           近线TOP币(就差一口气的): {top}')
    print('  [多头 G1多闸拦截]', dict(g1))
    for k, v in g1_syms.items():
        print(f'     {k}: {sorted(v)[:12]}')
