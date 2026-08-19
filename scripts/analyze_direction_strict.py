# -*- coding: utf-8 -*-
"""严谨版方向归因：按持仓状态逐笔重建，把【全部】手续费和资金费都摊到方向上。

上一版的错误：只把「平仓行」的手续费算进方向，开仓行(pnl=0)的手续费被完全漏掉。
做空824笔 vs 做多470笔，开仓费差异巨大，漏掉后结论完全失真。

本版方法（OKX net 单向持仓模式）：
  对每个 symbol 按时间排序，维护净张数 pos（正=多头，负=空头）
    subType=1(买入/强平买入) → pos += sz
    subType=2(卖出/强平卖出) → pos -= sz
  每笔账单的归属方向：
    开仓（操作前 pos==0）→ 按操作【后】的 pos 符号定方向
    平仓/加仓（操作前 pos!=0）→ 按操作【前】的 pos 符号定方向
  这样开仓费、平仓费、pnl、资金费全部准确归到对应方向，不重不漏。
  校验：所有方向的 pnl+fee 之和必须等于账单总和。
"""
import json, os, datetime, collections, statistics, math, re

BASE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
rows = json.load(open(os.path.join(BASE, 'scripts', 'bills_raw.json'), encoding='utf-8'))

BUY_SUB = {'1', '106', '102', '110'}   # 买入 / 强平买入 / 强减买入 / 强平转入
SELL_SUB = {'2', '107', '103', '111'}  # 卖出 / 强平卖出 / 强减卖出 / 强平转出

# 只有交易类和强平类会改变仓位；资金费(8)不改变仓位但要归方向
POS_TYPES = {'2', '5', '9'}

# 双向持仓(hedge)模式的 subType：多空各自独立成仓，单个净张数累加器会彻底失效。
# 该账户实测为 net 单向持仓（账单只出现 1/2），此处只做守卫，出现即报错而非静默算错。
HEDGE_SUB = {'3', '4', '5', '6', '104', '105'}
_hedge = {r['subType'] for r in rows if r['subType'] in HEDGE_SUB}
if _hedge:
    raise SystemExit(f'账单含双向持仓 subType {sorted(_hedge)}，净张数归因法不适用，'
                     '需改为按 posSide 分别跟踪多/空两条仓位链')

by_sym = collections.defaultdict(list)
for r in rows:
    by_sym[r['instId']].append(r)

recs = []      # 归因后的每条账单
unresolved = []
for sym, g in by_sym.items():
    g.sort(key=lambda r: (int(r['ts']), r['billId']))
    pos = 0.0
    for r in g:
        pnl = float(r['pnl'] or 0)
        fee = float(r['fee'] or 0)
        t = datetime.datetime.fromtimestamp(int(r['ts']) / 1000)
        typ, sub = r['type'], r['subType']
        try:
            sz = float(r['sz'] or 0)
        except ValueError:
            sz = 0.0

        if typ in POS_TYPES:
            before = pos
            if sub in BUY_SUB:
                pos += sz
            elif sub in SELL_SUB:
                pos -= sz
            after = pos
            ref = after if abs(before) < 1e-9 else before
            if abs(ref) < 1e-9:
                side = '无法判定'
                unresolved.append((sym, t, typ, sub, sz, pnl, fee))
            else:
                side = '做多' if ref > 0 else '做空'
            kind = '开仓' if abs(before) < 1e-9 else '平/减仓'
        elif typ == '8':
            # 资金费：按当时持仓方向归属
            side = '做多' if pos > 1e-9 else ('做空' if pos < -1e-9 else '无仓位')
            kind = '资金费'
        else:
            side, kind = '非交易', r.get('subType', '')

        recs.append(dict(t=t, sym=sym, side=side, kind=kind, pnl=pnl, fee=fee,
                         net=pnl + fee, typ=typ, sub=sub, forced=(typ in ('5', '9'))))

print('# 实盘方向归因（严谨版：全部手续费已摊入）\n')
recs.sort(key=lambda x: x['t'])
print(f"账单总条数: {len(rows)} | 区间 {recs[0]['t']:%m-%d %H:%M} → {recs[-1]['t']:%m-%d %H:%M}（北京时间）\n")

# ---------- 一致性校验 ----------
TP = sum(float(r['pnl'] or 0) for r in rows)
TF = sum(float(r['fee'] or 0) for r in rows)
SP = sum(x['pnl'] for x in recs)
SF = sum(x['fee'] for x in recs)
print('## 0. 归因完整性校验\n')
print('| 项目 | 账单原始合计 | 归因后合计 | 差异 |')
print('|---|---|---|---|')
print(f'| 已实现盈亏 | {TP:+.4f} | {SP:+.4f} | {SP-TP:+.6f} |')
print(f'| 手续费 | {TF:+.4f} | {SF:+.4f} | {SF-TF:+.6f} |')
ok = abs(SP - TP) < 1e-6 and abs(SF - TF) < 1e-6
print(f"\n{'✅ 一分钱不差，归因完整' if ok else '❌ 有遗漏，结论不可用'}")
if unresolved:
    print(f"\n⚠️ 无法判定方向的账单: {len(unresolved)} 条（仓位重建时 pos=0 但有pnl，通常是历史遗留仓位）")

# ---------- 1. 做多 vs 做空（全成本） ----------
print('\n## 1. 做多 vs 做空（全成本口径）\n')
print('| 方向 | 账单条数 | 已实现盈亏 | 手续费(开+平) | 资金费 | **净额** |')
print('|---|---|---|---|---|---|')
tot_net = 0.0
for side in ('做空', '做多', '无法判定', '无仓位', '非交易'):
    g = [x for x in recs if x['side'] == side]
    if not g:
        continue
    p = sum(x['pnl'] for x in g)
    f = sum(x['fee'] for x in g if x['kind'] != '资金费')
    fund = sum(x['pnl'] + x['fee'] for x in g if x['kind'] == '资金费')
    net = p + f
    tot_net += net
    star = '**' if side in ('做空', '做多') else ''
    print(f'| {star}{side}{star} | {len(g)} | {p:+.4f} | {f:+.4f} | {fund:+.4f} | {star}{net:+.4f}{star} |')
print(f'\n合计净额: **{tot_net:+.4f}**（账单口径 {TP+TF:+.4f}）')

# ---------- 2. 开仓费 vs 平仓费拆解 ----------
print('\n## 2. 手续费拆解：开仓侧 vs 平仓侧（上一版漏掉的部分）\n')
print('| 方向 | 开仓笔数 | 开仓费 | 平仓笔数 | 平仓费 | 手续费小计 |')
print('|---|---|---|---|---|---|')
for side in ('做空', '做多'):
    o = [x for x in recs if x['side'] == side and x['kind'] == '开仓']
    c = [x for x in recs if x['side'] == side and x['kind'] == '平/减仓']
    of = sum(x['fee'] for x in o); cf = sum(x['fee'] for x in c)
    print(f'| {side} | {len(o)} | {of:+.4f} | {len(c)} | {cf:+.4f} | {of+cf:+.4f} |')

# ---------- 3. 只看平仓行的胜负（策略质量） ----------
print('\n## 3. 平仓行胜负分布（策略本身质量，不含手续费）\n')
print('| 方向 | 平仓笔数 | 盈利笔 | 亏损笔 | 胜率 | 总盈利 | 总亏损 | 净盈亏 | 盈亏比 |')
print('|---|---|---|---|---|---|---|---|---|')
for side in ('做空', '做多'):
    g = [x for x in recs if x['side'] == side and x['kind'] == '平/减仓' and abs(x['pnl']) > 1e-9]
    if not g:
        continue
    w = [x['pnl'] for x in g if x['pnl'] > 0]
    l = [x['pnl'] for x in g if x['pnl'] < 0]
    pf = sum(w) / abs(sum(l)) if l else float('inf')
    print(f'| **{side}** | {len(g)} | {len(w)} | {len(l)} | {len(w)/len(g)*100:.1f}% | '
          f'{sum(w):+.4f} | {sum(l):+.4f} | {sum(w)+sum(l):+.4f} | {pf:.2f} |')

# ---------- 4. 做空的亏损单（用户要看的） ----------
short_loss = [x for x in recs if x['side'] == '做空' and x['pnl'] < 0]
short_win = [x for x in recs if x['side'] == '做空' and x['pnl'] > 0]
print(f'\n## 4. 做空明细：{len(short_loss)} 笔亏损 vs {len(short_win)} 笔盈利\n')
print(f"做空亏损合计: **{sum(x['pnl'] for x in short_loss):+.4f}**")
print(f"做空盈利合计: **{sum(x['pnl'] for x in short_win):+.4f}**")
print(f"做空手续费: **{sum(x['fee'] for x in recs if x['side']=='做空'):+.4f}**")
print(f"→ 做空最终净额: **{sum(x['net'] for x in recs if x['side']=='做空'):+.4f}**")
print('\n### 做空亏损 TOP15\n')
print('| 时间 | 币种 | 盈亏 | 手续费 | 强平? |')
print('|---|---|---|---|---|')
for x in sorted(short_loss, key=lambda x: x['pnl'])[:15]:
    print(f"| {x['t']:%m-%d %H:%M:%S} | {x['sym'].replace('-USDT-SWAP','')} | {x['pnl']:+.4f} | "
          f"{x['fee']:+.4f} | {'⚠️是' if x['forced'] else ''} |")

# ---------- 5. 方向 × 时段（全成本） ----------
print('\n## 5. 方向 × 白天/夜间（全成本净额）\n')
print('| 方向 | 时段 | 平仓笔数 | 胜率 | 盈亏 | 手续费 | 净额 |')
print('|---|---|---|---|---|---|---|')
for side in ('做空', '做多'):
    for tname, cond in (('白天08-19', lambda h: 8 <= h <= 19), ('夜间20-07', lambda h: h >= 20 or h <= 7)):
        allg = [x for x in recs if x['side'] == side and cond(x['t'].hour)]
        cl = [x for x in allg if x['kind'] == '平/减仓' and abs(x['pnl']) > 1e-9]
        if not cl:
            print(f'| {side} | {tname} | 0 | - | - | - | - |'); continue
        w = sum(1 for x in cl if x['pnl'] > 0)
        p = sum(x['pnl'] for x in allg); f = sum(x['fee'] for x in allg)
        print(f"| {side} | {tname} | {len(cl)} | {w/len(cl)*100:.1f}% | {p:+.4f} | {f:+.4f} | "
              f"**{p+f:+.4f}** |")

# ---------- 6. 按币种 × 方向 全成本 ----------
print('\n## 6. 按币种 × 方向（全成本净额，亏损 TOP20）\n')
agg = collections.defaultdict(lambda: [0.0, 0.0, 0])
for x in recs:
    if x['side'] not in ('做多', '做空'):
        continue
    k = (x['sym'].replace('-USDT-SWAP', ''), x['side'])
    agg[k][0] += x['pnl']; agg[k][1] += x['fee']
    if x['kind'] == '平/减仓' and abs(x['pnl']) > 1e-9:
        agg[k][2] += 1
print('| 币种 | 方向 | 平仓笔数 | 盈亏 | 手续费 | 净额 |')
print('|---|---|---|---|---|---|')
for (s, d), v in sorted(agg.items(), key=lambda kv: kv[1][0] + kv[1][1])[:20]:
    print(f'| {s} | {d} | {v[2]} | {v[0]:+.4f} | {v[1]:+.4f} | {v[0]+v[1]:+.4f} |')

# ---------- 7. 交叉验证 ----------
LOG = os.path.join(BASE, 'engine.log')
RE_C = re.compile(r'^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) \[平仓\] (\S+) (buy|sell) 入=([\d.]+) 出=([\d.]+) 盈亏=(-?[\d.]+)%')
log_c = []
with open(LOG, encoding='utf-8', errors='replace') as f:
    for line in f:
        m = RE_C.match(line.rstrip('\n'))
        if m:
            log_c.append((datetime.datetime.strptime(m[1], '%Y/%m/%d %H:%M:%S'), m[2], m[3]))
matched = agree = 0
mism = []
close_recs = [x for x in recs if x['kind'] == '平/减仓']
for lt, lsym, lside in log_c:
    want = '做空' if lside == 'sell' else '做多'
    cand = [x for x in close_recs if x['sym'] == lsym and abs((x['t'] - lt).total_seconds()) < 180]
    if not cand:
        continue
    matched += 1
    if cand[0]['side'] == want:
        agree += 1
    else:
        mism.append((lt, lsym, want, cand[0]['side']))
print('\n## 7. 交叉验证：仓位重建方向 vs 引擎日志方向\n')
if matched:
    print(f"可配对平仓: {matched} 笔 | 一致: **{agree}** ({agree/matched*100:.1f}%)")
    if mism:
        print('\n| 时间 | 币种 | 日志 | 重建 |')
        print('|---|---|---|---|')
        for m_ in mism[:10]:
            print(f"| {m_[0]:%m-%d %H:%M} | {m_[1].replace('-USDT-SWAP','')} | {m_[2]} | {m_[3]} |")
    else:
        print('→ ✅ 完全一致，方向归因可信')
else:
    print('无可配对记录')
