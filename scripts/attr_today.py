import json, time, hmac, hashlib, base64, datetime
from urllib.request import Request, build_opener, ProxyHandler

cfg = json.load(open('config.json'))
rk = cfg['okx_real']
key, secret, passphrase = rk['api_key'], rk['secret_key'], rk['passphrase']
_op = build_opener(ProxyHandler({'http': cfg['proxy'], 'https': cfg['proxy']}))

def get(path):
    ts = datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%S.000Z')
    msg = ts + 'GET' + path
    sig = base64.b64encode(hmac.new(secret.encode(), msg.encode(), hashlib.sha256).digest()).decode()
    req = Request('https://www.okx.com' + path)
    for k, v in {'OK-ACCESS-KEY': key, 'OK-ACCESS-SIGN': sig,
                 'OK-ACCESS-TIMESTAMP': ts, 'OK-ACCESS-PASSPHRASE': passphrase,
                 'User-Agent': 'QuantEngine-Go/1.0'}.items():
        req.add_header(k, v)
    return json.loads(_op.open(req, timeout=15).read())

def side_of(p):
    # posSide=net 时，pos 正负代表多/空
    return 'buy' if float(p.get('pos', '0')) > 0 else 'sell'

# 今天北京时间 00:00 = UTC 前一天 16:00
beijing_today = int(datetime.datetime(2026, 8, 5, 0, 0, 0,
    tzinfo=datetime.timezone(datetime.timedelta(hours=8))).timestamp() * 1000)

# === 当前开仓（归因：价格是否朝反方向走）===
pos = get('/api/v5/account/positions?instType=SWAP')
opens = [p for p in pos.get('data', []) if float(p.get('pos', '0')) != 0]
print('=== 当前开仓 %d 个（实盘）===' % len(opens))
for p in opens:
    s = side_of(p)
    upl = float(p['upl'])              # 美元未实现盈亏
    uplr = float(p['uplRatio']) * 100 # 保证金比例
    fee = float(p.get('realizedPnl', '0'))
    print('%-20s %-4s 开%s 现%s 未实现=%s$ (保证金%s%%) realizedPnl=%s$ fee=%s$' % (
        p['instId'], s, p['avgPx'], p['last'],
        ('+' if upl >= 0 else '') + str(round(upl, 4)),
        round(uplr, 2), p.get('realizedPnl', '0'), p.get('fee', '0')))

# === 今日已平仓（方向归因）===
ph = get('/api/v5/account/positions-history?instType=SWAP&limit=100')
rows = ph.get('data', [])
today = [r for r in rows if int(r.get('uTime', '0')) >= beijing_today]
print('\n=== 今日已平仓 %d 笔 ===' % len(today))
tot = lpnl = spnl = 0.0; win = lose = 0
sl_cnt = tp_cnt = oth_cnt = 0
for r in today:
    pnl = float(r.get('pnl', '0')); tot += pnl
    if pnl >= 0: win += 1
    else: lose += 1
    if r['direction'] == 'long': lpnl += pnl
    else: spnl += pnl
    t = r.get('type', '?')
    if t == '3' or t == '4': tp_cnt += 1   # 平仓/强平
    else: oth_cnt += 1
    print('%-20s %-5s pnl=%s%s 开%s 平%s type=%s' % (
        r['instId'], r['direction'],
        ('+' if pnl >= 0 else ''), round(pnl, 4),
        r['openAvgPx'], r['closeAvgPx'], t))
print('\n汇总: 总已实现pnl=%s$ 胜%d/负%d | 做多pnl=%s$ 做空pnl=%s$' % (
    round(tot, 4), win, lose, round(lpnl, 4), round(spnl, 4)))
print('平仓类型: 平仓/强平%d 减仓等其他%d' % (tp_cnt, oth_cnt))
