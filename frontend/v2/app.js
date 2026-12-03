/* ============================================================
   quant-engine 战情板 v2 — 零依赖, 轮询式
   数据源: /api/autotrade/status · /api/shadow · /api/autotrade/log
           /api/monitor/stats · /api/trades · /api/trades/stats
   ============================================================ */

const $ = (id) => document.getElementById(id);

const state = {
  running: null,
  observe: null,
  shadowParallel: false,   // [2026-11-24] 并行影子开关(来自 /api/positions)
  mode: '—',
  shadow: null,       // /api/shadow 或日志回退
  status: null,
  monitor: null,
  trades: [],          // 实盘成交 (/api/trades)
  shadowTrades: [],    // 影子成交 (/api/trades 的 shadow_trades, 2026-11-01)
  tradeFilter: 'all',  // 最近成交筛选: all | live | shadow
  tradeStats: null,
  logs: [],
  logFilter: 'all',
  logPaused: false,
  reportApiOK: true,
  reportFailN: 0,
  hist: null,        // 全量成交历史(/hist)
  histMode: false,   // 成交面板是否处于「全部/搜索」模式
  histQ: '',
  logQ: '',
  shadowApiOK: true,
  report: null,
  liveAgg: null,      // [2026-11-20] 实盘本轮聚合(PF/胜率/收益率): /stats > /hist > /api/trades
  liveAggAt: 0,       // 上次拉聚合的时间戳(60s 节流)
  starting: false,
  lastLogKey: '',
  lastRender: '',
};

/* ---------------- 工具 ---------------- */

const nf = (v, d = 2) =>
  (v === null || v === undefined || Number.isNaN(v)) ? '—'
    : Number(v).toLocaleString('en-US', { minimumFractionDigits: d, maximumFractionDigits: d });

const money = (v, d = 2) => (v === null || v === undefined || Number.isNaN(v)) ? '—' : '$' + nf(v, d);

const pct = (v, d = 2) => (v === null || v === undefined || Number.isNaN(v)) ? '—'
  : (v > 0 ? '+' : '') + Number(v).toFixed(d) + '%';

const usd = (v, d = 2) => (v === null || v === undefined || Number.isNaN(v)) ? '—'
  : (v > 0 ? '+' : '') + Number(v).toFixed(d) + 'U';

function price(v) {
  if (v === null || v === undefined || !isFinite(v) || v === 0) return '—';
  const a = Math.abs(v);
  if (a >= 1000) return v.toFixed(2);
  if (a >= 100) return v.toFixed(3);
  if (a >= 1) return v.toFixed(4);
  if (a >= 0.01) return v.toFixed(5);
  return v.toPrecision(4).replace(/0+$/, '').replace(/\.$/, '');
}

const cls = (v) => v > 0 ? 'up' : (v < 0 ? 'down' : 'flat');
// [2026-11-07] 影子账户真实收益率 = 权益增长率，不是逐笔收益率之和。
//   旧口径 sumPct 是"每笔收益率直接相加"，忽略单仓只占权益约 0.7 倍。
//   实测同一批 193 笔：逐笔合计 +61.6% vs 真实权益 +49.9%（比值 1.23），不是 1/0.698=1.43。
const eqPct = (s) => {
  if (!s) return null;
  const st = s.startEquity, eq = s.equity;
  if (st > 0 && eq != null) return (eq / st - 1) * 100;
  // 日志兜底路径(shadowFromLogs)没有 startEquity，直接吃引擎算好的账户收益率
  if (s.acctPct != null && isFinite(s.acctPct)) return s.acctPct;
  return null;
};

/* ---------------- 实盘聚合: PF / 胜率 / 收益率 ---------------- */
// [2026-11-20] 用户要求面板直接给 pf / 胜率 / 收益率。
//   旧实现只拿 /api/trades 的 50 笔(后端 handleTradeHistory 硬编码 GetRecentTrades(50))算「本轮」,
//   超过 50 笔后必然截断失真, 而且完全没有 PF 与账户收益率。
//   新实现三级数据源: ① /stats(战情板代理直读 trades.db 聚合, 只回几百字节)
//                     ② /hist(全量 100KB+, 仅 18767 门户有)
//                     ③ /api/trades(近 50 笔, 近似值, 面板上标出来)
//   实盘本轮起点 2026-11-19: 之前 9-10 月那 445 笔旧仓与本轮本金无关。
const LIVE_EPOCH = '2026-11-19';

const finiteOrNull = (v) => (v == null || !isFinite(v)) ? null : Number(v);

// PF 展示: 无亏损且有盈利 → ∞(服务端给 999.99), 无数据 → —
function pfText(pf) {
  if (pf == null) return '—';
  if (pf >= 999) return '∞';
  return Number(pf).toFixed(2);
}
function pfCls(pf) {
  if (pf == null) return '';
  return pf >= 1.2 ? 'up' : (pf < 1 ? 'down' : '');
}

// 逐笔聚合成 PF/胜率/净盈亏 (兼容 /api/trades 的 pnl 与 /hist 的 pnlU 两种字段)
function aggTrades(list, getPnl) {
  let n = 0, wins = 0, gp = 0, gl = 0;
  (list || []).forEach((t) => {
    const v = getPnl(t);
    if (!isFinite(v)) return;
    n++;
    if (v > 0) { wins++; gp += v; } else if (v < 0) { gl += -v; }
  });
  return {
    n, wins, wr: n ? 100 * wins / n : null,
    pf: gl > 0 ? gp / gl : (gp > 0 ? 999.99 : null),
    pnl: gp - gl, gp, gl,
  };
}

async function loadLiveAgg() {
  state.liveAggAt = Date.now();
  // ① 服务端聚合(主路径)
  try {
    const r = await fetch('/stats?src=live&since=' + LIVE_EPOCH, { cache: 'no-store' });
    if (r.ok) {
      const j = await r.json();
      if (j && j.ok && j.n != null) {
        state.liveAgg = { n: j.n, wins: j.wins, wr: j.wr, pf: j.pf, pnl: j.pnl, gp: j.grossProfit, gl: j.grossLoss, src: 'stats' };
        renderKPI(); renderTrades();
        return;
      }
    }
  } catch (e) {}
  // ② 全量成交(18767 门户的 /hist)
  try {
    const r = await fetch('/hist?src=live&limit=3000', { cache: 'no-store' });
    if (r.ok) {
      const j = await r.json();
      if (j && j.ok && Array.isArray(j.trades)) {
        const cur = j.trades.filter((t) => String(t.exitTime || '') >= LIVE_EPOCH);
        const a = aggTrades(cur, (t) => parseFloat(t.pnlU));
        a.src = 'hist';
        state.liveAgg = a;
        renderKPI(); renderTrades();
        return;
      }
    }
  } catch (e) {}
  // ③ 退化: /api/trades(50 笔截断)
  const cur = (state.trades || []).filter((t) => String(t.exit_time || '') >= LIVE_EPOCH);
  const a = aggTrades(cur, (t) => parseFloat(t.pnl));
  a.src = 'trades';
  state.liveAgg = a;
  renderKPI(); renderTrades();
}

// 实盘账户收益率。无出入金时「本轮起始权益」= 现权益 − 本轮已实现 − 当前浮动,
// 直接数学还原, 不写死本金(写死会在出入金后失真)。
function liveAcctPct(rep, agg) {
  const eq = Number(rep && rep.equity);
  // 本轮还没有平仓单时不报 0%: 那是「没数据」不是「打平」
  if (!(eq > 0) || !agg || !(Number(agg.n) > 0) || !isFinite(agg.pnl)) return null;
  const u = Number(rep.realUnrealized) || 0;
  const base = eq - Number(agg.pnl || 0) - u;
  if (!(base > 0)) return null;
  return (eq / base - 1) * 100;
}

async function get(path) {
  const r = await fetch(path, { cache: 'no-store' });
  if (!r.ok) throw new Error(path + ' ' + r.status);
  return r.json();
}

async function post(path, body) {
  const r = await fetch(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body || {}),
  });
  const txt = await r.text();
  let j = null;
  try { j = JSON.parse(txt); } catch (e) { j = { raw: txt }; }
  if (!r.ok) throw new Error((j && (j.error || j.msg)) || ('HTTP ' + r.status));
  return j;
}

/* ---------------- 主题 (深夜 / 深色 / 浅色) ---------------- */

const THEMES = [
  { id: 'midnight', label: '深夜', icon: '🌙' },
  { id: 'dark', label: '深色', icon: '◐' },
  { id: 'light', label: '浅色', icon: '☀' },
];

function applyTheme(id) {
  const t = THEMES.find((x) => x.id === id) || THEMES[0];
  document.documentElement.setAttribute('data-theme', t.id);
  const btn = $('btnTheme');
  if (btn) btn.textContent = t.icon + ' ' + t.label;
  try { localStorage.setItem('qe-theme', t.id); } catch (e) {}
}

(function initTheme() {
  let t = 'midnight';
  try {
    const saved = localStorage.getItem('qe-theme');
    if (saved && THEMES.some((x) => x.id === saved)) t = saved;
    else if (matchMedia('(prefers-color-scheme: light)').matches) t = 'light';
  } catch (e) {}
  applyTheme(t);
})();

$('btnTheme').addEventListener('click', () => {
  const cur = document.documentElement.getAttribute('data-theme');
  const i = THEMES.findIndex((x) => x.id === cur);
  applyTheme(THEMES[(i + 1) % THEMES.length].id);
});

/* ---------------- 时钟 ---------------- */

setInterval(() => {
  const d = new Date();
  $('clock').textContent = d.toTimeString().slice(0, 8);
}, 1000);

/* ---------------- 头部状态 ---------------- */

function renderHeader() {
  const st = state.status;
  const running = st ? !!st.running : null;

  const dot = $('dot');
  dot.className = 'dot ' + (running === null ? '' : (running ? 'on' : 'off'));

  const b = $('badgeRun');
  if (running === null) { b.className = 'badge'; b.textContent = '连接中…'; }
  else if (running) { b.className = 'badge ok'; b.textContent = '运行中'; }
  else { b.className = 'badge bad'; b.textContent = '已停止'; }

  const o = $('badgeObserve');
  if (state.observe === null) { o.className = 'badge ghost'; o.textContent = '—'; }
  else if (state.observe) { o.className = 'badge obs'; o.textContent = '观察模式 · 不下单'; }
  else if (state.shadowParallel) { o.className = 'badge live'; o.textContent = '实盘 · 真单 + 影子并行'; o.title = '每开一仓同时建一个独立影子仓(不占床位/不碰钱), 用于 WS 判定 vs OKX OCO 的出场对照'; }
  else { o.className = 'badge live'; o.textContent = '实盘 · 真单'; }

  const a = $('badgeAcct');
  if (state.reportApiOK === false) {
    a.className = 'badge bad';
    a.textContent = '数据延迟×' + (state.reportFailN || 1);
    a.title = '最近一次 /api/positions 拉取失败, 面板显示的是上一次成功的快照';
  } else {
    a.className = 'badge ghost';
    a.textContent = (st && st.mode === 'demo') ? 'DEMO 账户' : (st ? 'LIVE 账户' : '—');
    a.title = '';
  }

  // [2026-10-29] 启动请求要 10-20s(updateSymbols 两次 10s 超时), 期间轮询会把按钮重新点亮
  //  -> 用户再点一次就撞 "引擎已在运行"。用 starting 标志把整个等待期锁住。
  $('btnStart').disabled = running === true || state.starting === true;
  $('btnStop').disabled = running === false;
}

/* ---------------- 视图切换 (实盘 / 影子) ---------------- */

// [2026-11-19] 用户要求: 直接给实盘/影子分类, 点一下显示对应那一侧的信息。
//   state.view 为空时按引擎模式自动选(观察=影子, 实盘=实盘), 点过之后以点击为准。
function curView() {
  if (state.view === 'live' || state.view === 'shadow') return state.view;
  const rep = state.report || {};
  const observe = rep.observeOnly !== undefined ? !!rep.observeOnly : (state.observe !== false);
  return observe ? 'shadow' : 'live';
}

function renderAll() {
  renderKPI();
  renderPositions();
  renderTrades();
  renderFunnel();
  renderLogs();
}

function initViewSwitch() {
  try {
    const v0 = new URLSearchParams(location.search).get('view');
    if (v0 === 'live' || v0 === 'shadow') state.view = v0;
  } catch (e) {}
  const btns = document.querySelectorAll('.vbtn[data-view]');
  if (!btns.length) return;
  const sync = () => btns.forEach((x) => x.classList.toggle('active', x.dataset.view === curView()));
  btns.forEach((el) => {
    el.addEventListener('click', () => {
      state.view = el.dataset.view === 'shadow' ? 'shadow' : 'live';
      state.hist = null;
      if (state.histMode) loadHist();
      sync();
      renderAll();
      loadLiveAgg();
    });
  });
  sync();
  state._syncView = sync;
}

/* ---------------- KPI ---------------- */

// [2026-11-25] 回撤刹车状态: 峰值每日衰减(DD_BRAKE_DECAY_PER_DAY), 显示何时自动恢复满仓。
//   数据源: /api/positions 的 brake 块(实盘) / shadow.brake(影子, 后端 ShadowBrakeStatus)。
//   [2026-11-25 修] 切到影子视图必须用影子自己那一份 —— 旧代码只读顶层 brake,
//     于是影子视图显示"刹车生效中 · 峰值$476 · 恢复线$438", 而影子权益是 $2500, 数字对不上。
function renderBrake(rep, shadowView) {
  const el = $('brakeLine');
  if (!el) return;
  const s = (rep && rep.shadow) || {};
  const b = shadowView ? s.brake : (rep && rep.brake);
  const curEq = shadowView ? (s.liveEquity ?? s.equity ?? 0) : ((rep && rep.equity) || 0);
  if (!b) { el.textContent = shadowView ? '影子账户 · 独立尺寸(无刹车)' : '回撤刹车 —'; return; }
  const peak = money(b.peak, 2), line = money(b.recoveryLine, 2);
  const rate = (b.decayPerDay || 0) * 100;
  const scale = (b.scale || 0.5).toFixed(2);
  // 并行影子: 这套刹车不作用于影子(applies=false) —— 如实说明, 不搬实盘数字
  if (shadowView && b.applies === false) {
    el.innerHTML = `影子账户 <span class="up">独立尺寸</span> · 不占用回撤刹车`
      + ` · 影子权益 ${money(curEq, 2)}（峰值 ${peak} · 回撤 <span class="${cls(b.drawdownPct)}">${pct(b.drawdownPct, 1)}</span>）`
      + ` · 实盘刹车 ×${scale} 只压真单`;
    el.title = '并行影子开仓走 shadowSizeFor（posx/risk/cap），不乘实盘回撤刹车；实盘那一份刹车只作用于真单。';
    return;
  }
  if (b.on) {
    const d = b.daysToRelease || 0;
    const when = d > 0 ? `约 ${d.toFixed(0)} 天后自动解除` : '不会自动解除';
    const gap = b.recoveryLine > 0 ? (b.recoveryLine / Math.max(curEq, 1e-9) - 1) * 100 : null;
    el.innerHTML = `<span class="down">回撤刹车 生效中</span> · 新仓×${scale}`
      + ` · 峰值 ${peak}（每日衰减 ${rate.toFixed(1)}%）→ 恢复线 ${line}`
      + (gap != null ? ` · 还差 <span class="down">${pct(gap, 1)}</span>` : '')
      + ` · <b>${when}</b>`;
    el.title = '峰值为历史最高权益，按 DD_BRAKE_DECAY_PER_DAY 每日衰减；权益回到 峰值×' + (100 - (b.thresholdPct || 12)) + '% 以上即恢复满仓。';
  } else {
    el.innerHTML = `<span class="up">回撤刹车 未触发</span> · 峰值 ${peak}`
      + `（每日衰减 ${rate.toFixed(1)}%）→ 恢复线 ${line}`
      + ` · 当前回撤 <span class="${cls(b.drawdownPct)}">${pct(b.drawdownPct, 1)}</span>`;
    el.title = '当前权益高于恢复线，按满仓开新单。';
  }
}

function renderKPI() {
  const rep = state.report || {};
  const s = state.shadow || rep.shadow || {};
  const st = state.status || {};
  const mon = state.monitor || {};
  const ts = state.tradeStats || {};
  const observe = rep.observeOnly !== undefined ? !!rep.observeOnly : (state.observe !== false);
  const shadowView = curView() === 'shadow';

  const realPos = (rep.positions || []).filter((x) => !x.shadow);
  const realMargin = realPos.reduce((a, x) => a + (x.margin || 0), 0);

  // 卡1: 主权益(按视图切换 实盘/影子)
  if (shadowView) {
    $('k1Label').textContent = '影子实时权益';
    $('k1Tag').textContent = '影子';
    $('shLive').textContent = money(s.liveEquity ?? s.equity);
    $('k1Sub').innerHTML = `<span class="${cls(s.unrealized)}">${usd(s.unrealized ?? 0)}</span> 浮动 · 已结算 ${money(s.equity)}`;
    $('shLive').className = 'kpi-value ' + cls(s.unrealized);
  } else {
    const floatv = rep.realUnrealized ?? 0;
    $('k1Label').textContent = '账户总权益';
    $('k1Tag').textContent = '实盘';
    $('shLive').textContent = money(rep.equity ?? st.totalEq);
    $('k1Sub').innerHTML = `<span class="${cls(floatv)}">${usd(floatv)}</span> 浮动 · 可用 ${money(rep.balance ?? st.balance)}`;
    $('shLive').className = 'kpi-value ' + cls(floatv);
  }

  renderBrake(rep, shadowView);

  // 卡2: 战绩 = PF(大字) + 笔数 / 胜率 / 账户收益率
  // [2026-11-20] 用户要求补 pf / 胜率 / 收益率; 实盘改吃 /stats 全量聚合(旧代码只用 50 笔切片)
  if (shadowView) {
    $('k2Label').textContent = '影子战绩';
    const pf = finiteOrNull(s.pf);
    $('shPf').textContent = pfText(pf);
    $('shPf').className = 'kpi-value ' + pfCls(pf);
    const _ep = eqPct(s);
    const pu = (s.equity != null && s.startEquity > 0) ? (s.equity - s.startEquity) : null;
    $('k2Sub').innerHTML = `${s.closed ?? '—'} 笔 · 胜率 ${s.wr == null ? '—' : s.wr.toFixed(1) + '%'}`
      + ` · 收益率 <span class="${cls(_ep)}">${_ep == null ? '—' : pct(_ep, 1)}</span>`
      + `<br><span class="dim" title="盈亏=已结算权益−启动资金; 逐笔合计是满仓口径的收益率之和, 不是账户收益">盈亏 ${usd(pu)} · 逐笔合计 ${s.sumPct == null ? '—' : pct(s.sumPct, 1)}</span>`;
  } else {
    const a = state.liveAgg || {};
    const pf = finiteOrNull(a.pf);
    $('k2Label').textContent = '实盘战绩 · 本轮';
    $('shPf').textContent = pfText(pf);
    $('shPf').className = 'kpi-value ' + pfCls(pf);
    const _lp = liveAcctPct(rep, a);
    const srcTag = a.src === 'trades' ? '近50笔' : '全量';
    $('k2Sub').innerHTML = `${a.n ?? '—'} 笔 · 胜率 ${a.wr == null ? '—' : a.wr.toFixed(1) + '%'}`
      + ` · 收益率 <span class="${cls(_lp)}">${_lp == null ? '—' : pct(_lp, 1)}</span>`
      + `<br><span class="dim" title="收益率=账户权益/本轮起始权益−1 (起始=现权益−本轮已实现−浮动, 无出入金时精确)">盈亏 ${usd(a.pnl)} · 每笔 ${a.n ? usd(a.pnl / a.n) : '—'} · ${srcTag}</span>`;
  }

  // 卡3: 持仓/保证金
  $('k3Label').textContent = '持仓 / 保证金';
  const nPos = shadowView ? (s.n ?? (s.positions || []).length) : realPos.length;
  // [2026-12-03] 只显示当前持仓数: 加密可超额(max_positions_crypto=99)、美股仍 4 床,
  //   单一「上限」已无意义, 分币种上限在代码里判定, 面板不再展示分母(用户 2026-12-03 要求)。
  $('posCount').textContent = nPos + ' 仓';
  $('posCount').className = 'kpi-value';
  if (shadowView) {
    $('k3Sub').innerHTML = `占用 ${money(s.marginUsed)} · 峰值权益 ${money(s.peak)}`;
  } else {
    $('k3Sub').innerHTML = `占用 ${money(realMargin)} · 可用 ${money(rep.balance ?? st.balance)}`;
  }

  // 卡4: 另一侧
  if (shadowView) {
    $('k4Label').textContent = '影子账户';
    const _ep2 = eqPct(s);
    $('realEq').textContent = money(s.equity, 2);
    $('realEq').className = 'kpi-value ' + cls(_ep2);
    $('k4Sub').innerHTML = `启动 ${money(s.startEquity, 0)} → 现 ${money(s.equity, 2)} · 权益 <span class="${cls(_ep2)}">${_ep2 == null ? '—' : pct(_ep2, 1)}</span>`;
  } else {
    const bf = state.balFull || {};
    const usdt = ((bf.details || []).find((d) => d.ccy === 'USDT')) || {};
    const cashBal = usdt.cashBal != null ? parseFloat(usdt.cashBal) : (rep.balance ?? st.balance ?? 0);
    const avail = usdt.availBal != null ? parseFloat(usdt.availBal) : (rep.balance ?? st.balance ?? 0);
    const totalAsset = bf.totalEq != null ? parseFloat(bf.totalEq) : (rep.equity ?? st.totalEq ?? 0);
    $('k4Label').textContent = '总余额 / 可用';
    $('realEq').textContent = money(cashBal, 2);
    $('realEq').className = 'kpi-value';
    // 卡4 不再重复卡1/卡3 已有的「可用/占用」, 改成保证金率(占用/权益), 一眼看风险占用
    const mrate = (rep.equity > 0) ? (realMargin / rep.equity * 100) : 0;
    $('k4Sub').innerHTML = `占用 ${money(realMargin, 2)} · 保证金率 ${mrate.toFixed(1)}%`;
  }

  if (state._syncView) state._syncView();
  $('ver').textContent = mon.version || state.status?.version || ('—');
  $('uptime').textContent = fmtUptime(mon.uptime);
}
// Go duration "10m19.7652273s" / "1h2m3.4s" / "45.5s" → 10m19s
function fmtUptime(s) {
  if (!s) return '—';
  const m = String(s).match(/^(?:(\d+)h)?(?:(\d+)m)?([\d.]+)s$/);
  if (!m) return s;
  const h = m[1] ? m[1] + 'h' : '';
  const mm = m[2] ? m[2] + 'm' : '';
  const ss = Math.floor(parseFloat(m[3])) + 's';
  return 'uptime ' + h + mm + ss;
}

/* ---------------- 持仓 ---------------- */

function renderPositions() {
  const rep = state.report || {};
  const s = state.shadow || rep.shadow || {};
  const shadowView = curView() === 'shadow';
  const list = shadowView ? (s.positions || []) : (rep.positions || []).filter((x) => !x.shadow);
  const box = $('posList');

  $('posHint').textContent = list.length
    ? `${shadowView ? '影子' : '实盘'} ${list.length} 仓 · 名义 ${money(list.reduce((a, p) => a + (p.notional || 0), 0), 0)}`
    : (shadowView ? '影子空仓' : '实盘空仓');

  if (!list.length) {
    box.innerHTML = `<div class="empty">${shadowView ? '影子账户当前无持仓' : '实盘当前无持仓'}</div>`;
    return;
  }
  const html = list.map((p) => {
    const isShort = p.side === 'sell';
        const pn = p.pnlPct || 0;
        // [2026-12-04 保证金口径] 面板主显示 = 保证金收益率(与 OKX upl/margin 同源 = 价格% × 杠杆),
        // 价格口径放进 meta 保留与 K 线对账的能力。后端 pnlPct 仍是价格口径, 这里只做显示换算。
        const pnM = p.lever ? pn * p.lever : pn;
    const hasGeo = !!p.tpPct;
    const tp = Math.abs(p.tpPct || 0) || 1;
    // 进度条: 亏在左 / 盈在右, 满格 = 到 TP
    const frac = Math.max(-1, Math.min(1, pn / tp));
    const w = Math.abs(frac) * 50;
    const left = frac >= 0 ? 50 : 50 - w;
    const color = pn >= 0 ? 'var(--up)' : 'var(--down)';
    const hold = p.holdMin ?? 0;
    const holdMax = p.holdMaxMin || 0;

    const meta = [];
    if (p.entry) meta.push(`入 <b>${price(p.entry)}</b>`);
    if (p.price) meta.push(`现 <b>${price(p.price)}</b>`);
    if (p.notional) meta.push(`名义 <b>${money(p.notional, 0)}</b>`);
    if (p.margin) meta.push(`保证金 <b>${money(p.margin, 2)}</b>`);
    if (p.slPct) {
      // [2026-12-04 保证金口径] SL 是价格口径(与 OCO 触发价/K线对齐), 但打止损真实亏的是
      // 保证金% = 价格SL% × 杠杆 —— 4x 下 14% 的 cap 等于亏掉 56% 保证金, 不标出来会被严重低估。
      const slM = p.lever ? p.slPct * p.lever : 0;
      meta.push(slM > 0 ? `SL <b>${p.slPct.toFixed(2)}%</b><span style="opacity:.7">(保−${slM.toFixed(0)}%)</span>` : `SL <b>${p.slPct.toFixed(2)}%</b>`);
    }
    if (p.tpPct) meta.push(`TP <b>${p.tpPct.toFixed(1)}%</b>`);
    if (p.trailArmed !== undefined) {
          // [2026-12-04] 保证金模式下 trailArmPct 是保证金%, 必须标注单位, 否则与旁边价格%混读
          const isMargin = (p.trailMode || '').indexOf('margin') === 0;
          const tm = isMargin ? '' : (p.trailMode ? ` ${p.trailMode}` : '');
          const ta = p.trailArmPct ? (isMargin ? ` 保证金${p.trailArmPct}%` : ` ${p.trailArmPct}%`) : '';
          meta.push(p.trailArmed ? `<span class="trail armed">TRAIL 上膛${ta}${tm}</span>` : `<span class="trail">TRAIL 待机${ta}${tm}</span>`);
        }
        // 价格口径副显示(与 K 线对账用; 主显示已是保证金口径)
        meta.push(`价格 <b>${pct(pn, 2)}</b>`);
    if (holdMax) meta.push(`持仓 <b>${hold}m</b> / ${holdMax}m`);

    return `
      <div class="pos ${p.shadow ? 'shadow' : 'real'}">
        <div class="pos-top">
          <span class="sym">${p.symbol.replace('-USDT-SWAP', '')}</span>
          <span class="side ${isShort ? 'short' : 'long'}">${isShort ? '空' : '多'}</span>
          <span class="lev">${p.lever}x</span>
          <span class="tag ${p.shadow ? '' : 'real'}">${p.shadow ? '影子' : '实盘'}</span>
          <span class="spacer"></span>
          <span class="pnl ${cls(pnM)}">${pct(pnM, 2)}</span>
                    <span class="pnlu ${cls(p.pnlUSD)}">${usd(p.pnlUSD)}</span>
        </div>
        ${hasGeo ? `<div class="bar mid"><i style="left:${left}%;width:${w}%;color:${color}"></i></div>` : ''}
        <div class="pos-meta">${meta.map((m) => `<span>${m}</span>`).join('')}</div>
      </div>`;
  }).join('');

  box.innerHTML = html;
}

/* ---------------- 漏斗 ---------------- */

const RE_FUNNEL = /\[扫描摘要\] 近5分钟推理(\d+)次: 最大lp=([\d.]+) 最大sp=([\d.]+) \(过阈值 (\d+)\).*?漏斗 评估=(\d+) 出信号=(\d+) 价跳=(\d+) 4h缺=(\d+) 5m旧=(\d+) 4h旧=(\d+) 冷却=(\d+) 信号冷却=(\d+) 持仓=(\d+)/;
const RE_GATE = /\[v2桥\]\[gate\] (\S+) 闸 5分钟拦 (\d+) 个/;

function renderFunnel() {
  const box = $('funnel');
  let last = null;
  for (let i = state.logs.length - 1; i >= 0; i--) {
    const m = state.logs[i].match(RE_FUNNEL);
    if (m) { last = m; break; }
  }

  if (!last) {
    box.innerHTML = `<div class="empty">等待扫描摘要…</div>`;
    renderSysline();
    return;
  }

  const infer = +last[1], lp = +last[2], sp = +last[3], pass = +last[4];
  const evalN = +last[5], sigN = +last[6];
  const blocks = [
    ['价跳', +last[7]],
    ['4h缺', +last[8]],
    ['5m旧', +last[9]],
    ['4h旧', +last[10]],
    ['冷却', +last[11]],
    ['信号冷', +last[12]],
    ['持仓', +last[13]],
  ];

  const bar = (label, val, max, kind, wide) => {
    const w = max > 0 ? Math.max(1.5, Math.min(100, (val / max) * 100)) : 1.5;
    return `<div class="frow">
      <span class="k${wide ? ' wide' : ''}" title="${label}">${label}</span>
      <span class="track"><i class="fill ${kind || ''}" style="display:block;width:${w}%;height:100%"></i></span>
      <span class="v">${nf(val, 0)}</span>
    </div>`;
  };

  let html = '';
  html += bar('评估', evalN, evalN, 'mute');
  html += bar('过阈值', pass, Math.max(evalN, 1), '');
  html += bar('出信号', sigN, Math.max(evalN, 1), 'acc');

  const blocked = blocks.filter(([, v]) => v > 0);
  if (blocked.length) {
    html += `<div class="frow" style="margin-top:2px"><span class="k"></span><span class="hint" style="flex:1">漏斗拦截: ` +
      blocked.map(([k, v]) => `${k} ${v}`).join(' · ') + `</span></div>`;
  }

  // 闸拦截榜（[v2桥][gate] xxx 闸 5分钟拦 N 个）
  const gateMap = new Map();
  for (let i = state.logs.length - 1; i >= 0; i--) {
    const g = state.logs[i].match(RE_GATE);
    if (g && !gateMap.has(g[1])) gateMap.set(g[1], +g[2]);
  }
  if (gateMap.size) {
    const entries = [...gateMap.entries()].sort((a, b) => b[1] - a[1]).slice(0, 6);
    const gmax = Math.max(...entries.map((e) => e[1]), 1);
    html += `<div class="sep">闸拦截 · 近 5 分钟</div>`;
    entries.forEach(([k, v]) => { html += bar(k, v, gmax, 'acc', true); });
  }

  html += `<div class="frow" style="margin-top:2px"><span class="k"></span><span class="hint" style="flex:1">最大 lp ${lp.toFixed(3)} · 最大 sp ${sp.toFixed(3)} · 推理 ${nf(infer, 0)} 次</span></div>`;

  box.innerHTML = html;
  renderSysline();
}

function renderSysline() {
  const mon = state.monitor || {};
  const ws = mon.ws || {};
  const eng = mon.engine || {};
  const el = $('sysline');
  const parts = [];
  if (mon.memory_mb) parts.push(`内存 ${mon.memory_mb.toFixed(0)}MB`);
  if (mon.goroutines) parts.push(`协程 ${mon.goroutines}`);
  if (ws.connections !== undefined) parts.push(`WS ${ws.connections} 连 · ${ws.cached_symbols ?? '—'} 币`);
  if (eng.running !== undefined) parts.push(eng.running ? '主循环开' : '主循环停');
  if (mon.uptime) parts.push(fmtUptime(mon.uptime).replace('uptime ', '运行 '));
  el.innerHTML = parts.map((p) => `<span>${p}</span>`).join('');
}

/* ---------------- 成交 ---------------- */

// [2026-11-19] 历史成交: 点「全部」或输入搜索 → 走 /hist 全量(实盘=trades.db 445笔 / 影子=账本)
function renderHist() {
  const body = $('tradeBody');
  const q = (state.histQ || '').trim().toUpperCase();
  const rows = state.hist || [];
  const list = q ? rows.filter((r) => String(r.symbol || '').toUpperCase().includes(q)) : rows;
  // [2026-11-20] 历史模式直接把当前筛选结果的 PF/胜率/合计给出来
  const ha = aggTrades(list, (t) => parseFloat(t.pnlU));
  $('tradeStat').innerHTML = `历史 ${list.length} 笔 · 胜率 ${ha.wr == null ? '—' : ha.wr.toFixed(1) + '%'}`
    + ` · PF ${pfText(finiteOrNull(ha.pf))} · 合计 ${nf(ha.pnl, 2)}U · ${curView() === 'shadow' ? '影子账本' : '实盘库'}`;
  if (!list.length) {
    body.innerHTML = '<tr><td colspan="7" class="empty">无匹配成交</td></tr>';
    return;
  }
  let lastDay = '';
  body.innerHTML = list.slice(0, 800).map((t) => {
    const day = String(t.exitTime || '').slice(0, 10);
    const pp = parseFloat(t.pnlPct) || 0;
    // [2026-12-04 保证金口径] 历史视图同样主显示保证金口径(价格% × 该笔杠杆)
    const levH = parseInt(t.leverage, 10) || 0;
    const ppH = levH > 0 ? pp * levH : pp;
    const ppHTitle = levH > 0 ? `保证金口径 = 价格 ${pct(pp, 2)} × ${levH}x` : '价格口径(该笔无杠杆记录)';
    const isShort = t.side === 'sell';
    const reason = String(t.reason || '').replace(/\(.*?\)/g, '').slice(0, 16);
    let head = '';
    if (day !== lastDay) {
      lastDay = day;
      head = `<tr><td colspan="7" style="background:#11151a;color:#d9741f;font-size:11px;padding:6px">${day}</td></tr>`;
    }
    return head + `<tr>
      <td class="reason">${String(t.exitTime || '').slice(11, 19)}</td>
      <td><span class="tag ${curView() === 'shadow' ? '' : 'real'}" style="font-size:9.5px">${curView() === 'shadow' ? '影子' : '实盘'}</span></td>
      <td>${String(t.symbol || '').replace('-USDT-SWAP', '')}</td>
      <td><span class="side ${isShort ? 'short' : 'long'}" style="font-size:10.5px">${isShort ? '空' : '多'}</span></td>
      <td class="r ${cls(parseFloat(t.pnlU))}">${nf(t.pnlU, 2)}</td>
            <td class="r ${cls(ppH)}" title="${ppHTitle}">${pct(ppH, 2)}${levH > 0 ? '' : '*'}</td>
      <td class="reason">${reason}</td>
    </tr>`;
  }).join('');
}

async function loadHist() {
  try {
    // [2026-12-04] 原 fetch('/hist') 后端从未注册该路由 → 恒 404, 历史视图一直是空的。
    // 改走 /api/trades?limit=800 (后端已参数化), 并把 snake_case 映射成 renderHist 用的 camelCase。
    const r = await fetch(`/api/trades?limit=800`, { cache: 'no-store' });
    const j = await r.json();
    const raw = curView() === 'shadow' ? (j.shadow_trades || []) : (j.trades || []);
    // [2026-11-21] 历史库只保留「实盘上线(11-19)之后」——9/10 月那 445 笔是老版本策略，混进来会把
    // PF/胜率算歪(全量 481 笔 PF 0.68 vs 实盘 36 笔 PF 0.96)。用户明确要求不再显示老版本数据。
    state.hist = raw
      .map((t) => ({
        exitTime: t.exit_time || t.exitTime,
        pnlU: parseFloat(t.pnl != null ? t.pnl : t.pnlU) || 0,
        pnlPct: parseFloat(t.pnl_pct != null ? t.pnl_pct : t.pnlPct) || 0,
        leverage: parseInt(t.leverage != null ? t.leverage : t.lever, 10) || 0,
        symbol: t.symbol,
        side: t.side,
        closeReason: t.close_reason || t.closeReason,
                reason: t.close_reason || t.reason || t.closeReason,
              }))
      .filter((t) => String(t.exitTime || '') >= LIVE_EPOCH)
      .sort((a, b) => String(b.exitTime || '').localeCompare(String(a.exitTime || '')));
  } catch (e) {
    state.hist = [];
  }
  renderTrades();
}

function renderTrades() {
  const body = $('tradeBody');
  const st = state.tradeStats;
  const shadowView = curView() === 'shadow';
  if (state.histMode) return renderHist();

  const live = state.trades.map((t) => Object.assign({}, t, { _src: 'live' }));
  const SHADOW_LEDGER_START = '2026-10-28 00:00:00';
  const shadow = (state.shadowTrades || [])
    .filter((t) => String(t.exit_time || '') >= SHADOW_LEDGER_START)
    .map((t) => Object.assign({}, t, { _src: 'shadow' }));

  // [2026-11-19] 视图切换: 实盘页只列实盘成交, 影子页只列影子成交(不再混排)
  const LIVE_EPOCH_T = '2026-11-19';
  let merged = (shadowView ? shadow : live.filter((t) => String(t.exit_time || '') >= LIVE_EPOCH_T))
    .sort((a, b) => String(b.exit_time || '').localeCompare(String(a.exit_time || '')));

  const sh = state.shadow || (state.report && state.report.shadow) || {};
  if (shadowView) {
    if (sh.closed != null) {
      const _ep2 = eqPct(sh);
      $('tradeStat').textContent = `影子 ${nf(sh.closed, 0)} 笔 · 胜率 ${sh.wr == null ? '—' : sh.wr.toFixed(1)}%`
        + ` · PF ${pfText(finiteOrNull(sh.pf))} · 收益率 ${_ep2 == null ? '—' : pct(_ep2, 1)}`;
    } else {
      $('tradeStat').textContent = `影子 ${shadow.length} 笔`;
    }
  } else {
    // [2026-11-20] 用全量聚合(/stats 直读 trades.db), 不再拿 /api/trades 的 50 笔切片当「本轮」
    const a = state.liveAgg || {};
    const _lp = liveAcctPct(state.report || {}, a);
    $('tradeStat').innerHTML = `本轮 ${a.n ?? '—'} 笔 · 胜率 ${a.wr == null ? '—' : a.wr.toFixed(1) + '%'}`
      + ` · PF ${pfText(finiteOrNull(a.pf))} · 收益率 <span class="${cls(_lp)}">${_lp == null ? '—' : pct(_lp, 1)}</span>`;
  }

  if (!merged.length) {
    body.innerHTML = `<tr><td colspan="7" class="empty">${shadowView ? '影子暂无成交' : '本轮暂无成交（点「全部」看历史）'}</td></tr>`;
    return;
  }
  // [2026-11-21] 14 → 50: 实盘上线至今才 36 笔, 14 条会被当天交易填满, 看起来像"只显示当天"。
  // 50 条可完整覆盖 11-19 起的全部成交(目前 36 笔), 再往前点「全部」看。
  body.innerHTML = merged.slice(0, 50).map((t) => {
    const pnl = parseFloat(t.pnl);
        const pp = parseFloat(t.pnl_pct);
        // [2026-12-04 保证金口径] 成交列表主显示保证金收益率(= 价格% × 该笔实际杠杆), 与 OKX 一致;
        // leverage 缺失/为 0 的旧记录退回价格口径并标注, 避免两种口径混在一起看不出来。
        const levT = parseFloat(t.leverage) || 0;
        const ppM = levT > 0 ? pp * levT : pp;
        const ppTitle = levT > 0 ? `保证金口径 = 价格 ${pct(pp, 2)} × ${levT}x` : '价格口径(该笔无杠杆记录)';
    const isShort = t.side === 'sell';
    const isShadow = t._src === 'shadow';
    const tstr = (t.exit_time || '').replace(/^20\d\d-/, '').slice(0, 14);
    const reason = (t.close_reason || '').replace(/\(.*?\)/g, '').slice(0, 16);
    return `<tr class="${isShadow ? 'sh-row' : ''}">
      <td class="reason">${tstr}</td>
      <td><span class="tag ${isShadow ? '' : 'real'}" style="font-size:9.5px">${isShadow ? '影子' : '实盘'}</span></td>
      <td>${(t.symbol || '').replace('-USDT-SWAP', '')}</td>
      <td><span class="side ${isShort ? 'short' : 'long'}" style="font-size:10.5px">${isShort ? '空' : '多'}</span></td>
      <td class="r ${cls(pnl)}">${nf(pnl, 2)}</td>
            <td class="r ${cls(ppM)}" title="${ppTitle}">${pct(ppM, 2)}${levT > 0 ? '' : '*'}</td>
      <td class="reason">${reason}</td>
    </tr>`;
  }).join('');
}

/* ---------------- 日志 ---------------- */

const RE_T = /^\[(\d{2}:\d{2}:\d{2})\]\s?(.*)$/;

function logClass(line) {
  if (/\[ERROR\]|\[FATAL\]|panic|失败:/.test(line)) return 'err';
  if (/\[WARN/.test(line)) return 'warn';
  if (/🟢🟢|观察·满足|开仓·占床|结算|止盈/.test(line)) return 'good';
  if (/\[影子/.test(line)) return 'shadow';
  if (/\[排序后\]|\[信号\]|\[扫描摘要\]|\[开仓\]|\[平仓\]/.test(line)) return 'sig';
  if (/看门狗/.test(line)) return 'patrol';
  return '';
}

function passFilter(line) {
  const f = state.logFilter;
  if (f === 'all') return true;
  if (f === 'err') return /\[ERROR\]|\[WARN/.test(line);
  if (f === 'shadow') return /影子/.test(line);
  if (f === 'sig') return /\[排序后\]|\[信号\]|观察·满足|开仓|平仓|扫描摘要/.test(line);
  return true;
}

function renderLogs() {
  if (state.logPaused) return;
  const box = $('log');
  const q = (state.logQ || '').trim().toLowerCase();
  let src = state.logs.filter(passFilter);
  if (q) src = src.filter((l) => String(l).toLowerCase().includes(q));
  const rows = src.slice(-260);

  const key = q + '|' + rows.length + '|' + (rows[rows.length - 1] || '');
  if (key === state.lastLogKey) return;
  state.lastLogKey = key;

  box.innerHTML = rows.map((raw) => {
    const m = raw.match(RE_T);
    const t = m ? m[1] : '';
    const txt = m ? m[2] : raw;
    return `<div class="ln ${logClass(raw)}"><span class="t">${t}</span> ${escapeHtml(txt)}</div>`;
  }).join('');

  box.scrollTop = box.scrollHeight;
}

let toastTimer = null;

function toast(msg, kind) {
  const el = $('toast');
  if (!el) return;
  el.textContent = msg;
  el.className = 'toast show ' + (kind || '');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { el.className = 'toast'; }, 3200);
}

function escapeHtml(s) {
  return s.replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]));
}

/* ---------------- 数据刷新 ---------------- */

const RE_SHADOW = /\[影子账户\] 权益\$([\d.]+) \(浮动([+-][\d.]+), 保证金\$([\d.]+), 已结算\$([\d.]+)\) \| 持仓(\d+)\/(\d+) \[(.*?)\] \| 累计(\d+)笔 (?:账户([+-][\d.]+)% )?合计([+-][\d.]+)% PF([\d.]+) 胜率([\d.]+)%/;

function shadowFromLogs() {
  for (let i = state.logs.length - 1; i >= 0; i--) {
    const m = state.logs[i].match(RE_SHADOW);
    if (!m) continue;
    const positions = [];
    const reP = /([A-Z0-9]+-USDT-SWAP)([+-][\d.]+)%\/([+-][\d.]+)U (\d+)x\$([\d.]+)/g;
    let pm;
    while ((pm = reP.exec(m[7])) !== null) {
      positions.push({
        symbol: pm[1], side: 'sell',
        pnlPct: parseFloat(pm[2]), pnlUSD: parseFloat(pm[3]),
        lever: +pm[4], margin: parseFloat(pm[5]),
      });
    }
    return {
      liveEquity: parseFloat(m[1]),
      unrealized: parseFloat(m[2]),
      marginUsed: parseFloat(m[3]),
      equity: parseFloat(m[4]),
      n: +m[5], maxPos: +m[6],
      closed: +m[8], acctPct: m[9] == null ? null : parseFloat(m[9]),
            sumPct: parseFloat(m[10]),
            pf: parseFloat(m[11]), wr: parseFloat(m[12]),
      positions,
      partial: true,
    };
  }
  return null;
}

async function refreshFast() {
  try {
    const [status, logs] = await Promise.all([
      get('/api/autotrade/status'),
      get('/api/autotrade/log?lines=400').catch(() => ({ logs: [] })),
    ]);
    state.status = status;
    state.running = !!status.running;
    state.mode = status.mode || '—';
    if (Array.isArray(logs.logs)) state.logs = logs.logs;

    // 持仓/账户: 每轮都重试 /api/positions(影子+实盘通吃)。
    // [2026-11-19 修 BUG] 旧逻辑用 reportApiOK 单向标志: 只要某一次失败(反向代理 502 /
    //   请求超时 / 引擎重启瞬间) 就永久降级到 /api/shadow, 而实盘模式下影子没有仓位 →
    //   面板长期显示「0 持仓」, 引擎日志却还在 [监控] 同一个仓。现在改成:
    //   ① 失败不降级、不覆盖上一次成功的快照(宁可显示旧数据也不显示假的 0)
    //   ② 只有"从未拿到过快照"时才退化到 /api/shadow
    //   ③ 连续失败在角标上标出来, 用户能看出是数据延迟不是真没仓
    try {
      const rep = await get('/api/positions');
      state.report = rep;
      state.reportApiOK = true;
      state.reportFailN = 0;
      state.shadow = rep.shadow || state.shadow;
      state.observe = !!rep.observeOnly;
      state.shadowParallel = !!rep.shadowParallel;   // [2026-11-24] 实盘+影子并行
      // [2026-11-20] 首帧时序: report 没到之前 curView() 默认 shadow, 「最近成交」表头会先写
      //   "影子 0 笔" 再等 10s 的 refreshSlow 才纠正。拿到真实 observeOnly 后立刻同步视图与表头。
      if (!state.viewSynced) {
        state.viewSynced = true;
        if (state._syncView) state._syncView();
        renderKPI();     // 首帧 report 未到时会先按默认视图写一遍, 拿到真值立刻重画
        renderTrades();
      }
    } catch (e) {
      state.reportApiOK = false;
      state.reportFailN = (state.reportFailN || 0) + 1;
      if (!state.report) {
        try {
          state.shadow = await get('/api/shadow');
          state.observe = !!state.shadow.observeOnly;
          state.report = { observeOnly: state.observe, shadow: state.shadow, positions: state.shadow.positions || [] };
        } catch (e2) {
          const sh = shadowFromLogs();
          if (sh) {
            state.shadow = sh;
            state.observe = sh.n !== undefined;
            state.report = { observeOnly: state.observe, shadow: sh, positions: sh.positions || [] };
          }
        }
      }
    }
  } catch (e) {
    state.running = null;
  }

  renderHeader();
  renderKPI();
  renderPositions();
  renderFunnel();
  renderLogs();
}

async function refreshSlow() {
  try {
    state.monitor = await get('/api/monitor/stats');
  } catch (e) {}
  try {
    const t = await get('/api/trades?limit=15');
    state.trades = t.trades || [];
    state.shadowTrades = t.shadow_trades || []; // 影子成交(后端独立字段, trades 口径不变)
  } catch (e) {}
  try {
      state.tradeStats = await get('/api/trades/stats');
    } catch (e) {}
    // [2026-11-19] 实盘余额口径: 总余额/可用/总资产 三个数分开取, 只靠 /api/positions 的
    // equity 会只剩「权益」一个数字(用户要的是"总余额+可用")。取不到就静默降级。
    try {
      state.balFull = await get('/api/account/balance/full');
    } catch (e) {}
  // [2026-11-20] PF/胜率/收益率聚合: 60s 一次(/stats 只回几百字节), 首次进入立刻拉
  if (Date.now() - (state.liveAggAt || 0) > 60000) loadLiveAgg();
  renderTrades();
  renderSysline();
}

/* ---------------- 操作 ---------------- */

$('btnStart').addEventListener('click', async () => {
  if (state.starting) return;
  const s = state.status || {};
  state.starting = true;
  $('btnStart').disabled = true;
  $('btnStart').textContent = '启动中…';
  try {
    const r = await post('/api/autotrade/start', {
      mode: s.mode || 'live',
      symbols: [],
      scanAll: false,
      // [2026-10-29] 不覆盖杠杆意图: 回传引擎当前值(空=不改). 原来写死 10 会在日志里
      // 把 intent 从 'auto' 改成 '10', 看着像引擎自己变了(实际值本来就一直是 10)。
      leverage: s.leverage ? String(s.leverage) : '',
      marginMode: 'isolated',
    });
    toast(r && r.status === 'already_running' ? '引擎已在运行（未重复启动）' : '引擎已启动', 'ok');
  } catch (e) {
    toast('启动失败: ' + e.message, 'err');
  } finally {
    state.starting = false;
    $('btnStart').textContent = '启动';
  }
  setTimeout(refreshFast, 600);
});

$('btnStop').addEventListener('click', async () => {
  $('btnStop').disabled = true;
  try {
    await post('/api/autotrade/stop', {});
    toast('引擎已停止', 'ok');
  } catch (e) {
    toast('停止失败: ' + e.message, 'err');
  }
  setTimeout(refreshFast, 600);
});

document.querySelectorAll('.chip[data-f]').forEach((el) => {
  el.addEventListener('click', () => {
    document.querySelectorAll('.chip[data-f]').forEach((x) => x.classList.remove('active'));
    el.classList.add('active');
    state.logFilter = el.dataset.f;
    state.lastLogKey = '';
    renderLogs();
  });
});

// 深链: /?tf=live|shadow|all 直接进对应视图(也方便无头浏览器验收筛选分支)
try {
  const tf0 = new URLSearchParams(location.search).get('tf');
  if (tf0 === 'live' || tf0 === 'shadow' || tf0 === 'all') state.tradeFilter = tf0;
} catch (e) {}
document.querySelectorAll('.chip[data-tf]').forEach((x) => {
  x.classList.toggle('active', x.dataset.tf === state.tradeFilter);
});

document.querySelectorAll('.chip[data-tf]').forEach((el) => {
  el.addEventListener('click', () => {
    document.querySelectorAll('.chip[data-tf]').forEach((x) => x.classList.remove('active'));
    el.classList.add('active');
    state.tradeFilter = el.dataset.tf;
    renderTrades();
  });
});

$('btnPause').addEventListener('click', (e) => {
  state.logPaused = !state.logPaused;
  e.target.classList.toggle('active', state.logPaused);
  e.target.textContent = state.logPaused ? '继续' : '暂停';
  if (!state.logPaused) { state.lastLogKey = ''; renderLogs(); }
});

/* ---------------- 成交历史 / 日志搜索 ---------------- */

if ($('btnHist')) {
  $('btnHist').addEventListener('click', () => {
    state.histMode = !state.histMode;
    $('btnHist').classList.toggle('active', state.histMode);
    if (state.histMode) loadHist();
    else renderTrades();
  });
}
if ($('histQ')) {
  $('histQ').addEventListener('input', (e) => {
    state.histQ = e.target.value;
    if (!state.histMode) {
      state.histMode = true;
      $('btnHist') && $('btnHist').classList.add('active');
      loadHist();
    } else {
      renderTrades();
    }
  });
}
if ($('logQ')) {
  $('logQ').addEventListener('input', (e) => {
    state.logQ = e.target.value;
    state.lastLogKey = '';
    renderLogs();
  });
}

/* ---------------- 启动 ---------------- */

initViewSwitch();
loadLiveAgg();
refreshFast();
refreshSlow();
setInterval(refreshFast, 2000);
setInterval(refreshSlow, 10000);