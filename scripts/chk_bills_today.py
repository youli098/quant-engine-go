# -*- coding: utf-8 -*-
"""查 OKX 实盘账单，统计今天的真实盈亏结构（信号盈亏/手续费/强平）"""
import json, time, hmac, base64, hashlib, urllib.request, os, collections, datetime

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
cfg = json.load(open(os.path.join(ROOT, 'config.json'), encoding='utf-8'))
k = cfg['okx_real']
API, SEC, PASS = k['api_key'], k['secret_key'], k['passphrase']
PROXY = cfg.get('proxy') or ''

opener = urllib.request.build_opener(
    urllib.request.ProxyHandler({'http': PROXY, 'https': PROXY}) if PROXY else urllib.request.ProxyHandler({})
)

BASE = 'https://www.okx.com'


def sign(ts, method, path, body=''):
    msg = ts + method + path + body
    return base64.b64encode(hmac.new(SEC.encode(), msg.encode(), hashlib.sha256).digest()).decode()


def get(path):
    ts = datetime.datetime.utcnow().strftime('%Y-%m-%dT%H:%M:%S.') + '%03dZ' % (
        datetime.datetime.utcnow().microsecond // 1000)
    req = urllib.request.Request(BASE + path, method='GET')
    req.add_header('OK-ACCESS-KEY', API)
    req.add_header('OK-ACCESS-SIGN', sign(ts, 'GET', path))
    req.add_header('OK-ACCESS-TIMESTAMP', ts)
    req.add_header('OK-ACCESS-PASSPHRASE', PASS)
    req.add_header('Content-Type', 'application/json')
    req.add_header('User-Agent', 'Mozilla/5.0')
    for attempt in range(4):
        try:
            r = json.loads(opener.open(req, timeout=20).read().decode())
            if r.get('code') not in ('0', 0):
                print('  API err', r.get('code'), r.get('msg'))
                return []
            return r.get('data', [])
        except Exception as e:
            if attempt == 3:
                print('  fail', path, e)
                return []
            time.sleep(1.5)
    return []


# ---- 拉全部 SWAP 账单（分页 billId）----
bills, after = [], ''
while True:
    p = '/api/v5/account/bills?instType=SWAP&limit=100' + (('&after=' + after) if after else '')
    d = get(p)
    if not d:
        break
    bills += d
    after = d[-1]['billId']
    if len(d) < 100 or len(bills) > 3000:
        break
    time.sleep(0.12)

print('账单总条数 %d' % len(bills))
if not bills:
    raise SystemExit

# 北京时间边界
TZ8 = 8 * 3600 * 1000
def bj(ms):
    return datetime.datetime.utcfromtimestamp((int(ms) + TZ8) / 1000)

# 今天 = 北京 2026-08-01 00:00 起；另外单独看 11:12 之后
day_start = int(datetime.datetime(2026, 8, 1, 0, 0).timestamp() * 1000) + 0
# 用 utc 换算避免本机时区问题
day_start = int((datetime.datetime(2026, 8, 1, 0, 0) - datetime.datetime(1970, 1, 1)).total_seconds() * 1000) - TZ8
run_start = int((datetime.datetime(2026, 8, 1, 11, 12) - datetime.datetime(1970, 1, 1)).total_seconds() * 1000) - TZ8

TYPE = {'1': '划转', '2': '交易', '5': '强平', '8': '资金费', '6': '保证金划转', '7': '扣息'}


def report(label, lo):
    sel = [b for b in bills if int(b['ts']) >= lo]
    print('\n===== %s (%d 条) =====' % (label, len(sel)))
    if not sel:
        return
    agg = collections.defaultdict(lambda: [0.0, 0.0, 0])  # pnl, fee, n
    tot_pnl = tot_fee = 0.0
    for b in sel:
        t = b.get('type', '')
        pnl = float(b.get('pnl') or 0)
        fee = float(b.get('fee') or 0)
        agg[t][0] += pnl
        agg[t][1] += fee
        agg[t][2] += 1
        tot_pnl += pnl
        tot_fee += fee
    for t, (p, f, n) in sorted(agg.items(), key=lambda x: -abs(x[1][0]) - abs(x[1][1])):
        print('  type=%-3s %-6s 条数=%-4d 已实现pnl=%+.4f 手续费=%+.4f 净=%+.4f'
              % (t, TYPE.get(t, '?'), n, p, f, p + f))
    print('  ---- 合计 已实现pnl=%+.4f 手续费=%+.4f 净变动=%+.4f' % (tot_pnl, tot_fee, tot_pnl + tot_fee))

    # 按币归因（只看交易+强平）
    per = collections.defaultdict(lambda: [0.0, 0.0, 0, 0])  # pnl fee n liq
    for b in sel:
        if b.get('type') not in ('2', '5'):
            continue
        s = b.get('instId', '?')
        per[s][0] += float(b.get('pnl') or 0)
        per[s][1] += float(b.get('fee') or 0)
        if float(b.get('pnl') or 0) != 0:
            per[s][2] += 1
        if b.get('type') == '5':
            per[s][3] += 1
    rows = sorted(per.items(), key=lambda x: x[1][0] + x[1][1])
    print('  最亏 8:')
    for s, (p, f, n, liq) in rows[:8]:
        print('    %-22s 净%+.4f (pnl%+.4f fee%+.4f) 平仓%d笔%s' % (s, p + f, p, f, n, ' [强平]' if liq else ''))
    print('  最赚 8:')
    for s, (p, f, n, liq) in rows[-8:][::-1]:
        print('    %-22s 净%+.4f (pnl%+.4f fee%+.4f) 平仓%d笔%s' % (s, p + f, p, f, n, ' [强平]' if liq else ''))

    # 逐小时
    hourly = collections.defaultdict(lambda: [0.0, 0.0, 0])
    for b in sel:
        if b.get('type') not in ('2', '5'):
            continue
        h = bj(b['ts']).strftime('%m-%d %H')
        hourly[h][0] += float(b.get('pnl') or 0)
        hourly[h][1] += float(b.get('fee') or 0)
        if float(b.get('pnl') or 0) != 0:
            hourly[h][2] += 1
    print('  逐小时(北京):')
    for h in sorted(hourly):
        p, f, n = hourly[h]
        print('    %s  平仓%-3d 已实现%+.4f 手续费%+.4f 净%+.4f' % (h, n, p, f, p + f))


report('北京今天 00:00 起', day_start)
report('本轮实盘 11:12 起', run_start)

# 当前权益 + 持仓
bal = get('/api/v5/account/balance')
if bal:
    for d in bal[0].get('details', []):
        if d.get('ccy') == 'USDT':
            print('\n实盘USDT 权益=%s 可用=%s' % (d.get('eq'), d.get('availEq') or d.get('availBal')))
pos = get('/api/v5/account/positions?instType=SWAP')
print('当前持仓 %d 个' % len(pos))
for p in pos:
    if float(p.get('pos') or 0) == 0:
        continue
    print('  %-20s %s pos=%s 名义$%.2f 杠杆%s 均价%s 标记%s 浮盈%+.4f (%.2f%%)' % (
        p['instId'], p.get('posSide'), p.get('pos'),
        abs(float(p.get('notionalUsd') or 0)), p.get('lever'),
        p.get('avgPx'), p.get('markPx'),
        float(p.get('upl') or 0), float(p.get('uplRatio') or 0) * 100))
