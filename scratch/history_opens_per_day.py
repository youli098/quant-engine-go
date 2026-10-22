# -*- coding: utf-8 -*-
# 作用: 用 OKX positions-history(真账铁证源)拉近3个月每天真实开仓数,
#       统计"死水日(开仓<=3)"每月几天、是否扎堆周末/特定行情 —— 回答"前几个月是不是也这样、周一这么少反不反常"。
# 口径(踩坑定案): 私有API时间戳必须ISO格式(unix秒=401); 签名串=ts+method+path(含query);
#                翻页 after=上一页最后一条的 uTime(用posId报400); cTime=开仓时刻(按cTime归日);
#                必须带User-Agent(否则403); 走7890代理。
import json, hmac, base64, datetime, time, collections
import requests

PROXY = {'http': 'http://127.0.0.1:7890', 'https': 'http://127.0.0.1:7890'}
cfg = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/config.json'))
ok = cfg['okx_real']
KEY, SEC, PASS = ok['api_key'], ok['secret_key'], ok['passphrase']
sess = requests.Session(); sess.proxies = PROXY; sess.headers['User-Agent'] = 'Mozilla/5.0'

def get(path):
    # [踩坑定案] 时间戳必须毫秒精度 %f[:-3]+Z (完整微秒=401)
    ts = datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%S.%f')[:-3] + 'Z'
    msg = (ts + 'GET' + path).encode()
    sign = base64.b64encode(hmac.new(SEC.encode(), msg, hashlib.sha256).digest()).decode()
    h = {'OK-ACCESS-KEY': KEY, 'OK-ACCESS-SIGN': sign, 'OK-ACCESS-TIMESTAMP': ts,
         'OK-ACCESS-PASSPHRASE': PASS, 'Content-Type': 'application/json'}
    for _ in range(3):
        try:
            return sess.get('https://www.okx.com' + path, headers=h, timeout=15).json()
        except Exception as e:
            err = str(e)
            time.sleep(1)
    return {'data': [], 'err': err}

import hashlib
recs = []
after = ''
for page in range(60):
    q = '/api/v5/account/positions-history?instType=SWAP&limit=100'
    if after:
        q += f'&after={after}'
    d = get(q)
    data = d.get('data') or []
    if not data:
        break
    recs.extend(data)
    after = data[-1]['uTime']
    if len(data) < 100:
        break
print('总成交记录:', len(recs))

opens = collections.Counter()
by_type = collections.Counter()
for r in recs:
    ct = int(r['cTime'])
    day = datetime.datetime.fromtimestamp(ct / 1000).strftime('%Y-%m-%d')
    opens[day] += 1
    by_type[day + ('' if True else '')] += 0

days = sorted(opens)
print(f'覆盖 {days[0]} -> {days[-1]} 共 {len(days)} 天(有记录)')
month = collections.defaultdict(list)
for d in days:
    month[d[:7]].append(d)
print(f'\n{"月份":8s}{"天数":>4s}{"总开仓":>6s}{"日均":>6s}{"满仓日(>=6)":>10s}{"死水日(<=3)":>10s}  死水日明细(星期)')
for m in sorted(month):
    ds = month[m]
    tot = sum(opens[d] for d in ds)
    full = [d for d in ds if opens[d] >= 6]
    dead = [d for d in ds if opens[d] <= 3]
    wd = []
    for d in dead:
        w = datetime.date(*map(int, d.split('-'))).weekday()
        wd.append(f'{d[5:]}(周{"一二三四五六日"[w]})')
    print(f'{m:8s}{len(ds):>4d}{tot:>6d}{tot/len(ds):>6.1f}{len(full):>10d}{len(dead):>10d}  {wd}')
print('\n== 每日开仓明细(近30天) ==')
for d in days[-30:]:
    w = datetime.date(*map(int, d.split('-'))).weekday()
    bar = '#' * opens[d]
    print(f'{d} 周{"一二三四五六日"[w]} {opens[d]:3d} {bar}')
