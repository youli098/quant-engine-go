# -*- coding: utf-8 -*-
"""拉取 OKX 实盘全量 SWAP 账单，按北京时间小时段统计真实美元盈亏。"""
import json, hmac, base64, hashlib, datetime, urllib.request, os, collections, sys

BASE = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..')
cfg = json.load(open(os.path.join(BASE, 'config.json'), encoding='utf-8'))
K = cfg['okx_real']
P = cfg.get('proxy')
opener = urllib.request.build_opener(urllib.request.ProxyHandler({'http': P, 'https': P})) if P else urllib.request.build_opener()


def req(path):
    ts = datetime.datetime.utcnow().isoformat('T', 'milliseconds') + 'Z'
    sign = base64.b64encode(hmac.new(K['secret_key'].encode(), (ts + 'GET' + path).encode(), hashlib.sha256).digest()).decode()
    r = urllib.request.Request('https://www.okx.com' + path, headers={
        'OK-ACCESS-KEY': K['api_key'], 'OK-ACCESS-SIGN': sign, 'OK-ACCESS-TIMESTAMP': ts,
        'OK-ACCESS-PASSPHRASE': K['passphrase'], 'Content-Type': 'application/json',
        'User-Agent': 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0'})
    return json.loads(opener.open(r, timeout=30).read())


def fetch_all(endpoint):
    rows, after, pages = [], None, 0
    while pages < 25:
        p = f'{endpoint}?instType=SWAP&limit=100' + (f'&after={after}' if after else '')
        try:
            d = req(p)
        except Exception as e:
            print(f'[警告] {endpoint} 第{pages+1}页请求失败: {e}', file=sys.stderr)
            break
        if d['code'] != '0':
            print(f"[警告] {endpoint} code={d['code']} msg={d.get('msg')}", file=sys.stderr)
            break
        batch = d['data']
        if not batch:
            break
        rows += batch
        after = batch[-1]['billId']
        pages += 1
    return rows, pages


rows, pg = fetch_all('/api/v5/account/bills-archive')
src = 'bills-archive'
if not rows:
    rows, pg = fetch_all('/api/v5/account/bills')
    src = 'bills'
# 两个端点覆盖窗口不同(archive=7天前的历史, bills=近7天)，合并去重拿全量
extra, pg2 = fetch_all('/api/v5/account/bills')
seen = {r['billId'] for r in rows}
rows += [r for r in extra if r['billId'] not in seen]

json.dump(rows, open(os.path.join(BASE, 'scripts', 'bills_raw.json'), 'w'), ensure_ascii=False)

if not rows:
    print('**API 未返回任何账单数据**')
    sys.exit(0)

TYPE = {'1': '划转', '2': '交易', '5': '强制平仓', '6': '保证金划转', '7': '扣息',
        '8': '资金费', '9': '自动减仓', '10': '穿仓亏损', '11': '系统换币', '12': '策略划拨',
        '13': '对冲减仓', '14': '大宗交易', '22': '一键还债'}
SUB = {'1': '买入', '2': '卖出', '3': '开多', '4': '开空', '5': '平多', '6': '平空',
       '9': '资金费支出', '8': '资金费收入', '100': '强减平多', '101': '强减平空',
       '102': '强减买入', '103': '强减卖出', '104': '强平平多', '105': '强平平空',
       '106': '强平买入', '107': '强平卖出', '108': '穿仓亏损', '110': '强平转入',
       '111': '强平转出', '118': '系统换币转入', '119': '系统换币转出',
       '160': '手动追加保证金', '161': '手动减少保证金', '162': '自动追加保证金',
       '173': '资金费支出', '174': '资金费收入'}

for r in rows:
    r['_t'] = datetime.datetime.fromtimestamp(int(r['ts']) / 1000)   # 本机时区=北京时间
    r['_pnl'] = float(r['pnl'] or 0)
    r['_fee'] = float(r['fee'] or 0)
    r['_net'] = r['_pnl'] + r['_fee']
rows.sort(key=lambda r: r['_t'])

pr = print
pr('# OKX 实盘账单分析（真实美元）\n')
pr(f"数据源: {src} (+bills 合并去重) | 总条数: **{len(rows)}** | 翻页: {pg}+{pg2} 页")
pr(f"时间范围: {rows[0]['_t']:%Y-%m-%d %H:%M:%S} → {rows[-1]['_t']:%Y-%m-%d %H:%M:%S} （北京时间）\n")

tp, tf = sum(r['_pnl'] for r in rows), sum(r['_fee'] for r in rows)
pr('## 总计\n')
pr('| 项目 | 金额(USDT) |')
pr('|---|---|')
pr(f'| 已实现盈亏 sum(pnl) | {tp:+.4f} |')
pr(f'| 手续费 sum(fee) | {tf:+.4f} |')
pr(f'| **净额** | **{tp+tf:+.4f}** |')

BUCKETS = [(0, 3, '00-03 深夜'), (4, 7, '04-07 凌晨'), (8, 11, '08-11 上午'),
           (12, 15, '12-15 午后'), (16, 19, '16-19 傍晚'), (20, 23, '20-23 夜间')]
pr('\n## 按北京时间小时段（核心）\n')
pr('| 时段 | 条数 | 盈亏 | 手续费 | 净额 |')
pr('|---|---|---|---|---|')
for a, b, name in BUCKETS:
    g = [r for r in rows if a <= r['_t'].hour <= b]
    if not g:
        pr(f'| {name} | 0 | - | - | - |'); continue
    pr(f"| {name} | {len(g)} | {sum(r['_pnl'] for r in g):+.4f} | {sum(r['_fee'] for r in g):+.4f} | **{sum(r['_net'] for r in g):+.4f}** |")

pr('\n### 逐小时净额\n')
pr('| 时 | 条数 | 盈亏 | 手续费 | 净额 |')
pr('|---|---|---|---|---|')
hs = []
for h in range(24):
    g = [r for r in rows if r['_t'].hour == h]
    if not g: continue
    n = sum(r['_net'] for r in g)
    hs.append((h, n))
    pr(f"| {h:02d} | {len(g)} | {sum(r['_pnl'] for r in g):+.4f} | {sum(r['_fee'] for r in g):+.4f} | {n:+.4f} |")
if hs:
    worst, best = min(hs, key=lambda x: x[1]), max(hs, key=lambda x: x[1])
    pr(f"\n最亏的小时: **{worst[0]:02d}点 {worst[1]:+.4f}** | 最赚的小时: **{best[0]:02d}点 {best[1]:+.4f}**")

pr('\n## 按账单类型\n')
pr('| type | 含义 | 条数 | 盈亏 | 手续费 | 净额 |')
pr('|---|---|---|---|---|---|')
byt = collections.defaultdict(list)
for r in rows: byt[r['type']].append(r)
liq_loss = 0.0
for t, g in sorted(byt.items(), key=lambda x: sum(r['_net'] for r in x[1])):
    n = sum(r['_net'] for r in g)
    if t in ('5', '9', '10'): liq_loss += n
    pr(f"| {t} | {TYPE.get(t, '?')} | {len(g)} | {sum(r['_pnl'] for r in g):+.4f} | {sum(r['_fee'] for r in g):+.4f} | {n:+.4f} |")

tot_loss = sum(r['_net'] for r in rows if r['_net'] < 0)
pr(f"\n强平/减仓类(type 5/9/10)合计净额: **{liq_loss:+.4f}**")
pr(f"所有负数账单合计: {tot_loss:+.4f}")
if tot_loss:
    pr(f"→ 强平类占总亏损: **{abs(liq_loss)/abs(tot_loss)*100:.1f}%**")
    pr(f"→ 手续费占总亏损: **{abs(tf)/abs(tot_loss)*100:.1f}%**")

pr('\n## 按币种净盈亏（全部）\n')
pr('| 币种 | 条数 | 盈亏 | 手续费 | 净额 |')
pr('|---|---|---|---|---|')
bys = collections.defaultdict(list)
for r in rows: bys[r['instId']].append(r)
for s, g in sorted(bys.items(), key=lambda x: sum(r['_net'] for r in x[1])):
    pr(f"| {s} | {len(g)} | {sum(r['_pnl'] for r in g):+.4f} | {sum(r['_fee'] for r in g):+.4f} | {sum(r['_net'] for r in g):+.4f} |")

pr('\n## 单笔亏损最大的 10 条\n')
pr('| 时间 | 币种 | type | subType | 盈亏 | 手续费 | 净额 |')
pr('|---|---|---|---|---|---|---|')
for r in sorted(rows, key=lambda r: r['_net'])[:10]:
    pr(f"| {r['_t']:%m-%d %H:%M:%S} | {r['instId']} | {TYPE.get(r['type'],r['type'])} | "
       f"{SUB.get(r['subType'], r['subType'])} | {r['_pnl']:+.4f} | {r['_fee']:+.4f} | {r['_net']:+.4f} |")
