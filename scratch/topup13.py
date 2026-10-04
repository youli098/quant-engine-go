# -*- coding: utf-8 -*-
"""补拉13币近5日5m(今天尸检用): 单请求1440根 /market/history-candles"""
import json, time
import requests

PROXY = {'http': 'http://127.0.0.1:7890', 'https': 'http://127.0.0.1:7890'}
COINS = ['CASHCAT-USDT-SWAP','MEGA-USDT-SWAP','DATA-USDT-SWAP','SONY-USDT-SWAP',
         'SAND-USDT-SWAP','FWDI-USDT-SWAP','MAGIC-USDT-SWAP','TWLO-USDT-SWAP',
         'SPCX-USDT-SWAP','BSP-USDT-SWAP','TTWO-USDT-SWAP','SNOW-USDT-SWAP','ROK-USDT-SWAP']

s = requests.Session()
s.proxies = PROXY
s.headers['User-Agent'] = 'Mozilla/5.0'
ok = 0
for coin in COINS:
    p = f'D:/okx/5m/{coin}_5m.json'
    try:
        old = json.load(open(p))
        rows_old = old['rows']
    except Exception:
        rows_old = []
    r = s.get('https://www.okx.com/api/v5/market/history-candles',
              params={'instId': coin, 'bar': '5m', 'limit': '300'}, timeout=15)
    data = r.json().get('data', [])
    if not data:
        print(coin, '拉取空'); continue
    have = {x[0] for x in rows_old}
    add = [x[:9] for x in data if int(x[0]) not in have]
    merged = rows_old + add
    merged.sort(key=lambda x: int(x[0]))
    json.dump({'inst': coin, 'bar': '5m', 'rows': merged[-3000:]}, open(p, 'w'))
    print(f'{coin}: 新增{len(add)}根 至{merged[-1][0]}')
    ok += 1
    time.sleep(0.3)
print(f'完成 {ok}/{len(COINS)}')
