package okx

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"
)

// ===== [2026-10-26 纯影子写闸] =====
// 观察模式(observe_only=true)下用户要求「只跑影子记录, 不进行任何操作」。
// 原实现只挡开仓/平仓, 但启动同步会导入手工仓并补挂 OCO / 加保证金 / 降杠杆 = 真操作。
// 语义: fail-closed —— 所有变更类方法首行判定, 命中直接返回 ErrShadowNoWrite, 调用方按失败处理。
var shadowNoWrite atomic.Bool

// ErrShadowNoWrite 纯影子模式拒绝任何交易所写操作。
var ErrShadowNoWrite = errors.New("影子模式: 禁止任何交易所写操作")

// SetShadowNoWrite 开关写闸(main 启动时按 cfg.ObserveOnly 设置)。
func SetShadowNoWrite(v bool) { shadowNoWrite.Store(v) }

// ShadowNoWrite 当前是否纯影子(禁写)。
func ShadowNoWrite() bool { return shadowNoWrite.Load() }

// 日志辅助函数
// [2026-09-28 修复] 原实现 logInfo 调自己 → 无限递归 → 栈溢出。改为 log.Printf。
func logInfo(module, format string, args ...interface{}) {
	log.Printf("[INFO ] [%s] %s", module, fmt.Sprintf(format, args...))
}
func logWarn(module, format string, args ...interface{}) {
	log.Printf("[WARN ] [%s] %s", module, fmt.Sprintf(format, args...))
}
func logError(module, format string, args ...interface{}) {
	log.Printf("[ERROR] [%s] %s", module, fmt.Sprintf(format, args...))
}

const (
	BaseURL      = "https://www.okx.com"
	PublicWSURL  = "wss://ws.okx.com:8443/ws/v5/public"
	PrivateWSURL = "wss://ws.okx.com:8443/ws/v5/private"
)

// getString 从map中安全获取字符串字段
func getString(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// getFloat 从map中安全获取数值字段（支持字符串和数字两种格式，空字符串返回0）
// [2026-10-11 F组①] 仅限非风控字段(instruments 规格等)；mmr 等风控字段必须走 getFloatStrict。
func getFloat(m map[string]interface{}, key string) float64 {
	if v, ok := m[key]; ok {
		switch val := v.(type) {
		case string:
			if val == "" {
				return 0
			}
			var f float64
			fmt.Sscanf(val, "%f", &f)
			return f
		case float64:
			return val
		}
	}
	return 0
}

// getFloatStrict [2026-10-11 F组①] 严格版 getFloat：垃圾值返回 error 而非静默归 0。
// 键缺失/值 null → (0, nil) 表示「字段未提供」。
func getFloatStrict(m map[string]interface{}, key string) (float64, error) {
	v, ok := m[key]
	if !ok {
		return 0, nil
	}
	return parseFloatStrict(v)
}

// parseFloatStrict [2026-10-11 F组①] 严格版 parseFloat：失败返回 error，不返回 0 蒙混。
// 用于 mmr/liqPx/markPx/avgPx/pos/size 等风控字段解析点 —— 垃圾值静默归 0 会让
// 强平距高估（实测有仓位强平线算错的事故），宁可报错拒收。
// 语义：缺失/空串/null → (0, nil)「未提供」（0 是不可用标记而非真值，调用方告警不猜值）；
// 垃圾串/未知类型/NaN/Inf → (0, error)。
func parseFloatStrict(v interface{}) (float64, error) {
	switch val := v.(type) {
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return 0, fmt.Errorf("parseFloatStrict: 非有限值 %v", val)
		}
		return val, nil
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return 0, nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, fmt.Errorf("parseFloatStrict: 无法解析 %q: %w", val, err)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, fmt.Errorf("parseFloatStrict: 非有限值 %q", val)
		}
		return f, nil
	case nil:
		return 0, nil
	default:
		return 0, fmt.Errorf("parseFloatStrict: 未知类型 %T: %v", v, v)
	}
}

// instKey / instEntry：合约规格按 (品种类型, 盘口) 分别缓存。
// 实盘 421 个 USDT-SWAP、模拟盘 141 个，且 28 个 lotSz / 16 个 ctVal 不同 ——
// 用单份缓存会让后请求的盘口覆盖前一个，交易路径拿到另一个盘的规格 → 51121 拒单。
type instKey struct {
	instType string
	demo     bool
}

type instEntry struct {
	insts []Instrument
	at    time.Time
}

// clOrdIDSeq 保证不同逻辑单 clOrdId 必不相同（Windows 下 UnixNano 可碰撞 → 合法单被幂等去重拒）。
// 同一 placeOrder 调用内重试必须复用同一 id：在 body 构造时生成一次。
var clOrdIDSeq int64

// ===== [2026-11-10 Broker 返佣归因] =====
// OKX 经纪商返佣只认订单请求里的 `tag = Broker Code`：《Broker 返佣统计与接口处理列表》明确
// 「当请求参数有 tag 时, 请务必录入专属 Broker code」, 不带 tag 的成交不进经纪商统计 = 一分返佣没有。
// 只注入「下单 / 算法单(TP·SL OCO) / 全平」三类请求; 撤单·划转·改杠杆·加保证金不影响归因, 不动。
// 时序: main 必须在扫描启动前 SetBrokerTag(与 SetObserveOnly / SetLiqGate 同一要求)。
var brokerTagVal atomic.Value // string

// SetBrokerTag 注入 Broker Code(空=不注入)。格式与 clOrdId 同约束: 1-32 位字母数字。
func SetBrokerTag(t string) {
	t = strings.TrimSpace(t)
	if t == "" {
		brokerTagVal.Store("")
		logInfo("okx", "[Broker] tag 未配置 —— 订单不带 Broker Code, 经纪商后台统计为 0")
		return
	}
	if !validClOrdID(t) {
		brokerTagVal.Store("")
		logWarn("okx", "[Broker] tag=%q 非法(1-32 位字母数字), 已忽略 —— 返佣不会计入", t)
		return
	}
	brokerTagVal.Store(t)
	logInfo("okx", "[Broker] Broker Code 已注入: tag=%s (下单/算法单/全平均携带)", t)
}

// BrokerTag 返回当前生效的 Broker Code(空=未配置)
func BrokerTag() string {
	if v, ok := brokerTagVal.Load().(string); ok {
		return v
	}
	return ""
}

// tagBody 给订单类请求补 tag; 未配置时保持原样(绝不影响下单)。
func tagBody(body map[string]string) {
	if t := BrokerTag(); t != "" {
		body["tag"] = t
	}
}

// newClOrdID 生成单调唯一幂等键（纯数字 ≤32 位，符合 OKX 约束）。
//
// ⚠️ [P0-3 存疑项·幂等键不覆盖调用方级重试] 本函数只保证「同一次 placeOrder 调用内
// doRequest 的网络级重试复用同一 id」(body 构造时生成一次)。但 trade/executor.go 的
// 51004 降级路径在【调用方级】失败重试时会换新 clOrdId 重新下单 —— 若那次"失败"其实
// 是超时假失败(请求已到 OKX 且已成交, 只是响应丢了), 换新 id 再下一笔 = 幂等去重失效
// → 同一逻辑单双开双倍仓位。本文件不改 executor(归另一路), 此处留档风险与建议方案:
//
//	建议A(推荐): 调用方级重试必须复用同一 clOrdId —— 重试前把首次生成的 id 传回来,
//	  同 id 重发时 OKX 幂等去重, 不会双开;
//	建议B: 换新 id 前先 GetOrder(clOrdId=旧id) 查实首单状态(live/filled/canceled),
//	  已成交/挂中则不再重下, 只对确无记录的单换新 id;
//	建议C: 超时假失败一律先查 fills/GetOrder 再决定重下, 不以"超时=没成交"为前提。
func newClOrdID() string {
	n := atomic.AddInt64(&clOrdIDSeq, 1)
	return fmt.Sprintf("%d%06d", time.Now().UnixNano(), n%1000000)
}

// validClOrdID [OKX 硬约束 · 2026-10-22 事故] clOrdId 只接受 1-32 位大小写字母或数字。
//
//	事故: trade 层曾生成 "qe-<nanos>-<seq>"(带两个连字符) → OKX 稳定回
//	sCode=51000 "Parameter clOrdId error", 06:00 开盘后 4/4 开仓静默全灭。
//	(mock 单测只验"ID 透传/重试稳定", 交易所侧字符集校验本地无从暴露。)
//	本函数只做判定, 调用方失败即 errBadClOrdID fail-fast。
//	⚠️ 绝不在此静默重生成 ID: 那会破坏调用方级幂等 —— 调用方按旧 ID 查单会查不到,
//	误判"没成交"换新 ID 重下 = 双开(见 newClOrdID 注释 P0-3)。
func validClOrdID(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			continue
		}
		return false
	}
	return true
}

// errBadClOrdID [fail-fast] 非法 clOrdID 本地拒单(不发请求, 不白吃限流桶)。
func errBadClOrdID(s string) error {
	return fmt.Errorf("clOrdID 非法, 未发单(OKX 只接受 1-32 位字母/数字, 不含 '-' '_' '.' 等): %q", s)
}

// Client OKX API客户端
type Client struct {
	apiKey      string
	secretKey   string
	passphrase  string
	httpClient  *http.Client
	demo        bool
	baseURL     string        // REST 根地址，默认 BaseURL；测试可指向 httptest 服务器
	rateLimit   chan struct{} // 私有交易类限流器（下单/撤单/改杠杆/平仓/成交查询）
	syncLimit   chan struct{} // 私有同步类限流器（持仓/余额/挂单查询），与交易类隔离，避免被扫描抢光
	publicLimit chan struct{} // 公开行情限流器（K线/盘口/Ticker），与私有隔离（OKX公私接口限流独立）
	// instruments 缓存（公开数据，不需要限流）
	instMu    sync.RWMutex
	instCache map[instKey]instEntry
	// 维持保证金率缓存：各币差异极大（BTC 0.4% / 山寨 1% / BOME 2% / 部分 5%），
	// 强平距离 = 1/杠杆 - mmr，算错就等于止损形同虚设。
	mmrMu    sync.RWMutex
	mmrCache map[string]float64
	mmrAt    map[string]time.Time
	// [P2-①] position-tiers 全档表缓存(instID → tiers), 按目标张数本地选档
	mmrTiers   map[string][]mmrTier
	mmrTiersAt map[string]time.Time
	// [审计#48] 令牌桶 goroutine 的停止信号，Close() 关闭后退出
	stopCh    chan struct{}
	closeOnce sync.Once
}

// NewClient 创建OKX客户端
func NewClient(apiKey, secretKey, passphrase, proxyURL string) *Client {
	// 强制 HTTP/1.1，禁用 HTTP/2。
	// 根因：Go 默认对 okx.com 协商 HTTP/2，经本地 FlClash 代理走的是「CONNECT 隧道内的
	// HTTP/2 多路复用」单条连接。这条隧道一旦因代理节点切换/网络抖动假死
	//（"awaiting headers"），所有并发请求共用这一条连接 → 成片超时（日志里 0/74 + 余额连挂）。
	// 改 HTTP/1.1 + 多独立连接后，单条连接假死只影响个别请求，代理也更稳。
	// 另：放大连接池，避免并发刷新 K 线时反复建/拆隧道把代理打满（Go 默认每 host 只留 2 条空闲连接）。
	transport := &http.Transport{
		ForceAttemptHTTP2: false,
		// [审计#52] 最低 TLS1.2
		TLSClientConfig:     &tls.Config{NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS12},
		MaxIdleConns:        200,
		MaxIdleConnsPerHost: 100,
		MaxConnsPerHost:     200,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if proxyURL != "" {
		proxyParsed, perr := url.Parse(proxyURL)
		if perr != nil {
			logError("client", "[OKX] 代理URL解析失败: %s err=%v", proxyURL, perr)
		} else {
			switch proxyParsed.Scheme {
			case "socks5", "socks5h":
				// [审计#19] SOCKS5 代理支持用户名/口令
				var auth *proxy.Auth
				if proxyParsed.User != nil {
					pw, _ := proxyParsed.User.Password()
					auth = &proxy.Auth{User: proxyParsed.User.Username(), Password: pw}
				}
				socksDialer, derr := proxy.SOCKS5("tcp", proxyParsed.Host, auth, proxy.Direct)
				if derr == nil {
					transport.Proxy = nil
					transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
						return socksDialer.Dial(network, addr)
					}
				} else {
					logError("client", "[OKX] SOCKS5代理初始化失败(%v)，降级直连", derr)
				}
			default:
				transport.Proxy = http.ProxyURL(proxyParsed)
			}
		}
	}
	// 三档独立令牌桶（OKX 公私接口限流独立，私有再分「交易」与「同步」两档互不饿死）：
	//  - rateCh   : 私有交易类（下单/撤单/平仓/改杠杆/成交查询），容量10，每100ms放行1个
	//  - syncCh   : 私有同步类（持仓/余额/挂单查询），容量10，每100ms放行1个
	//  - publicCh : 公开行情类（K线/盘口/Ticker），容量2，每120ms放行1个
	//    (容量2+120ms 是有意的: 2秒窗口 2+16=18<20, 根治 50011。勿调大。)
	// 扫描421币时公开行情请求量极大，若与交易类共用令牌桶会把 SyncFromOKX/SyncBalance 饿死
	// → 手动平仓后引擎内存清不掉（幽灵持仓）。三档隔离后同步类永远能在 ~100ms 内拿到令牌。
	// 公开桶突发容量从10降到2：OKX公开接口限速20次/2秒，原配置桶满瞬间突发10个+后续20个=30>20
	// 必触发50011。改容量2+间隔120ms后2秒窗口最多发 2+16=18<20，根治限流。
	rateCh := make(chan struct{}, 10)
	syncCh := make(chan struct{}, 10)
	publicCh := make(chan struct{}, 2) // [OKX官方] candles 40次/2秒=20/秒; 容量2+100ms=20/s, 2秒窗口22<40
	stopCh := make(chan struct{})      // [审计#48] 令牌桶 goroutine 停止信号
	startBucket := func(ch chan struct{}, interval time.Duration) {
		// [审计#48] 可停止：Client.Close() 关闭 stopCh 后 goroutine 退出，避免泄漏
		go func() {
			t := time.NewTicker(interval)
			defer t.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-t.C:
					select {
					case ch <- struct{}{}:
					default:
					}
				}
			}
		}()
	}
	startBucket(rateCh, 100*time.Millisecond)
	startBucket(syncCh, 100*time.Millisecond)
	// [2026-09-25 3-1] 100ms → 120ms，与上面注释里的推导对齐。
	//   代码曾写成 100ms（=20/s 满速），而注释的根治推导是 120ms（2秒窗口 2+16=18<20）。
	//   100ms + 突发容量2 = 每个完整2秒窗口最多 2+20=22 > 20，满载扫描时 50011 会回来。
	//   代价是公开类吞吐降 17%（419币×5页 5m 回填约 210s→175s 的 1.2 倍），换限流稳定。
	// [2026-11-24] 120ms(8.3/s) → 80ms(12.5/s): OKX candles 官方限速 40次/2秒=20/s,
	//   原值只用了 40%, 415 币单轮 84-90s 的瓶颈之一。12.5/s 仍只有官方 62%, 留出 books/tickers 余量。
	startBucket(publicCh, 80*time.Millisecond)
	return &Client{
		apiKey:      apiKey,
		secretKey:   secretKey,
		passphrase:  passphrase,
		demo:        false,
		baseURL:     BaseURL,
		rateLimit:   rateCh,
		syncLimit:   syncCh,
		publicLimit: publicCh,
		mmrCache:    make(map[string]float64),
		mmrAt:       make(map[string]time.Time),
		mmrTiers:    make(map[string][]mmrTier),
		mmrTiersAt:  make(map[string]time.Time),
		stopCh:      stopCh,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   10 * time.Second,
		},
	}
}

// Close 停止限速令牌桶 goroutine。幂等，可重复调用。[审计#48]
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		if c.stopCh != nil {
			close(c.stopCh)
		}
	})
}

// sign 生成HMAC-SHA256签名
func (c *Client) sign(timestamp, method, requestPath, body string) string {
	msg := timestamp + method + requestPath + body
	mac := hmac.New(sha256.New, []byte(c.secretKey))
	mac.Write([]byte(msg))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// timestamp 获取ISO8601 UTC时间戳
func timestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// doRequest 发送私有API请求（默认策略: 网络/5xx/HTML错误页退避重试 3 次）
func (c *Client) doRequest(method, path string, body interface{}) ([]byte, error) {
	return c.doRequestOpts(method, path, body, true)
}

// doRequestOpts 发送私有API请求。
// [P1-⑤] retryNet=false 用于【可能已被交易所执行】的请求(资金划转):
// 传输层错误(超时/连接重置)与非 2xx 响应一律不盲重试 ——「请求已达交易所、响应丢失」
// 时盲重试 = 双倍执行(双花)。仅 50011 限流(明确未受理)继续退避重试。
func (c *Client) doRequestOpts(method, path string, body interface{}, retryNet bool) ([]byte, error) {
	var bodyStr string
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("json marshal error: %w", err)
		}
		bodyStr = string(b)
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		// [审计#3] 每次 attempt 都取令牌，重试不再放大 QPS
		select {
		case <-c.rateLimit:
		case <-time.After(3 * time.Second):
			return nil, fmt.Errorf("限流器超时: 等待3秒未获取令牌，拒绝请求")
		}
		// 每次重试重新生成签名和request（POST body读一次就没了）
		ts := timestamp()
		sign := c.sign(ts, method, path, bodyStr)

		var req *http.Request
		var err error
		if method == "GET" {
			req, err = http.NewRequest(method, c.baseURL+path, nil)
		} else {
			req, err = http.NewRequest(method, c.baseURL+path, strings.NewReader(bodyStr))
		}
		if err != nil {
			return nil, err
		}

		req.Header.Set("OK-ACCESS-KEY", c.apiKey)
		req.Header.Set("OK-ACCESS-SIGN", sign)
		req.Header.Set("OK-ACCESS-TIMESTAMP", ts)
		req.Header.Set("OK-ACCESS-PASSPHRASE", c.passphrase)
		if method != "GET" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("User-Agent", "QuantEngine-Go/1.0")
		req.Header.Set("Cache-Control", "no-cache, no-store")
		req.Header.Set("Pragma", "no-cache")
		if c.isDemo() {
			req.Header.Set("x-simulated-trading", "1")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			// [P1-⑤] 传输层错误无法区分「未到达」与「已执行但响应丢失」,
			//   retryNet=false 时不盲重试(资金划转防双花)。
			if !retryNet {
				return nil, fmt.Errorf("OKX请求失败(不重试防重复执行): path=%s err=%w", path, err)
			}
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		limitedBody := io.LimitReader(resp.Body, 10<<20)
		data, readErr := io.ReadAll(limitedBody)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		// 限流错误(50011): 代理出口IP限流/扫描期请求密集属正常, 退避重试自愈, 不打印避免刷屏
		if bytes.Contains(data, []byte(`"code":"50011"`)) || bytes.Contains(data, []byte(`"sCode":"50011"`)) {
			time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
			continue
		}
		// [2026-08-31 修复] 代理/网关瞬时故障会返回 HTML 错误页(以 '<' 开头),
		// 若直接 return 给调用方 json.Unmarshal 会报 "invalid character '<' looking for beginning of value",
		// 进而污染余额/持仓同步。非2xx 或 HTML 响应一律当作网络错误重试,
		// 重试耗尽后向上返回 error(不返回裸HTML), 引擎侧仅记日志并自愈, 不会panic。
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			// [2026-09-27] 错误响应带 body 摘要: 400 的具体原因(参数错/类型错)在 body 里,
			// 之前只留状态码, 排查 orders-algo-history 400 时两眼一抹黑。
			summary := string(data)
			if len(summary) > 300 {
				summary = summary[:300]
			}
			lastErr = fmt.Errorf("OKX HTTP %d (path=%s) body=%s", resp.StatusCode, path, summary)
			// [P2-③] 400/401/403 是确定性客户端错误(参数错/签名错/权限错),
			//   重试必败还烧限流令牌, 直接返回。
			if resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 {
				return nil, lastErr
			}
			// [P1-⑤] retryNet=false: 响应已达但执行状态未知(5xx/HTML), 不盲重试
			if !retryNet {
				return nil, lastErr
			}
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		if len(data) > 0 && (data[0] == '<' || bytes.HasPrefix(bytes.TrimSpace(data), []byte("<!"))) {
			lastErr = fmt.Errorf("OKX返回非JSON响应(疑似代理/网关HTML错误页, %d字节, path=%s)", len(data), path)
			if !retryNet {
				return nil, lastErr
			}
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		return data, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("API请求失败(重试3次)")
}

// doSyncRequest 发送「同步类」私有只读请求（持仓/余额/挂单查询），走独立的 syncLimit 令牌桶。
// 与交易类（下单/撤单）隔离：扫描421币时交易类突发把 rateLimit 抽光，若同步类共用同一桶，
// 每120秒的 SyncFromOKX/SyncBalance 会抢不到令牌而 3 秒超时 → return err → 内存幽灵持仓清不掉
// （用户在 APP 手动平仓后，引擎前端/日志仍显示持仓）。隔离后同步类永远能在 ~100ms 内拿到令牌。
func (c *Client) doSyncRequest(method, path string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		// [审计#3] 每次 attempt 都取令牌
		select {
		case <-c.syncLimit:
		case <-time.After(3 * time.Second):
			return nil, fmt.Errorf("限流器超时(同步): 等待3秒未获取令牌，拒绝请求")
		}
		ts := timestamp()
		sign := c.sign(ts, method, path, "")
		req, err := http.NewRequest(method, c.baseURL+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("OK-ACCESS-KEY", c.apiKey)
		req.Header.Set("OK-ACCESS-SIGN", sign)
		req.Header.Set("OK-ACCESS-TIMESTAMP", ts)
		req.Header.Set("OK-ACCESS-PASSPHRASE", c.passphrase)
		req.Header.Set("User-Agent", "QuantEngine-Go/1.0")
		req.Header.Set("Cache-Control", "no-cache, no-store")
		req.Header.Set("Pragma", "no-cache")
		if c.isDemo() {
			req.Header.Set("x-simulated-trading", "1")
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		limitedBody := io.LimitReader(resp.Body, 10<<20)
		data, readErr := io.ReadAll(limitedBody)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		// 限流(50011): 退避重试自愈, 不打印(同步类请求密集触发属正常)
		if bytes.Contains(data, []byte(`"code":"50011"`)) || bytes.Contains(data, []byte(`"sCode":"50011"`)) {
			time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
			continue
		}
		// [2026-08-31 修复] 同步类(余额/持仓)同样需拦截非2xx与HTML错误页, 否则代理抖动会污染json解析
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("OKX HTTP %d (sync, path=%s)", resp.StatusCode, path)
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		if len(data) > 0 && (data[0] == '<' || bytes.HasPrefix(bytes.TrimSpace(data), []byte("<!"))) {
			lastErr = fmt.Errorf("OKX返回非JSON响应(同步类, 疑似代理HTML错误页, %d字节, path=%s)", len(data), path)
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		return data, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("API请求失败(重试3次)")
}

// doPublicRequest 发送公开API请求。
// 公开行情限流：走独立的 publicLimit，不与私有交易/同步请求抢令牌。
// 重试 3 次：K 线刷新之前完全没有重试，代理一抖就整批 0/N（见 engine.log 的 0/74），
// 加和 doRequest/doSyncRequest 一致的退避重试，单点抖动即可自愈。
func (c *Client) doPublicRequest(path string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		// [审计#3] 每次 attempt 都取令牌
		// 令牌等待 8s: 太长会把整个刷新队列堵死(曾设60s导致5m/1H十几分钟跑不完)。
		// 等不到就跳过该请求, 下轮刷新补。
		select {
		case <-c.publicLimit:
		case <-time.After(8 * time.Second):
			return nil, fmt.Errorf("限流器超时(公开): 等待8秒未获取令牌，拒绝请求")
		}
		req, err := http.NewRequest("GET", c.baseURL+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "QuantEngine-Go/1.0")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		// [P2-2 Fix] 每次重试的 Body 立即关闭，避免 defer 在 for 循环内导致连接泄漏
		// P0-7: 限制响应体大小10MB
		limitedBody := io.LimitReader(resp.Body, 10<<20)
		data, readErr := io.ReadAll(limitedBody)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		// [审计#14] 公开请求同样识别 50011 限流码并退避
		if bytes.Contains(data, []byte(`"code":"50011"`)) || bytes.Contains(data, []byte(`"sCode":"50011"`)) {
			lastErr = fmt.Errorf("OKX限流50011 (public, path=%s)", path)
			time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
			continue
		}
		// [2026-08-31 修复] 公开行情同样拦截非2xx与HTML错误页, 避免代理抖动的HTML污染json解析(0/N假死)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("OKX HTTP %d (public, path=%s)", resp.StatusCode, path)
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		if len(data) > 0 && (data[0] == '<' || bytes.HasPrefix(bytes.TrimSpace(data), []byte("<!"))) {
			lastErr = fmt.Errorf("OKX返回非JSON响应(公开类, 疑似代理HTML错误页, %d字节, path=%s)", len(data), path)
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		return data, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("公开API请求失败(重试3次)")
}

// SetDemo 切换模拟盘/实盘。切盘会作废 instruments 缓存 —— 见 GetInstruments。
func (c *Client) SetDemo(demo bool) {
	c.instMu.Lock()
	defer c.instMu.Unlock()
	if c.demo != demo {
		c.instCache = nil
	}
	c.demo = demo
}

// isDemo 读当前盘口。必须走锁：SetDemo 会被前端切盘请求异步调用，
// 而下单/查规格在另一批 goroutine 里读它。
func (c *Client) isDemo() bool {
	c.instMu.RLock()
	defer c.instMu.RUnlock()
	return c.demo
}

// IsDemo 导出方法：供 executor 等包外代码判断是否处于模拟盘。
// 挂单价在模拟盘 MUST 用 WS 推送的模拟盘现价偏移，不能调 GetBestBidAsk
// （其 REST 公开接口不带 x-simulated-trading 头，返回实盘盘口 → 价格分裂）。
func (c *Client) IsDemo() bool { return c.isDemo() }

// SetBaseURL 覆盖 REST 根地址，仅供测试指向 httptest 服务器。
func (c *Client) SetBaseURL(u string) { c.baseURL = u }

// InvalidateInstruments 作废规格缓存，下次 GetInstruments 重拉。
// 用于 51121 这类「本地规格与交易所不一致」的拒单 —— 拿旧规格重试只会每轮都失败。
func (c *Client) InvalidateInstruments() {
	c.instMu.Lock()
	defer c.instMu.Unlock()
	c.instCache = nil
}

// === 公开API ===

// GetInstruments 获取当前盘口的合约规格（缓存1小时）。
//
// 跟随 c.demo 带 x-simulated-trading 头：规格是「下单账户」的属性，不是全局常量。
// 实测 177 个模拟盘合约里 28 个 lotSz / 28 个 minSz / 16 个 ctVal 与实盘不同
// （AAOI lotSz 实盘 0.01 vs 模拟盘 1；BRETT ctVal 100 vs 10）。旧代码为拿全量列表
// 故意不带头，于是模拟盘按实盘 lotSz 算出 74.33 张 → 51121 每 12 秒重试一次永远失败。
//
// 交易路径（下单/算张数/过滤可交易池）都该用这个。
// 前端的「可选币种列表」不该用 —— 见 GetInstrumentsLive。
func (c *Client) GetInstruments(instType string) ([]Instrument, error) {
	return c.instrumentsFor(instType, c.isDemo())
}

// GetInstrumentsLive 始终返回实盘合约列表，与当前盘口无关。
//
// 前端选币池子必须用这个：实盘 421 个 vs 模拟盘 141 个，差 3 倍。
// 启动时序是 client 先 demo=true、7 秒后才切实盘，若前端此刻拉列表就只拿到
// 模拟盘那 141 个 —— 用户点「全选」得到 140，看着像 bug 实则池子本身错了。
// 选中后引擎的 [可交易过滤] 会按当前模式再筛一遍，多选无害。
func (c *Client) GetInstrumentsLive(instType string) ([]Instrument, error) {
	return c.instrumentsFor(instType, false)
}

// instrumentsFor 按 (instType, demo) 取规格，两个盘口各自缓存互不覆盖。
func (c *Client) instrumentsFor(instType string, demo bool) ([]Instrument, error) {
	key := instKey{instType: instType, demo: demo}

	c.instMu.RLock()
	ent, hit := c.instCache[key]
	c.instMu.RUnlock()
	if hit && time.Since(ent.at) < 1*time.Hour {
		// [审计#49] 返回副本，防调用方写坏共享缓存
		cp := make([]Instrument, len(ent.insts))
		copy(cp, ent.insts)
		return cp, nil
	}

	// [2026-08-26 修复] 翻页逻辑彻底重写:
	// 原缺陷: 翻页任一出错(含代理超时) -> stale(err) -> 回退旧缓存3480 -> 新数据被丢弃 -> 152个币合约缺失
	// 新逻辑: 单页失败跳过继续翻, 连续失败3次终止; 只要拉到>=1页新数据就不回退旧缓存
	instClient := &http.Client{Transport: c.httpClient.Transport, Timeout: 30 * time.Second}
	allData := make([]json.RawMessage, 0, 500)
	after := ""
	pagesOK := 0
	pagesFailed := 0
	for page := 0; page < 20; page++ {
		// [审计#43] instruments 也接入公开限速桶，避免绕过限流加剧 50011。
		// 用短超时 + 放行：instruments 仅启动/缓存过期时拉取（1h 一次，约 5 页），
		// 公开桶现为 2/100ms，短超时下通常秒级拿到；超时则放行不卡启动。
		select {
		case <-c.publicLimit:
		case <-time.After(500 * time.Millisecond):
			if page == 0 {
				logWarn("client", "[okx][审计#43] instruments %s 等公开令牌超时500ms, 放行不阻塞启动", instType)
			}
		}
		url := c.baseURL + fmt.Sprintf("/api/v5/public/instruments?instType=%s&limit=100", instType)
		if after != "" {
			url += "&after=" + after
		}
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			break
		}
		req.Header.Set("User-Agent", "QuantEngine-Go/1.0")
		if demo {
			req.Header.Set("x-simulated-trading", "1")
		}
		resp, err := instClient.Do(req)
		if err != nil {
			pagesFailed++
			// [审计#44] 翻页失败退避
			time.Sleep(time.Duration(pagesFailed) * 200 * time.Millisecond)
			if pagesFailed >= 3 {
				break
			}
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		resp.Body.Close()
		if err != nil {
			pagesFailed++
			if pagesFailed >= 3 {
				break
			}
			continue
		}
		var outer struct {
			Code string
			Data []json.RawMessage
		}
		if err := json.Unmarshal(body, &outer); err != nil {
			pagesFailed++
			if pagesFailed >= 3 {
				break
			}
			continue
		}
		if outer.Code != "0" {
			pagesFailed++
			if pagesFailed >= 3 {
				break
			}
			continue
		}
		if len(outer.Data) == 0 {
			break
		}
		allData = append(allData, outer.Data...)
		pagesOK++
		pagesFailed = 0
		var last map[string]interface{}
		if json.Unmarshal(outer.Data[len(outer.Data)-1], &last) == nil {
			after = getString(last, "instId")
		} else {
			// [P2-⑥] 游标解析失败必须计入 pagesFailed: 否则 pagesFailed=0 被误判
			//   「全量成功」→ 半截合约表写进 1 小时缓存 → 缺合约漏扫/51121。
			pagesFailed++
			break // 终止翻页，避免重复拉同一页
		}
		if len(outer.Data) < 100 {
			break // 末页(不足一页), 游标到此为止; 尾行是坏合约也不算翻页失败
		}
		if after == "" {
			// [P2-⑥] 满页却拿不到游标(尾行无 instId): 继续翻页只会 after 空重复拉
			//   同一页×20, 同批合约进表 20 遍。计入 pagesFailed 后终止, 不缓存残缺表。
			pagesFailed++
			break
		}
	}

	instruments := parseInstruments(allData)
	// [审计#5] 仅当翻页全量成功才覆盖缓存；半页失败保留旧数据，避免残缺合约表污染 1 小时
	fullSuccess := pagesFailed == 0 && pagesOK > 0
	if fullSuccess && len(instruments) > 0 {
		c.instMu.Lock()
		if c.instCache == nil {
			c.instCache = make(map[instKey]instEntry, 2)
		}
		c.instCache[key] = instEntry{insts: instruments, at: time.Now()}
		c.instMu.Unlock()
		// [审计#49] 返回副本, 防调用方原地修改污染缓存
		cp := make([]Instrument, len(instruments))
		copy(cp, instruments)
		return cp, nil
	}
	// [审计#5] 半页/全失败：不覆盖缓存。有旧缓存则回退，否则报错。
	if len(instruments) > 0 {
		logInfo("client", "[okx][审计#5] instruments 翻页不完整(pagesOK=%d pagesFailed=%d got=%d)，丢弃半页结果", pagesOK, pagesFailed, len(instruments))
	}
	if hit {
		cp := make([]Instrument, len(ent.insts))
		copy(cp, ent.insts)
		return cp, nil // [审计#49] 返回副本
	}
	return nil, fmt.Errorf("instrumentsFor %s demo=%v: 拉取失败且无缓存 (pagesOK=%d pagesFailed=%d)", instType, demo, pagesOK, pagesFailed)
}

func parseInstruments(allData []json.RawMessage) []Instrument {
	instruments := make([]Instrument, 0, len(allData))
	skipped := 0
	for _, raw := range allData {
		var m map[string]interface{}
		if err := json.Unmarshal(raw, &m); err != nil {
			skipped++
			continue
		}
		inst := Instrument{
			InstID:    getString(m, "instId"),
			SettleCcy: getString(m, "settleCcy"),
			State:     getString(m, "state"),
			CtVal:     getFloat(m, "ctVal"),
			CtMult:    getFloat(m, "ctMult"),
			TickSz:    getFloat(m, "tickSz"),
			LotSz:     getFloat(m, "lotSz"),
			MinSz:     getFloat(m, "minSz"),
			MaxLmtSz:  getFloat(m, "maxLmtSz"),
			Lever:     getFloat(m, "lever"),
		}
		if inst.InstID == "" || inst.CtVal <= 0 {
			skipped++
			continue
		}
		instruments = append(instruments, inst)
	}
	if skipped > 0 {
		logError("client", "[OKX] GetInstruments: 跳过%d个解析失败的合约", skipped)
	}
	return instruments
}

// GetTradableSymbols 返回当前账户模式下真正可交易的合约集合。
//
// 从 GetInstruments 派生（同一份缓存、同一个 demo 头），不再单独发一次请求：
// 两次独立请求可能拿到不一致的两份列表，而「能扫的池子」和「规格表」必须同源，
// 否则又会出现「扫到了但下单规格是另一个盘的」这类 51121 拒单。
//
// state != live 的合约（下架/预上线/暂停）同样不可下单，一并过滤。
func (c *Client) GetTradableSymbols(instType string) (map[string]bool, error) {
	insts, err := c.GetInstruments(instType)
	if err != nil {
		return nil, err
	}
	return liveSet(insts), nil
}

// GetTradableSymbolsLive 实盘可交易集合，与当前盘口无关。供前端选币列表使用。
func (c *Client) GetTradableSymbolsLive(instType string) (map[string]bool, error) {
	insts, err := c.GetInstrumentsLive(instType)
	if err != nil {
		return nil, err
	}
	return liveSet(insts), nil
}

func liveSet(insts []Instrument) map[string]bool {
	out := make(map[string]bool, len(insts))
	for _, i := range insts {
		if i.InstID != "" && i.State == "live" {
			out[i.InstID] = true
		}
	}
	return out
}

// mmrTier [P2-①] position-tiers 的一档: [MinSz, MaxSz) 张数区间对应的维持保证金率。
// MaxSz=0 表示无上限(最高档)。OKX 返回按 minSz 升序, 本地再排一次防漂移。
type mmrTier struct {
	MinSz float64
	MaxSz float64
	MMR   float64
}

// GetMMR 查该合约的维持保证金率（带1小时缓存）。
// [P2-①] 可选 targetSz: 按目标持仓张数选对应 tier。OKX position-tiers 返回多档
// (minSz~maxSz 各档 mmr 不同, 大仓位档 mmr 更高), 旧实现恒取 Data[0](tier1) ——
// 大仓位按 tier1 的低 mmr 算强平距离 → 强平线偏乐观 → 止损挂在强平线外面 = 形同虚设。
// 不传 sz = 未知张数 = 取最高档 mmr（最大 mmr = 最短强平距 = 最保守，[2026-10-11 P0]
// 修正；旧"取最小档 tier1"行为已废止，勿改回）。结果缓存 key=instID 或 instID|sz。
//
// 强平距离 = 1/杠杆 - mmr。各币 mmr 差异极大（实测 BTC 0.4%、多数山寨 1%、
// BOME/CRWV 2%、个别 5%），硬编码会让强平线算错几个百分点，
// 直接导致止损单挂在强平线外面 = 形同虚设。
// 查不到返回 0.06（保守偏大，宁可止损更紧也别被强平；[2026-10-11 P0] 0.02→0.06）。
func (c *Client) GetMMR(instID string, targetSz ...float64) float64 {
	sz := 0.0
	if len(targetSz) > 0 && targetSz[0] != 0 {
		sz = math.Abs(targetSz[0]) // [2026-10-11 P0] net模式空单 Size 为负(-972), 旧值直传
		//  会命中 selectMMR 的"未知取最高档"兜底 → mmr=46% 垃圾档 → 保证金保障按50%兜底
		//  疯狂补保证金($63)+强平距负数告警刷屏。张数天然是无符号数, 取绝对值。
	}
	key := instID
	if sz > 0 {
		key = fmt.Sprintf("%s|%.10g", instID, sz)
	}
	c.mmrMu.RLock()
	if v, ok := c.mmrCache[key]; ok {
		if t, ok2 := c.mmrAt[key]; ok2 && time.Since(t) < 1*time.Hour {
			c.mmrMu.RUnlock()
			return v
		}
	}
	c.mmrMu.RUnlock()

	tiers, ok := c.getMMRTiers(instID)
	if !ok {
		// [审计#13] 失败不写缓存，返回保守默认但不污染 1 小时
		// [2026-10-11 P0] 保守默认 0.02→0.06: 0.02 低于真实维持率(实测 2-6%) 是激进方向,
		//   会让强平距高估、止损钳松、贴强平被抢跑。保守 = 取实测上限。
		logError("client", "[okx][审计#13] GetMMR %s(目标%.4g张) 拉tier失败，返回保守 0.06 且不缓存", instID, sz)
		return 0.06
	}
	mmr := selectMMR(tiers, sz)
	c.mmrMu.Lock()
	c.mmrCache[key] = mmr
	c.mmrAt[key] = time.Now()
	c.mmrMu.Unlock()
	return mmr
}

// getMMRTiers [P2-①] 拉取并缓存全 tier 表(1小时)。失败返回 false 且不写缓存。
func (c *Client) getMMRTiers(instID string) ([]mmrTier, bool) {
	c.mmrMu.RLock()
	tiers, have := c.mmrTiers[instID]
	ts, tsOK := c.mmrTiersAt[instID]
	c.mmrMu.RUnlock()
	if have && tsOK && time.Since(ts) < 1*time.Hour {
		return tiers, true
	}
	uly := strings.TrimSuffix(instID, "-SWAP")
	path := fmt.Sprintf("/api/v5/public/position-tiers?instType=SWAP&tdMode=isolated&uly=%s", uly)
	data, err := c.doPublicRequest(path)
	if err != nil {
		logError("client", "[okx][审计#13] GetMMR %s 失败: %v", instID, err)
		return nil, false
	}
	var resp struct {
		Code string                   `json:"code"`
		Data []map[string]interface{} `json:"data"`
	}
	if json.Unmarshal(data, &resp) != nil || resp.Code != "0" || len(resp.Data) == 0 {
		logWarn("client", "[okx][审计#13] GetMMR %s 响应异常，不缓存", instID)
		return nil, false
	}
	tiers = make([]mmrTier, 0, len(resp.Data))
	for i, row := range resp.Data {
		// [2026-10-11 F组①] mmr/minSz/maxSz 走严格解析：垃圾值 = 整表不可信 → 拒收整表
		// (不缓存)，由 GetMMR 走保守 0.06 兜底。静默归 0 跳行是 fail-open：丢掉高档 mmr
		// 会让 selectMMR 取到更低档 → 强平距高估(激进方向)，与保守铁律相反。
		m, err := parseFloatStrict(row["mmr"])
		if err != nil {
			logWarn("client", "[okx][F组①] GetMMR %s tier[%d] mmr 解析失败，拒收整表走保守0.06: %v", instID, i, err)
			return nil, false
		}
		if m <= 0 {
			continue
		}
		minSz, err1 := parseFloatStrict(row["minSz"])
		maxSz, err2 := parseFloatStrict(row["maxSz"])
		if err1 != nil || err2 != nil {
			logWarn("client", "[okx][F组①] GetMMR %s tier[%d] minSz/maxSz 解析失败，拒收整表走保守0.06: %v %v", instID, i, err1, err2)
			return nil, false
		}
		tiers = append(tiers, mmrTier{MinSz: minSz, MaxSz: maxSz, MMR: m})
	}
	if len(tiers) == 0 {
		logWarn("client", "[okx][审计#13] GetMMR %s 无有效tier(mmr<=0)，不缓存", instID)
		return nil, false
	}
	sort.Slice(tiers, func(i, j int) bool { return tiers[i].MinSz < tiers[j].MinSz })
	c.mmrMu.Lock()
	c.mmrTiers[instID] = tiers
	c.mmrTiersAt[instID] = time.Now()
	c.mmrMu.Unlock()
	return tiers, true
}

// selectMMR [P2-①] 按目标张数选 tier: 命中 [MinSz, MaxSz) 取该档; sz<=0 未给目标取
// 最高档(最大 mmr = 最短强平距 = 最保守, [2026-10-11 P0] 修正, 旧"取 tier1 最小档"
// 行为已废止, 勿改回); 超出最高档取最高档。边界(正好等于 maxSz)归上一档 ——
// 上档 mmr 更高 = 强平距离算更紧, 宁紧勿松。
func selectMMR(tiers []mmrTier, sz float64) float64 {
	if len(tiers) == 0 {
		return 0.06 // [2026-10-11 P0] 保守方向: 真实维持率 2-6%(实测 MAGIC 强平隐含~6%), 0.02 会高估强平距
	}
	if sz <= 0 {
		// [2026-10-11 P0] 未知张数取最高档(最大 mmr=最短强平距=最保守), 不再取 tiers[0]
		//   (旧bug: 5个调用点全不传张数 → 永远第1档2% → 强平距高估40% → 止损贴强平被抢跑,
		//    MAGIC 10-11 12:59 逐仓9x 估算强平距9.11% 实际~5.1% 就爆的真凶)
		return tiers[len(tiers)-1].MMR
	}
	for _, t := range tiers {
		if sz >= t.MinSz && (t.MaxSz == 0 || sz < t.MaxSz) {
			return t.MMR
		}
	}
	return tiers[len(tiers)-1].MMR
}

// validBar 校验 K 线周期。[审计#46] 非法 bar 必须拦截，否则 OKX 返回 51000 污染上层。
var validBar = map[string]bool{
	"1m": true, "3m": true, "5m": true, "15m": true, "30m": true,
	"1H": true, "2H": true, "4H": true, "6H": true, "12H": true,
	"1D": true, "2D": true, "3D": true, "1W": true, "1M": true,
	"1Hutc": true, "4Hutc": true, "1Dutc": true,
}

// GetCandles 获取K线数据（只返回已收盘 bar）。
// limit>300 时自动翻页拼满（OKX 单页上限 300）。[加速: 修 #46 钳位导致 1500 根永远拉不满]
func (c *Client) GetCandles(instID, bar string, limit int) ([]Candle, error) {
	// [审计#46] 非法 bar 直接拒绝；limit 钳到 (1,1500]，单页 getCandlesPage 再钳到 ≤300
	if !validBar[bar] {
		return nil, fmt.Errorf("GetCandles 非法 bar=%q（[审计#46] 跳过非法 bar）", bar)
	}
	if limit <= 0 {
		limit = 100
	}
	const maxPage = 300
	if limit > 1500 {
		limit = 1500
	}
	if limit <= maxPage {
		return c.getCandlesPage(instID, bar, limit, "")
	}
	pages := (limit + maxPage - 1) / maxPage
	// 需要多页时串行翻页（after 游标）
	// [2026-09-25 P0 分页修复] OKX v5 分页语义（实测 candletest 探针确认）:
	//   before=取 ts>before 的【更新】数据; after=取 ts<after 的【更早】数据。
	//   原实现往历史翻却用 before=最早ts-1 → 第2~5页拉回的全是第一页同样的最新300根,
	//   去重后恒为 299 根 ⇒ 「缓存浅了拉满1500」(v2.1.10)自上线起从未生效,
	//   15:26 首个真引擎运行才暴露: [深度告警] 410/410 币仅 375~380 根。
	//   改为 after 串行翻页: 每页用上一页【实际】最早 ts 做游标, 页间无重叠无缝隙;
	//   任何一页失败 → 整体报错 (保留 3-2 fail-closed 语义, 拒绝带洞历史)。
	var all []Candle
	cursor := ""
	for p := 0; p < pages; p++ {
		cs, err := c.getCandlesPage(instID, bar, maxPage, cursor)
		if err != nil {
			return nil, fmt.Errorf("GetCandles %s %s 第%d/%d页失败: %w", instID, bar, p+1, pages, err)
		}
		if len(cs) == 0 {
			break // 历史尽头
		}
		all = append(all, cs...)
		// 注意: 不能用 len(cs)<maxPage 判"历史尽头" —— OKX limit=300 会含 1 根
		//   未收盘K线, 被 confirm=="0" 过滤后恒为 299, 若据此 break 则永远只翻一页
		//   (2026-09-25 探针实测踩坑)。终止只靠 len(cs)==0(游标处再往前已无数据)。
		// getCandlesPage 返回正序, [0] 是本页最早一根 → 下一页取它之前的 300 根
		cursor = fmt.Sprintf("%d", cs[0].Ts)
	}
	// 去重(边界 ts 可能重叠) + 截到 limit
	seen := make(map[int64]bool, len(all))
	uniq := make([]Candle, 0, len(all))
	for _, x := range all {
		if x.Ts > 0 && !seen[x.Ts] {
			seen[x.Ts] = true
			uniq = append(uniq, x)
		}
	}
	sort.Slice(uniq, func(i, j int) bool { return uniq[i].Ts < uniq[j].Ts })
	if len(uniq) > limit {
		uniq = uniq[len(uniq)-limit:]
	}
	return uniq, nil
}

func barMsOf(bar string) int64 {
	switch bar {
	case "1m":
		return 60000
	case "5m":
		return 300000
	case "15m":
		return 900000
	case "1H":
		return 3600000
	case "4H":
		return 14400000
	case "1D":
		return 86400000
	}
	return 300000
}

// getCandlesPage 单页 ≤300 根。
// cursor 为空取最新一页；否则传 OKX 的 after 参数（取 ts<cursor 的更早数据）。
// [2026-09-25 P0 分页修复] 原来这里拼的是 &before= —— OKX 语义 before=取【更新】数据,
//   往历史翻页必须用 after（取更早数据）。用 before 做历史翻页, 第2~N页拉回的全是
//   最新一页同样的数据, 去重后恒为 ~300 根, 「拉满1500」从未生效。
func (c *Client) getCandlesPage(instID, bar string, limit int, cursor string) ([]Candle, error) {
	if limit > 300 {
		limit = 300
	}
	path := fmt.Sprintf("/api/v5/market/candles?instId=%s&bar=%s&limit=%d", instID, bar, limit)
	if cursor != "" {
		path += "&after=" + cursor
	}
	data, err := c.doPublicRequest(path)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string          `json:"code"`
		Data [][]interface{} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	candles := make([]Candle, 0, len(resp.Data))
	for _, item := range resp.Data {
		if len(item) < 6 {
			continue
		}
		// [审计#21] confirm=="0" 为未收盘 K 线，丢弃。
		// [P2 修复] 原 `len(item) >= 9 && item[8]` 固定下标: OKX 各 candles 端点/历史版本
		// 字段数会漂移(6/7/8/9/10 列, confirm 不一定在下标 8), 漏检时未收盘 bar 混入,
		// 「丢最后一根」的日线口径被污染。改为 range 扫描查 confirm 字段(见 candleConfirm)。
		if s, ok := candleConfirm(item); ok && s == "0" {
			continue
		}
		ts := int64(parseFloat(item[0]))
		o, h, l, cl := parseFloat(item[1]), parseFloat(item[2]), parseFloat(item[3]), parseFloat(item[4])
		if ts <= 0 || !(o > 0) || !(h > 0) || !(l > 0) || !(cl > 0) {
			continue
		}
		qv := 0.0
		if len(item) > 7 { // 9列格式: [ts,o,h,l,c,vol,volCcy,volCcyQuote,confirm]
			qv = parseFloat(item[7])
		}
		candles = append(candles, Candle{
			Ts: ts, Open: o, High: h, Low: l, Close: cl, Volume: parseFloat(item[5]), QuoteVol: qv,
		})
	}
	// OKX返回倒序，反转为正序
	for i, j := 0, len(candles)-1; i < j; i, j = i+1, j-1 {
		candles[i], candles[j] = candles[j], candles[i]
	}
	return candles, nil
}

// candleConfirm 用 range 扫描定位 K 线行里的 confirm 字段(值域只可能是 "0"/"1")。
// OKX 文档里 confirm 是最后一列(9 列时在下标 8), 但历史端点/旧版本字段数会漂移
// (6/7/8/9/10 列), 固定下标会漏检或误读。前 6 列是 ts/o/h/l/close/vol, 不可能是
// confirm; 越靠近行尾越可信 → 后出现的标记覆盖先出现的。扫不到=无 confirm 信息,
// 按已收盘保留(与原 len>=9 时的宽松行为一致)。
func candleConfirm(item []interface{}) (string, bool) {
	s, found := "", false
	for i, f := range item {
		if i < 6 {
			continue
		}
		if v, ok := f.(string); ok && (v == "0" || v == "1") {
			s, found = v, true
		}
	}
	return s, found
}

// GetBestBidAsk 取盘口最优买卖价（原样返回交易所的价格字符串，天然对齐 tickSz）
// 挂单价直接用它，避免自己格式化价格被 OKX 以 51000 拒单。
func (c *Client) GetBestBidAsk(instID string) (bid string, ask string, err error) {
	data, err := c.doPublicRequest("/api/v5/market/books?instId=" + instID + "&sz=1")
	if err != nil {
		return "", "", err
	}
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			Bids [][]interface{} `json:"bids"`
			Asks [][]interface{} `json:"asks"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", "", err
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return "", "", fmt.Errorf("OKX API error: %s", string(data))
	}
	px := func(rows [][]interface{}) string {
		if len(rows) > 0 && len(rows[0]) > 0 {
			if s, ok := rows[0][0].(string); ok {
				return s
			}
		}
		return ""
	}
	bid, ask = px(resp.Data[0].Bids), px(resp.Data[0].Asks)
	if bid == "" || ask == "" {
		return "", "", fmt.Errorf("盘口为空: %s", instID)
	}
	return bid, ask, nil
}

// GetOrderBook 获取订单簿（20档）
func (c *Client) GetOrderBook(instID string, depth int) (bids []float64, asks []float64, err error) {
	path := fmt.Sprintf("/api/v5/market/books?instId=%s&sz=%d", instID, depth)
	data, err := c.doPublicRequest(path)
	if err != nil {
		return nil, nil, err
	}
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			Bids [][]interface{} `json:"bids"`
			Asks [][]interface{} `json:"asks"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, nil, err
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return nil, nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	for _, b := range resp.Data[0].Bids {
		if len(b) >= 2 {
			bids = append(bids, parseFloat(b[1]))
		}
	}
	for _, a := range resp.Data[0].Asks {
		if len(a) >= 2 {
			asks = append(asks, parseFloat(a[1]))
		}
	}
	return bids, asks, nil
}

// DepthLevel 单档盘口。Px=数值价格, PxStr=交易所原样价格串(挂单直接用, 天然对齐 tickSz), Sz=张数。
// [2026-11-09 流动性闸] 与 GetOrderBook 的区别: 后者按设计只返回 size 数组、丢弃价格
// （okx/audit_fix_test.go:921 钉死该语义），无法用于滑点计算，故另开本函数。
type DepthLevel struct {
	Px    float64
	PxStr string
	Sz    float64
}

// GetDepthLevels 取盘口价格+数量(最多 400 档)。okx /market/books 的 sz 上限就是 400。
func (c *Client) GetDepthLevels(instID string, depth int) (bids, asks []DepthLevel, err error) {
	if depth <= 0 {
		depth = 400
	}
	if depth > 400 {
		depth = 400
	}
	path := fmt.Sprintf("/api/v5/market/books?instId=%s&sz=%d", instID, depth)
	data, err := c.doPublicRequest(path)
	if err != nil {
		return nil, nil, err
	}
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			Bids [][]interface{} `json:"bids"`
			Asks [][]interface{} `json:"asks"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, nil, err
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return nil, nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	conv := func(raw [][]interface{}) []DepthLevel {
		out := make([]DepthLevel, 0, len(raw))
		for _, lv := range raw {
			if len(lv) < 2 {
				continue
			}
			d := DepthLevel{Px: parseFloat(lv[0]), Sz: parseFloat(lv[1])}
			if s, ok := lv[0].(string); ok {
				d.PxStr = s
			} else {
				d.PxStr = strconv.FormatFloat(d.Px, 'f', -1, 64)
			}
			if d.Px <= 0 || d.Sz <= 0 || d.PxStr == "" {
				continue
			}
			out = append(out, d)
		}
		return out
	}
	bids = conv(resp.Data[0].Bids)
	asks = conv(resp.Data[0].Asks)
	if len(bids) == 0 && len(asks) == 0 {
		return nil, nil, fmt.Errorf("盘口为空: %s", instID)
	}
	return bids, asks, nil
}

// GetPendingOrders 获取挂单数量
// GetPendingLimitOrders 获取pending限价单详情
// Transfer 资金划转
// [P1-⑤] ① clientId 幂等键: OKX 对重复 clientId 拒单(51016), 「请求已执行但响应丢失」
// 的重放不会双花。② 网络超时/HTTP 错误不盲重试(doRequestOpts retryNet=false):
// 划转是资金操作, 无法确认是否已执行时重试=双倍划转; 仅 50011(明确未受理)退避重试。
// ③ 校验外层 code: 旧实现丢弃响应体, code≠0 也返回 nil(划转失败被当成功)。
func (c *Client) Transfer(ccy, amount, from, to string) error {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] Transfer ccy=%s amount=%s", ccy, amount)
		return ErrShadowNoWrite
	}
	path := "/api/v5/asset/transfer"
	body := map[string]string{
		"ccy":      ccy,
		"amt":      amount,
		"from":     from,
		"to":       to,
		"clientId": newClOrdID(),
	}
	data, err := c.doRequestOpts("POST", path, body, false)
	if err != nil {
		return err
	}
	var resp struct {
		Code string `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("Transfer 响应解析失败: %v (raw=%s)", err, string(data))
	}
	if resp.Code != "0" {
		return fmt.Errorf("OKX API error: %s", string(data))
	}
	return nil
}

func (c *Client) GetPendingLimitOrders(instID string) ([]map[string]interface{}, error) {
	return c.getPendingOrders(instID, "limit", true) // 同步类：走 syncLimit
}

// GetPendingOrders 获取该合约所有类型的挂单（limit/market/reduceOnly...）。
// 平仓前必须用这个：close-position 只要有任何未完成的平仓单就报 51115，
// 而 ordType=limit 过滤查不到 reduceOnly 的 market 单 → 取消不掉 → 平仓永久失败
// （实测 YB 卡了一整天，8 次重试全挂）。
func (c *Client) GetPendingOrders(instID string) ([]map[string]interface{}, error) {
	return c.getPendingOrders(instID, "", false) // 平仓前取消挂单：走交易类 rateLimit
}

func (c *Client) getPendingOrders(instID, ordType string, syncMode bool) ([]map[string]interface{}, error) {
	path := fmt.Sprintf("/api/v5/trade/orders-pending?instType=SWAP&instId=%s", instID)
	if ordType != "" {
		path += "&ordType=" + ordType
	}
	var data []byte
	var err error
	if syncMode {
		data, err = c.doSyncRequest("GET", path)
	} else {
		data, err = c.doRequest("GET", path, nil)
	}
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string                   `json:"code"`
		Data []map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return resp.Data, nil
}

func (c *Client) GetPendingLimitCount() (int, error) {
	data, err := c.doRequest("GET", "/api/v5/trade/orders-pending?instType=SWAP&ordType=limit", nil)
	if err != nil {
		return 0, err
	}
	var resp struct {
		Code string        `json:"code"`
		Data []interface{} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return 0, err
	}
	if resp.Code != "0" {
		return 0, fmt.Errorf("OKX API error: %s", string(data))
	}
	return len(resp.Data), nil
}

// GetFundingRate 获取资金费率
func (c *Client) GetFundingRate(instID string) (*FundingRate, error) {
	// [审计#47] funding-rate 按 instId 只返回当前一根，limit=1 是无效冗余参数，删掉避免误导
	path := fmt.Sprintf("/api/v5/public/funding-rate?instId=%s", instID)
	data, err := c.doPublicRequest(path)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string        `json:"code"`
		Data []FundingRate `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return &resp.Data[0], nil
}

// GetOpenInterest 获取持仓量
func (c *Client) GetOpenInterest(instID string) (*OpenInterest, error) {
	path := fmt.Sprintf("/api/v5/public/open-interest?instType=SWAP&instId=%s", instID)
	data, err := c.doPublicRequest(path)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string         `json:"code"`
		Data []OpenInterest `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return &resp.Data[0], nil
}

// LongShortRatio 多空比(账户维度)
// OKX rubik 接口返回格式: data 是二维数组 [[ts, ratio], ...], 最新一根在前
// 注意: 该接口参数用 ccy(币种, 如 BTC) 而非 instId
type LongShortRatio struct {
	Ratio float64
	Ts    int64
}

// GetLongShortRatio 获取合约多空持仓人数比(OKX rubik 公开接口, 最近一根)
// ccy: 币种(如 BTC, 从 instId 取前缀); period: 5m/1h/1D; 用于 crowd 反向信号。
// 返回 ratio(多头/空头账户数之比, >1 多头多)
func (c *Client) GetLongShortRatio(instID, period string) (float64, error) {
	// instId -> ccy: BTC-USDT-SWAP -> BTC
	ccy := instID
	if idx := indexOfDash(instID); idx > 0 {
		ccy = instID[:idx]
	}
	path := fmt.Sprintf("/api/v5/rubik/stat/contracts/long-short-account-ratio?ccy=%s&period=%s", ccy, period)
	data, err := c.doPublicRequest(path)
	if err != nil {
		return 0, err
	}
	var resp struct {
		Code string          `json:"code"`
		Data [][]interface{} `json:"data"` // [[ts, ratio], ...]
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return 0, err
	}
	if resp.Code != "0" || len(resp.Data) == 0 || len(resp.Data[0]) < 2 {
		return 0, fmt.Errorf("OKX API error or empty: %s", string(data))
	}
	ratio, ok := resp.Data[0][1].(string)
	if !ok {
		// 有时是 float
		if rf, ok2 := resp.Data[0][1].(float64); ok2 {
			return rf, nil
		}
		return 0, fmt.Errorf("lsr parse fail: %v", resp.Data[0][1])
	}
	v, err := strconv.ParseFloat(ratio, 64)
	if err != nil {
		return 0, err
	}
	return v, nil
}

// indexOfDash 返回第一个 '-' 的位置, 没有返回 -1
func indexOfDash(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '-' {
			return i
		}
	}
	return -1
}

// === 私有API ===

// GetBalance 获取账户余额
func (c *Client) GetBalance() (*Balance, error) {
	data, err := c.doSyncRequest("GET", "/api/v5/account/balance")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string    `json:"code"`
		Data []Balance `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return &resp.Data[0], nil
}

// GetPositions 获取持仓
// [P2-② 修复] 逐行解析: 单行字段垃圾值不再拖垮整批(旧实现 Data []Position 整包
// Unmarshal, 任一行解析失败 → 整个 GetPositions 报错 → 全部持仓"看不见"→ 裸奔/对账失明)。
// 新契约: 单行失败丢弃该行 + logError 留痕, 保留其余行; 仅【全部行都失败】才返回错误
// (全失败还返回空列表 = 谎报"无持仓", 比报错更危险)。
func (c *Client) GetPositions(instType string) ([]Position, error) {
	path := fmt.Sprintf("/api/v5/account/positions?instType=%s", instType)
	data, err := c.doSyncRequest("GET", path)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string            `json:"code"`
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	// [P2-⑤] 过滤空仓行: OKX 对刚平掉的仓位仍返回 pos=0&availPos=0 的残留行,
	// 调用方拿它当"有仓"会反复对账/尝试平仓。pos/availPos 双 0 才丢(任一非 0 保留)。
	out := make([]Position, 0, len(resp.Data))
	failed := 0
	for i, raw := range resp.Data {
		var ps Position
		if err := json.Unmarshal(raw, &ps); err != nil {
			failed++
			logError("client", "[okx][P2-②] GetPositions 第%d/%d行解析失败, 丢弃该行保留其余行: %v (raw=%s)", i+1, len(resp.Data), err, string(raw))
			continue
		}
		if ps.Size == 0 && ps.AvailPos == 0 {
			continue
		}
		out = append(out, ps)
	}
	if len(resp.Data) > 0 && failed == len(resp.Data) {
		return nil, fmt.Errorf("GetPositions 全部 %d 行解析失败(响应格式异常), 拒绝谎报空持仓: %s", failed, string(data))
	}
	return out, nil
}

// minNotionalUSD 最小名义价值（USDT）。OKX USDT 合约普遍要求名义≥5，否则 51121/51008 拒单。
const minNotionalUSD = 5.0

// checkMinNotional [审计#51] 下单前校验名义价值 ≥5 USDT，不足则拒绝并记日志。
// 名义 = sz × ctVal × px（张数 × 合约面值 × 价格）。px 为空（市价单）时无法算，跳过。
func (c *Client) checkMinNotional(instID, sz, px string) error {
	if px == "" {
		// [P2-⑦] fail-open①: 市价单无法预算名义，交由交易所校验(留痕)
		logInfo("client", "[okx][审计#51] checkMinNotional %s 市价单(px空)无法预检, fail-open 交交易所校验", instID)
		return nil
	}
	szF, err1 := strconv.ParseFloat(sz, 64)
	pxF, err2 := strconv.ParseFloat(px, 64)
	if err1 != nil || err2 != nil || szF <= 0 || pxF <= 0 {
		// [P2-⑦] fail-open②: sz/px 解析失败或非正, 不拦但留痕(避免误伤)
		logWarn("client", "[okx][审计#51] checkMinNotional %s sz=%q px=%q 解析失败/非正, fail-open 不拦截", instID, sz, px)
		return nil
	}
	insts, err := c.instrumentsFor("SWAP", c.isDemo())
	if err != nil {
		// [P2-⑦] fail-open③: 拿不到规格则不拦(留痕)
		logWarn("client", "[okx][审计#51] checkMinNotional %s 规格拉取失败, fail-open 不拦截: %v", instID, err)
		return nil
	}
	for _, in := range insts {
		if in.InstID != instID {
			continue
		}
		ctVal := in.CtVal
		if ctVal <= 0 {
			ctVal = 1
		}
		notional := szF * ctVal * pxF
		if notional < minNotionalUSD {
			logWarn("client", "[okx][审计#51] 拒绝下单 %s: 名义=%.4f USDT < %.0f (sz=%s ctVal=%g px=%s)", instID, notional, minNotionalUSD, sz, ctVal, px)
			return fmt.Errorf("名义价值 %.4f USDT < 最小 %.0f USDT, 拒绝下单 %s", notional, minNotionalUSD, instID)
		}
		return nil
	}
	// [P2-⑦] fail-open④: 合约不在规格表(缓存残缺/未知合约), 不拦但留痕
	logWarn("client", "[okx][审计#51] checkMinNotional %s 不在规格表(%d个), fail-open 不拦截", instID, len(insts))
	return nil
}

// ============ [P0-A1] OKX 双层错误码统一校验 ============
//
// OKX v5 交易类接口(下单/撤单/算法单/平仓)是【双层错误码】:
//
//	外层 code=0 只表示「请求被受理」，单条订单的成败在 data[0].sCode / sMsg。
//	只看外层 code 会把拒单(51008保证金不足/51121规格不符/51115有挂单/51004超限等)
//	当成功 → 上层照样建本地持仓 → 幽灵仓占死 max_positions, 平仓被拒也当已平删记录。
//
// 契约(strings.Contains 分支依赖, 严禁破坏):
//
//	sCode 非 "0" 时 error 串里原样带 sCode/sMsg —— trade/executor、engine 用
//	strings.Contains(err, "59102"/"51008"/"51115"/"51400"/"51121"/"51004"...) 分支
//	降档/拉黑/拆单/查 fills; 外层 code 非 "0" 保持旧格式 "OKX API error: <raw>"。
//
// idemCodes: 视为【幂等成功】的 sCode(如撤单 51603=单不存在、51169=无仓可减/已了结)。
// 【P0-3 修复】幂等白名单必须扫完 resp.Data 全部行才能判成功:
// 旧实现在第一行命中白名单时就 return nil, 把同批后续行的真实拒单一起吞掉
// (批量撤单 [51603,51008] → 被当全成功, 51008 保证金不足的真实拒单消失);
// 且旧实现把空 sCode 当成功放行(响应格式异常被当已成交)。新契约:
//
//	① 逐行扫完整个 data: 仅当【全部】非零 sCode 都命中幂等白名单才返回 nil;
//	② 任一行出现非幂等 sCode → 返回含该行 sCode/sMsg 的错误(串格式不变,
//	   调用方 strings.Contains(err,"51008"/"51400"...) 契约不破坏);
//	③ 任一行 sCode 为空 → 判为响应格式异常返回错误(留痕, 绝不等于成功)。
//
// 注意 51400(已成交/已撤/不存在 —— 可能其实已成交!)不在白名单:
// 必须保留错误串让调用方 strings.Contains(err, "51400") 查 fills 确认(见 executor
// KAITO 8/19 实证: 当"已撤"吞掉 → 幽灵删除 → 看门狗误杀/裸奔)。
func checkOrderResp(data []byte, ctx string, idemCodes ...string) error {
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			SCode string `json:"sCode"`
			SMsg  string `json:"sMsg"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("%s 响应解析失败: %v (raw=%s)", ctx, err, string(data))
	}
	// 外层 code 非 0 / data 为空: 保持旧错误串格式 "OKX API error: <raw>"
	if resp.Code != "0" || len(resp.Data) == 0 {
		return fmt.Errorf("OKX API error: %s", string(data))
	}
	// [P0-3] 先扫完所有行收集结果, 不允许命中白名单就提前 return 吞掉后面的拒单。
	badSCode, badSMsg := "", ""
	for _, d := range resp.Data {
		if d.SCode == "0" {
			continue
		}
		if d.SCode == "" {
			// 空 sCode = 双层错误码结构缺失(格式异常), 不能当成功放行。
			logError("client", "[okx][P0-3] %s 响应行缺 sCode(格式异常), 拒绝按成功放行: %s", ctx, string(data))
			return fmt.Errorf("%s响应格式异常: data行缺sCode, 不当成功 (raw=%s)", ctx, string(data))
		}
		idem := false
		for _, code := range idemCodes {
			if d.SCode == code {
				idem = true
				break
			}
		}
		if idem {
			logInfo("client", "[okx][P0-A1] %s sCode=%s 命中幂等白名单, 视为成功: %s", ctx, d.SCode, d.SMsg)
			continue
		}
		// 记住第一处真实拒单, 继续扫完剩余行(留痕完整), 扫完统一报错。
		if badSCode == "" {
			badSCode, badSMsg = d.SCode, d.SMsg
		}
	}
	if badSCode != "" {
		return fmt.Errorf("%s失败: sCode=%s sMsg=%s (raw=%s)", ctx, badSCode, badSMsg, string(data))
	}
	return nil
}

// ErrAlgoAlreadyDone [P1-①] algo 单已了结(已触发/已失效/无仓可减)的类型化哨兵。
// CancelAlgos 对 sCode=51169(OCO 已触发 = 正常)按幂等成功返回 nil(旧调用方均把
// err!=nil 当失败走重试/放弃路径, 返回哨兵会污染其正常清理流程);
// 需要区分「本次真撤掉」与「本来就没了」的调用方可用 IsAlgoAlreadyDone 分类。
var ErrAlgoAlreadyDone = errors.New("okx: algo order already done (triggered or dead)")

// IsAlgoAlreadyDone [P1-①] 判断错误是否属于「algo 单已了结」类(errors.Is 语义)。
func IsAlgoAlreadyDone(err error) bool { return errors.Is(err, ErrAlgoAlreadyDone) }

// PlaceOrder 限价单下单
func (c *Client) PlaceOrder(instID, side, posSide, ordType, sz, px string) (*OrderResult, error) {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] PlaceOrder inst=%s", instID)
		return nil, ErrShadowNoWrite
	}
	if err := c.checkMinNotional(instID, sz, px); err != nil {
		return nil, err
	}
	return c.placeOrder(instID, side, posSide, ordType, sz, px, false)
}

// PlaceOrderReduceOnly 带reduceOnly的下单（平仓专用）。
// [2026-08-19 修复P0-2] net模式下不带reduceOnly的平仓方向限价单需要占用新保证金，
// 满仓(isolated全锁死)时可用余额趋零 → 平仓单必然51008(8/19 14:44起CRO实证，
// 循环到停机都挂不出)。reduceOnly=true的平仓单不占用新保证金。
func (c *Client) PlaceOrderReduceOnly(instID, side, ordType, sz, px string) (*OrderResult, error) {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] PlaceOrderReduceOnly inst=%s", instID)
		return nil, ErrShadowNoWrite
	}
	return c.placeOrder(instID, side, "", ordType, sz, px, true)
}

// PlaceOrderPostOnly 带 postOnly 标志的下单（开仓 maker 尝试专用）。
// [2026-09-13 费率路线] OKX 规则: postOnly 单若挂单瞬间会穿越盘口, 直接【拒单】
// (不降级 taker) => 一旦成交必为 maker 费率 0.02%(对比 taker 0.05%)。
// 配合 executor.go 的 maker 分支: spread>=MAKER_SPREAD_MIN 时挂同侧 + 本标志,
// 未成交由既有的 [maker超时] 轮询 goroutine 撤单清理。
// 注意: 拒单会以 err 形式返回(非0code), 调用方按"下单失败"处理 = 放弃该笔入场。
// [幂等键基建] 原方法 = newClOrdID() 自动生成后委托 PlaceOrderPostOnlyWithID(调用方
// 级重试复用同一 ID 请用 WithID 版, 见 newClOrdID 注释 P0-3 存疑项)。
func (c *Client) PlaceOrderPostOnly(instID, side, posSide, ordType, sz, px string) (*OrderResult, error) {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] PlaceOrderPostOnly inst=%s", instID)
		return nil, ErrShadowNoWrite
	}
	return c.PlaceOrderPostOnlyWithID(instID, side, posSide, ordType, sz, px, newClOrdID())
}

// PlaceOrderPostOnlyWithID [幂等键基建] 带【调用方注入 clOrdID】的 postOnly 下单。
//
// 契约(与 trade 层钉死, 签名一字不改): clOrdID 由调用方生成并跨调用方级重试复用 ——
// 同 ID 重发由 OKX 幂等去重(51016, 见 IsDupClOrdID), 「请求已达交易所且已成交、响应
// 丢失」的重试不会双开。空 clOrdID 属调用方契约违例: 回退自动生成并 logWarn
// (保持下单可用, 但调用方级幂等随之失效, 调用方必须修)。
func (c *Client) PlaceOrderPostOnlyWithID(instID, side, posSide, ordType, sz, px, clOrdID string) (*OrderResult, error) {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] PlaceOrderPostOnlyWithID inst=%s", instID)
		return nil, ErrShadowNoWrite
	}
	if err := c.checkMinNotional(instID, sz, px); err != nil {
		return nil, err
	}
	if clOrdID == "" {
		logWarn("client", "[okx][幂等键] PlaceOrderPostOnlyWithID %s 调用方传空 clOrdID, 回退自动生成(调用方级重试幂等失效, 契约违例)", instID)
		clOrdID = newClOrdID()
	}
	if !validClOrdID(clOrdID) {
		return nil, errBadClOrdID(clOrdID)
	}
	body := map[string]string{
		"instId":   instID,
		"tdMode":   "isolated",
		"side":     side,
		"posSide":  posSide,
		"ordType":  ordType,
		"sz":       sz,
		"postOnly": "true",
		"stpMode":  "cancel_taker",
		// [审计#4] 幂等键: doRequest 重试间不变，防「已成交但响应丢失」双倍开仓
		"clOrdId": clOrdID,
	}
	if px != "" {
		body["px"] = px
	}
	tagBody(body)
	data, err := c.doRequest("POST", "/api/v5/trade/order", body)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string        `json:"code"`
		Data []OrderResult `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	// [P0-A1] 双层错误码: code=0 只是受理, 拒单成败看 data[0].sCode
	if err := checkOrderResp(data, "PostOnly下单"); err != nil {
		return nil, err
	}
	return &resp.Data[0], nil
}

func (c *Client) placeOrder(instID, side, posSide, ordType, sz, px string, reduceOnly bool) (*OrderResult, error) {
	return c.placeOrderTif(instID, side, posSide, ordType, sz, px, reduceOnly, "", "")
}

// placeOrderTif 下单核心。clOrdID 可注入([幂等键基建]):
//
//	clOrdID==""  → 本次调用生成一次(原行为: 同一次调用内 doRequest 的 3 次网络级重试
//	               复用同一 id, OKX 幂等去重, 「已成交但响应丢失」盲重试不双开);
//	clOrdID!=""  → 用调用方注入的 ID(PlaceOrderIOCWithID 等), 调用方级失败重试也复用
//	               同一 ID = 幂等断路, 彻底关掉 P0-3 存疑项里的「换新 id 双开」口子。
func (c *Client) placeOrderTif(instID, side, posSide, ordType, sz, px string, reduceOnly bool, tif, clOrdID string) (*OrderResult, error) {
	body := map[string]string{
		"instId":  instID,
		"tdMode":  "isolated",
		"side":    side,
		"posSide": posSide,
		"ordType": ordType,
		"sz":      sz,
		"stpMode": "cancel_taker",
	}
	if tif != "" {
		body["timeInForce"] = tif
	}
	// [2026-09-13 P0-1 审计修复] 幂等键: doRequest 对所有请求(含POST下单)重试3次,
	//   超时场景下"请求已达交易所并成交、响应丢失"会盲重试 => 双倍开仓。
	//   clOrdId 由 OKX 服务端去重: 同 ID 的重复单被拒绝 => 重试安全。
	//   每次调用生成一次(在同一次 placeOrder 的 3 次重试间保持不变, 正是幂等所需)。
	//   格式: 纯数字19位, 符合 OKX clOrdId 约束(字母数字, ≤32)。
	// [幂等键基建] 生成路径可注入: 空串=自动生成(原行为), 非空=调用方 ID(见函数注释)。
	if clOrdID == "" {
		clOrdID = newClOrdID()
	}
	body["clOrdId"] = clOrdID
	if reduceOnly {
		body["reduceOnly"] = "true"
	}
	if px != "" {
		body["px"] = px
	}
	tagBody(body)
	data, err := c.doRequest("POST", "/api/v5/trade/order", body)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string        `json:"code"`
		Data []OrderResult `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	// [P0-A1] 双层错误码: code=0 只是受理, 拒单成败看 data[0].sCode
	if err := checkOrderResp(data, "下单"); err != nil {
		return nil, err
	}
	return &resp.Data[0], nil
}

// PlaceOrderIOC IOC限价单: 立即成交或取消(tif=ioc), 绝不在盘口排队。
// [2026-10-06 逆向选择根治] 入场单从"挂盘口排队(post-only/对手价GTC)"改为 IOC:
//   排队单只在价格逆向时成交(逆向选择), 价格顺向奔跑永远等不到成交 = 赢单全漏
//   (实测: 257单成交261/撤323 ≈ 45%成交率, 漏掉的138笔全是赢单);
//   IOC 立即撮合消灭逆向选择; 价格上限(px=对手价±滑点窗)封顶防薄盘口吃穿。
//   OKX 判 maker/taker 只看是否立即成交, IOC 过对手价必为 taker 0.05%,
//   与原对手价挂单费率相同, 无费率回退。
func (c *Client) PlaceOrderIOC(instID, side, posSide, ordType, sz, px string) (*OrderResult, error) {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] PlaceOrderIOC inst=%s", instID)
		return nil, ErrShadowNoWrite
	}
	// [幂等键基建] 原方法 = newClOrdID() 自动生成后委托 WithID 版(原行为不变:
	// 同一次调用内重试复用同一 id)。调用方级失败重试要幂等请用 PlaceOrderIOCWithID。
	return c.PlaceOrderIOCWithID(instID, side, posSide, ordType, sz, px, newClOrdID())
}

// PlaceOrderIOCWithID [幂等键基建] 带【调用方注入 clOrdID】的 IOC 下单。
//
// 契约(与 trade 层钉死, 签名一字不改): clOrdID 由调用方生成并跨调用方级重试复用 ——
// 超时假失败(请求已到 OKX 且可能已成交, 响应丢了)后重试必须复用同一 ID, 由 OKX 幂等
// 去重(51016, 见 IsDupClOrdID), 不会同一逻辑单双开双倍仓位(见 newClOrdID 注释 P0-3)。
// 换新 ID 重下前先 GetOrderByClOrdID 查实首单状态(建议B), 只对确定不存在的单换新 ID。
// 空 clOrdID 属调用方契约违例: 回退自动生成并 logWarn(下单仍可用, 调用方级幂等失效)。
func (c *Client) PlaceOrderIOCWithID(instID, side, posSide, ordType, sz, px, clOrdID string) (*OrderResult, error) {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] PlaceOrderIOCWithID inst=%s", instID)
		return nil, ErrShadowNoWrite
	}
	if ordType == "" {
		ordType = "limit"
	}
	// [P2-⑦] IOC 补名义预检(此前唯一没预检的下单入口): <5 USDT 直接拒,
	// 不送交易所吃 51121/51008 白跑一趟。
	if err := c.checkMinNotional(instID, sz, px); err != nil {
		return nil, err
	}
	if clOrdID == "" {
		logWarn("client", "[okx][幂等键] PlaceOrderIOCWithID %s 调用方传空 clOrdID, 回退自动生成(调用方级重试幂等失效, 契约违例)", instID)
		clOrdID = newClOrdID()
	}
	if !validClOrdID(clOrdID) {
		return nil, errBadClOrdID(clOrdID)
	}
	return c.placeOrderTif(instID, side, posSide, ordType, sz, px, false, "ioc", clOrdID)
}

// IsDupClOrdID [幂等键基建] 判定错误是否属于「clOrdId 重复被 OKX 幂等去重拒」类。
//
// OKX 对同 clOrdId 的重放单返回 sCode 51016(Duplicate clOrdId) —— 这不是下单失败,
// 而是「该 ID 的单此前已被受理」的幂等信号: 调用方级重试撞上它 = 首单已在交易所,
// 必须转 GetOrderByClOrdID 查实首单状态, 绝不能当失败再换新 ID 重下(= 双开)。
// 分类依据错误串(与 checkOrderResp 的 sCode 原样携带契约一致):
//
//	sCode=51016 / "Duplicate clOrdId" / "clOrdId duplicated" / "Duplicate client order ID"
//
// 不认其他拒单(51008/51121/51004 等): 那些是真失败, 走调用方原有失败分支。
func IsDupClOrdID(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "51016") ||
		strings.Contains(s, "duplicate clordid") ||
		strings.Contains(s, "clordid duplicated") ||
		strings.Contains(s, "duplicate client order")
}

// GetOrderByClOrdID [幂等键基建] 按 clOrdId 查实订单状态(三态契约, 与 trade 层钉死)。
//
//	返回 (exists, filled, accFillSz, err):
//	err != nil       → 查询失败/响应格式异常/未知状态 = 【未知态】, 调用方不得当作
//	                    「不存在」换新 ID 重下(那正是双开事故的入口), 必须保守处理;
//	exists=false     → 确定不存在(查实, 可安全换新 ID 重下);
//	filled=true      → 已完全成交(state=filled), 禁止重下;
//	exists=true,
//	filled=false     → 存在但未完全成交(live/partially_filled/canceled/mmp_canceled),
//	                    部分成交量看 accFillSz(字符串原样, ""=0), 重下前按 accFillSz
//	                    缩量或直接放弃, 禁止整量重下。
//
// 查询: GET /api/v5/trade/order?instId=&clOrdId=(OKX 查单端点原生支持 clOrdId)。
// 「确定不存在」的判据只认两种硬信号: ① data 行 sCode=51603(Order does not exist,
// OKX 查无此单的原生返回, 外层 code 为 1); ② 外层 code=0 且 data 为空(查询成功但无
// 该单)。其余非 0 code / 未知 state / 空 state 一律 err(未知态), fail-closed。
func (c *Client) GetOrderByClOrdID(instID, clOrdID string) (exists bool, filled bool, accFillSz string, err error) {
	if instID == "" || clOrdID == "" {
		return false, false, "", fmt.Errorf("GetOrderByClOrdID 参数为空: instId=%q clOrdId=%q", instID, clOrdID)
	}
	if !validClOrdID(clOrdID) {
		return false, false, "", errBadClOrdID(clOrdID)
	}
	path := fmt.Sprintf("/api/v5/trade/order?instId=%s&clOrdId=%s",
		url.QueryEscape(instID), url.QueryEscape(clOrdID))
	data, qerr := c.doRequest("GET", path, nil)
	if qerr != nil {
		return false, false, "", fmt.Errorf("GetOrderByClOrdID 查询失败(状态未知): %w", qerr)
	}
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			OrdID     string `json:"ordId"`
			State     string `json:"state"`
			AccFillSz string `json:"accFillSz"`
			SCode     string `json:"sCode"`
			SMsg      string `json:"sMsg"`
		} `json:"data"`
	}
	if uerr := json.Unmarshal(data, &resp); uerr != nil {
		return false, false, "", fmt.Errorf("GetOrderByClOrdID 响应解析失败(状态未知): %v (raw=%s)", uerr, string(data))
	}
	// ① 确定不存在: data 行 sCode=51603(OKX 查无此单原生形态, 外层 code 可为 1)
	for _, d := range resp.Data {
		if d.SCode == "51603" {
			return false, false, "", nil
		}
	}
	if len(resp.Data) == 0 {
		// ② 查询成功但无该单 = 确定不存在; 外层 code 非 0 且无行 = 查询失败(未知态)
		if resp.Code == "0" {
			return false, false, "", nil
		}
		return false, false, "", fmt.Errorf("GetOrderByClOrdID 查询失败(状态未知): code=%s (raw=%s)", resp.Code, string(data))
	}
	row := resp.Data[0]
	if row.SCode != "" && row.SCode != "0" {
		return false, false, "", fmt.Errorf("GetOrderByClOrdID 查询失败(状态未知): sCode=%s sMsg=%s (raw=%s)", row.SCode, row.SMsg, string(data))
	}
	if resp.Code != "0" {
		return false, false, "", fmt.Errorf("GetOrderByClOrdID 查询失败(状态未知): code=%s (raw=%s)", resp.Code, string(data))
	}
	// 状态映射(契约钉死): state=filled→filled=true; live/partially_filled→exists=true
	// filled=false; canceled→exists=true filled=false。mmp_canceled(做市保护撤单)同 canceled。
	// 未知/空 state = 无法映射 → err(未知态), 不猜。
	switch row.State {
	case "filled":
		return true, true, row.AccFillSz, nil
	case "live", "partially_filled":
		return true, false, row.AccFillSz, nil
	case "canceled", "mmp_canceled":
		return true, false, row.AccFillSz, nil
	default:
		return false, false, "", fmt.Errorf("GetOrderByClOrdID 未知订单状态(状态未知): state=%q (raw=%s)", row.State, string(data))
	}
}

// CancelOrder 取消订单
func (c *Client) CancelOrder(instID, ordID string) (*OrderResult, error) {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] CancelOrder inst=%s", instID)
		return nil, ErrShadowNoWrite
	}
	body := map[string]string{
		"instId": instID,
		"ordId":  ordID,
	}
	data, err := c.doRequest("POST", "/api/v5/trade/cancel-order", body)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string        `json:"code"`
		Data []OrderResult `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	// [P0-A1] 双层错误码校验。
	// 51603(单不存在)/51169(无仓可减/已了结) → 幂等成功(nil): 撤单目标(单不再存活)已达成。
	// 51400(已成交/已撤/不存在)【不吞】: 它可能意味着订单其实已成交, trade/executor 依赖
	// strings.Contains(err, "51400") 走查 fills 确认后再挂 OCO(KAITO 8/19 实证: 吞成
	// "已撤"→幽灵删除→看门狗误杀/裸奔), 故保留错误返回。
	if err := checkOrderResp(data, "撤单", "51603", "51169"); err != nil {
		return nil, err
	}
	return &resp.Data[0], nil
}

// GetOrderState 查询单笔订单状态（用于 maker 外侧挂单超时撤单判断）。
// 返回 OKX 订单 state 字段：live=未成交 / filled=已成交 / canceled=已撤销 / partially_filled=部分成交。
// [P1-④] 同时返回成交明细: accFillSz=累计成交张数, avgPx=成交均价(未成交为空串→0)。
// maker 超时撤单后确认「实际成交多少/什么均价」不再只能拉 /trade/fills 反推。
// 注意: 返回值由 (state, err) 扩为 (state, accFillSz, avgPx, err) —— 调用方需同步改
// 为 state, accFillSz, avgPx, err := ...(不需要明细处用 _ 占位)。
func (c *Client) GetOrderState(instID, ordID string) (string, float64, float64, error) {
	path := fmt.Sprintf("/api/v5/trade/order?instId=%s&ordId=%s", instID, ordID)
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return "", 0, 0, err
	}
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			State     string          `json:"state"`
			AccFillSz json.RawMessage `json:"accFillSz"`
			AvgPx     json.RawMessage `json:"avgPx"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", 0, 0, err
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return "", 0, 0, fmt.Errorf("OKX API error: %s", string(data))
	}
	// OKX 数值字段串/裸 number 漂移, 用 parseFlex; avgPx 未成交时为 "" → 0
	return resp.Data[0].State, parseFlex(resp.Data[0].AccFillSz), parseFlex(resp.Data[0].AvgPx), nil
}

// PlaceTriggerOrder 单向止损单（不含止盈）
//
//	[2026-10-21 IRYS事故·勿再直连] OKX 拒 trigger+reduceOnly: sCode 51205 "Reduce Only is not available"
//	(实测4/4必败; 同端点 ordType=oco 带 reduceOnly 正常)。保护单场景禁止走本路径 ——
//	trade 层已改为极远TP占位+双腿OCO(placeholderTP), 本函数仅留档。
//	若将来必须用: 先实弹验证该账户/模式下 trigger 是否收 reduceOnly, 再决定去掉 reduceOnly 的残余风险
//	(净仓模式下仓位消失后触发会反向开仓, 比裸奔更糟, 不接受)。
//
// 【2026-10-21 P0-3 硬阻断】警示注释挡不住调用: 本函数开头直接返回错误, 不发任何请求。
// 任何再踩此路径的调用都会立刻拿到 "51205死路禁止调用" 错误并留痕 logError,
// 而不是又一次 51205 拒单后裸奔。函数保留(不删)以容忍仍引用它的代码编译通过;
// 保护单一律走 PlaceAlgoOrder(双腿 OCO + 极远TP占位)。
//
// 【2026-08-19 Fix】OKX API 字段名修正（历史留档, 已被硬阻断不再生效）：
// trigger 单的正确字段名是 triggerPx / orderPx，不是 slTriggerPx / slOrdPx。
// slTriggerPx / slOrdPx 只用于 oco (ordType=oco)。
// 旧代码传错字段名 → OKX 找不到 triggerPx → 返回 51000 "Parameter triggerPx error"。
func (c *Client) PlaceTriggerOrder(instID, side, posSide, sz, slTriggerPx, slOrdPx string) (*AlgoOrderResult, error) {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] PlaceTriggerOrder inst=%s", instID)
		return nil, ErrShadowNoWrite
	}
	// [2026-10-21 P0-3 硬阻断] 51205 死路: trigger+reduceOnly 必被 OKX 拒(实测4/4),
	// 留档函数禁止再被调用。返回错误而非 panic: 调用方按失败路径处理即可, 不得带崩引擎。
	logError("client", "[okx][P0-3] PlaceTriggerOrder 被硬阻断(51205死路禁止调用): %s %s %s sz=%s", instID, side, posSide, sz)
	return nil, fmt.Errorf("51205死路禁止调用: PlaceTriggerOrder(trigger+reduceOnly) 必被OKX拒(sCode 51205), 保护单走 PlaceAlgoOrder 双腿OCO(极远TP占位); 本函数仅留档")
}

// PlaceAlgoOrder OCO止损止盈单
func (c *Client) PlaceAlgoOrder(instID, side, posSide, sz, tpTriggerPx, tpOrdPx, slTriggerPx, slOrdPx string) (*AlgoOrderResult, error) {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] PlaceAlgoOrder inst=%s", instID)
		return nil, ErrShadowNoWrite
	}
	body := map[string]string{
		"instId":      instID,
		"tdMode":      "isolated",
		"side":        side,
		"posSide":     posSide,
		"ordType":     "oco",
		"sz":          sz,
		"tpTriggerPx": tpTriggerPx,
		"tpOrdPx":     tpOrdPx,
		"slTriggerPx": slTriggerPx,
		"slOrdPx":     slOrdPx,
		// [2026-10-11 防扫针] SL触发=标记价(防单交易所扎针, 与强平同基准, 见 PlaceTriggerOrder 注);
		//   TP触发显式钉 last(OKX默认值, 显式防漂移): 止盈吃针是提前锁利, 无痛, 不动。
		"slTriggerPxType": "mark",
		"tpTriggerPxType": "last",
		"stpMode":         "cancel_taker",
		// [P1-②] 保护单必须 reduce-only(同 PlaceTriggerOrder): 触发只减仓不开新仓,
		// 净仓模式下仓位没了再触发 OCO 不会反向开仓。
		"reduceOnly": "true",
		// [审计#45] 算法单同样带幂等键
		"clOrdId": newClOrdID(),
	}
	tagBody(body)
	data, err := c.doRequest("POST", "/api/v5/trade/order-algo", body)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string            `json:"code"`
		Data []AlgoOrderResult `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	// [P0-A1] 双层错误码: code=0 只是受理, 拒单成败看 data[0].sCode
	if err := checkOrderResp(data, "保护单(oco)"); err != nil {
		return nil, err
	}
	return &resp.Data[0], nil
}

// CancelAlgos 取消OCO单
func (c *Client) CancelAlgos(algoID, instID string) error {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] CancelAlgos inst=%s", instID)
		return ErrShadowNoWrite
	}
	body := []map[string]string{
		{"instId": instID, "algoId": algoID},
	}
	data, err := c.doRequest("POST", "/api/v5/trade/cancel-algos", body)
	if err != nil {
		return err
	}
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			AlgoID string `json:"algoId"`
			SCode  string `json:"sCode"`
			SMsg   string `json:"sMsg"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return err
	}
	if resp.Code != "0" {
		return fmt.Errorf("OKX API error: %s", string(data))
	}
	// [审计#23] 双层错误码: 外层 code=0 仍要看 data[].sCode
	for _, d := range resp.Data {
		if d.SCode != "" && d.SCode != "0" {
			// [P1-①] 51169(无仓可减/OCO 已触发) = 正常: 撤单目标(单不再存活)天然达成,
			// 按幂等成功返回 nil(见 ErrAlgoAlreadyDone 注释)。否则启动对账/平仓清理
			// 会把已触发的 OCO 永远当失败重试。其余 sCode(含 51400)保留【原错误串格式】,
			// 旧 strings.Contains(err, "51400") 等分支语义不变。
			if d.SCode == "51169" {
				logInfo("client", "[okx][P1-①] CancelAlgos algoId=%s sCode=51169(OCO已触发/已了结), 幂等成功: %s", d.AlgoID, d.SMsg)
				return nil
			}
			return fmt.Errorf("CancelAlgos 被拒 algoId=%s sCode=%s sMsg=%s", d.AlgoID, d.SCode, d.SMsg)
		}
	}
	return nil
}

// GetPendingAlgos 获取挂起的OCO单（[审计#22] 按分页拉全量）
func (c *Client) GetPendingAlgos(instID, ordType string) ([]map[string]interface{}, error) {
	all := make([]map[string]interface{}, 0, 8)
	after := ""
	for page := 0; page < 20; page++ {
		path := fmt.Sprintf("/api/v5/trade/orders-algo-pending?instType=SWAP&instId=%s&ordType=%s&limit=100", instID, ordType)
		if after != "" {
			path += "&after=" + after
		}
		data, err := c.doRequest("GET", path, nil)
		if err != nil {
			// [P2-②] 翻页失败返回 err(fail-closed), 不返回半份列表:
			//   半份会让防重检查/平仓清理按残缺名单行动(重复挂单/漏撤孤儿止损)。
			logError("client", "[okx][审计#22] GetPendingAlgos %s %s 翻页第%d页失败(已拉%d条, 丢弃): %v", instID, ordType, page+1, len(all), err)
			return nil, fmt.Errorf("GetPendingAlgos 翻页第%d页失败(不返回半份): %w", page+1, err)
		}
		var resp struct {
			Code string                   `json:"code"`
			Data []map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, err
		}
		if resp.Code != "0" {
			return nil, fmt.Errorf("OKX API error: %s", string(data))
		}
		if len(resp.Data) == 0 {
			break
		}
		all = append(all, resp.Data...)
		if len(resp.Data) < 100 {
			break
		}
		// 用最后一条的 algoId 作 after 游标
		if v, ok := resp.Data[len(resp.Data)-1]["algoId"].(string); ok && v != "" {
			after = v
		} else {
			break
		}
	}
	return all, nil
}

// GetPendingProtectAlgos 获取挂起的保护单（oco + conditional 两类合并）。
//
// 【2026-08-19 Fix】TP=999（不挂止盈）场景挂的是 conditional 单向止损单，
// 而 OKX orders-algo-pending 的 ordType 一次只能查一种类型。
// 若只查 "oco"：防重检查查不到已挂的 conditional → 重复挂止损；
// 平仓清理撤不到 → 孤儿止损单残留（net 模式下触发会反向开仓）。
// 两类都查、合并返回。[P1-③] 任一类查询失败即整体返回 err(fail-closed):
// 旧实现单类失败静默返回【半份列表】→ 防重检查误判"没挂保护单"重复挂单、
// 平仓清理漏撤失败那类 → 孤儿止损残留(net 模式触发会反向开仓)。
// 调用方拿到 err 会跳过本轮(宁可漏一轮检查, 不按残缺名单行动)。
func (c *Client) GetPendingProtectAlgos(instID string) ([]map[string]interface{}, error) {
	oco, err1 := c.GetPendingAlgos(instID, "oco")
	if err1 != nil {
		return nil, fmt.Errorf("GetPendingProtectAlgos %s oco 查询失败: %w", instID, err1)
	}
	cond, err2 := c.GetPendingAlgos(instID, "conditional")
	if err2 != nil {
		return nil, fmt.Errorf("GetPendingProtectAlgos %s conditional 查询失败: %w", instID, err2)
	}
	return append(oco, cond...), nil
}

// GetAlgoHistory 查询 algo 单历史（orders-algo-history），看被撤/触发的真实状态。
// [2026-09-27] 诊断用: 引擎日志「已挂+确认」只代表下单 API 返回 algoId，
// 不代表单子后来没被交易所撤掉（如股票永续结算时段自动撤、保证金模式变更撤）。
func (c *Client) GetAlgoHistory(instID, ordType string) ([]map[string]interface{}, error) {
	// [2026-09-27 实测] 该端点必须带 state 或 algoId (OKX code 50015)。
	// state: effective=已触发, canceled=已撤, dead=失效。全查合并。
	all := make([]map[string]interface{}, 0)
	for _, st := range []string{"effective", "canceled", "dead"} {
		path := fmt.Sprintf("/api/v5/trade/orders-algo-history?instType=SWAP&instId=%s&ordType=%s&state=%s&limit=50", instID, ordType, st)
		data, err := c.doRequest("GET", path, nil)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Code string                   `json:"code"`
			Data []map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, err
		}
		if resp.Code != "0" {
			return nil, fmt.Errorf("OKX API error: %s", string(data))
		}
		all = append(all, resp.Data...)
	}
	return all, nil
}

// GetAllPendingProtectAlgos 一次调用获取全部 SWAP 合约的挂起保护单（oco + conditional）。
// [2026-09-16 Fix] 替代原来逐币 463 次 API 调用的 GetPendingProtectAlgos 循环。
// 不传 instId → OKX 返回所有合约的挂起 algo 单。
func (c *Client) GetAllPendingProtectAlgos() ([]map[string]interface{}, error) {
	path1 := "/api/v5/trade/orders-algo-pending?instType=SWAP&ordType=oco"
	path2 := "/api/v5/trade/orders-algo-pending?instType=SWAP&ordType=conditional"
	// [P1-③] 任一类失败即整体报错(fail-closed), 不再返回半份列表
	oco, err1 := c.getAllPendingAlgosByPath(path1)
	if err1 != nil {
		return nil, fmt.Errorf("GetAllPendingProtectAlgos oco 查询失败: %w", err1)
	}
	cond, err2 := c.getAllPendingAlgosByPath(path2)
	if err2 != nil {
		return nil, fmt.Errorf("GetAllPendingProtectAlgos conditional 查询失败: %w", err2)
	}
	return append(oco, cond...), nil
}

func (c *Client) getAllPendingAlgosByPath(path string) ([]map[string]interface{}, error) {
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string                   `json:"code"`
		Data []map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return resp.Data, nil
}

// GetFills 获取成交记录
// [2026-09-28] limit 改可选参数(默认10, 上限100): 反推真实开仓时刻需要拉到
// 开仓那笔成交, 10 条经常被后续成交挤出窗口。老调用方签名不变。
// [P2-④] 按订单精确过滤用 GetFillsByOrder(ordId/clOrdId), 本签名保持兼容。
func (c *Client) GetFills(instID string, limit ...int) ([]Fill, error) {
	return c.GetFillsByOrder(instID, "", "", limit...)
}

// GetFillsByOrder [P2-④] 成交记录 + 可选 ordId/clOrdId 过滤(空串=不过滤)。
// 过滤参数交 OKX 服务端(fills 端点原生支持), 避免客户端拉一屏再筛漏成交。
func (c *Client) GetFillsByOrder(instID, ordID, clOrdID string, limit ...int) ([]Fill, error) {
	n := 10
	if len(limit) > 0 && limit[0] > 0 {
		n = limit[0]
		if n > 100 {
			n = 100
		}
	}
	path := fmt.Sprintf("/api/v5/trade/fills?instType=SWAP&instId=%s&limit=%d", instID, n)
	if ordID != "" {
		path += "&ordId=" + url.QueryEscape(ordID)
	}
	if clOrdID != "" {
		path += "&clOrdId=" + url.QueryEscape(clOrdID)
	}
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string `json:"code"`
		Data []Fill `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return resp.Data, nil
}

// PosHistory [2026-11-21] OKX /account/positions-history 的一条已平仓位（唯一真账）。
//
// 用途：平仓后 fills 尚未落库（实测平仓后 1-2 秒查 fills 会返回空）时，用它按
// openAvgPx 锚定本仓、补真实平仓均价与已实现盈亏，避免落 PENDING_RECONCILE 占位行。
// 11-21 三笔（AT/DATA/SAPIEN，合计 +9.17U）就是这么漏账的。
type PosHistory struct {
	InstID      string
	PosID       string
	Direction   string // long / short
	OpenAvgPx   float64
	CloseAvgPx  float64
	RealizedPnl float64 // 含费净盈亏 USDT
	Fee         float64
	FundingFee  float64
	CTimeMs     int64
	UTimeMs     int64
}

// GetPositionsHistory 查已平仓位（instID 空=全市场）。
//
// 与 trade.OKXAPI.FetchPositionsHistory 同源不同壳：后者由 config 自建实例、供 24h 对账用；
// 这里挂在引擎 Client 上供平仓当场补价，Executor 因此不需要知道 config.json 路径。
func (c *Client) GetPositionsHistory(instID string, limit int) ([]PosHistory, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	path := fmt.Sprintf("/api/v5/account/positions-history?instType=SWAP&limit=%d", limit)
	if instID != "" {
		path += "&instId=" + url.QueryEscape(instID)
	}
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			InstID      string `json:"instId"`
			PosID       string `json:"posId"`
			Direction   string `json:"direction"`
			OpenAvgPx   string `json:"openAvgPx"`
			CloseAvgPx  string `json:"closeAvgPx"`
			RealizedPnl string `json:"realizedPnl"`
			Fee         string `json:"fee"`
			FundingFee  string `json:"fundingFee"`
			CTime       string `json:"cTime"`
			UTime       string `json:"uTime"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	f := func(s string) float64 { v, _ := strconv.ParseFloat(s, 64); return v }
	i64 := func(s string) int64 { v, _ := strconv.ParseInt(s, 10, 64); return v }
	out := make([]PosHistory, 0, len(resp.Data))
	for _, d := range resp.Data {
		out = append(out, PosHistory{
			InstID: d.InstID, PosID: d.PosID, Direction: d.Direction,
			OpenAvgPx: f(d.OpenAvgPx), CloseAvgPx: f(d.CloseAvgPx),
			RealizedPnl: f(d.RealizedPnl), Fee: f(d.Fee), FundingFee: f(d.FundingFee),
			CTimeMs: i64(d.CTime), UTimeMs: i64(d.UTime),
		})
	}
	return out, nil
}

// ErrSetLeverageNoData [2026-10-11 F组②] set-leverage 外层 code=0 但 data 为空。
// set-leverage 正常一定回一条明细；空 data = 响应结构变化/被中间层改写，杠杆到底
// 设没设上根本无法确认。旧实现按成功放行（fail-open）：杠杆没设上却继续按新杠杆算
// 张数下单 → 保证金敞口对不上 / 直接吃 51008。改为报错拒收，由调用方决定重试或
// 放弃（trade/executor 对非 59102 错误重试 2 次后终止开仓 = fail-closed）。
// 错误串不得携带 "59102"，否则会误触发 executor 的降档链。
var ErrSetLeverageNoData = errors.New("set-leverage 响应 data 为空(无法确认杠杆已设置)")

// setLeverageRespError 解析 set-leverage 的返回，判断到底成功没有。
//
// 拆成纯函数是为了能脱离网络做单测（doRequest 要真打交易所）。
//
// 为什么要看两层：OKX 账户类接口会出现「外层 code=0、明细 sCode≠0」。
// 只看外层 code 就把"杠杆没设上"当成成功，后果有两层：
//  1. 59102（杠杆超限）识别不出来 → executor 的降档链不触发 → 直接下单
//     报 51008（保证金不足），整笔开仓白跑一趟；
//  2. 更坏的：按上一次的杠杆成交，但张数是按新杠杆算出来的，保证金敞口对不上。
// 所以错误串里必须原样带上 sCode —— executor 依赖 strings.Contains(err, "59102")
// 来决定是否降档。
//
// [2026-10-11 F组②] data 为空且 code=0 也不再按成功放行（原 fail-open 已废止）：
// 无法确认杠杆真设置上了，返回 ErrSetLeverageNoData 交调用方 fail-closed 处理。
func setLeverageRespError(data []byte) error {
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			SCode string `json:"sCode"`
			SMsg  string `json:"sMsg"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return err
	}
	if resp.Code != "0" {
		return fmt.Errorf("OKX API error: %s", string(data))
	}
	if len(resp.Data) == 0 {
		logWarn("client", "[okx][F组②] set-leverage code=0 但 data 为空，无法确认杠杆已设置: %.200s", string(data))
		return fmt.Errorf("%w: raw=%.300s", ErrSetLeverageNoData, string(data))
	}
	for _, d := range resp.Data {
		if d.SCode != "" && d.SCode != "0" {
			return fmt.Errorf("OKX set-leverage 明细失败: sCode=%s sMsg=%s (raw=%s)",
				d.SCode, d.SMsg, string(data))
		}
	}
	return nil
}

// SetLeverage 设置杠杆
func (c *Client) SetLeverage(instID, lever, mgnMode string) error {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] SetLeverage inst=%s", instID)
		return ErrShadowNoWrite
	}
	body := map[string]string{
		"instId":  instID,
		"lever":   lever,
		"mgnMode": mgnMode,
	}
	data, err := c.doRequest("POST", "/api/v5/account/set-leverage", body)
	if err != nil {
		return err
	}
	return setLeverageRespError(data)
}

// AddPositionMargin [2026-10-11 铁律] 逐仓加保证金(把强平线推远, 保障宽止损不被强平抢跑)。
//
//	POST /api/v5/account/position/margin-balance  {instId, posSide, type:"add", amt}
//	posSide: 账户 net_mode → "net"; amt 为 USDT 数量(字符串)。
//	双层错误码校验(code + data[0].sCode, 审计#sCode教训)。
func (c *Client) AddPositionMargin(instID string, amt float64) error {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] AddPositionMargin inst=%s", instID)
		return ErrShadowNoWrite
	}
	if amt <= 0 {
		return fmt.Errorf("AddPositionMargin amt<=0: %g", amt)
	}
	body := map[string]string{
		"instId":  instID,
		"posSide": "net",
		"type":    "add",
		"amt":     strconv.FormatFloat(amt, 'f', -1, 64),
	}
	data, err := c.doRequest("POST", "/api/v5/account/position/margin-balance", body)
	if err != nil {
		return err
	}
	var resp struct {
		Code string                   `json:"code"`
		Msg  string                   `json:"msg"`
		Data []map[string]interface{} `json:"data"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return fmt.Errorf("AddPositionMargin 响应解析失败: %.200s", string(data))
	}
	if resp.Code != "0" {
		return fmt.Errorf("AddPositionMargin 失败 code=%s msg=%s", resp.Code, resp.Msg)
	}
	if len(resp.Data) > 0 {
		if sc, _ := resp.Data[0]["sCode"].(string); sc != "" && sc != "0" {
			sm, _ := resp.Data[0]["sMsg"].(string)
			return fmt.Errorf("AddPositionMargin 业务失败 sCode=%s sMsg=%s", sc, sm)
		}
	}
	return nil
}

// ClosePosition 平仓（sz为空时全量平仓，否则指定数量）
func (c *Client) ClosePosition(instID, mgnMode, posSide string, sz ...string) error {
	if shadowNoWrite.Load() {
		logWarn("okx", "[影子·禁写] ClosePosition inst=%s", instID)
		return ErrShadowNoWrite
	}
	body := map[string]string{
		"instId":  instID,
		"mgnMode": mgnMode,
	}
	if posSide != "" {
		body["posSide"] = posSide
	}
	if len(sz) > 0 && sz[0] != "" {
		body["sz"] = sz[0]
	}
	tagBody(body)
	data, err := c.doRequest("POST", "/api/v5/trade/close-position", body)
	if err != nil {
		return err
	}
	// [P0-A1] close-position 同样是双层错误码(data[0].sCode): 只看外层 code=0 会把
	// 被拒的平仓(51115有挂单/51108超市价限额/51023仓位不存在等)当成功 → 调用方删
	// 本地记录 → 裸奔。错误串保留 sCode/sMsg, 旧 strings.Contains("51115"/"51108"/
	// "51023") 分支(拆单平仓/查fills)继续可用。
	return checkClosePositionResp(data, instID)
}

// checkClosePositionResp 专用于 /trade/close-position 的响应判定。
//
// [2026-11-19 P0] 该接口的 data 行**不返回 sCode**（与 place-order 的双层错误码不同）。
// 旧实现复用 checkOrderResp 的"sCode 为空=格式异常=失败"规则，把**成功的市价平仓判成失败**：
//   实测 11-19 一天 4 次（CAP×1 / UVXY×3），随后走「对账确认已平 → 删本地 →
//   下一轮同步把延迟仓位导成幽灵仓 → 给幽灵仓挂 OCO → 再删本地」，
//   挂出去的 OCO 再没人撤，交易所留下无仓可保的孤儿单（CAP algoId 4113346454597009408）。
//
// 判定规则（宁可判失败也不误判成功，但不再要求 sCode 必须存在）：
//   code != "0"                    → 失败（外层已拒）
//   data 为空                       → 失败（无从确认）
//   行内 sCode 存在且 != "0"        → 失败（逐行拒单原因保留）
//   行内 instId 与请求不一致         → 失败（防串行/串币误判）
//   其余（含缺 sCode）              → 成功
func checkClosePositionResp(data []byte, instID string) error {
	var resp struct {
		Code string `json:"code"`
		Msg  string `json:"msg"`
		Data []struct {
			InstID string `json:"instId"`
			SCode  string `json:"sCode"`
			SMsg   string `json:"sMsg"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("平仓响应解析失败: %v (raw=%s)", err, string(data))
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return fmt.Errorf("OKX API error: %s", string(data))
	}
	for _, d := range resp.Data {
		if d.SCode != "" && d.SCode != "0" {
			return fmt.Errorf("平仓被拒: sCode=%s sMsg=%s (raw=%s)", d.SCode, d.SMsg, string(data))
		}
		if instID != "" && d.InstID != "" && d.InstID != instID {
			return fmt.Errorf("平仓响应instId不匹配: want=%s got=%s (raw=%s)", instID, d.InstID, string(data))
		}
	}
	return nil
}

// parseFloat 安全解析interface{}为float64
func parseFloat(v interface{}) float64 {
	switch val := v.(type) {
	case float64:
		return val
	case string:
		var f float64
		if n, err := fmt.Sscanf(val, "%f", &f); err != nil || n == 0 {
			// [审计#50] 不再静默吞解析错误
			logError("client", "[okx][审计#50] parseFloat 解析失败: %q", val)
			return 0
		}
		return f
	case nil:
		return 0
	default:
		// [审计#50] 未知类型记日志
		logInfo("client", "[okx][审计#50] parseFloat 未知类型 %T: %v", v, v)
		return 0
	}
}

// GetTickerPrice 获取单个币种最新价格（REST兜底）
// GetTickersBatch 一次拉全量 SWAP ticker(1 次公共请求), map key=裸名(与价格地图一致)。
// [2026-09-29 P0] 替代逐币 ticker 60 连发 — 连发打爆公共限速桶(20/2s)导致兜底大面积失败。
// GetChg24h 批量拉全部 SWAP 的 24h 涨跌幅% (symbol -> (last/open24h-1)*100)。
// [10-07 night_mom24 门] 夜段拉盘币禁空: 数据源=ticker 自带 open24h, 零状态。
func (c *Client) GetChg24h() (map[string]float64, error) {
	out := make(map[string]float64, 512)
	d, err := c.doPublicRequest("/api/v5/market/tickers?instType=SWAP")
	if err != nil {
		return out, err
	}
	var parsed struct {
		Code string `json:"code"`
		Data []struct {
			InstID  string `json:"instId"`
			Last    string `json:"last"`
			Open24h string `json:"open24h"`
		} `json:"data"`
	}
	if err := json.Unmarshal(d, &parsed); err != nil {
		return out, err
	}
	// [P1-⑥] 校验外层 code: 旧实现不看 code, 错误响应(data 空/残缺)被当空涨跌图
	// 返回 nil → 调用方(夜段拉盘币禁空门等)拿空数据误放行/误判。code≠0 一律返 err。
	if parsed.Code != "0" {
		return out, fmt.Errorf("GetChg24h OKX API error code=%s: %s", parsed.Code, string(d))
	}
	for _, row := range parsed.Data {
		last, e1 := strconv.ParseFloat(row.Last, 64)
		open, e2 := strconv.ParseFloat(row.Open24h, 64)
		if e1 != nil || e2 != nil || open <= 0 {
			continue
		}
		out[row.InstID] = (last/open - 1) * 100
	}
	return out, nil
}

func (c *Client) GetTickersBatch() (map[string]float64, error) {
	data, err := c.doPublicRequest("/api/v5/market/tickers?instType=SWAP")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			InstId string `json:"instId"`
			Last   string `json:"last"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return nil, fmt.Errorf("tickers batch error code=%s n=%d", resp.Code, len(resp.Data))
	}
	m := make(map[string]float64, len(resp.Data))
	for _, d := range resp.Data {
		var px float64
		fmt.Sscanf(d.Last, "%f", &px)
		if px > 0 {
			m[strings.TrimSuffix(d.InstId, "-SWAP")] = px
		}
	}
	return m, nil
}

func (c *Client) GetTickerPrice(instID string) (float64, error) {
	// [2026-09-29 P0] 价格地图 key 是裸名(ws TrimSuffix), 直接拼 instId 会:
	//   ①无现货对的币 → OKX 查无此 instId → "ticker error"(实测 36/60 失败)
	//   ②有现货对的币 → 查回现货价(错误价格源, "+37%"老事故根因)
	//   归一化为 SWAP 永久修复; 传全名不变.
	if instID != "" && !strings.HasSuffix(instID, "-SWAP") {
		instID += "-SWAP"
	}
	// [审计#20] 公开行情走公开限速桶，不占私有配额
	data, err := c.doPublicRequest("/api/v5/market/ticker?instId=" + instID)
	if err != nil {
		return 0, err
	}
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			Last string `json:"last"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return 0, err
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return 0, fmt.Errorf("ticker error")
	}
	var price float64
	fmt.Sscanf(resp.Data[0].Last, "%f", &price)
	// [审计#20] 拒绝 0 价/解析失败
	if !(price > 0) {
		return 0, fmt.Errorf("ticker %s 无效价格: %q", instID, resp.Data[0].Last)
	}
	return price, nil
}
