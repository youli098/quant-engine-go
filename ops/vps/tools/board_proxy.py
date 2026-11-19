#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""战情板（8081）的对外门户：带 token 的反向代理。

为什么需要它: 引擎 HTTP :8081 是**无鉴权**的（/api/trade 能下单、/api/autotrade/stop 能停机、
/api/setup/keys 能读配置），绝不能直接对公网开。本服务在 18767 上做一层：
  ① 只认 token（?k=TOKEN 首次访问写 Cookie，之后按 Cookie 校验）
  ② 通过校验后把请求原样转发到 127.0.0.1:8081
  ③ 只读不改引擎，不落盘。

用法: python3 board_proxy.py --port 18767 --token XXX --upstream http://127.0.0.1:8081
"""
import argparse
import json
import os
import sqlite3
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs, urlencode

CFG = {"token": "", "upstream": "http://127.0.0.1:8081",
       "db": "/opt/quant/trades.db", "shadow": "/opt/quant/shadow_trades.live.json"}
HOP = {"connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
       "te", "trailers", "transfer-encoding", "upgrade", "host", "content-length"}
LOGIN = """<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>需要 token</title>
<body style="background:#04060a;color:#b9c6d4;font:14px system-ui;padding:40px 20px;text-align:center">
<div style="max-width:420px;margin:0 auto">
  <div style="font-size:18px;margin-bottom:10px">战情板 · 需要 token</div>
  <div style="color:#6b7a8a;line-height:1.7">地址后面加 <code style="color:#d9741f">?k=你的token</code><br>
  或者 <a style="color:#d9741f" href="/login">点这里粘贴</a></div>
</div></body>"""


def _cookie_token(headers):
    for part in (headers.get("Cookie") or "").split(";"):
        k, _, v = part.strip().partition("=")
        if k == "k":
            return v
    return ""


class H(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "board-proxy"

    def log_message(self, *a):
        pass

    def _auth_ok(self, qs):
        tok = CFG["token"]
        if not tok:  # 没配 token = 不设防（仅本机调试用）
            return True
        k = (qs.get("k") or [""])[0] or self.headers.get("X-Token", "") or _cookie_token(self.headers)
        return k == tok

    def _send(self, body, code=200, ctype="text/html; charset=utf-8", extra=None):
        if isinstance(body, str):
            body = body.encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.end_headers()
        try:
            self.wfile.write(body)
        except Exception:
            pass

    def _proxy(self, method):
        u = urlparse(self.path)
        qs = parse_qs(u.query)
        if not self._auth_ok(qs):
            return self._send(LOGIN, 200)
        # 转发时剔除 k 参数, 别把 token 传到上游日志里
        fwd = {k: v for k, v in qs.items() if k != "k"}
        q = urlencode(fwd, doseq=True)
        target = CFG["upstream"] + u.path + (("?" + q) if q else "")
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n) if n else None
        req = urllib.request.Request(target, data=body, method=method)
        for k, v in self.headers.items():
            if k.lower() not in HOP:
                req.add_header(k, v)
        try:
            with urllib.request.urlopen(req, timeout=20) as r:
                data = r.read()
                ctype = r.headers.get("Content-Type", "application/octet-stream")
                self._send(data, r.status, ctype)
        except urllib.error.HTTPError as e:
            data = e.read()
            self._send(data, e.code, e.headers.get("Content-Type", "text/plain"))
        except Exception as e:
            self._send(json.dumps({"ok": False, "err": "上游不可达: %s" % e}), 502,
                       "application/json; charset=utf-8")


    def _stats(self, qs):
        """聚合 PF / 胜率 / 盈亏, 只回几百字节(前端每 60s 拉一次)。

        为什么不在前端算: /hist 全量是 100KB+, 手机走公网每 10s 一拉就是几百 MB/天。
        src=live 读 trades.db; src=shadow 读影子账本。
        since 是 exit_time 的日期前缀(YYYY-MM-DD), 空=全期。
        """
        src = (qs.get("src") or ["live"])[0]
        since = (qs.get("since") or [""])[0]
        pnls = []
        try:
            if src == "shadow":
                with open(CFG["shadow"], encoding="utf-8") as f:
                    d = json.load(f)
                for t in (d.get("trades") or []):
                    if since and str(t.get("exitTime") or "")[:10] < since:
                        continue
                    pnls.append(float(t.get("pnlU") or 0.0))
            else:
                con = sqlite3.connect("file:%s?mode=ro" % CFG["db"], uri=True, timeout=3)
                try:
                    if since:
                        cur = con.execute(
                            "SELECT pnl FROM trades WHERE account='live' AND exit_time >= ?", (since,))
                    else:
                        cur = con.execute("SELECT pnl FROM trades WHERE account='live'")
                    pnls = [float(r[0] or 0.0) for r in cur.fetchall()]
                finally:
                    con.close()
        except Exception as e:
            return self._send(json.dumps({"ok": False, "err": str(e)}, ensure_ascii=False), 500,
                              "application/json; charset=utf-8")
        n = len(pnls)
        wins = sum(1 for v in pnls if v > 0)
        gp = sum(v for v in pnls if v > 0)
        gl = -sum(v for v in pnls if v < 0)
        # PF = 总盈利 / 总亏损。无亏损且有盈利 → 999.99(前端显示 ∞), 全平 → None
        pf = (gp / gl) if gl > 0 else (None if gp <= 0 else 999.99)
        self._send(json.dumps({
            "ok": True, "src": src, "since": since,
            "n": n, "wins": wins, "losses": n - wins,
            "wr": (100.0 * wins / n if n else None), "pf": pf,
            "pnl": gp - gl, "grossProfit": gp, "grossLoss": gl,
        }, ensure_ascii=False), 200, "application/json; charset=utf-8")

    def _hist(self, qs):
        """全量成交: 实盘读 trades.db, 影子读账本 json。板子「全部/搜索」用。"""
        src = (qs.get("src") or ["live"])[0]
        try:
            lim = int((qs.get("limit") or ["800"])[0] or 800)
        except ValueError:
            lim = 800
        lim = max(1, min(3000, lim))
        rows = []
        try:
            if src == "shadow":
                with open(CFG["shadow"], encoding="utf-8") as f:
                    d = json.load(f)
                for t in (d.get("trades") or []):
                    rows.append({"exitTime": str(t.get("exitTime") or "")[:19],
                                 "symbol": t.get("symbol"), "side": t.get("side"),
                                 "entry": t.get("entry"), "exit": t.get("exit"),
                                 "pnlPct": t.get("pnlPct"), "pnlU": t.get("pnlU"),
                                 "reason": t.get("reason")})
            else:
                con = sqlite3.connect("file:%s?mode=ro" % CFG["db"], uri=True, timeout=3)
                try:
                    cur = con.execute(
                        "SELECT symbol,side,entry_price,exit_price,pnl,pnl_pct,close_reason,exit_time "
                        "FROM trades WHERE account='live' ORDER BY exit_time DESC LIMIT ?", (lim,))
                    for r in cur.fetchall():
                        rows.append({"exitTime": str(r[7] or "")[:19], "symbol": r[0], "side": r[1],
                                     "entry": r[2], "exit": r[3], "pnlU": r[4], "pnlPct": r[5],
                                     "reason": r[6]})
                finally:
                    con.close()
        except Exception as e:
            return self._send(json.dumps({"ok": False, "err": str(e)}, ensure_ascii=False), 500,
                              "application/json; charset=utf-8")
        rows.sort(key=lambda r: str(r.get("exitTime") or ""), reverse=True)
        self._send(json.dumps({"ok": True, "count": len(rows), "trades": rows[:lim]}, ensure_ascii=False),
                   200, "application/json; charset=utf-8")

    def do_GET(self):
        u = urlparse(self.path)
        if u.path == "/_health":
            return self._send(json.dumps({"ok": True, "ts": int(time.time())}), 200,
                              "application/json; charset=utf-8")
        qs = parse_qs(u.query)
        if u.path == "/login" and not (qs.get("k") or [""])[0]:
            return self._send(LOGIN, 200)
        if not self._auth_ok(qs):
            return self._send(LOGIN, 200)
        if u.path == "/stats":
            return self._stats(qs)
        if u.path == "/hist":
            return self._hist(qs)
        # 首次带 ?k= 进来 → 写 Cookie, 之后 /api/*、/v2/* 都能自动带上
        extra = {}
        if (qs.get("k") or [""])[0] == CFG["token"] and CFG["token"]:
            extra["Set-Cookie"] = "k=%s; Path=/; Max-Age=2592000; HttpOnly; SameSite=Lax" % CFG["token"]
        self._proxy_get_with(extra)

    def _proxy_get_with(self, extra):
        u = urlparse(self.path)
        qs = parse_qs(u.query)
        fwd = {k: v for k, v in qs.items() if k != "k"}
        q = urlencode(fwd, doseq=True)
        target = CFG["upstream"] + u.path + (("?" + q) if q else "")
        req = urllib.request.Request(target)
        for k, v in self.headers.items():
            if k.lower() not in HOP:
                req.add_header(k, v)
        try:
            with urllib.request.urlopen(req, timeout=20) as r:
                data = r.read()
                self._send(data, r.status, r.headers.get("Content-Type", "application/octet-stream"), extra)
        except urllib.error.HTTPError as e:
            self._send(e.read(), e.code, e.headers.get("Content-Type", "text/plain"), extra)
        except Exception as e:
            self._send(json.dumps({"ok": False, "err": "上游不可达: %s" % e}), 502,
                       "application/json; charset=utf-8", extra)

    def do_POST(self):
        self._proxy("POST")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=18767)
    ap.add_argument("--token", default=os.environ.get("BOARD_TOKEN", ""))
    ap.add_argument("--upstream", default="http://127.0.0.1:8081")
    a = ap.parse_args()
    CFG["token"] = a.token
    CFG["upstream"] = a.upstream.rstrip("/")
    srv = ThreadingHTTPServer(("0.0.0.0", a.port), H)
    print("战情板门户 http://0.0.0.0:%d/ token=%s upstream=%s" % (a.port, "有" if a.token else "无", CFG["upstream"]), flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()