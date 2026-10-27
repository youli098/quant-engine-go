"""enginelog — 引擎实时日志站(手机适配)
布局: 上半部分固定面板(4卡片+持仓+过滤)，下半部分日志独立滚动，整页不滚。
用法: python logsite.py --port 18765 --token XXX [--log <engine.log>] [--no-tail]
接口: GET / | /api/lines?since=N&k= | /api/stats?k= | /api/health | POST /ingest
"""
import argparse, json, os, re, socket, threading, time
from collections import deque
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

RING, POLL = 5000, 1.0
lock = threading.Lock()
buf = deque(maxlen=RING)
seq = 0
pos = None

RE_SHADOW = re.compile(r'\[影子账户\]\s*权益\$([\d.]+)\s*\(浮动([+-][\d.]+),\s*保证金\$([\d.]+)(?:,\s*本金\$([\d.]+))?\)\s*\|?\s*持仓(\d+)/(\d+)\s*\[([^\]]*)\]')
RE_BAL = re.compile(r'余额已同步:\s*\$([\d.]+)')
RE_SCAN = re.compile(r'\[扫描摘要\]\s*(.*)')


def tailer(p):
    global seq, pos
    while True:
        try:
            if not os.path.exists(p):
                time.sleep(2); continue
            size = os.path.getsize(p)
            if pos is not None and size < pos:
                pos = None
            if pos is None:
                with open(p, 'r', encoding='utf-8', errors='replace') as f:
                    f.seek(max(0, size - 1_200_000))
                    lines = f.read().splitlines()[-1200:]
                with lock:
                    for ln in lines:
                        buf.append(ln); seq += 1
                pos = size
            else:
                with open(p, 'r', encoding='utf-8', errors='replace') as f:
                    f.seek(pos)
                    chunk = f.read()
                    pos = f.tell()
                if chunk:
                    with lock:
                        for ln in chunk.splitlines():
                            if ln.strip():
                                buf.append(ln); seq += 1
        except Exception as e:
            with lock:
                buf.append('[logsite] 读取失败: %r' % (e,)); seq += 1
        time.sleep(POLL)


def stats():
    with lock:
        lines = list(buf)
    out = {'bal': None, 'shadow': None, 'scan': ''}
    for ln in reversed(lines):
        m = RE_SHADOW.search(ln)
        if m and out['shadow'] is None:
            eq, fl, mg, principal, n, cap, plist = m.groups()
            eq, fl = float(eq), float(fl)
            if principal is not None:
                live, start = eq, float(principal)
            else:
                live, start = eq + fl, eq
            pos_list = []
            for tok in plist.split():
                mm = re.match(r'(.+?)([+-][\d.]+)%$', tok)
                if mm:
                    pos_list.append({'sym': mm.group(1).split('-')[0], 'pnl': float(mm.group(2))})
            out['shadow'] = {'start': start, 'float': fl, 'margin': float(mg),
                             'live': round(live, 2), 'n': int(n), 'cap': int(cap), 'pos': pos_list}
        m = RE_BAL.search(ln)
        if m and out['bal'] is None:
            out['bal'] = float(m.group(1))
        m = RE_SCAN.search(ln)
        if m and not out['scan']:
            out['scan'] = m.group(1)[:200]
        if out['bal'] is not None and out['shadow'] is not None and out['scan']:
            break
    return out


PAGE = r"""<!doctype html><html lang="zh"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<meta name="theme-color" content="#0b0f14"><title>引擎</title><style>
:root{--bg:#0b0f14;--card:#131a23;--line:#1e2732;--fg:#dbe4ee;--dim:#7d8b9c;
--up:#26d07c;--down:#ff5c5c}
*{box-sizing:border-box;-webkit-tap-highlight-color:transparent}
html,body{height:100%}
body{margin:0;background:var(--bg);color:var(--fg);display:flex;flex-direction:column;
overflow:hidden;font:14px/1.45 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif}
.top{flex:0 0 auto;padding:8px 10px 6px;border-bottom:1px solid var(--line)}
.cards{display:grid;grid-template-columns:1fr 1fr;gap:6px}
.card{background:var(--card);border:1px solid var(--line);border-radius:11px;padding:7px 10px}
.k{color:var(--dim);font-size:10.5px}
.v{font-size:19px;font-weight:650;font-variant-numeric:tabular-nums;margin-top:1px}
.s{color:var(--dim);font-size:10.5px}
.up{color:var(--up)}.down{color:var(--down)}
.chips{display:flex;flex-wrap:wrap;gap:5px;margin-top:6px}
.chip{background:#0f1620;border:1px solid var(--line);border-radius:999px;padding:2px 8px;
font-size:12px;font-variant-numeric:tabular-nums}
.bar{display:flex;gap:6px;margin-top:7px}
input{flex:1;min-width:0;background:var(--card);border:1px solid var(--line);color:var(--fg);
border-radius:9px;padding:7px 10px;font:inherit;font-size:13px;outline:none}
.btn{background:var(--card);border:1px solid var(--line);color:var(--fg);border-radius:9px;
padding:7px 11px;font:inherit;font-size:12.5px;white-space:nowrap}
.btn.on{background:#17304d;border-color:#27527f;color:#cfe3ff}
.sum{color:var(--dim);font-size:10.5px;font-family:ui-monospace,Menlo,Consolas,monospace;
white-space:nowrap;overflow:hidden;text-overflow:ellipsis;margin-top:5px}
#log{flex:1 1 auto;overflow-y:auto;-webkit-overflow-scrolling:touch;padding:4px 10px 14px;
font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:12px;line-height:1.5}
.l{padding:2px 5px;border-radius:5px;white-space:pre-wrap;word-break:break-all}
.l:nth-child(odd){background:#0e141b}
.t{color:#5b6b7d;margin-right:5px}
.l.e{color:#ff8484}.l.w{color:#e8c072}.l.ok{color:#6fd7a0}
.hint{flex:0 0 auto;color:var(--dim);font-size:10.5px;text-align:center;padding:3px 0 5px;
border-top:1px solid var(--line)}
.dot{display:inline-block;width:6px;height:6px;border-radius:50%;background:var(--down);
margin-right:5px;vertical-align:middle}
.dot.on{background:var(--up);box-shadow:0 0 5px var(--up)}
</style></head><body>
<div class="top">
  <div class="cards">
    <div class="card"><div class="k">真实账户</div><div class="v" id="bal">—</div></div>
    <div class="card"><div class="k">影子权益（实时）</div><div class="v" id="live">—</div></div>
    <div class="card"><div class="k">浮动盈亏</div><div class="v" id="fl">—</div></div>
    <div class="card"><div class="k">持仓 / 保证金</div><div class="v" id="np">—</div></div>
  </div>
  <div class="chips" id="chips"><span class="chip">空仓</span></div>
  <div class="bar">
    <input id="q" placeholder="过滤：信号/开仓/错误/币名">
    <button class="btn on" id="follow">自动滚动</button>
  </div>
  <div class="sum" id="sum">等待扫描摘要…</div>
</div>
<div id="log"></div>
<div class="hint"><span class="dot" id="dot"></span><span id="st">连接中…</span></div>
<script>
const K = new URLSearchParams(location.search).get('k') || '';
const $ = id => document.getElementById(id);
const LOG = $('log');
let seq = 0, follow = true, shown = [], first = true;
const MAX = 1200, esc = s => s.replace(/[<>&]/g, c => ({'<':'&lt;','>':'&gt;','&':'&amp;'}[c]));
function cls(s){
  if(/\[ERROR\]|panic|失败|拒绝/.test(s)) return ' e';
  if(/\[WARN/.test(s)) return ' w';
  if(/开仓|平仓|满足全部开仓条件|止损|止盈/.test(s)) return ' ok';
  return '';
}
function paint(){
  const pat = $('q').value.trim(); let re = null;
  if (pat) { try { re = new RegExp(pat,'i'); } catch(e){} }
  const list = re ? shown.filter(l => re.test(l)) : shown;
  LOG.innerHTML = list.map(l => {
    const ts = l.slice(11,19), rest = l.length > 20 ? l.slice(20) : l;
    return '<div class="l'+cls(l)+'"><span class="t">'+ts+'</span>'+esc(rest)+'</div>';
  }).join('');
  if (follow) LOG.scrollTop = LOG.scrollHeight;
}
function money(v, sign){
  const c = v > 0 ? 'up' : (v < 0 ? 'down' : '');
  return '<span class="'+c+'">'+(v>0&&sign?'+':'')+v.toFixed(2)+'</span>';
}
function showStats(s){
  if (s.bal !== null && s.bal !== undefined) $('bal').textContent = '$'+s.bal.toFixed(2);
  if (s.shadow){
    const d = s.shadow;
    $('live').innerHTML = money(d.live, false);
    $('fl').innerHTML = money(d.float, true);
    $('np').innerHTML = d.n+' / '+d.cap;
    $('chips').innerHTML = d.pos.length
      ? d.pos.map(p=>'<span class="chip">'+p.sym+' <b class="'+(p.pnl>=0?'up':'down')+'">'
          +(p.pnl>=0?'+':'')+p.pnl.toFixed(1)+'%</b></span>').join('')
        + '<span class="chip" style="color:var(--dim)">保证金 $'+d.margin.toFixed(0)+'</span>'
      : '<span class="chip">空仓</span>';
  }
  if (s.scan) $('sum').textContent = s.scan;
}
async function tick(){
  try{
    const url = first ? ('/api/lines?since=0&k='+encodeURIComponent(K))
                      : ('/api/lines?since='+seq+'&k='+encodeURIComponent(K));
    const j = await (await fetch(url, {cache:'no-store'})).json();
    if (first){ shown = (j.lines||[]).map(x=>x[1]).slice(-300); first = false; }
    else if (j.lines && j.lines.length){
      shown = shown.concat(j.lines.map(x=>x[1]));
      if (shown.length > MAX) shown = shown.slice(-MAX);
    }
    seq = j.seq; showStats(j.stats||{}); paint();
    $('dot').classList.add('on'); $('st').textContent = '实时 · '+shown.length+' 行';
  }catch(e){ $('dot').classList.remove('on'); $('st').textContent = '断线重连中…'; }
}
$('follow').onclick = e => { follow = !follow; e.target.classList.toggle('on', follow); };
$('q').addEventListener('input', paint);
setInterval(tick, 2000); tick();
</script></body></html>"""


class H(BaseHTTPRequestHandler):
    token = ''

    def log_message(self, *a): pass

    def _send(self, body, ctype='application/json; charset=utf-8', code=200):
        b = body.encode('utf-8') if isinstance(body, str) else body
        self.send_response(code)
        self.send_header('Content-Type', ctype)
        self.send_header('Content-Length', str(len(b)))
        self.send_header('Cache-Control', 'no-store')
        self.end_headers()
        self.wfile.write(b)

    def do_POST(self):
        if urlparse(self.path).path != '/ingest':
            return self._send('not found', 'text/plain', 404)
        if self.token and self.headers.get('X-Token', '') != self.token:
            return self._send(json.dumps({'ok': False, 'err': 'bad token'}), code=403)
        try:
            n = int(self.headers.get('Content-Length', '0'))
            body = json.loads(self.rfile.read(n).decode('utf-8'))
        except Exception as e:
            return self._send(json.dumps({'ok': False, 'err': repr(e)}), code=400)
        global seq
        got = 0
        with lock:
            for ln in body.get('lines', []):
                if isinstance(ln, str) and ln.strip():
                    buf.append(ln); seq += 1; got += 1
        return self._send(json.dumps({'ok': True, 'n': got, 'seq': seq}))

    def do_GET(self):
        u = urlparse(self.path); qs = parse_qs(u.query)
        if u.path == '/api/health':
            return self._send(json.dumps({'ok': True, 'seq': seq}))
        if self.token:
            ok = (qs.get('k') or [''])[0] == self.token or self.headers.get('X-Token', '') == self.token
            if not ok:
                return self._send('forbidden', 'text/plain; charset=utf-8', 403)
        if u.path in ('/', '/index.html', '/logs', '/logs/'):
            return self._send(PAGE, 'text/html; charset=utf-8')
        if u.path in ('/api/lines', '/logs/api/lines'):
            since = int((qs.get('since') or ['0'])[0] or 0)
            with lock:
                total, n = seq, len(buf)
                start = max(0, n - (total - since)) if since < total else n
                items = [[total - n + i + 1, buf[i]] for i in range(start, n)]
            return self._send(json.dumps({'seq': total, 'lines': items, 'stats': stats()}, ensure_ascii=False))
        if u.path in ('/api/stats', '/logs/api/stats'):
            return self._send(json.dumps({'seq': seq, 'stats': stats()}, ensure_ascii=False))
        return self._send('not found', 'text/plain', 404)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('--port', type=int, default=18765)
    ap.add_argument('--log', default='C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/engine.log')
    ap.add_argument('--token', default='')
    ap.add_argument('--no-tail', action='store_true')
    a = ap.parse_args()
    H.token = a.token
    if not a.no_tail:
        threading.Thread(target=tailer, args=(a.log,), daemon=True).start()
    # 双栈监听: '::' 同时接受 IPv4 和 IPv6（IPv6 直连是 CF 之外的备用入口）
    # Linux 默认 bindv6only=0，'::' 也能吃到 IPv4；失败则退回 0.0.0.0。
    srv = None
    try:
        ThreadingHTTPServer.address_family = socket.AF_INET6
        srv = ThreadingHTTPServer(('::', a.port), H)
        desc = '::(双栈)'
    except OSError as e:
        print('IPv6 监听失败(%s), 退回 IPv4' % e, flush=True)
        ThreadingHTTPServer.address_family = socket.AF_INET
        srv = ThreadingHTTPServer(('0.0.0.0', a.port), H)
        desc = '0.0.0.0'
    print('日志站 http://[%s]:%d/ token=%s tail=%s' % (desc, a.port, '有' if a.token else '无', not a.no_tail), flush=True)
    srv.serve_forever()


if __name__ == '__main__':
    main()