# -*- coding: utf-8 -*-
# 作用: 死水日规律挖掘 —— 114天真账开仓数(OKX positions-history) × D:/okx/5m 市场状态
#       每天算: BTC日涨跌 / 上涨广度(24h ret>0占比) / 贴顶占比(距24h高点<1%) / 前3日累计涨幅
#       对比: 历史死水日 vs 死水日 vs 当前3天(10/17-19), 并统计死水日后1-2天的开仓恢复。
# 内存纪律: 逐文件解析即弃(30万行/文件), 只留每日聚合小字典 —— 严禁驻留全量rows(30G教训)。
import json, os, glob, datetime, collections, time

CST = datetime.timezone(datetime.timedelta(hours=8))
D5 = 'D:/okx/5m'
DAY0, DAY1 = '2026-06-17', '2026-10-19'

def day_of(ms):
    return datetime.datetime.fromtimestamp(ms / 1000, CST).strftime('%Y-%m-%d')

# ---- 1) 开仓数/日: 优先读缓存, 否则OKX拉 ----
cache = 'C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch/opens_per_day.json'
if os.path.exists(cache):
    opens = json.load(open(cache))
else:
    import hmac, base64, hashlib, requests
    ok = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/config.json'))['okx_real']
    sess = requests.Session(); sess.proxies = {'http':'http://127.0.0.1:7890','https':'http://127.0.0.1:7890'}
    sess.headers['User-Agent'] = 'Mozilla/5.0'
    def get(path):
        ts = datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%S.%f')[:-3] + 'Z'
        sign = base64.b64encode(hmac.new(ok['secret_key'].encode(), (ts+'GET'+path).encode(), hashlib.sha256).digest()).decode()
        h = {'OK-ACCESS-KEY': ok['api_key'], 'OK-ACCESS-SIGN': sign, 'OK-ACCESS-TIMESTAMP': ts,
             'OK-ACCESS-PASSPHRASE': ok['passphrase'], 'Content-Type': 'application/json'}
        return sess.get('https://www.okx.com' + path, headers=h, timeout=15).json().get('data', [])
    recs, after = [], ''
    for _ in range(60):
        q = '/api/v5/account/positions-history?instType=SWAP&limit=100' + (f'&after={after}' if after else '')
        d = get(q)
        if not d: break
        recs += d
        after = d[-1]['uTime']
        if len(d) < 100: break
    opens = collections.Counter()
    for r in recs:
        opens[day_of(int(r['cTime']))] += 1
    json.dump(dict(opens), open(cache, 'w'))
    print('拉取', len(recs), '条, 累计天数', len(opens))
opens = {k: v for k, v in opens.items() if DAY0 <= k <= DAY1}

# ---- 2) 市场状态: 逐文件(每3个取1个+BTC) ----
files = sorted(glob.glob(f'{D5}/*.json'))
sample = files[::3]
btc = f'{D5}/BTC-USDT-SWAP_5m.json'
if btc in files and btc not in sample:
    sample.append(btc)
print('采样币数:', len(sample))
metrics = collections.defaultdict(lambda: {'up': 0, 'pin': 0, 'n': 0, 'ret': []})
prev_close = {}
for fi, f in enumerate(sample):
    try:
        obj = json.load(open(f))
    except Exception:
        continue
    rows = obj.get('rows') or []
    inst = os.path.basename(f).split('_')[0]
    daily = {}
    for row in rows:
        ts = int(row[0]); d = day_of(ts)
        if d < DAY0 or d > DAY1: continue
        h, c = float(row[2]), float(row[4])
        rec = daily.setdefault(d, {'h': 0.0, 'c': 0.0, 'last_ts': 0})
        if h > rec['h']: rec['h'] = h
        if ts >= rec['last_ts']:
            rec['last_ts'] = ts; rec['c'] = c
    del rows, obj
    days = sorted(daily)
    for i, d in enumerate(days):
        if i == 0:
            continue
        prev = daily[days[i - 1]]['c']
        if prev <= 0 or daily[d]['c'] <= 0 or daily[d]['h'] <= 0:
            continue
        ret = daily[d]['c'] / prev - 1
        dist = (daily[d]['h'] - daily[d]['c']) / daily[d]['h']
        m = metrics[d]
        m['up'] += 1 if ret > 0 else 0
        m['pin'] += 1 if dist < 0.01 else 0
        m['n'] += 1
        m['ret'].append(ret)
    if (fi + 1) % 30 == 0:
        print(f'  已解析 {fi+1}/{len(sample)} 文件...')
days = sorted(set(list(opens) + list(metrics)))
print(f'\n{"日期":11s}{"周":3s}{"开仓":>4s}{"广度%":>6s}{"贴顶%":>6s}{"均涨%":>7s}{"BTC%":>7s}  判定')
out = []
for d in days:
    m = metrics.get(d, {'up': 0, 'pin': 0, 'n': 0, 'ret': []})
    n = m['n'] or 1
    up, pin = m['up'] / n * 100, m['pin'] / n * 100
    meanret = sum(m['ret']) / n * 100 if m['ret'] else 0
    # BTC: 用 BTC-USDT-SWAP 该日 ret
    w = '一二三四五六日'[datetime.date(*map(int, d.split('-'))).weekday()]
    o = opens.get(d, 0)
    tag = '死水' if o <= 3 else ('满仓' if o >= 6 else '中')
    out.append((d, w, o, up, pin, meanret, tag))
for d, w, o, up, pin, mr, tag in out:
    print(f'{d:11s}周{w}{o:>4d}{up:>6.0f}{pin:>6.0f}{mr:>+7.2f}{"":>7s}  {tag}')
json.dump(out, open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch/dead_day_metrics.json', 'w'))

# ---- 3) 统计对比 ----
dead = [x for x in out if x[2] <= 3]
live = [x for x in out if x[2] >= 6]
def avg(xs, i): return sum(x[i] for x in xs) / len(xs) if xs else 0
print(f'\n== 对比 ==')
print(f'死水日 n={len(dead)}: 广度 {avg(dead,3):.0f}%  贴顶 {avg(dead,4):.0f}%  均涨 {avg(dead,5):+.2f}%')
print(f'满仓日 n={len(live)}: 广度 {avg(live,3):.0f}%  贴顶 {avg(live,4):.0f}%  均涨 {avg(live,5):+.2f}%')
print(f'全部   n={len(out)}: 广度 {avg(out,3):.0f}%  贴顶 {avg(out,4):.0f}%  均涨 {avg(out,5):+.2f}%')
# 死水日后1/2天恢复
rec1, rec2 = [], []
for i, x in enumerate(out):
    if x[2] <= 3:
        if i + 1 < len(out): rec1.append(out[i + 1][2])
        if i + 2 < len(out): rec2.append(out[i + 2][2])
print(f'死水日次日开仓: {rec1}  均值 {avg([(v,) for v in rec1],0):.1f}')
print(f'死水日隔日开仓: {rec2}  均值 {avg([(v,) for v in rec2],0):.1f}')
