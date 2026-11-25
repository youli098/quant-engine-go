package engine

// [2026-11-24 挤空监测器 · 纯观测]
//
// 背景: 今天的 7 笔大亏全部是"做空一枚正在被挤空的币"。5m K 线看不见挤空过程
// (PROS 19:01 入场 → 19:10 冲到最高, 9 分钟走完 8.5%, 只有 2 根 5m bar)。
// OKX 的 history-trades 只给最近 100 笔且不可翻页 → 逐笔成交的历史数据不存在
// → 基于成交流水的信号【永远无法回测】, 只能实盘观察。
//
// 本文件只做一件事: 用一条【独立的】 WebSocket 订阅持仓币的 trades 频道,
// 在持仓浮亏每跨一个整数档(-3%/-4%/...)时, 记录当时的主动买量占比与笔速。
// 两周后用 "当时的买量占比" vs "之后 5 分钟价格走向" 做相关, 判定这个信号是否有效。
//
// 隔离契约(任何一条被破坏都必须视为 P0):
//  1. 独立 WS 连接 —— 不与 ws_manager 共享 conn / dialer / 重连状态。
//     理由: ws_manager 有"闭市币价格不动→整批重连"的历史风暴, 不能把新通道挂进去。
//  2. 独立 goroutine + recover —— panic 不传染主循环。
//  3. 只读: 只调用 executor.GetPositions()/GetShadowPositions()/ctValOf, 不调任何交易方法。
//  4. 失败只打一行 WARN, 不重试风暴, 不阻塞。
//  5. 默认关闭(env SQUEEZE_MON 未设或 !=1 时完全不启动, 零连接零 goroutine)。

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/net/proxy"
)

const (
	sqWinMs   int64 = 60_000  // 信号窗口: 最近 60 秒
	sqBaseMs  int64 = 120_000 // 基线窗口: 60~120 秒前
	sqMaxBuf        = 60_000  // 单币最多缓存条数(防爆内存)
	sqRatioOn       = 0.65    // 主动买量占比阈值(仅用于日志标记/持续计时)
	sqTickMs        = 5_000   // 持仓评估间隔
	sqResubMs       = 30_000  // 订阅集刷新间隔
	sqSnapMs        = 60_000  // 快照行间隔(无门槛, 提供对照组)
	// [2026-11-24] 5min -> 1min: 实测瀑布/挤空事件只有 1-2 分钟
	//   (01:39 $62k、01:40 $198k 两分钟砸 3.6%), 5 分钟快照漏掉 60-80% 的事件。
	sqBurstMult = 10.0     // 爆量判定: 60s 成交额 >= 基准的 N 倍
	sqBurstMin  = 20_000.0 // 爆量判定: 且绝对值 >= 该金额(滤掉死盘)
	sqBurstCdMs = 60_000   // 同币爆量行最小间隔(防每次 tick 刷屏)
)

type sqTrade struct {
	tsMs int64
	buy  bool
	usd  float64
	px   float64
}

type sqBook struct {
	trades []sqTrade
}

// squeezeMon 挤空监测器。零值不可用, 一律经 newSqueezeMon 构造。
type squeezeMon struct {
	e     *Engine
	proxy string

	mu    sync.Mutex
	books map[string]*sqBook
	subs  map[string]bool

	logged    map[string]map[int]bool // symbol -> 已记录的浮亏档位(绝对值, 如 3 表示 -3%)
	lastSnap  map[string]int64        // symbol -> 上次快照时刻(ms), 每仓独立计时
	lastBurst map[string]int64        // symbol -> 上次爆量行时刻(ms), 冷却用
	since     map[string]int64        // symbol -> 买量占比首次超阈值的毫秒时刻

	csvMu sync.Mutex
	csv   *os.File
}

func squeezeMonEnabled() bool {
	return strings.TrimSpace(os.Getenv("SQUEEZE_MON")) == "1"
}

// sqCSVPath 与引擎可执行文件同目录(与 alerts.log / cache 同规矩)。
func sqCSVPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "squeeze_monitor.csv"
	}
	return filepath.Join(filepath.Dir(exe), "squeeze_monitor.csv")
}

func newSqueezeMon(e *Engine, proxyURL string) *squeezeMon {
	s := &squeezeMon{
		e:         e,
		proxy:     proxyURL,
		books:     make(map[string]*sqBook),
		subs:      make(map[string]bool),
		logged:    make(map[string]map[int]bool),
		lastSnap:  make(map[string]int64),
		lastBurst: make(map[string]int64),
		since:     make(map[string]int64),
	}
	if f, err := os.OpenFile(sqCSVPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		s.csv = f
		if st, serr := f.Stat(); serr == nil && st.Size() == 0 {
			f.WriteString("ts,symbol,side_tag,kind,pnl_pct,buy_ratio,rate_per_s,base_rate_per_s,rate_mult,sustained_s,price,n_trades,turnover_usd\n")
		}
	} else {
		e.addLog(fmt.Sprintf("[挤空监测] CSV 打开失败: %v (仅记录到日志)", err))
	}
	return s
}

// StartSqueezeMonitor 启动监测器(独立 goroutine)。默认不启用(env SQUEEZE_MON=1 才开)。
func StartSqueezeMonitor(e *Engine, proxyURL string) {
	if !squeezeMonEnabled() {
		return
	}
	s := newSqueezeMon(e, proxyURL)
	e.addLog("[挤空监测] 已启用(纯观测: 独立WS + 只读持仓, 不参与任何交易决策)")
	go s.run()
}

func (s *squeezeMon) run() {
	defer func() {
		if r := recover(); r != nil {
			s.e.addLog(fmt.Sprintf("[挤空监测] panic 已捕获(不影响交易): %v", r))
		}
	}()
	go s.tickLoop()
	for {
		if err := s.connectAndServe(); err != nil {
			s.e.addLog(fmt.Sprintf("[挤空监测] 连接结束: %v (10s 后重连)", err))
		}
		time.Sleep(10 * time.Second)
	}
}

func (s *squeezeMon) dialer() *websocket.Dialer {
	d := &websocket.Dialer{
		HandshakeTimeout: 15 * time.Second,
		TLSClientConfig:  &tls.Config{MaxVersion: tls.VersionTLS12},
	}
	if s.proxy != "" {
		if pu, err := url.Parse(s.proxy); err == nil {
			switch pu.Scheme {
			case "socks5", "socks5h":
				if sd, derr := proxy.SOCKS5("tcp", pu.Host, nil, proxy.Direct); derr == nil {
					d.NetDial = sd.Dial
				}
			case "http", "https":
				d.Proxy = http.ProxyURL(pu)
			}
		}
	}
	return d
}

func (s *squeezeMon) connectAndServe() error {
	// [2026-11-25 修复] subs/books 记的是"本连接"的状态, 换连接必须清空。
	// 原实现: 断线重连后 subs[sym] 仍为 true → ensureSubs 认为已订阅, 不会重新订阅
	//   → 该币价格永久冻结在断线那一刻。
	// 实测: 07:07:59 close 1006 断线, SHAZ/TTMI 的 CSV 价格冻在 16.85/59.68 近 1 小时,
	//   而交易所实际已走到 16.59/58.88, 逼得我基于假数据下了"死盘必然超时"的错误结论。
	s.mu.Lock()
	s.subs = map[string]bool{}
	s.books = map[string]*sqBook{}
	s.mu.Unlock()

	conn, _, err := s.dialer().Dial("wss://ws.okx.com/ws/v5/public", nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tk := time.NewTicker(20 * time.Second)
		rs := time.NewTicker(time.Duration(sqResubMs) * time.Millisecond)
		defer tk.Stop()
		defer rs.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				conn.WriteMessage(websocket.TextMessage, []byte("ping"))
			case <-rs.C:
				s.ensureSubs(conn)
			}
		}
	}()

	s.ensureSubs(conn)
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		// [2026-11-24 必修] 每条消息都续期读超时。
		//   坑: OKX 公共 WS 要求客户端发**文本** "ping", 服务端回**文本** "pong";
		//   SetPongHandler 只对 WebSocket 控制帧生效 → 收不到 → 60 秒后必然 i/o timeout。
		//   实测 20:53:18 断线一次, 每 60 秒丢一次数据。
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		s.onMessage(msg)
	}
}

// ensureSubs 计算"当前持仓币"与已订阅集合的差, 增量订阅/退订。
func (s *squeezeMon) ensureSubs(conn *websocket.Conn) {
	want := make(map[string]bool)
	for sym := range s.e.executor.GetPositions() {
		want[sym] = true
	}
	for sym := range s.e.executor.GetShadowPositions() {
		want[sym] = true
	}

	s.mu.Lock()
	var add, del []string
	for sym := range want {
		if !s.subs[sym] {
			add = append(add, sym)
			s.subs[sym] = true
		}
	}
	for sym := range s.subs {
		if !want[sym] {
			del = append(del, sym)
			delete(s.subs, sym)
			delete(s.books, sym)
			delete(s.logged, sym)
			delete(s.since, sym)
		}
	}
	s.mu.Unlock()

	if len(add) > 0 {
		args := make([]map[string]string, 0, len(add))
		for _, sym := range add {
			args = append(args, map[string]string{"channel": "trades", "instId": sym})
		}
		b, _ := json.Marshal(map[string]interface{}{"op": "subscribe", "args": args})
		if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
			s.e.addLog(fmt.Sprintf("[挤空监测] 订阅失败: %v", err))
			return
		}
	}
	if len(del) > 0 {
		args := make([]map[string]string, 0, len(del))
		for _, sym := range del {
			args = append(args, map[string]string{"channel": "trades", "instId": sym})
		}
		b, _ := json.Marshal(map[string]interface{}{"op": "unsubscribe", "args": args})
		conn.WriteMessage(websocket.TextMessage, b)
	}
}

type sqMsg struct {
	Arg  struct{ Channel, InstId string } `json:"arg"`
	Data []struct {
		InstId  string `json:"instId"`
		Px      string `json:"px"`
		Sz      string `json:"sz"`
		Side    string `json:"side"`
		TradeID string `json:"tradeId"`
		Ts      string `json:"ts"`
	} `json:"data"`
}

func (s *squeezeMon) onMessage(raw []byte) {
	if len(raw) == 0 || raw[0] != '{' {
		return // pong / 订阅确认
	}
	var m sqMsg
	if err := json.Unmarshal(raw, &m); err != nil || m.Arg.Channel != "trades" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range m.Data {
		px, e1 := strconv.ParseFloat(d.Px, 64)
		sz, e2 := strconv.ParseFloat(d.Sz, 64)
		ts, e3 := strconv.ParseInt(d.Ts, 10, 64)
		if e1 != nil || e2 != nil || e3 != nil || px <= 0 || sz <= 0 {
			continue
		}
		ctv := s.e.ctValOf(d.InstId)
		if ctv <= 0 {
			ctv = 1
		}
		bk := s.books[d.InstId]
		if bk == nil {
			bk = &sqBook{}
			s.books[d.InstId] = bk
		}
		bk.trades = append(bk.trades, sqTrade{tsMs: ts, buy: d.Side == "buy", usd: px * sz * ctv, px: px})
		// 裁剪: 以最新一条的 ts 为基准, 丢掉 120s 之前的(比墙钟可靠, 不受本机时钟偏差影响)
		if cut := ts - sqBaseMs - 5_000; len(bk.trades) > 8 && bk.trades[0].tsMs < cut {
			k := 0
			for k < len(bk.trades) && bk.trades[k].tsMs < cut {
				k++
			}
			if k > 0 {
				bk.trades = bk.trades[k:]
			}
		}
		if len(bk.trades) > sqMaxBuf {
			bk.trades = bk.trades[len(bk.trades)-sqMaxBuf:]
		}
	}
}

// stats 计算 60s 窗口买量占比与笔速, 以及 60~120s 基线笔速。调用方需持锁。
// 同时返回成交笔数 n 与成交额 turnover —— 薄盘币(每分钟几笔)的"买量占比 1.00"毫无意义,
// 实测 PROS 20:52:53 就是 9 笔/60s 却显示占比 1.0000。
func (b *sqBook) stats(now int64) (buyRatio, rate, baseRate float64, n int, turnover, baseTurnover float64, ok bool) {
	var buy, sell float64
	var bn int
	var baseTurn float64
	for i := len(b.trades) - 1; i >= 0; i-- {
		age := now - b.trades[i].tsMs
		if age > sqBaseMs {
			// [2026-11-24] 用 continue 而不是 break: OKX 批量推送不保证批内有序,
			//   一条乱序的旧成交出现在队尾就会让 break 把整个窗口丢掉(测试抓到过)。
			continue
		}
		if age <= sqWinMs {
			if b.trades[i].buy {
				buy += b.trades[i].usd
			} else {
				sell += b.trades[i].usd
			}
			n++
		} else {
			bn++
			baseTurn += b.trades[i].usd
		}
	}
	tot := buy + sell
	if tot <= 0 {
		return 0, 0, 0, n, tot, baseTurn, false
	}
	// [2026-11-24] 占比/笔速**始终**按真实值返回, ok 只表示"是否达到事件行门槛"。
	//   旧实现未达门槛时返回 0 占比 —— 快照行要的正是"没达门槛时的真实占比",
	//   实测 21:29:47 那行显示"买量占比0.00 笔数9"其实是 9 笔里有买有卖, 被抹成 0 了。
	buyRatio = buy / tot
	rate = float64(n) / 60.0
	baseRate = float64(bn) / 60.0
	ok = tot >= 500 && n >= 10 // 最小活跃度: 薄盘噪音不写事件行
	return buyRatio, rate, baseRate, n, tot, baseTurn, ok
}

func (s *squeezeMon) tickLoop() {
	defer func() {
		if r := recover(); r != nil {
			s.e.addLog(fmt.Sprintf("[挤空监测] tick panic 已捕获: %v", r))
		}
	}()
	t := time.NewTicker(time.Duration(sqTickMs) * time.Millisecond)
	defer t.Stop()
	for range t.C {
		s.tick()
	}
}

type sqPos struct {
	sym    string
	shadow bool
	entry  float64
	sell   bool
}

func (s *squeezeMon) tick() {
	var ps []sqPos
	for sym, p := range s.e.executor.GetPositions() {
		if p != nil && p.EntryPrice > 0 {
			ps = append(ps, sqPos{sym, false, p.EntryPrice, p.Side == "sell"})
		}
	}
	for sym, p := range s.e.executor.GetShadowPositions() {
		if p != nil && p.EntryPrice > 0 {
			ps = append(ps, sqPos{sym, true, p.EntryPrice, p.Side == "sell"})
		}
	}
	if len(ps) == 0 {
		return
	}
	now := time.Now().UnixMilli()

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range ps {
		bk := s.books[p.sym]
		if bk == nil || len(bk.trades) == 0 {
			continue
		}
		px := bk.trades[len(bk.trades)-1].px
		if px <= 0 {
			continue
		}
		pnl := (px/p.entry - 1) * 100
		if p.sell {
			pnl = -pnl
		}
		tag := "live"
		if p.shadow {
			tag = "shadow"
		}

		// [2026-11-24 快照行] 每仓每 5 分钟一条, 无任何门槛 —— 提供对照组。
		//   没有对照组就无法判断"买量占比 0.76"是否异常(也许平时也是 0.76)。
		//   同时能回答"死盘持仓是否必然超时": 实测 EWT 每分 4 笔 $35, 120 分钟只走 0.79%。
		if now-s.lastSnap[p.sym] >= sqSnapMs {
			s.lastSnap[p.sym] = now
			r2, rt2, b2, n2, t2, _, _ := bk.stats(now)
			m2 := 0.0
			if b2 > 0 {
				m2 = rt2 / b2
			}
			ratioOut := r2
			if n2 == 0 {
				ratioOut = -1 // 哨兵: 无成交, 占比无意义
			}
			s.e.addLog(fmt.Sprintf("[挤空快照] %s %s 浮亏%.1f%% 买量占比%.2f 笔数%d 成交额$%.0f 笔速%.1f/s 现价%.6g",
				p.sym, tag, pnl, ratioOut, n2, t2, rt2, px))
			s.writeCSV(now, p.sym, tag, "snap", pnl, ratioOut, rt2, b2, m2, 0, px, n2, t2)
		}

		// [2026-11-24 爆量事件] 与"浮亏跨档"事件对称: 捕捉"成交额突然放大"这一类。
		//   实测 01:40 那根 1m K 线成交额 $198k = 平时 20-60 倍, 价格 2 分钟砸 3.6%;
		//   挤空(21:49)则是 $114k + 买盘主导。两者都是"爆量", 方向由 buy_ratio 区分。
		//   这类事件平均只持续 1-2 分钟, 5 分钟快照会漏, 所以单独记一行。
		{
			r3, rt3, b3, n3, t3, bt3, _ := bk.stats(now)
			if bt3 > 0 && t3 >= sqBurstMin && t3 >= bt3*sqBurstMult &&
				now-s.lastBurst[p.sym] >= sqBurstCdMs {
				s.lastBurst[p.sym] = now
				dir := "均衡"
				if r3 >= 0.65 {
					dir = "买盘主导(挤空型)"
				} else if r3 <= 0.35 {
					dir = "卖盘主导(瀑布型)"
				}
				s.e.addLog(fmt.Sprintf("[挤空爆量] %s %s 浮亏%.1f%% 占比%.2f %s 成交额$%.0f(基准$%.0f x%.1f) 笔数%d 现价%.6g",
					p.sym, tag, pnl, r3, dir, t3, bt3, safeDiv(t3, bt3), n3, px))
				s.writeCSV(now, p.sym, tag, "burst", pnl, r3, rt3, b3, safeDiv(rt3, b3), 0, px, n3, t3)
			}
		}

		if pnl > -3.0 {
			continue // 事件行只看浮亏 >= 3% 的
		}
		bucket := int(-pnl) // 3,4,5...
		if bucket > 20 {
			bucket = 20
		}
		set := s.logged[p.sym]
		if set == nil {
			set = make(map[int]bool)
			s.logged[p.sym] = set
		}
		if set[bucket] {
			continue
		}

		ratio, rate, base, ntrades, turnover, _, ok := bk.stats(now)
		if !ok {
			continue // 薄盘/样本不足: 不记, 也不占档位(下一个 tick 还能补记)
		}
		set[bucket] = true

		mult := 0.0
		if base > 0 {
			mult = rate / base
		}
		if ratio >= sqRatioOn {
			if _, has := s.since[p.sym]; !has {
				s.since[p.sym] = now
			}
		} else {
			delete(s.since, p.sym)
		}
		sustained := 0.0
		if t0, has := s.since[p.sym]; has {
			sustained = float64(now-t0) / 1000.0
		}
		s.e.addLog(fmt.Sprintf("[挤空监测] %s %s 浮亏%.1f%% 买量占比%.2f 笔数%d 成交额$%.0f 笔速%.1f/s(基准%.1f/s x%.1f) 持续%.0fs 现价%.6g",
			p.sym, tag, pnl, ratio, ntrades, turnover, rate, base, mult, sustained, px))
		s.writeCSV(now, p.sym, tag, "event", pnl, ratio, rate, base, mult, sustained, px, ntrades, turnover)
	}
}

func (s *squeezeMon) writeCSV(ts int64, sym, tag, kind string, pnl, ratio, rate, base, mult, sustained, price float64, ntrades int, turnover float64) {
	if s.csv == nil {
		return
	}
	s.csvMu.Lock()
	defer s.csvMu.Unlock()
	fmt.Fprintf(s.csv, "%d,%s,%s,%s,%.3f,%.4f,%.3f,%.3f,%.2f,%.0f,%.8g,%d,%.0f\n",
		ts, sym, tag, kind, pnl, ratio, rate, base, mult, sustained, price, ntrades, turnover)
	s.csv.Sync()
}

// safeDiv 除法保护: 分母 <=0 时返回 0(爆量行的倍数用)。
func safeDiv(a, b float64) float64 {
	if b <= 0 {
		return 0
	}
	return a / b
}
