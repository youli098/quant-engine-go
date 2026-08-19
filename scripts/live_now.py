"""当前实盘持仓 + 账户权益"""
import json, time, hmac, base64, hashlib, urllib.request, urllib.parse, datetime, os

BASE = "https://www.okx.com"
CFG = os.path.join(os.path.dirname(__file__), "..", "config.json")
c = json.load(open(CFG, encoding="utf-8"))["okx_real"]
AK, SK, PP = c["api_key"], c["secret_key"], c["passphrase"]


def get(path, params=None):
    if params:
        path = path + "?" + urllib.parse.urlencode(params)
    ts = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.") + "%03dZ" % (
        datetime.datetime.now().microsecond // 1000)
    sig = base64.b64encode(hmac.new(SK.encode(), (ts + "GET" + path).encode(), hashlib.sha256).digest()).decode()
    req = urllib.request.Request(BASE + path, method="GET")
    for k, v in (("OK-ACCESS-KEY", AK), ("OK-ACCESS-SIGN", sig), ("OK-ACCESS-TIMESTAMP", ts),
                 ("OK-ACCESS-PASSPHRASE", PP), ("Content-Type", "application/json"), ("User-Agent", "Mozilla/5.0")):
        req.add_header(k, v)
    for a in range(3):
        try:
            with urllib.request.urlopen(req, timeout=20) as r:
                d = json.loads(r.read())
            if d.get("code") not in ("0", 0):
                print("ERR", d.get("code"), d.get("msg"));  return []
            return d["data"]
        except Exception as e:
            if a == 2:
                print("FAIL", e);  return []
            time.sleep(1)


CST = datetime.timezone(datetime.timedelta(hours=8))
bal = get("/api/v5/account/balance")
if bal:
    d = bal[0]
    usdt = [x for x in d.get("details", []) if x["ccy"] == "USDT"]
    print(f"实盘权益 totalEq=${float(d.get('totalEq') or 0):.4f}")
    if usdt:
        u = usdt[0]
        print(f"  USDT eq=${float(u.get('eq') or 0):.4f} 可用=${float(u.get('availEq') or u.get('availBal') or 0):.4f} 占用保证金=${float(u.get('imr') or 0):.4f} 未实现={float(u.get('upl') or 0):+.4f}")

pos = get("/api/v5/account/positions", {"instType": "SWAP"})
pos = [p for p in pos if float(p.get("pos") or 0) != 0]
print(f"\n当前持仓 {len(pos)} 个")
if pos:
    print(f"{'币':<18}{'方向':<6}{'开价':>12}{'现价':>12}{'涨跌%':>8}{'浮盈$':>9}{'ROE%':>8}{'杠杆':>5}{'名义$':>9}{'保证金$':>9}  {'开仓时间'}")
    tot = 0.0
    for p in sorted(pos, key=lambda x: float(x.get("upl") or 0)):
        op = float(p.get("avgPx") or 0);  mk = float(p.get("markPx") or 0)
        side = p.get("posSide") if p.get("posSide") in ("long", "short") else ("long" if float(p["pos"]) > 0 else "short")
        chg = (mk - op) / op * 100 if op else 0
        upl = float(p.get("upl") or 0);  tot += upl
        roe = float(p.get("uplRatio") or 0) * 100
        notional = float(p.get("notionalUsd") or 0)
        mgn = float(p.get("margin") or p.get("imr") or 0)
        t = datetime.datetime.fromtimestamp(int(p["cTime"]) / 1000, CST)
        print(f"{p['instId'][:17]:<18}{side:<6}{op:>12.6g}{mk:>12.6g}{chg:>+8.2f}{upl:>+9.3f}{roe:>+8.1f}{p.get('lever',''):>5}{notional:>9.2f}{mgn:>9.3f}  {t.strftime('%m-%d %H:%M:%S')}")
    print(f"{'合计浮盈':<18}{tot:+.4f}")
    nl = sum(1 for p in pos if (p.get("posSide") == "long" or float(p["pos"]) > 0))
    ll = sum(float(p.get("upl") or 0) for p in pos if (p.get("posSide") == "long" or float(p["pos"]) > 0))
    ns = len(pos) - nl
    ls = tot - ll
    print(f"做多{nl}个 浮盈{ll:+.4f} | 做空{ns}个 浮盈{ls:+.4f}")

orders = get("/api/v5/trade/orders-pending", {"instType": "SWAP"})
print(f"\n挂单中 {len(orders)} 个")
for o in orders:
    print(f"  {o['instId']:<18}{o.get('side'):<5}{o.get('ordType'):<8} px={o.get('px')} sz={o.get('sz')} state={o.get('state')}")
algos = get("/api/v5/trade/orders-algo-pending", {"instType": "SWAP", "ordType": "oco"})
print(f"OCO保护单 {len(algos)} 个: " + ", ".join(a["instId"] for a in algos))
