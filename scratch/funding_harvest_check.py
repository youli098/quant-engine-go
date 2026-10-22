# -*- coding: utf-8 -*-
# 作用: 死水日赚钱方案的可行性验证 —— 资金费率套保收割(现货多+永续空, 零方向, 吃费率)。
#       死水日签名=普涨拥挤钉顶 → 费率恰恰在这些天最高(多头拥挤付费), 是死水日的镜像收入。
# 验证内容: ①近30天各币费率分布(8h结算) ②死水日当天费率是否更高 ③现货腿是否存在(股票代币x前缀)
#          ④净收益经济账(费率收入-两腿往返手续费, 标准费率/真实返佣两档)
import json, time, datetime, statistics, collections
from urllib.request import Request, build_opener, ProxyHandler

opener = build_opener(ProxyHandler({'https': 'http://127.0.0.1:7890'}))
HDR = {'User-Agent': 'Mozilla/5.0'}

def api(path):
    for _ in range(3):
        try:
            r = Request('https://www.okx.com' + path, headers=HDR)
            return json.loads(opener.open(r, timeout=15).read()).get('data', [])
        except Exception:
            time.sleep(1)
    return []

DEAD = {'2026-06-18', '2026-06-19', '2026-07-08', '2026-07-09', '2026-08-25', '2026-08-26',
        '2026-08-27', '2026-09-23', '2026-10-10', '2026-10-17', '2026-10-18', '2026-10-19'}

COINS = ['SOXL-USDT-SWAP', 'MVLL-USDT-SWAP', 'SNXX-USDT-SWAP', 'KORU-USDT-SWAP',
         'IREN-USDT-SWAP', 'BTC-USDT-SWAP', 'ETH-USDT-SWAP', 'SOL-USDT-SWAP', 'DOGE-USDT-SWAP']

print(f"{'合约':22s}{'30d均/8h':>9s}{'中位':>8s}{'最大':>8s}{'>0.1%占比':>10s}{'死水日均':>9s}{'非死水均':>9s}")
rows = []
for inst in COINS:
    d = api(f'/api/v5/public/funding-rate-history?instId={inst}&limit=100')
    time.sleep(0.6)
    if not d:
        print(f'{inst:22s}  拉取失败'); continue
    # 每条: fundingRate, fundingTime(ms)
    vals, deadv, lived = [], [], []
    for r in d:
        fr = float(r['fundingRate']) * 100  # %
        dt = datetime.datetime.fromtimestamp(int(r['fundingTime']) / 1000, datetime.timezone(datetime.timedelta(hours=8)))
        vals.append(fr)
        (deadv if dt.strftime('%Y-%m-%d') in DEAD else lived).append(fr)
    avg = statistics.mean(vals)
    med = statistics.median(vals)
    mx = max(vals)
    hi = sum(1 for v in vals if v >= 0.1) / len(vals) * 100
    da = statistics.mean(deadv) if deadv else float('nan')
    la = statistics.mean(lived) if lived else float('nan')
    rows.append((inst, avg, med, mx, hi, da, la))
    print(f'{inst:22s}{avg:>9.4f}{med:>8.4f}{mx:>8.3f}{hi:>9.0f}%{da:>9.4f}{la:>9.4f}')

print('\n== 现货腿可用性(股票代币x前缀检查) ==')
spots = api('/api/v5/public/instruments?instType=SPOT')
time.sleep(0.6)
spot_ids = {s['instId'] for s in spots}
for base in ['SOXL', 'MVLL', 'SNXX', 'KORU', 'IREN', 'BTC', 'ETH', 'SOL', 'DOGE']:
    cands = [i for i in spot_ids if i.startswith(base) or i.startswith('x' + base)]
    print(f'  {base:6s} 现货腿: {cands[:3] if cands else "无"}')

print('\n== 经济账(全对冲: 现货多1份+永续空1份, 无方向) ==')
for inst, avg, med, mx, hi, da, la in rows:
    daily = avg * 3          # 每天3次结算
    fee_std = 0.30           # 标准: 现货taker 0.1%*2 + 永续taker 0.05%*2 = 0.30% 往返
    fee_reb = -0.20          # 真实返佣: 4腿各-5bp = +0.20% 往返(收佣)
    be_std = fee_std / daily if daily > 0 else float('inf')
    net30_std = daily * 30 - fee_std
    net30_reb = daily * 30 - fee_reb
    print(f'{inst:22s} 日收{daily:.3f}%  标准费回本{be_std:.1f}天  30d净: 标准{net30_std:+.1f}% / 返佣{net30_reb:+.1f}%')
print('\n(基数=对冲名义本金$178; 每日收益=名义×日收%)')
