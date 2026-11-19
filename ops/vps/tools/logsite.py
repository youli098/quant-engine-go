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

RE_SHADOW = re.compile(r'\[影子账户\]\s*权益\$([\d.]+)\s*\(浮动([+-][\d.]+),\s*保证金\$([\d.]+)(?:,\s*(?:本金|已结算)\$([\d.]+))?\)\s*\|?\s*持仓(\d+)/(\d+)\s*\[([^\]]*)\](?:\s*\|\s*累计(\d+)笔\s*(?:账户([+-][\d.]+)%\s*)?合计([+-][\d.]+)%\s*PF([\d.]+)\s*胜率([\d.]+)%)?')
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
            g_all = m.groups()
            eq, fl, mg, principal, n, cap, plist = g_all[:7]   # 后 4 组是 累计/合计/PF/胜率(可选)
            eq, fl = float(eq), float(fl)
            if principal is not None:
                live, start = eq, float(principal)
            else:
                live, start = eq + fl, eq
            # [2026-10-27] 新格式 SYM+1.4%/+7.0U 4x$188
            #   坑: 不能用 split() 再逐 token 匹配 —— 杠杆/保证金是空格分隔的独立 token,
            #   拆开后必然丢字段。整串 finditer 才拿得到。
            pos_list = []
            for mm in re.finditer(r'(\S+?)([+-][\d.]+)%(?:/([+-][\d.]+)U)?(?:\s+(\d+)x\$(\d+(?:\.\d+)?))?', plist):
                sym = mm.group(1)
                if not sym or sym[0].isdigit() and 'x$' in sym:
                    continue
                pos_list.append({'sym': sym.split('-')[0], 'pnl': float(mm.group(2)),
                                 'usd': float(mm.group(3)) if mm.group(3) else None,
                                 'lev': int(mm.group(4)) if mm.group(4) else None,
                                 'margin': float(mm.group(5)) if mm.group(5) else None})
            g = g_all
            out['shadow'] = {'start': start, 'float': fl, 'margin': float(mg),
                             'live': round(live, 2), 'n': int(n), 'cap': int(cap), 'pos': pos_list,
                             # [2026-10-27] 面板显示考核进度: 累计笔数/合计/胜率/PF
                             'closed': int(g[7]) if len(g) > 7 and g[7] else None,
                                                          # [2026-11-07] acct_pct = 权益/启动资金-1(真实口径); sumpct = 逐笔收益率之和(旧口径, 高估约 1.23 倍)
                                                          'acct_pct': float(g[8]) if len(g) > 8 and g[8] else None,
                                                          'sumpct': float(g[9]) if len(g) > 9 and g[9] else None,
                                                          'pf': float(g[10]) if len(g) > 10 and g[10] else None,
                                                          'wr': float(g[11]) if len(g) > 11 and g[11] else None}
        m = RE_BAL.search(ln)
        if m and out['bal'] is None:
            out['bal'] = float(m.group(1))
        m = RE_SCAN.search(ln)
        if m and not out['scan']:
            out['scan'] = m.group(1)[:200]
        if out['bal'] is not None and out['shadow'] is not None and out['scan']:
            break
    return out


PAGE = r"""<!doctype html><html lang="zh" data-theme="light"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<meta name="theme-color" content="#f7f1e3" id="tcolor"><title>引擎 · 实盘监控</title><style>
:root{
  --mono:ui-monospace,SFMono-Regular,"SF Mono",Menlo,Consolas,"Liberation Mono",monospace;
  --sans:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Hiragino Sans GB","Microsoft YaHei",Roboto,sans-serif;
}
/* ── 日间: 暖米黄 ───────────────────── */
html[data-theme="light"]{
  --bg:#f7f1e3; --panel:#fffdf6; --panel2:#f1e9d7; --line:#e3d8c0; --line2:#d3c4a6;
  --fg:#2e2822; --dim:#8b7f6b; --dim2:#a89a83;
  --up:#18885e; --down:#cc4040; --accent:#e8620c; --warn:#a87a12;
  --rowHover:rgba(232,98,12,.05); --errBg:rgba(204,64,64,.08);
  --logTx:#4a4038; --logErr:#a52f2f; --logOk:#14724f; --logWarn:#8a6410;
}
/* ── 夜间: 原深色 ───────────────────── */
html[data-theme="dark"]{
  --bg:#0c1015; --panel:#141b23; --panel2:#18212b; --line:#222d39; --line2:#2b3846;
  --fg:#e6edf5; --dim:#7d8b9c; --dim2:#5a6875;
  --up:#2ecc8f; --down:#ff5f6d; --accent:#f2a93b; --warn:#e8b04b;
  --rowHover:rgba(255,255,255,.022); --errBg:rgba(255,95,109,.09);
  --logTx:#93a2b1; --logErr:#ff8b95; --logOk:#2ecc8f; --logWarn:#e8b04b;
}
*{box-sizing:border-box;-webkit-tap-highlight-color:transparent}
html,body{height:100%}
body{margin:0;background:var(--bg);color:var(--fg);font:14px/1.5 var(--sans);
display:flex;flex-direction:column;overflow:hidden;font-variant-numeric:tabular-nums;
transition:background .18s ease,color .18s ease}

.hd{flex:0 0 auto;padding:10px 12px 8px;border-bottom:1px solid var(--line);background:var(--bg)}
.brand{display:flex;align-items:center;gap:8px;margin-bottom:9px}
.brand h1{margin:0;font-size:14px;font-weight:650;letter-spacing:.02em}
.brand .sub{color:var(--dim2);font-size:11px;letter-spacing:.03em}
.seg{margin-left:auto;display:flex;background:var(--panel2);border:1px solid var(--line);
border-radius:8px;padding:2px;gap:2px}
.seg button{border:0;background:transparent;color:var(--dim);font:500 11px/1 var(--sans);
padding:5px 9px;border-radius:6px;cursor:pointer;min-height:26px}
.seg button.on{background:var(--panel);color:var(--fg);box-shadow:0 1px 2px rgba(0,0,0,.07)}
.live{display:flex;align-items:center;gap:5px;font-size:11px;color:var(--dim);margin-left:2px}
.dot{width:7px;height:7px;border-radius:50%;background:var(--dim2);position:relative}
.dot.on{background:var(--up)}
.dot.on::after{content:"";position:absolute;inset:-3px;border-radius:50%;
background:var(--up);opacity:.25;animation:pulse 2.2s ease-out infinite}
@keyframes pulse{0%{transform:scale(.6);opacity:.4}70%{transform:scale(1.7);opacity:0}100%{opacity:0}}

.kpis{display:grid;grid-template-columns:1fr 1fr;gap:8px}
@media (min-width:560px){.kpis{grid-template-columns:repeat(4,1fr)}}
.kpi{background:var(--panel);border:1px solid var(--line);border-radius:11px;padding:9px 11px 10px;min-width:0}
.kpi .k{font-size:10px;letter-spacing:.08em;text-transform:uppercase;color:var(--dim2);
white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.kpi .v{font-family:var(--mono);font-size:21px;font-weight:600;letter-spacing:-.01em;margin-top:3px;
white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.kpi .u{font-family:var(--mono);font-size:11px;color:var(--dim);margin-top:2px;
white-space:nowrap;overflow:hidden;text-overflow:ellipsis}

.chips{display:flex;gap:6px;overflow-x:auto;padding:9px 0 2px;scrollbar-width:none;-webkit-overflow-scrolling:touch}
.chips::-webkit-scrollbar{display:none}
.chip{flex:0 0 auto;display:flex;align-items:center;gap:6px;background:var(--panel2);
border:1px solid var(--line);border-radius:999px;padding:5px 11px;font-family:var(--mono);font-size:12px}
.chip .s{font-family:var(--sans);font-size:11px;color:var(--dim);letter-spacing:.04em}

.track{display:flex;flex-wrap:wrap;gap:9px;margin-top:7px;font-family:var(--mono);
font-size:11px;color:var(--dim)}
.track b{font-weight:600;color:var(--fg)}
.track .sep{color:var(--line2)}
.bar{display:flex;gap:7px;margin-top:8px;align-items:center}
.q{flex:1;min-width:0;background:var(--panel);border:1px solid var(--line);color:var(--fg);
border-radius:9px;padding:9px 11px;font:13px/1.2 var(--sans);outline:none;
transition:border-color .15s,box-shadow .15s}
.q::placeholder{color:var(--dim2)}
.q:focus{border-color:var(--accent);box-shadow:0 0 0 3px rgba(232,98,12,.14)}
.btn{flex:0 0 auto;background:var(--panel);border:1px solid var(--line);color:var(--fg);
border-radius:9px;padding:9px 12px;font:500 12px/1.2 var(--sans);cursor:pointer;
transition:background .15s,border-color .15s;min-height:38px}
.btn.on{background:rgba(232,98,12,.1);border-color:rgba(232,98,12,.4);color:var(--accent)}

.sum{margin-top:7px;color:var(--dim2);font-family:var(--mono);font-size:10.5px;line-height:1.55;
border-left:2px solid var(--line2);padding-left:8px;white-space:pre-wrap;word-break:break-all}

.log{flex:1 1 auto;overflow-y:auto;-webkit-overflow-scrolling:touch;padding:6px 0 18px}
.l{display:flex;gap:9px;padding:3px 12px;font-family:var(--mono);font-size:11.5px;line-height:1.55;
border-left:2px solid transparent}
.l:hover{background:var(--rowHover)}
.l .t{flex:0 0 auto;color:var(--dim2);font-size:10.5px;padding-top:1px}
.l .x{flex:1 1 auto;min-width:0;word-break:break-all;color:var(--logTx)}
.l.ok .x{color:var(--logOk)}
.l.e{background:var(--errBg);border-left-color:var(--down)}
.l.e .x{color:var(--logErr)}
.l.w{border-left-color:var(--warn)}
.l.w .x{color:var(--logWarn)}
.l.hd2 .x{color:var(--fg);font-weight:600}

.ft{flex:0 0 auto;display:flex;align-items:center;gap:8px;
padding:7px 12px calc(7px + env(safe-area-inset-bottom));
border-top:1px solid var(--line);color:var(--dim2);font-family:var(--mono);font-size:10.5px}
.ft .st{flex:1 1 auto;min-width:0;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
</style></head><body>

<div class="hd">
  <div class="brand">
    <h1>引擎 · 实盘监控 <a id="bdlink" style="font-size:11px;color:var(--accent);text-decoration:none;margin-left:6px">战情板 →</a> <a id="tlink" style="font-size:11px;color:var(--accent);text-decoration:none">成交 →</a></h1>
    <span class="sub">QUANT / SHADOW</span>
    <div class="live"><span class="dot" id="dot"></span><span id="st">连接中…</span></div>
    <div class="seg">
      <button id="th-light" class="on">日间</button>
      <button id="th-dark">夜间</button>
    </div>
  </div>

  <div class="kpis">
    <div class="kpi"><div class="k">真实账户</div><div class="v" id="bal">—</div><div class="u">OKX 余额</div></div>
    <div class="kpi"><div class="k">影子权益(已冻结)</div><div class="v" id="live">—</div><div class="u" id="liveSub">本金 + 浮动</div></div>
    <div class="kpi"><div class="k">浮动盈亏</div><div class="v" id="fl">—</div><div class="u">未实现</div></div>
    <div class="kpi"><div class="k">持仓 / 保证金</div><div class="v" id="np">—</div><div class="u" id="npSub">—</div></div>
  </div>

  <div class="chips" id="chips"><span class="chip"><span class="s">空仓</span></span></div>
  <div class="track" id="track"></div>

  <div class="bar">
    <input class="q" id="q" placeholder="过滤日志：开仓 / 止损 / 币名 / ERROR" autocomplete="off">
    <button class="btn on" id="follow">自动滚动</button>
    <button class="btn" id="top">最新</button>
  </div>

  <div class="sum" id="sum">等待扫描摘要…</div>
</div>

<div class="log" id="log"></div>

<div class="ft"><span class="st" id="st2">—</span><span id="cnt">0 行</span></div>

<script>
const K = new URLSearchParams(location.search).get('k') || '';
try{document.getElementById('bdlink').href=location.protocol+'//'+location.hostname+':18767/?k='+encodeURIComponent(K);
document.getElementById('tlink').href=location.protocol+'//'+location.hostname+':18766/?k='+encodeURIComponent(K);}catch(e){}
const $ = id => document.getElementById(id);
const LOG = $('log');
let seq = 0, follow = true, shown = [], first = true;
const MAX = 1200, esc = s => s.replace(/[<>&]/g, c => ({'<':'&lt;','>':'&gt;','&':'&amp;'}[c]));

/* ── 主题 ───────────────────────────── */
function applyTheme(t){
  document.documentElement.setAttribute('data-theme', t);
  $('th-light').classList.toggle('on', t === 'light');
  $('th-dark').classList.toggle('on', t === 'dark');
  const m = document.querySelector('meta[name=theme-color]');
  if (m) m.setAttribute('content', t === 'light' ? '#f7f1e3' : '#0c1015');
  try { localStorage.setItem('engineTheme', t); } catch(e){}
}
$('th-light').onclick = () => applyTheme('light');
$('th-dark').onclick  = () => applyTheme('dark');
let savedTheme = 'light';
try { savedTheme = localStorage.getItem('engineTheme') || 'light'; } catch(e){}
applyTheme(savedTheme);

/* ── 渲染 ───────────────────────────── */
function cls(s){
  if (/\[ERROR\]|panic|失败|拒绝|error/i.test(s)) return ' e';
  if (/\[WARN/.test(s)) return ' w';
  if (/开仓|平仓|止损|止盈|满足全部开仓条件/.test(s)) return ' ok';
  if (/影子账户\] 权益|余额已同步/.test(s)) return ' hd2';
  return '';
}
function paint(){
  const pat = $('q').value.trim(); let re = null;
  if (pat) { try { re = new RegExp(pat,'i'); } catch(e){} }
  const list = re ? shown.filter(l => re.test(l)) : shown;
  LOG.innerHTML = list.map(l => {
    const ts = l.length > 19 ? l.slice(11,19) : '';
    const rest = l.length > 20 ? l.slice(20) : l;
    return '<div class="l'+cls(l)+'"><span class="t">'+ts+'</span><span class="x">'+esc(rest)+'</span></div>';
  }).join('');
  $('cnt').textContent = list.length + ' 行';
  if (follow) LOG.scrollTop = LOG.scrollHeight;
}
function money(v, sign){
  const c = v > 0 ? 'up' : (v < 0 ? 'down' : '');
  return '<span class="'+c+'" style="color:var('+(v>0?'--up':v<0?'--down':'--fg')+')">'
    + (sign && v > 0 ? '+' : '') + v.toFixed(2) + '</span>';
}
function showStats(s){
  if (s.bal !== null && s.bal !== undefined) $('bal').textContent = '$'+s.bal.toFixed(2);
  if (s.shadow){
    const d = s.shadow;
    $('live').innerHTML = money(d.live, false);
    $('liveSub').textContent = '本金 ' + (d.start||0).toFixed(2);
    $('fl').innerHTML = money(d.float, true);
    $('np').textContent = d.n + ' / ' + d.cap;
    $('npSub').textContent = '保证金 $' + d.margin.toFixed(0);
    const tr = [];
    if (d.closed !== null && d.closed !== undefined) tr.push('累计 <b>'+d.closed+'</b> 笔');
    if (d.acct_pct !== null && d.acct_pct !== undefined)
          tr.push('账户 <b style="color:var('+(d.acct_pct>=0?'--up':'--down')+')">'
                  + (d.acct_pct>=0?'+':'') + d.acct_pct.toFixed(1) + '%</b>');
        if (d.sumpct !== null && d.sumpct !== undefined)
          tr.push('逐笔合计 <b style="color:var('+(d.sumpct>=0?'--up':'--down')+')">'
                  + (d.sumpct>=0?'+':'') + d.sumpct.toFixed(1) + '%</b>');
    if (d.wr !== null && d.wr !== undefined) tr.push('胜率 <b>'+d.wr.toFixed(0)+'%</b>');
    if (d.pf !== null && d.pf !== undefined) tr.push('PF <b>'+d.pf.toFixed(2)+'</b>');
    $('track').innerHTML = tr.length ? tr.join(' <span class="sep">·</span> ') : '';
    $('chips').innerHTML = d.pos.length
      ? d.pos.map(p => '<span class="chip"><span class="s">'+esc(p.sym)+'</span>'
          + '<b style="color:var('+(p.pnl>=0?'--up':'--down')+')">'
          + (p.pnl>=0?'+':'') + p.pnl.toFixed(1) + '%</b>'
          + (p.usd === null || p.usd === undefined ? ''
             : '<span style="color:var(--dim);font-size:11px;font-family:var(--mono)">'
               + (p.usd>=0?'+':'') + p.usd.toFixed(1) + 'U</span>')
          // [2026-10-27] 用户要求: 每币显示杠杆与保证金
          + (p.lev ? '<span style="color:var(--dim2);font-size:10.5px;font-family:var(--mono)">'
               + p.lev + 'x' + (p.margin ? '·$' + p.margin.toFixed(0) : '') + '</span>' : '')
          + '</span>').join('')
      : '<span class="chip"><span class="s">空仓</span></span>';
  }
  if (s.scan) $('sum').textContent = s.scan;
}

/* ── 数据轮询 ───────────────────────── */
let lastOk = 0, busy = false;
function resync(){ first = true; seq = 0; shown = []; }
async function tick(){
  if (busy) return;
  busy = true;
  const ctl = new AbortController();
  const to = setTimeout(() => ctl.abort(), 8000);
  try{
    const url = first ? ('/api/lines?since=0&k='+encodeURIComponent(K))
                      : ('/api/lines?since='+seq+'&k='+encodeURIComponent(K));
    const r = await fetch(url, {cache:'no-store', signal: ctl.signal});
    const j = await r.json();
    if (!first && typeof j.seq === 'number' && j.seq < seq){ resync(); return; }
    if (first){ shown = (j.lines||[]).map(x=>x[1]).slice(-300); first = false; }
    else if (j.lines && j.lines.length){
      shown = shown.concat(j.lines.map(x=>x[1]));
      if (shown.length > MAX) shown = shown.slice(-MAX);
    }
    seq = j.seq || 0;
    lastOk = Date.now();
    showStats(j.stats||{}); paint();
    $('dot').classList.add('on'); $('st').textContent = '实时';
    $('st2').textContent = new Date().toLocaleTimeString('zh-CN',{hour12:false}) + ' 已更新';
  }catch(e){
    $('dot').classList.remove('on'); $('st').textContent = '重连中';
    $('st2').textContent = '连接异常，正在重连';
  }finally{ clearTimeout(to); busy = false; }
}
$('follow').onclick = e => { follow = !follow; e.target.classList.toggle('on', follow); if (follow) LOG.scrollTop = LOG.scrollHeight; };
$('top').onclick = () => { follow = true; $('follow').classList.add('on'); LOG.scrollTop = LOG.scrollHeight; };
$('q').addEventListener('input', paint);

document.addEventListener('visibilitychange', () => { if (!document.hidden){ resync(); tick(); } });
window.addEventListener('pageshow', e => { if (e.persisted){ resync(); tick(); } });
setInterval(() => { if (!document.hidden && Date.now() - lastOk > 25000){ resync(); tick(); } }, 5000);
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
    # Linux 默认 bindv6only=0，'::' 也能吃到 IPv4；但 **Windows 默认 IPV6_V6ONLY=1**，
    # 不显式关掉就只吃 v6 → 127.0.0.1 / 局域网 IPv4 一律连不上（curl 报 code 000）。
    def _mk(fam, addr):
        class _S(ThreadingHTTPServer):
            address_family = fam

            def server_bind(self):
                if fam == socket.AF_INET6:
                    try:
                        self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
                    except OSError:
                        pass
                super().server_bind()

        return _S(addr, H)

    srv = None
    try:
        srv = _mk(socket.AF_INET6, ('::', a.port))
        desc = '::(双栈)'
    except OSError as e:
        print('IPv6 监听失败(%s), 退回 IPv4' % e, flush=True)
        srv = _mk(socket.AF_INET, ('0.0.0.0', a.port))
        desc = '0.0.0.0'
    print('日志站 http://[%s]:%d/ token=%s tail=%s' % (desc, a.port, '有' if a.token else '无', not a.no_tail), flush=True)
    srv.serve_forever()


if __name__ == '__main__':
    main()