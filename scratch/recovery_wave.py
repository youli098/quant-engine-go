# -*- coding: utf-8 -*-
# 作用: 恢复浪解剖 —— 114天真账里每个死水连击结束后的放量日, 钱从哪来、怎么多抓。
#       分析维度: ①恢复日开仓/盈亏 vs 普通活跃日 ②按当日开仓序位(第几笔)看盈亏集中度
#       ③按开仓小时看波峰 ④持仓时长 ⑤股票币vs加密币 —— 全部用OKX台账(realizedPnl=含费净盈亏)。
import json, os, datetime, collections, hmac, base64, hashlib, time

CACHE = 'C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch/okx_ledger_full.json'
if os.path.exists(CACHE):
    recs = json.load(open(CACHE))
else:
    import requests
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
        time.sleep(0.15)
    json.dump(recs, open(CACHE, 'w'))
    print('台账缓存:', len(recs), '条')

STOCK = set()
src = open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/internal/risk/gate_basic.go', encoding='utf-8').read()
import re
m = re.search(r'stockTokenSet\s*=\s*map\[string\]bool\{(.*?)\n\}', src, re.S)
STOCK = set(re.findall(r'"([A-Z0-9]+)"', m.group(1)))

trades = []
for r in recs:
    ct, ut = int(r['cTime']), int(r['uTime'])
    d = datetime.datetime.fromtimestamp(ct / 1000)
    sym = r['instId'].split('-')[0]
    trades.append({
        'day': d.strftime('%Y-%m-%d'), 'hour': d.hour, 'ts': ct,
        'sym': sym, 'stock': sym in STOCK,
        'pnl': float(r['realizedPnl']), 'hold_min': (ut - ct) / 60000,
    })
by_day = collections.defaultdict(list)
for t in trades:
    by_day[t['day']].append(t)
for d in by_day:
    by_day[d].sort(key=lambda t: t['ts'])

# 死水连击段(<=3开仓)与其后恢复日
days = sorted(by_day)
streaks, run = [], []
for d in days:
    if len(by_day[d]) <= 3: run.append(d)
    else:
        if run: streaks.append(run); run = []
if run: streaks.append(run)
print(f'\n死水连击段: {[ (s[0][5:], len(s)) for s in streaks ]}')
RECOVER = []   # (恢复日, 距连击结束第几天)
for s in streaks:
    end_i = days.index(s[-1])
    for k in range(1, 4):
        if end_i + k < len(days):
            RECOVER.append((days[end_i + k], k))

rec_days = {d for d, k in RECOVER}
norm_days = {d for d in days if d not in rec_days and len(by_day[d]) >= 6}

def agg(dayset, label):
    ts = [t for d in dayset for t in by_day[d]]
    if not ts:
        print(label, '无数据'); return
    n = len(ts)
    tot = sum(t['pnl'] for t in ts)
    win = sum(1 for t in ts if t['pnl'] > 0)
    print(f'{label}: {len(dayset)}天 {n}笔  总盈亏${tot:+.1f}  每笔${tot/n:+.2f}  胜率{win/n*100:.0f}%  持仓中位{sorted(t["hold_min"] for t in ts)[n//2]:.0f}min')

agg(rec_days, '恢复浪日(死水后1-3天)')
agg(norm_days, '普通活跃日        ')

print('\n== 恢复浪: 按当日开仓序位看钱(第几笔进的) ==')
rank_pnl = collections.defaultdict(lambda: [0, 0.0])
for d in sorted(rec_days):
    for i, t in enumerate(by_day[d]):
        bucket = min(i // 4, 3)   # 0:第1-4笔 1:5-8 2:9-12 3:13+
        rank_pnl[bucket][0] += 1
        rank_pnl[bucket][1] += t['pnl']
for b in sorted(rank_pnl):
    n, p = rank_pnl[b]
    lbl = ['第1-4笔', '第5-8笔', '第9-12笔', '第13笔+'][b]
    print(f'  {lbl:9s} {n:3d}笔  ${p:+8.1f}  每笔${p/n:+.2f}')

print('\n== 恢复浪: 按开仓小时(UTC+8) ==')
hour_pnl = collections.defaultdict(lambda: [0, 0.0])
for d in sorted(rec_days):
    for t in by_day[d]:
        hour_pnl[t['hour']][0] += 1
        hour_pnl[t['hour']][1] += t['pnl']
for h in sorted(hour_pnl):
    n, p = hour_pnl[h]
    print(f'  {h:02d}时  {n:3d}笔  ${p:+8.1f}')

print('\n== 恢复浪: 币类拆分 ==')
for kind, f in [('美股币', lambda t: t['stock']), ('加密币', lambda t: not t['stock'])]:
    ts = [t for d in rec_days for t in by_day[d] if f(t)]
    if ts:
        tot = sum(t['pnl'] for t in ts)
        win = sum(1 for t in ts if t['pnl'] > 0)
        print(f'  {kind}: {len(ts)}笔 ${tot:+.1f} 每笔${tot/len(ts):+.2f} 胜率{win/len(ts)*100:.0f}%')

print('\n== 恢复浪逐日明细 ==')
for d, k in RECOVER:
    ts = by_day[d]
    tot = sum(t['pnl'] for t in ts)
    print(f'  {d}(恢复第{k}天) {len(ts):3d}笔 ${tot:+7.1f} 每笔${tot/len(ts) if ts else 0:+.2f}')
