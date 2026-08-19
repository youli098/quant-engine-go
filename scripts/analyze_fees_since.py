# -*- coding: utf-8 -*-
"""只看「昨晚到现在」的实盘成交：逐笔算真实手续费率，判断到底吃的是 maker 还是 taker。

OKX USDT 永续（普通等级 Lv1）：maker 0.020%，taker 0.050%。
费率 = |fee| / 成交名义值。名义值 = fillSz * fillPx * ctVal。
"""
import json, hmac, base64, hashlib, datetime, urllib.request, os, collections, sys

BASE = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..')
cfg = json.load(open(os.path.join(BASE, 'config.json'), encoding='utf-8'))
K, PX = cfg['okx_real'], cfg.get('proxy')
opener = urllib.request.build_opener(urllib.request.ProxyHandler({'http': PX, 'https': PX})) if PX else urllib.request.build_opener()
UA = 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0'


def req(path):
    ts = datetime.datetime.utcnow().isoformat('T', 'milliseconds') + 'Z'
    sign = base64.b64encode(hmac.new(K['secret_key'].encode(), (ts + 'GET' + path).encode(), hashlib.sha256).digest()).decode()
    r = urllib.request.Request('https://www.okx.com' + path, headers={
        'OK-ACCESS-KEY': K['api_key'], 'OK-ACCESS-SIGN': sign, 'OK-ACCESS-TIMESTAMP': ts,
        'OK-ACCESS-PASSPHRASE': K['passphrase'], 'Content-Type': 'application/json', 'User-Agent': UA})
    return json.loads(opener.open(r, timeout=30).read())


def pub(path):
    r = urllib.request.Request('https://www.okx.com' + path, headers={'User-Agent': UA})
    return json.loads(opener.open(r, timeout=25).read())


# 起点：昨天 20:00（北京时间）
now = datetime.datetime.now()
start = (now - datetime.timedelta(days=1)).replace(hour=20, minute=0, second=0, microsecond=0)
START_MS = int(start.timestamp() * 1000)
print(f'# 昨晚到现在的实盘成交分析\n')
print(f'统计区间: **{start:%Y-%m-%d %H:%M} → {now:%Y-%m-%d %H:%M}**（北京时间）\n')

# ---- 拉 fills（近3天接口），分页 ----
fills, after, pages = [], None, 0
while pages < 20:
    p = '/api/v5/trade/fills?instType=SWAP&limit=100' + (f'&after={after}' if after else '')
    d = req(p)
    if d['code'] != '0':
        print(f"[错误] fills code={d['code']} msg={d.get('msg')}"); break
    b = d['data']
    if not b: break
    fills += b
    after = b[-1]['billId']
    pages += 1
    if int(b[-1]['ts']) < START_MS: break

fills = [f for f in fills if int(f['ts']) >= START_MS]
if not fills:
    print('**该区间内无成交记录**'); sys.exit(0)

# ---- 合约面值 ----
inst = {i['instId']: float(i['ctVal'] or 0) for i in pub('/api/v5/public/instruments?instType=SWAP')['data']}

# ---- 手续费等级 ----
try:
    fr = req('/api/v5/account/trade-fee?instType=SWAP')
    if fr['code'] == '0':
        d0 = fr['data'][0]
        print(f"账户费率档位（API 实测）: maker **{abs(float(d0['maker']))*100:.4f}%** | "
              f"taker **{abs(float(d0['taker']))*100:.4f}%**\n")
except Exception as e:
    print(f'[提示] 费率接口读取失败: {e}\n')

rows = []
for f in fills:
    sz, px = float(f['fillSz']), float(f['fillPx'])
    ctv = inst.get(f['instId'], 0)
    notional = sz * px * ctv
    fee = abs(float(f['fee'] or 0))
    rows.append(dict(t=datetime.datetime.fromtimestamp(int(f['ts']) / 1000), sym=f['instId'],
                     side=f['side'], sz=sz, px=px, ctv=ctv, notional=notional, fee=fee,
                     rate=(fee / notional * 100 if notional > 0 else None),
                     pnl=float(f['fillPnl'] or 0), ordid=f['ordId']))
rows.sort(key=lambda r: r['t'])

tot_not = sum(r['notional'] for r in rows)
tot_fee = sum(r['fee'] for r in rows)
tot_pnl = sum(r['pnl'] for r in rows)
print('## 汇总\n')
print('| 项目 | 值 |')
print('|---|---|')
print(f'| 成交笔数 | {len(rows)} |')
print(f'| 成交名义值合计 | ${tot_not:.2f} |')
print(f'| 手续费合计 | **-${tot_fee:.4f}** |')
print(f'| 已实现盈亏合计 | **{tot_pnl:+.4f}** |')
print(f'| 净额(盈亏-手续费) | **{tot_pnl - tot_fee:+.4f}** |')
print(f'| 加权平均费率 | **{tot_fee/tot_not*100:.4f}%**（名义值加权）|')

MAKER, TAKER = 0.020, 0.050
mk = [r for r in rows if r['rate'] is not None and r['rate'] < (MAKER + TAKER) / 2]
tk = [r for r in rows if r['rate'] is not None and r['rate'] >= (MAKER + TAKER) / 2]
print(f'\n## maker / taker 判定（阈值 {(MAKER+TAKER)/2:.3f}%）\n')
print('| 类型 | 笔数 | 占比 | 手续费合计 | 平均费率 |')
print('|---|---|---|---|---|')
for name, g in (('maker(挂单成交)', mk), ('taker(吃单成交)', tk)):
    if not g:
        print(f'| {name} | 0 | 0% | - | - |'); continue
    print(f"| {name} | {len(g)} | {len(g)/len(rows)*100:.1f}% | -${sum(x['fee'] for x in g):.4f} | "
          f"{sum(x['fee'] for x in g)/sum(x['notional'] for x in g)*100:.4f}% |")

if tot_pnl:
    print(f"\n手续费 / |已实现盈亏| = **{tot_fee/abs(tot_pnl)*100:.1f}%**")
saved = tot_not * (TAKER - MAKER) / 100
print(f"若全部走 maker（0.020%）可省: **${saved:.4f}**")

print('\n## 逐笔明细\n')
print('| 时间 | 币种 | 方向 | 张数 | 成交价 | 名义值 | 手续费 | 实测费率 | 判定 | 该笔盈亏 |')
print('|---|---|---|---|---|---|---|---|---|---|')
for r in rows:
    rt = f"{r['rate']:.4f}%" if r['rate'] is not None else 'ctVal缺失'
    jd = '-' if r['rate'] is None else ('maker' if r['rate'] < (MAKER + TAKER) / 2 else '**taker**')
    print(f"| {r['t']:%m-%d %H:%M:%S} | {r['sym'].replace('-USDT-SWAP','')} | {r['side']} | {r['sz']:g} | "
          f"{r['px']:.8g} | ${r['notional']:.2f} | -${r['fee']:.4f} | {rt} | {jd} | {r['pnl']:+.4f} |")

print('\n## 按币种\n')
print('| 币种 | 成交笔数 | 名义值 | 手续费 | 盈亏 | 净额 |')
print('|---|---|---|---|---|---|')
by = collections.defaultdict(list)
for r in rows: by[r['sym']].append(r)
for s, g in sorted(by.items(), key=lambda x: sum(r['pnl'] - r['fee'] for r in x[1])):
    print(f"| {s.replace('-USDT-SWAP','')} | {len(g)} | ${sum(r['notional'] for r in g):.2f} | "
          f"-${sum(r['fee'] for r in g):.4f} | {sum(r['pnl'] for r in g):+.4f} | "
          f"{sum(r['pnl'] - r['fee'] for r in g):+.4f} |")
