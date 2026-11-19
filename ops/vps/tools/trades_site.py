#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""影子成交明细站（只读）
用法: python3 trades_site.py --port 18766 --token XXX --json /opt/quant/shadow_trades.live.json
接口: GET /?k=TOKEN  ·  GET /api/trades?k=TOKEN  ·  GET /api/health
只读：不写任何文件、不碰引擎、不下单。
"""
import argparse, datetime, json, os, sqlite3, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

LOCK = threading.Lock()
CACHE = {"mtime": 0, "data": None}
CFG = {"path": "", "token": "", "db": "/opt/quant/trades.db"}


def load_trades():
    """按 mtime 缓存读取，文件很小(百 KB 级)。"""
    p = CFG["path"]
    try:
        m = os.path.getmtime(p)
    except OSError as e:
        return {"ok": False, "err": "读不到成交文件: %s" % e, "trades": []}
    with LOCK:
        if CACHE["data"] is not None and CACHE["mtime"] == m:
            return CACHE["data"]
    try:
        with open(p, "r", encoding="utf-8") as f:
            d = json.load(f)
    except Exception as e:
        return {"ok": False, "err": "解析失败: %s" % e, "trades": []}
    trades = d.get("trades") or []
    out = {"ok": True, "count": len(trades), "savedAt": d.get("savedAt"), "trades": trades}
    with LOCK:
        CACHE["mtime"] = m
        CACHE["data"] = out
    return out



LIVECACHE = {"mtime": 0, "data": None}


def _ms(s):
    """'2026-11-19 13:01:56' (北京时间) -> epoch ms；解析不了返回 0。"""
    try:
        dt = datetime.datetime.strptime(str(s)[:19], "%Y-%m-%d %H:%M:%S")
        return int((dt - datetime.datetime(1970, 1, 1)).total_seconds() * 1000
                   - 8 * 3600 * 1000)
    except Exception:
        return 0


def load_live():
    """实盘成交：直接只读 trades.db（account='live'）。引擎挂了也能看。"""
    p = CFG["db"]
    try:
        m = os.path.getmtime(p)
    except OSError as e:
        return {"ok": False, "err": "读不到 trades.db: %s" % e, "trades": []}
    with LOCK:
        if LIVECACHE["data"] is not None and LIVECACHE["mtime"] == m:
            return LIVECACHE["data"]
    try:
        con = sqlite3.connect("file:%s?mode=ro" % p, uri=True, timeout=3)
        try:
            rows = con.execute(
                "SELECT symbol,side,entry_price,exit_price,pnl,pnl_pct,close_reason,"
                "entry_time,exit_time,leverage FROM trades WHERE account='live' "
                "ORDER BY exit_time DESC LIMIT 3000").fetchall()
        finally:
            con.close()
    except Exception as e:
        return {"ok": False, "err": "查询失败: %s" % e, "trades": []}
    out = []
    for r in rows:
        et = str(r[7] or "")[:19]
        xt = str(r[8] or "")[:19]
        out.append({
            "symbol": r[0], "side": r[1], "entry": r[2], "exit": r[3],
            "pnlPct": r[5], "pnlU": r[4], "reason": r[6], "leverage": r[9],
            "entryTime": et, "exitTime": xt,
            "entryMs": _ms(et), "exitMs": _ms(xt),
        })
    res = {"ok": True, "count": len(out), "trades": out}
    with LOCK:
        LIVECACHE["mtime"] = m
        LIVECACHE["data"] = res
    return res


PAGE = r"""<!doctype html>
<html lang="zh-CN"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<title>影子成交明细</title>
<style>
:root{--bg:#0d0f12;--panel:#15181d;--line:#242a33;--fg:#e8eaed;--dim:#8b93a1;--dim2:#5b6472;
--up:#3ecf8e;--down:#f2555a;--gold:#d4a24c;}
*{box-sizing:border-box;-webkit-tap-highlight-color:transparent}
body{margin:0;background:var(--bg);color:var(--fg);font:13px/1.45 -apple-system,BlinkMacSystemFont,"Segoe UI",system-ui,sans-serif}
.wrap{max-width:1100px;margin:0 auto;padding:10px 10px 40px}
h1{font-size:15px;margin:6px 0 10px;font-weight:600;letter-spacing:.3px}
h1 span{color:var(--gold)}
.cards{display:grid;grid-template-columns:repeat(4,1fr);gap:6px;margin-bottom:10px}
.card{background:var(--panel);border:1px solid var(--line);border-radius:10px;padding:8px 9px}
.card .k{font-size:10px;color:var(--dim2);letter-spacing:.4px}
.card .v{font-size:16px;font-weight:600;margin-top:2px;font-variant-numeric:tabular-nums}
.cards2{display:grid;grid-template-columns:repeat(4,1fr);gap:6px;margin-bottom:12px}
.bar{display:flex;gap:6px;margin-bottom:10px;align-items:center}
input{flex:1;min-width:0;background:var(--panel);border:1px solid var(--line);color:var(--fg);
border-radius:9px;padding:9px 11px;font-size:13px;outline:none}
input:focus{border-color:var(--gold)}
.seg{display:flex;background:var(--panel);border:1px solid var(--line);border-radius:9px;overflow:hidden}
.seg button{border:0;background:transparent;color:var(--dim);padding:9px 11px;font-size:12px}
.seg button.on{background:#20242b;color:var(--fg)}
.tb{width:100%;border-collapse:collapse;font-variant-numeric:tabular-nums}
.tb th{position:sticky;top:0;background:var(--bg);font-size:10px;color:var(--dim2);text-align:right;
padding:7px 5px;border-bottom:1px solid var(--line);font-weight:500;white-space:nowrap}
.tb th:first-child,.tb td:first-child{text-align:left}
.tb td{text-align:right;padding:8px 5px;border-bottom:1px solid #1a1e25;white-space:nowrap;font-size:12px}
.tb tr:active{background:#1a1f27}
.sym{font-weight:600}
.up{color:var(--up)}.down{color:var(--down)}
.rs{color:var(--dim);font-size:11px}
.day{background:#11151a;color:var(--gold);font-size:11px;padding:6px 5px;border-bottom:1px solid var(--line)}
.mut{color:var(--dim2);font-size:11px}
.hb{display:inline-flex;align-items:center;gap:4px;font-size:11px;margin-left:8px;padding:2px 8px;
border-radius:999px;background:#1b2028;color:var(--dim);vertical-align:middle}
.hb.on{background:#12261c;color:var(--up)}
.hb.off{background:#2a1518;color:var(--down)}
.hb i{width:6px;height:6px;border-radius:50%;background:currentColor;display:inline-block}
.err{background:#3a1d1f;color:#ffb4b6;padding:9px;border-radius:9px;margin-bottom:9px;display:none}
@media(max-width:520px){
 .cards,.cards2{grid-template-columns:repeat(2,1fr)}
 .tb td,.tb th{padding:7px 3px;font-size:11px}
}
</style></head><body><div class="wrap">
<h1><span id="title">实盘成交明细</span> <span id="cnt"></span><span id="hb" class="hb"><i></i>引擎 …</span> <span class="mut" id="saved"></span><a id="lg" style="float:right;font-size:12px;color:var(--gold);text-decoration:none">看日志 →</a><a id="bd" style="float:right;font-size:12px;color:var(--gold);text-decoration:none;margin-right:10px">战情板 →</a></h1>
<div class="err" id="err"></div>
<div class="cards">
  <div class="card"><div class="k">总盈亏 U</div><div class="v" id="c1">-</div></div>
  <div class="card"><div class="k">胜率</div><div class="v" id="c2">-</div></div>
  <div class="card"><div class="k">平均每笔</div><div class="v" id="c3">-</div></div>
  <div class="card"><div class="k">PF（按每笔%）</div><div class="v" id="c4">-</div></div>
</div>
<div class="cards2">
  <div class="card"><div class="k">今日笔数</div><div class="v" id="c5">-</div></div>
  <div class="card"><div class="k">今日盈亏</div><div class="v" id="c6">-</div></div>
  <div class="card"><div class="k">最大单笔赢</div><div class="v" id="c7">-</div></div>
  <div class="card"><div class="k">最大单笔亏</div><div class="v" id="c8">-</div></div>
</div>
<div class="bar">
  <div class="seg" id="viewsw"><button data-v="live" class="on">实盘</button><button data-v="shadow">影子</button></div>
  <div class="seg" id="dseg"><button data-d="cur" class="on">本轮</button><button data-d="all">全部</button></div>
  <input id="q" placeholder="搜币种，如 SOPH">
  <div class="seg"><button data-n="50" class="on">50</button><button data-n="200">200</button><button data-n="0">全部</button></div>
</div>
<table class="tb"><thead><tr>
<th>平仓时间</th><th>币种</th><th>入场</th><th>出场</th><th>盈亏%</th><th>盈亏U</th><th>原因</th><th>时长</th>
</tr></thead><tbody id="tb"></tbody></table>
</div>
<script>
const K = new URLSearchParams(location.search).get('k') || '';
const F = (x,n=2)=> (x===null||x===undefined||isNaN(x))?'-':Number(x).toFixed(n);
const S = (x)=> (x>=0?'+':'')+F(x);
let ALL=[], RAW=[], LIMIT=50, VIEW='live', DMODE='cur';
const EPOCH='2026-11-19';
function dur(a,b){const m=(b-a)/60000; return m<60?Math.round(m)+'m':(m/60).toFixed(1)+'h';}
function ymd(s){return (s||'').slice(0,10);}
function render(){
  const q=(document.getElementById('q').value||'').trim().toUpperCase();
  let rows=ALL.filter(t=>!q||(t.symbol||'').toUpperCase().includes(q));
  const body=document.getElementById('tb'); body.innerHTML='';
  let lastDay='';
  rows.slice(0, LIMIT||rows.length).forEach(t=>{
    const d=ymd(t.exitTime);
    if(d!==lastDay){lastDay=d;
      const tr=document.createElement('tr');
      tr.innerHTML='<td colspan="8" class="day">'+d+'</td>';
      body.appendChild(tr);
    }
    const tr=document.createElement('tr');
    const p=t.pnlPct||0, u=t.pnlU||0, cls=p>=0?'up':'down';
    tr.innerHTML='<td>'+(t.exitTime||'').slice(11,16)+'</td>'
      +'<td class="sym">'+(t.symbol||'').replace('-USDT-SWAP','')+'</td>'
      +'<td>'+F(t.entry,6)+'</td><td>'+F(t.exit,6)+'</td>'
      +'<td class="'+cls+'">'+S(p)+'%</td>'
      +'<td class="'+cls+'">'+S(u)+'</td>'
      +'<td class="rs">'+(t.reason||'').replace('超时平仓:兜底上限','超时')+'</td>'
      +'<td class="mut">'+dur(t.entryMs,t.exitMs)+'</td>';
    body.appendChild(tr);
  });
  if(!rows.length){const tr=document.createElement('tr');
    tr.innerHTML='<td colspan="8" class="day">本轮暂无平仓成交（点「全部」看历史）</td>';body.appendChild(tr);}
  document.getElementById('cnt').textContent='('+rows.length+' 笔)';
}
function stats(){
  const n=ALL.length; if(!n) return;
  const sumU=ALL.reduce((a,t)=>a+(t.pnlU||0),0);
  const wins=ALL.filter(t=>(t.pnlPct||0)>0), loss=ALL.filter(t=>(t.pnlPct||0)<0);
  const gainP=wins.reduce((a,t)=>a+t.pnlPct,0), lostP=-loss.reduce((a,t)=>a+t.pnlPct,0);
  const gainU=wins.reduce((a,t)=>a+(t.pnlU||0),0), lostU=-loss.reduce((a,t)=>a+(t.pnlU||0),0);
  const avgP=ALL.reduce((a,t)=>a+(t.pnlPct||0),0)/n;
  document.getElementById('c1').textContent=S(sumU);
  document.getElementById('c1').className='v '+(sumU>=0?'up':'down');
  document.getElementById('c2').textContent=F(wins.length/n*100,1)+'%';
  document.getElementById('c3').textContent=S(avgP)+'%';
  const pfP=lostP>0?gainP/lostP:Infinity, pfU=lostU>0?gainU/lostU:Infinity;
  document.getElementById('c4').textContent=isFinite(pfP)?F(pfP,2):'∞';
  document.getElementById('c4').title='按金额算 PF='+(isFinite(pfU)?F(pfU,2):'∞')+'（引擎口径=按每笔%）';
  const today=new Date(Date.now()+8*3600e3).toISOString().slice(0,10); // 北京时间日期，不能用 UTC
  const td=ALL.filter(t=>ymd(t.exitTime)===today);
  const tdU=td.reduce((a,t)=>a+(t.pnlU||0),0);
  document.getElementById('c5').textContent=td.length;
  document.getElementById('c6').textContent=S(tdU);
  document.getElementById('c6').className='v '+(tdU>=0?'up':'down');
  const mx=Math.max(...ALL.map(t=>t.pnlU||0)), mn=Math.min(...ALL.map(t=>t.pnlU||0));
  document.getElementById('c7').textContent=S(mx);
  document.getElementById('c7').className='v up';
  document.getElementById('c8').textContent=S(mn);
  document.getElementById('c8').className='v down';
}
// [2026-11-19] 实盘/影子 切换: 数据源不同(实盘=trades.db, 影子=json 账本)
function applyView(){
  RAW=(RAW||[]).slice().sort((a,b)=>(b.exitMs||0)-(a.exitMs||0));
  ALL=(VIEW==='live'&&DMODE==='cur')?RAW.filter(t=>ymd(t.exitTime)>=EPOCH):RAW;
  document.getElementById('title').textContent=(VIEW==='live'?'实盘':'影子')+'成交明细';
  document.getElementById('dseg').style.display=VIEW==='live'?'flex':'none';
  document.getElementById('err').style.display='none';
  stats(); render();
}
async function load(){
  try{
    const url=(VIEW==='live'?'/api/live?k=':'/api/trades?k=')+encodeURIComponent(K);
    const r=await fetch(url,{cache:'no-store'});
    const j=await r.json();
    if(!j.ok){document.getElementById('err').style.display='block';
      document.getElementById('err').textContent=j.err||'读取失败';return;}
    RAW=(j.trades||[]);
    document.getElementById('saved').textContent=j.savedAt?('· 更新 '+(j.savedAt+'').slice(11,19)):'';
    applyView();
  }catch(e){document.getElementById('err').style.display='block';
    document.getElementById('err').textContent='网络错误: '+e;}
}
document.getElementById('q').addEventListener('input',render);
document.getElementById('lg').href=location.protocol+'//'+location.hostname+':18765/?k='+encodeURIComponent(K);
document.getElementById('bd').href=location.protocol+'//'+location.hostname+':18767/?k='+encodeURIComponent(K);
document.querySelectorAll('.seg button').forEach(b=>b.onclick=()=>{
  document.querySelectorAll('.seg button').forEach(x=>x.classList.remove('on'));
  b.classList.add('on'); LIMIT=Number(b.dataset.n); render();});
document.querySelectorAll('#viewsw button').forEach(b=>b.onclick=()=>{
  document.querySelectorAll('#viewsw button').forEach(x=>x.classList.remove('on'));
  b.classList.add('on'); VIEW=b.dataset.v; load();});
document.querySelectorAll('#dseg button').forEach(b=>b.onclick=()=>{
  document.querySelectorAll('#dseg button').forEach(x=>x.classList.remove('on'));
  b.classList.add('on'); DMODE=b.dataset.d; applyView();});
load(); setInterval(load, 30000);
async function health(){
  try{
    const r=await fetch('/api/health',{cache:'no-store'});
    const j=await r.json();
    const a=j.hb_age, el=document.getElementById('hb');
    const on=(a!==null&&a!==undefined&&a<=180);
    el.className='hb '+(on?'on':'off');
    let txt;
    if(on) txt='引擎 在线 '+(a<60?a+'s':Math.round(a/60)+'m');
    else if(a>=999999) txt='引擎 无心跳';
    else txt='引擎 无心跳 '+Math.round(a/60)+'m';
    el.innerHTML='<i></i>'+txt;
  }catch(e){}
}
health(); setInterval(health,30000);
</script></body></html>"""


class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _send(self, body, code=200, ctype="application/json; charset=utf-8"):
        if isinstance(body, str):
            body = body.encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def do_GET(self):
        u = urlparse(self.path)
        qs = parse_qs(u.query)
        k = (qs.get("k") or [""])[0] or self.headers.get("X-Token", "")
        if u.path == "/api/health":
            hb = 999999
            try:
                hb = max(0, int(time.time() - os.path.getmtime(
                    os.path.join(os.path.dirname(CFG["path"]), "heartbeat"))))
            except OSError:
                pass
            return self._send(json.dumps({"ok": True, "ts": int(time.time()), "hb_age": hb}))
        if CFG["token"] and k != CFG["token"]:
            return self._send(json.dumps({"ok": False, "err": "bad token"}), 403)
        if u.path == "/api/trades":
            return self._send(json.dumps(load_trades(), ensure_ascii=False))
        if u.path == "/api/live":
            return self._send(json.dumps(load_live(), ensure_ascii=False))
        if u.path in ("/", "/index.html"):
            return self._send(PAGE, ctype="text/html; charset=utf-8")
        self._send(json.dumps({"ok": False, "err": "not found"}), 404)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=18766)
    ap.add_argument("--token", default="")
    ap.add_argument("--json", default="/opt/quant/shadow_trades.live.json")
    ap.add_argument("--db", default="/opt/quant/trades.db")
    a = ap.parse_args()
    CFG["path"] = a.json
    CFG["db"] = a.db
    CFG["token"] = a.token
    srv = ThreadingHTTPServer(("0.0.0.0", a.port), H)
    print("成交明细站 http://0.0.0.0:%d/ token=%s json=%s db=%s" % (a.port, "有" if a.token else "无", a.json, a.db), flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()