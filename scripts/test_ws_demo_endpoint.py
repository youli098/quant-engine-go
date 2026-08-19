# -*- coding: utf-8 -*-
"""端到端实测：v1.25.4 的模拟盘 WS 端点是否真的返回模拟盘价格。

不是看代码，是真的连上两个 WS 端点各订阅同一批币，对比推送来的价格，
再和 REST 的实盘/模拟盘 ticker 交叉验证。

判定标准：demo WS 推的价格必须贴合 demo REST，而不是贴合 live REST。
"""
import json, os, time, threading, urllib.request, ssl

BASE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
cfg = json.load(open(os.path.join(BASE, 'config.json'), encoding='utf-8'))
PROXY = cfg.get('proxy')
UA = 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0'

LIVE_WS = "wss://ws.okx.com/ws/v5/public"
DEMO_WS = "wss://wspap.okx.com/ws/v5/public?brokerId=9999"
# 选价差最大的冷门币 + 两个主流币做对照
SYMS = ["YB-USDT-SWAP", "CAP-USDT-SWAP", "BOME-USDT-SWAP", "BTC-USDT-SWAP", "ETH-USDT-SWAP"]

_op = urllib.request.build_opener(
    urllib.request.ProxyHandler({'http': PROXY, 'https': PROXY})) if PROXY else urllib.request.build_opener()


def rest_ticker(sym, demo):
    h = {'User-Agent': UA}
    if demo:
        h['x-simulated-trading'] = '1'
    r = urllib.request.Request(f'https://www.okx.com/api/v5/market/ticker?instId={sym}', headers=h)
    d = json.loads(_op.open(r, timeout=15).read())
    if d['code'] != '0' or not d['data']:
        return None
    return float(d['data'][0]['last'])


def ws_collect(url, syms, seconds=12):
    """连 WS 收集价格。返回 {sym: price}"""
    import websocket
    got = {}
    proxy_host = proxy_port = None
    if PROXY:
        p = urllib.parse.urlparse(PROXY)
        proxy_host, proxy_port = p.hostname, p.port

    def on_open(ws):
        ws.send(json.dumps({"op": "subscribe",
                            "args": [{"channel": "tickers", "instId": s} for s in syms]}))

    def on_message(ws, msg):
        try:
            d = json.loads(msg)
        except Exception:
            return
        for it in d.get('data', []) or []:
            if 'instId' in it and 'last' in it:
                got[it['instId']] = float(it['last'])
        if len(got) >= len(syms):
            ws.close()

    ws = websocket.WebSocketApp(url, on_open=on_open, on_message=on_message)
    t = threading.Thread(target=lambda: ws.run_forever(
        sslopt={"cert_reqs": ssl.CERT_NONE},
        http_proxy_host=proxy_host, http_proxy_port=proxy_port,
        proxy_type="http" if proxy_host else None), daemon=True)
    t.start()
    deadline = time.time() + seconds
    while time.time() < deadline and len(got) < len(syms):
        time.sleep(0.3)
    try:
        ws.close()
    except Exception:
        pass
    return got


import urllib.parse
print('# v1.25.4 模拟盘 WS 端点端到端实测\n')
print(f'实盘端点: {LIVE_WS}')
print(f'模拟盘端点: {DEMO_WS}')
print(f'代理: {PROXY}\n')

print('拉取 REST 基准价...')
rest = {}
for s in SYMS:
    rest[s] = (rest_ticker(s, False), rest_ticker(s, True))

print('连接实盘 WS...')
live = ws_collect(LIVE_WS, SYMS)
print(f'  收到 {len(live)}/{len(SYMS)} 个币的推送')
print('连接模拟盘 WS...')
demo = ws_collect(DEMO_WS, SYMS)
print(f'  收到 {len(demo)}/{len(SYMS)} 个币的推送\n')

print('## 四方对比\n')
print('| 币种 | REST实盘 | REST模拟盘 | WS实盘推送 | WS模拟盘推送 | demo WS 贴合谁? |')
print('|---|---|---|---|---|---|')
verdicts = []
for s in SYMS:
    lr, dr = rest[s]
    lw, dw = live.get(s), demo.get(s)
    short = s.replace('-USDT-SWAP', '')

    def fmt(v):
        return f'{v:.8g}' if v is not None else '—'

    verdict = '?'
    if dw is not None and lr is not None and dr is not None:
        # 贴合判定：离哪个 REST 更近
        d_live = abs(dw - lr) / lr
        d_demo = abs(dw - dr) / dr
        if abs(lr - dr) / lr < 0.005:
            verdict = '两市场同价(无法区分)'
        elif d_demo < d_live:
            verdict = '✅ 模拟盘'
            verdicts.append(True)
        else:
            verdict = '❌ 实盘(修复无效!)'
            verdicts.append(False)
    print(f'| {short} | {fmt(lr)} | {fmt(dr)} | {fmt(lw)} | {fmt(dw)} | {verdict} |')

print('\n## 判定\n')
discriminating = [s for s in SYMS
                  if rest[s][0] and rest[s][1] and abs(rest[s][0] - rest[s][1]) / rest[s][0] >= 0.005]
print(f'有区分度的币种（两市场价差≥0.5%）: {[s.replace("-USDT-SWAP","") for s in discriminating]}')
if not verdicts:
    print('\n⚠️ 无有效判定样本（可能 WS 未收到推送，或所选币种两市场同价）')
elif all(verdicts):
    print(f'\n✅ **修复有效**：模拟盘 WS 端点推送的是模拟盘价格（{len(verdicts)}/{len(verdicts)} 个可判定币种全部贴合模拟盘 REST）')
else:
    print(f'\n❌ **修复无效**：{verdicts.count(False)}/{len(verdicts)} 个币种的 demo WS 推送仍贴合实盘价')
