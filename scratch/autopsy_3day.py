# -*- coding: utf-8 -*-
"""三天尸检: OKX台账(cTime=真开仓) × 5m K线上下文
   产出: 每笔入场画像(前1h/6h/24h/区间/连阳/时段) + 入场后走势(MAE/最大浮盈) + 分层归因"""
import json, time, requests, hmac, hashlib, base64
import numpy as np
from datetime import datetime, timezone, timedelta

CST = timezone(timedelta(hours=8))
PROXY = {'http': 'http://127.0.0.1:7890', 'https': 'http://127.0.0.1:7890'}
cfg = json.load(open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/config.json'))
ok = cfg['okx_real']
KEY, SEC, PAS = ok['api_key'], ok['secret_key'], ok['passphrase']

def fetch_ledger():
    s = requests.Session(); s.proxies = PROXY; s.headers['User-Agent'] = 'Mozilla/5.0'
    trades = []
    for _ in range(8):
        ts = datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%S.%f')[:-3] + 'Z'
        q = 'instType=SWAP&limit=100' + (f'&after={trades[-1]["uTime"]}' if trades else '')
        path = '/api/v5/account/positions-history?' + q
        mac = hmac.new(SEC.encode(), (ts + 'GET' + path).encode(), hashlib.sha256).digest()
        h = {'OK-ACCESS-KEY': KEY, 'OK-ACCESS-SIGN': base64.b64encode(mac).decode(),
             'OK-ACCESS-TIMESTAMP': ts, 'OK-ACCESS-PASSPHRASE': PAS, 'Content-Type': 'application/json'}
        d = s.get('https://www.okx.com' + path, headers=h, timeout=15).json().get('data', [])
        if not d: break
        trades += d
        if len(d) < 100: break
        time.sleep(0.2)
    return trades

def topup(coin, pages=6):
    p = f'D:/okx/5m/{coin}_5m.json'
    try:
        rows = json.load(open(p))['rows']
    except Exception:
        rows = []
    have = {int(x[0]) for x in rows}
    s = requests.Session(); s.proxies = PROXY; s.headers['User-Agent'] = 'Mozilla/5.0'
    new = []
    after = ''
    for _ in range(pages):
        params = {'instId': coin, 'bar': '5m', 'limit': '300'}
        if after: params['after'] = after
        d = None
        for attempt in range(4):
            try:
                d = s.get('https://www.okx.com/api/v5/market/history-candles', params=params, timeout=15).json().get('data', [])
                break
            except Exception:
                time.sleep(1.5)
        if not d: break
        new += [x[:9] for x in d if int(x[0]) not in have and int(x[0]) not in {int(y[0]) for y in new}]
        after = d[-1][0]
        time.sleep(0.25)
    merged = rows + new
    merged.sort(key=lambda x: int(x[0]))
    merged = merged[-6000:]
    json.dump({'inst': coin, 'bar': '5m', 'rows': merged}, open(p, 'w'))
    return len(new)

def main():
    trades = fetch_ledger()
    json.dump(trades, open('C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch/ledger_1004.json', 'w'))
    CSTt = timezone(timedelta(hours=8))
    sel = []
    for t in trades:
        cts = int(t['cTime']) / 1000
        dt = datetime.fromtimestamp(cts, CSTt)
        if dt >= datetime(2026, 10, 1, tzinfo=CSTt):
            sel.append(t)
    coins = sorted({t['instId'] for t in sel})
    print(f'三日交易 {len(sel)} 笔, 涉及 {len(coins)} 币, 补数据...')
    for c in coins:
        n = topup(c)
        print(f'  {c}: +{n}', flush=True)

    # 逐笔入场画像
    print(f'\n{"开仓CST":13s} {"币":10s} {"向":3s} {"盈亏U":>7s} | {"前1h":>6s} {"前6h":>6s} {"前24h":>6s} {"区间":>4s} {"连阳":>4s} {"MAE%":>6s} {"MFE%":>6s} 结局')
    recs = []
    for t in sel:
        coin = t['instId']
        cts = int(t['cTime'])
        epx = float(t['openAvgPx'] or 0)
        pnl = float(t.get('realizedPnl') or 0) + float(t.get('fee') or 0) + float(t.get('fundingFee') or 0)
        side = t.get('direction', '')
        dt = datetime.fromtimestamp(cts / 1000, CSTt)
        try:
            rows = json.load(open(f'D:/okx/5m/{coin}_5m.json'))['rows']
        except Exception:
            continue
        ts = np.array([int(x[0]) for x in rows], np.int64)
        c = np.array([float(x[4]) for x in rows], np.float64)
        o = np.array([float(x[1]) for x in rows], np.float64)
        h = np.array([float(x[2]) for x in rows], np.float64)
        l = np.array([float(x[3]) for x in rows], np.float64)
        i = int(np.searchsorted(ts, cts, side='right')) - 1
        if i < 288: continue
        px0 = epx if epx > 0 else c[i]
        pre1 = (px0 / c[i-12] - 1) * 100
        pre6 = (px0 / c[i-72] - 1) * 100
        pre24 = (px0 / c[i-288] - 1) * 100
        h24, l24 = c[i-288:i+1].max(), c[i-288:i+1].min()
        rng = (px0 - l24) / (h24 - l24) * 100 if h24 > l24 else 50
        ups = float((c[i-72:i] > o[i-72:i]).mean()) * 100
        # MAE/MFE: 入场后6小时
        j = min(i + 72, len(c) - 1)
        seg_h, seg_l = h[i:j], l[i:j]
        if side == 'sell':
            mae = (seg_h.max() / px0 - 1) * 100
            mfe = (px0 / seg_l.min() - 1) * 100
        else:
            mae = (px0 / seg_l.min() - 1) * 100
            mfe = (seg_h.max() / px0 - 1) * 100
        recs.append(dict(t=dt.strftime('%m-%d %H:%M'), coin=coin.replace('-USDT-SWAP',''), side=side,
                         pnl=pnl, pre1=pre1, pre6=pre6, pre24=pre24, rng=rng, ups=ups, mae=mae, mfe=mfe))
        print(f'{dt.strftime("%m-%d %H:%M"):13s} {coin.replace("-USDT-SWAP",""):10s} {side[:3]:3s} {pnl:>+7.2f} | {pre1:>+5.1f}% {pre6:>+5.1f}% {pre24:>+5.1f}% {rng:>4.0f} {ups:>4.0f} {mae:>+5.1f}% {mfe:>+5.1f}%')

    # 分层归因
    losers = [r for r in recs if r['pnl'] < -0.5]
    winners = [r for r in recs if r['pnl'] > 0.5]
    print(f'\n=== 分层(亏{len(losers)}笔 vs 赢{len(winners)}笔, ±0.5U以上) ===')
    for name, grp in (('亏单', losers), ('赢单', winners)):
        if not grp: continue
        a = lambda k: np.mean([g[k] for g in grp])
        print(f'{name}: 前1h{a("pre1"):+.1f}% 前6h{a("pre6"):+.1f}% 前24h{a("pre24"):+.1f}% 区间{a("rng"):.0f}% 连阳{a("ups"):.0f}% MAE{a("mae"):+.1f}% MFE{a("mfe"):+.1f}%')
    print('\n=== 追空检验(做空单, 入场前6h动量分层) ===')
    shorts = [r for r in recs if str(r['side']).lower() == 'short']
    for label, pred in (('前6h>+1%(追空)', lambda r: r['pre6'] > 1.0), ('前6h 0~+1%', lambda r: 0 < r['pre6'] <= 1.0), ('前6h<=0(逆势空)', lambda r: r['pre6'] <= 0)):
        g = [r for r in shorts if pred(r)]
        if g:
            print(f'{label}: {len(g)}笔 合计{sum(r["pnl"] for r in g):+.2f}U 均MAE{np.mean([r["mae"] for r in g]):+.1f}%')
    print('\n=== 24h区间位置分层(做空) ===')
    for label, pred in (('区间>80%(顶部追空)', lambda r: r['rng'] > 80), ('区间50-80%', lambda r: 50 <= r['rng'] <= 80), ('区间<50%', lambda r: r['rng'] < 50)):
        g = [r for r in shorts if pred(r)]
        if g:
            print(f'{label}: {len(g)}笔 合计{sum(r["pnl"] for r in g):+.2f}U')

if __name__ == '__main__':
    main()
