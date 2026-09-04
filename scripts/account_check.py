# -*- coding: utf-8 -*-
"""只读查询 OKX 模拟盘+实盘 两个账户的 权益/持仓, 定位引擎实际交易在哪个盘."""
import json, hmac, hashlib, base64, time, urllib.request
from datetime import datetime, timezone

cfg = json.load(open(r'C:\Users\A\Desktop\text\quant-engine-go\config.json', encoding='utf-8'))
PROXY = cfg.get('proxy', '')
if PROXY:
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({'http': PROXY, 'https': PROXY}))
else:
    opener = urllib.request.build_opener()

def ts():
    return datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%S.%f')[:-3] + 'Z'

def call(section, path):
    s = cfg[section]
    if not s.get('api_key'):
        return {'error': 'no key'}
    t = ts()
    msg = t + 'GET' + path
    sign = base64.b64encode(hmac.new(s['secret_key'].encode(), msg.encode(), hashlib.sha256).digest()).decode()
    req = urllib.request.Request('https://www.okx.com' + path, headers={'User-Agent': 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36'})
    req.add_header('OK-ACCESS-KEY', s['api_key'])
    req.add_header('OK-ACCESS-SIGN', sign)
    req.add_header('OK-ACCESS-TIMESTAMP', t)
    req.add_header('OK-ACCESS-PASSPHRASE', s['passphrase'])
    if s.get('demo'):
        req.add_header('x-simulated-trading', '1')
    with opener.open(req, timeout=25) as r:
        return json.loads(r.read().decode())

for section in ('okx', 'okx_real'):
    print(f"\n========== {section} (demo={cfg[section].get('demo')}) ==========")
    bal = call(section, '/api/v5/account/balance?ccy=USDT')
    if 'error' in bal or bal.get('code') != '0':
        print("  balance 查询失败:", bal.get('msg', bal.get('error'))[:60] if isinstance(bal, dict) else bal)
    else:
        det = bal['data'][0].get('details', [])
        for x in det:
            if x.get('ccy') == 'USDT':
                print(f"  USDT: 可用余额={x.get('availBal')} 总权益eq={x.get('eq')} 逐仓权益={x.get('isoEq')}")
        tot = bal['data'][0].get('totalEq')
        print(f"  账户总权益(totalEq): ${tot}")
    pos = call(section, '/api/v5/account/positions?instType=SWAP')
    if pos.get('code') == '0':
        ps = [p for p in pos['data'] if float(p.get('pos', 0) or 0) != 0]
        print(f"  持仓数: {len(ps)}")
        for p in ps[:12]:
            upl = float(p.get('upl', 0) or 0)
            print(f"    {p['instId']:<20}{p['posSide']:<6} 数量={p['pos']:<10} 保证金={p.get('margin','?'):<10} 未实现盈亏={upl:+.2f}$ 均价={p.get('avgPx')}")
    else:
        print("  positions 查询失败:", pos.get('msg', '')[:60] if isinstance(pos, dict) else pos)
    time.sleep(0.3)
