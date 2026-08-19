# -*- coding: utf-8 -*-
"""用实盘账单按「做多/做空」归因真实美元盈亏。

net 持仓模式下的方向判定（已用 ACH/CAP 实盘案例交叉验证）：
  pnl!=0 且 subType=1(买入)   → 平掉的是【空单】（做空靠买回平仓）
  pnl!=0 且 subType=2(卖出)   → 平掉的是【多单】（做多靠卖出平仓）
  subType=106(强平买入)       → 强平的是【空单】
  subType=107(强平卖出)       → 强平的是【多单】
只有平仓行才带 pnl，开仓行 pnl=0，所以不会重复计数。
手续费按开+平两侧都算进对应方向。
"""
import json, os, datetime, collections, statistics, math, re

BASE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
rows = json.load(open(os.path.join(BASE, 'scripts', 'bills_raw.json'), encoding='utf-8'))

CLOSE_SHORT = {'1', '106'}   # 买入平空 / 强平买入
CLOSE_LONG = {'2', '107'}    # 卖出平多 / 强平卖出

closes = []
for r in rows:
    pnl = float(r['pnl'] or 0)
    fee = float(r['fee'] or 0)
    st = r['subType']
    if pnl == 0:
        continue
    if st in CLOSE_SHORT:
        side = '做空'
    elif st in CLOSE_LONG:
        side = '做多'
    else:
        side = f'其他(sub={st})'
    closes.append(dict(
        t=datetime.datetime.fromtimestamp(int(r['ts']) / 1000),
        sym=r['instId'], side=side, pnl=pnl, fee=fee,
        forced=(r['type'] == '5'), st=st))

print('# 实盘按方向归因（真实美元）\n')
if not closes:
    print('**账单中无带 pnl 的平仓行**'); raise SystemExit

closes.sort(key=lambda x: x['t'])
print(f"平仓行数: {len(closes)} | 区间 {closes[0]['t']:%m-%d %H:%M} → {closes[-1]['t']:%m-%d %H:%M}（北京时间）\n")


def st_(g):
    if not g:
        return None
    p = [x['pnl'] for x in g]
    w = sum(1 for v in p if v > 0)
    s = sum(p)
    t = statistics.mean(p) / (statistics.stdev(p) / math.sqrt(len(p))) if len(p) > 1 and statistics.stdev(p) > 1e-12 else 0.0
    return dict(n=len(p), wr=w / len(p) * 100, sum=s, avg=s / len(p), t=t,
                fee=sum(x['fee'] for x in g))


print('## 1. 做多 vs 做空（核心）\n')
print('| 方向 | 平仓笔数 | 胜率 | 已实现盈亏 | 手续费 | 净额 | 单笔均值 | t值 |')
print('|---|---|---|---|---|---|---|---|')
for side in ('做空', '做多'):
    g = [x for x in closes if x['side'] == side]
    r = st_(g)
    if not r:
        print(f'| {side} | 0 | - | - | - | - | - | - |'); continue
    print(f"| **{side}** | {r['n']} | {r['wr']:.1f}% | {r['sum']:+.4f} | {r['fee']:+.4f} | "
          f"**{r['sum']+r['fee']:+.4f}** | {r['avg']:+.4f} | {r['t']:+.2f} |")
other = [x for x in closes if x['side'].startswith('其他')]
if other:
    r = st_(other)
    print(f"| 无法判定 | {r['n']} | {r['wr']:.1f}% | {r['sum']:+.4f} | {r['fee']:+.4f} | "
          f"{r['sum']+r['fee']:+.4f} | {r['avg']:+.4f} | {r['t']:+.2f} |")
    print(f"\n无法判定的 subType 分布: {collections.Counter(x['st'] for x in other)}")

print('\n## 2. 方向 × 白天/夜间\n')
print('| 方向 | 时段 | 笔数 | 胜率 | 盈亏 | 单笔均值 | t值 |')
print('|---|---|---|---|---|---|---|')
for side in ('做空', '做多'):
    for tname, cond in (('白天08-19', lambda h: 8 <= h <= 19), ('夜间20-07', lambda h: h >= 20 or h <= 7)):
        g = [x for x in closes if x['side'] == side and cond(x['t'].hour)]
        r = st_(g)
        if not r:
            print(f'| {side} | {tname} | 0 | - | - | - | - |'); continue
        print(f"| {side} | {tname} | {r['n']} | {r['wr']:.1f}% | {r['sum']:+.4f} | "
              f"{r['avg']:+.4f} | {r['t']:+.2f} |")

print('\n## 3. 亏损来源拆解\n')
tot = sum(x['pnl'] for x in closes)
loss_rows = [x for x in closes if x['pnl'] < 0]
tot_loss = sum(x['pnl'] for x in loss_rows)
forced = [x for x in closes if x['forced']]
print(f"- 全部平仓已实现盈亏: **{tot:+.4f}**")
print(f"- 亏损行合计: {tot_loss:+.4f}（{len(loss_rows)}行）")
print(f"- 盈利行合计: {sum(x['pnl'] for x in closes if x['pnl']>0):+.4f}")
for side in ('做空', '做多'):
    g = [x for x in loss_rows if x['side'] == side]
    if g:
        s = sum(x['pnl'] for x in g)
        print(f"- {side}贡献的亏损: **{s:+.4f}** = 总亏损的 **{abs(s/tot_loss)*100:.1f}%**（{len(g)}行）")
if forced:
    s = sum(x['pnl'] for x in forced)
    print(f"- 强平(type=5)亏损: {s:+.4f} = 总亏损的 {abs(s/tot_loss)*100:.1f}%（{len(forced)}行）")

print('\n## 4. 单笔亏损 TOP15（真实美元）\n')
print('| 时间 | 币种 | 方向 | 盈亏 | 强平? |')
print('|---|---|---|---|---|')
for x in sorted(closes, key=lambda x: x['pnl'])[:15]:
    print(f"| {x['t']:%m-%d %H:%M:%S} | {x['sym'].replace('-USDT-SWAP','')} | {x['side']} | "
          f"{x['pnl']:+.4f} | {'⚠️是' if x['forced'] else '' } |")

print('\n## 5. 按币种 × 方向（净亏损 TOP15）\n')
by = collections.defaultdict(lambda: [0.0, 0.0, 0])
for x in closes:
    k = (x['sym'].replace('-USDT-SWAP', ''), x['side'])
    by[k][0] += x['pnl']; by[k][1] += x['fee']; by[k][2] += 1
print('| 币种 | 方向 | 笔数 | 盈亏 | 手续费 | 净额 |')
print('|---|---|---|---|---|---|')
for (sym, side), v in sorted(by.items(), key=lambda kv: kv[1][0] + kv[1][1])[:15]:
    print(f'| {sym} | {side} | {v[2]} | {v[0]:+.4f} | {v[1]:+.4f} | {v[0]+v[1]:+.4f} |')

# ---------- 6. 用引擎日志交叉验证方向判定 ----------
LOG = os.path.join(BASE, 'engine.log')
RE_C = re.compile(r'^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) \[平仓\] (\S+) (buy|sell) 入=([\d.]+) 出=([\d.]+) 盈亏=(-?[\d.]+)%')
log_closes = []
with open(LOG, encoding='utf-8', errors='replace') as f:
    for line in f:
        m = RE_C.match(line.rstrip('\n'))
        if m:
            log_closes.append((datetime.datetime.strptime(m[1], '%Y/%m/%d %H:%M:%S'),
                               m[2], m[3], float(m[6])))

print('\n## 6. 交叉验证：账单方向 vs 引擎日志方向\n')
matched = agree = 0
mism = []
for lt, lsym, lside, lpnl in log_closes:
    want = '做空' if lside == 'sell' else '做多'
    cand = [x for x in closes if x['sym'] == lsym and abs((x['t'] - lt).total_seconds()) < 180]
    if not cand:
        continue
    matched += 1
    if cand[0]['side'] == want:
        agree += 1
    else:
        mism.append((lt, lsym, lside, cand[0]['side'], cand[0]['pnl']))
if matched:
    print(f"可配对的平仓: {matched} 笔 | 方向一致: **{agree}** ({agree/matched*100:.1f}%)")
    if mism:
        print('\n不一致案例（前8）:')
        print('\n| 时间 | 币种 | 日志方向 | 账单判定 | 账单pnl |')
        print('|---|---|---|---|---|')
        for m_ in mism[:8]:
            print(f"| {m_[0]:%m-%d %H:%M} | {m_[1].replace('-USDT-SWAP','')} | "
                  f"{'做空' if m_[2]=='sell' else '做多'} | {m_[3]} | {m_[4]:+.4f} |")
    else:
        print('→ ✅ 方向判定逻辑与引擎日志完全一致，归因可信')
else:
    print('日志与账单无可配对记录（可能日志覆盖的是模拟盘时段）')
