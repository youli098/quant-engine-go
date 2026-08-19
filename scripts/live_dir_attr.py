"""实盘按方向归因：走 OKX /api/v5/account/positions-history（含方向/开平价/已实现盈亏/手续费/平仓类型）"""
import json, time, hmac, base64, hashlib, urllib.request, urllib.parse, collections, datetime, os

BASE = "https://www.okx.com"
CFG = os.path.join(os.path.dirname(__file__), "..", "config.json")
c = json.load(open(CFG, encoding="utf-8"))["okx_real"]
AK, SK, PP = c["api_key"], c["secret_key"], c["passphrase"]


def sign(ts, method, path, body=""):
    msg = ts + method + path + body
    return base64.b64encode(hmac.new(SK.encode(), msg.encode(), hashlib.sha256).digest()).decode()


def get(path, params=None):
    if params:
        path = path + "?" + urllib.parse.urlencode(params)
    ts = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.") + "%03dZ" % (
        datetime.datetime.now().microsecond // 1000)
    req = urllib.request.Request(BASE + path, method="GET")
    req.add_header("OK-ACCESS-KEY", AK)
    req.add_header("OK-ACCESS-SIGN", sign(ts, "GET", path))
    req.add_header("OK-ACCESS-TIMESTAMP", ts)
    req.add_header("OK-ACCESS-PASSPHRASE", PP)
    req.add_header("Content-Type", "application/json")
    req.add_header("User-Agent", "Mozilla/5.0")
    for attempt in range(3):
        try:
            with urllib.request.urlopen(req, timeout=20) as r:
                d = json.loads(r.read())
            if d.get("code") not in ("0", 0):
                print("ERR", d.get("code"), d.get("msg"))
                return []
            return d["data"]
        except Exception as e:
            if attempt == 2:
                print("FAIL", path, e)
                return []
            time.sleep(1)


rows, after = [], None
while True:
    p = {"instType": "SWAP", "limit": "100"}
    if after:
        p["after"] = after
    batch = get("/api/v5/account/positions-history", p)
    if not batch:
        break
    rows += batch
    after = batch[-1]["posId"]
    if len(batch) < 100:
        break
    time.sleep(0.2)

print("总平仓记录:", len(rows))
if not rows:
    raise SystemExit

CST = datetime.timezone(datetime.timedelta(hours=8))
TYPE = {"1": "部分平仓", "2": "完全平仓", "3": "强平", "4": "自动减仓", "5": "穿仓亏损", "6": "系统换币"}


def bj(ms):
    return datetime.datetime.fromtimestamp(int(ms) / 1000, CST)


for r in rows:
    r["_t"] = bj(r["uTime"])
    r["_pnl"] = float(r.get("realizedPnl") or 0)
    r["_fee"] = float(r.get("fee") or 0)
    r["_fund"] = float(r.get("fundingFee") or 0)
    r["_pnlRaw"] = float(r.get("pnl") or 0)
    r["_dir"] = r.get("direction") or r.get("posSide") or "?"

rows.sort(key=lambda x: x["_t"])
print("时间范围:", rows[0]["_t"], "→", rows[-1]["_t"])

# 按日+方向
print("\n=== 按日期 x 方向（已实现盈亏含手续费）===")
agg = collections.defaultdict(lambda: [0, 0.0, 0.0, 0.0, 0])
for r in rows:
    k = (r["_t"].strftime("%m-%d"), r["_dir"])
    a = agg[k]
    a[0] += 1
    a[1] += r["_pnl"]
    a[2] += r["_pnlRaw"]
    a[3] += r["_fee"] + r["_fund"]
    a[4] += 1 if r["_pnlRaw"] > 0 else 0
print(f"{'日期':<7}{'方向':<7}{'笔数':>5}{'净盈亏':>10}{'毛盈亏':>10}{'费用':>9}{'胜率':>7}{'PF':>7}")
for k in sorted(agg):
    n, pnl, raw, fee, w = agg[k]
    sub = [r["_pnlRaw"] for r in rows if (r["_t"].strftime("%m-%d"), r["_dir"]) == k]
    gp = sum(x for x in sub if x > 0)
    gl = -sum(x for x in sub if x < 0)
    pf = gp / gl if gl > 0 else float("inf")
    print(f"{k[0]:<7}{k[1]:<7}{n:>5}{pnl:>10.3f}{raw:>10.3f}{fee:>9.3f}{w/n*100:>6.1f}%{pf:>7.2f}")

print("\n=== 汇总 x 方向 ===")
for d in ("long", "short"):
    sub = [r for r in rows if r["_dir"] == d]
    if not sub:
        continue
    n = len(sub)
    pnl = sum(r["_pnl"] for r in sub)
    raw = sum(r["_pnlRaw"] for r in sub)
    fee = sum(r["_fee"] + r["_fund"] for r in sub)
    w = sum(1 for r in sub if r["_pnlRaw"] > 0)
    gp = sum(r["_pnlRaw"] for r in sub if r["_pnlRaw"] > 0)
    gl = -sum(r["_pnlRaw"] for r in sub if r["_pnlRaw"] < 0)
    print(f"{d:<6} 笔数{n:>4} 净{pnl:>9.3f} 毛{raw:>9.3f} 费{fee:>8.3f} 胜率{w/n*100:>5.1f}% PF={gp/gl if gl else 999:.2f} 单笔均{raw/n:+.4f}")

print("\n=== 平仓类型 x 方向 ===")
t2 = collections.defaultdict(lambda: [0, 0.0])
for r in rows:
    k = (r["_dir"], TYPE.get(str(r.get("type")), r.get("type")))
    t2[k][0] += 1
    t2[k][1] += r["_pnlRaw"]
for k in sorted(t2):
    print(f"  {k[0]:<6}{k[1]:<8} {t2[k][0]:>4}笔  毛盈亏{t2[k][1]:>9.3f}")

print("\n=== 做多明细（毛盈亏升序，最多25条）===")
lg = sorted([r for r in rows if r["_dir"] == "long"], key=lambda x: x["_pnlRaw"])
print(f"{'时间':<17}{'币':<16}{'开价':>12}{'平价':>12}{'涨跌%':>8}{'毛':>8}{'费':>7}{'杠杆':>5} {'平仓类型'}")
for r in lg[:25]:
    op = float(r.get("openAvgPx") or 0)
    cp = float(r.get("closeAvgPx") or 0)
    chg = (cp - op) / op * 100 if op else 0
    print(f"{r['_t'].strftime('%m-%d %H:%M:%S'):<17}{r['instId'][:15]:<16}{op:>12.6g}{cp:>12.6g}{chg:>+8.2f}{r['_pnlRaw']:>8.3f}{r['_fee']+r['_fund']:>7.3f}{r.get('lever',''):>5} {TYPE.get(str(r.get('type')),'')}")

print("\n=== 做空明细（毛盈亏升序，最多15条）===")
sh = sorted([r for r in rows if r["_dir"] == "short"], key=lambda x: x["_pnlRaw"])
for r in sh[:15]:
    op = float(r.get("openAvgPx") or 0)
    cp = float(r.get("closeAvgPx") or 0)
    chg = (cp - op) / op * 100 if op else 0
    print(f"{r['_t'].strftime('%m-%d %H:%M:%S'):<17}{r['instId'][:15]:<16}{op:>12.6g}{cp:>12.6g}{chg:>+8.2f}{r['_pnlRaw']:>8.3f}{r['_fee']+r['_fund']:>7.3f}{r.get('lever',''):>5} {TYPE.get(str(r.get('type')),'')}")

# 持仓时长
print("\n=== 持仓时长 x 方向 ===")
for d in ("long", "short"):
    sub = [r for r in rows if r["_dir"] == d and r.get("cTime")]
    if not sub:
        continue
    mins = sorted((int(r["uTime"]) - int(r["cTime"])) / 60000 for r in sub)
    md = mins[len(mins) // 2]
    print(f"  {d:<6} 中位{md:.1f}分钟  最短{mins[0]:.1f}  最长{mins[-1]:.1f}")
