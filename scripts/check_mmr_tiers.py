# -*- coding: utf-8 -*-
"""实测各币种 tier1 维持保证金率(mmr)，验证 杠杆↔强平距离 公式。

强平距离 ≈ 1/lever - mmr - 手续费缓冲   →   mmr ≈ 1/lever - 强平距离
"""
import json, urllib.request, os, statistics, concurrent.futures as cf

BASE = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..')
cfg = json.load(open(os.path.join(BASE, 'config.json'), encoding='utf-8'))
P = cfg.get('proxy')
opener = urllib.request.build_opener(urllib.request.ProxyHandler({'http': P, 'https': P})) if P else urllib.request.build_opener()
UA = {'User-Agent': 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0'}


def get(path):
    r = urllib.request.Request('https://www.okx.com' + path, headers=UA)
    return json.loads(opener.open(r, timeout=25).read())


MUST = ['ACH', 'CAP', 'BOME', 'PROS', 'MMT', 'ESP', 'YB', 'BEAT', 'LAB', 'RE', 'FLOW',
        'IRYS', 'BLEND', 'UVXY', 'ROBO', 'PEOPLE', 'ACU', 'ADBE', 'AERO', 'ARX']

d = get('/api/v5/public/instruments?instType=SWAP')
usdt = [i['instId'] for i in d['data'] if i['instId'].endswith('-USDT-SWAP')]
print(f'USDT-SWAP 合约总数: {len(usdt)}')

targets = [f'{b}-USDT-SWAP' for b in MUST if f'{b}-USDT-SWAP' in usdt]
missing = [b for b in MUST if f'{b}-USDT-SWAP' not in usdt]
for s in usdt:
    if len(targets) >= 40:
        break
    if s not in targets:
        targets.append(s)


def tier1(inst):
    for path in (f'/api/v5/public/position-tiers?instType=SWAP&tdMode=isolated&instId={inst}',
                 f"/api/v5/public/position-tiers?instType=SWAP&tdMode=isolated&uly={inst.replace('-SWAP','')}"):
        try:
            r = get(path)
            if r['code'] == '0' and r['data']:
                t = r['data'][0]
                return inst, float(t['mmr']), float(t['maxLever']), None
        except Exception as e:
            err = str(e)[:60]
            continue
    return inst, None, None, 'tier API 无数据'


with cf.ThreadPoolExecutor(20) as ex:
    res = list(ex.map(tier1, targets))

ok = [r for r in res if r[1] is not None]


def safe_lever(sl_pct, mmr, factor=0.75):
    return 1.0 / (sl_pct / 100 / factor + mmr)


print(f'\n## 各币种 tier1 维持保证金率（实测 {len(ok)}/{len(targets)} 个）\n')
print('| 币种 | tier1 mmr | OKX最大杠杆 | SL=10%安全杠杆上限 | SL=4%安全杠杆上限 |')
print('|---|---|---|---|---|')
for inst, mmr, mx, _ in sorted(ok, key=lambda x: -x[1]):
    print(f'| {inst} | {mmr*100:.2f}% | {mx:.0f}x | {safe_lever(10, mmr):.1f}x | {safe_lever(4, mmr):.1f}x |')

for inst, mmr, mx, err in res:
    if mmr is None:
        print(f'| {inst} | 查询失败: {err} | | | |')
if missing:
    print(f'\n未上市/无合约的指定币种: {missing}')

ms = [r[1] for r in ok]
print(f'\n## mmr 分布\n')
print('| 指标 | 值 |')
print('|---|---|')
print(f'| 最小 | {min(ms)*100:.2f}% |')
print(f'| 最大 | {max(ms)*100:.2f}% |')
print(f'| 中位数 | {statistics.median(ms)*100:.2f}% |')
print(f'| 均值 | {statistics.mean(ms)*100:.2f}% |')
over = [r[0] for r in ok if r[1] > 0.02]
print(f'| mmr > 2%（0.02缓冲不够用） | **{len(over)} / {len(ok)} 个** |')
if over:
    print(f'\nmmr 超过 2% 的币种: {", ".join(over[:20])}')

print('\n## 交叉验证：用实盘 liqPx 反推 mmr\n')
LIVE = [('BOME-USDT-SWAP', 14, 0.00059056, 0.00061993),
        ('PROS-USDT-SWAP', 8, 0.4461, 0.49168099),
        ('MMT-USDT-SWAP', 8, 0.203, 0.22368736)]
tier_map = {r[0]: r[1] for r in ok}
print('| 币种 | 杠杆 | 实测强平距离 | 1/lever | 反推mmr | tier API mmr | 误差 | 吻合? |')
print('|---|---|---|---|---|---|---|---|')
for inst, lev, avg, liq in LIVE:
    dist = abs(liq - avg) / avg
    implied = 1.0 / lev - dist
    api = tier_map.get(inst)
    if api is None:
        print(f'| {inst} | {lev}x | {dist*100:.2f}% | {100/lev:.2f}% | {implied*100:.2f}% | 无数据 | - | - |')
        continue
    err = abs(implied - api) * 100
    print(f'| {inst} | {lev}x | {dist*100:.2f}% | {100/lev:.2f}% | {implied*100:.2f}% | '
          f'{api*100:.2f}% | {err:.2f}pp | {"✅" if err < 0.5 else "❌"} |')

print('\n## 结论\n')
worst = max(ms)
print(f'- 实测 mmr 最大值 **{worst*100:.2f}%**，固定缓冲 0.02 (=2%) '
      f'{"**不够**" if worst > 0.02 else "够用"}（有 {len(over)} 个币种超过）')
print(f'- SL=10% 时，按最差 mmr({worst*100:.2f}%) 算安全杠杆上限 = **{safe_lever(10, worst):.1f}x**；'
      f'按中位数算 = {safe_lever(10, statistics.median(ms)):.1f}x')
print(f'- SL=4% 时，按最差 mmr 算 = **{safe_lever(4, worst):.1f}x**；'
      f'按中位数算 = {safe_lever(4, statistics.median(ms)):.1f}x')
