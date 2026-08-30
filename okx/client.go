package okx

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/proxy"
)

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
		TLSClientConfig:   &tls.Config{NextProtos: []string{"http/1.1"}},
		MaxIdleConns:        200,
		MaxIdleConnsPerHost: 100,
		MaxConnsPerHost:     200,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if proxyURL != "" {
		proxyParsed, perr := url.Parse(proxyURL)
		if perr != nil {
			log.Printf("[OKX] 代理URL解析失败: %s err=%v", proxyURL, perr)
		} else {
			switch proxyParsed.Scheme {
			case "socks5", "socks5h":
				socksDialer, derr := proxy.SOCKS5("tcp", proxyParsed.Host, nil, proxy.Direct)
				if derr == nil {
					transport.Proxy = nil
					transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
						return socksDialer.Dial(network, addr)
					}
				} else {
					log.Printf("[OKX] SOCKS5代理初始化失败(%v)，降级直连", derr)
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
	// 扫描421币时公开行情请求量极大，若与交易类共用令牌桶会把 SyncFromOKX/SyncBalance 饿死
	// → 手动平仓后引擎内存清不掉（幽灵持仓）。三档隔离后同步类永远能在 ~100ms 内拿到令牌。
	// 公开桶突发容量从10降到2：OKX公开接口限速20次/2秒，原配置桶满瞬间突发10个+后续20个=30>20
	// 必触发50011。改容量2+间隔120ms后2秒窗口最多发 2+16=18<20，根治限流。
	rateCh := make(chan struct{}, 10)
	syncCh := make(chan struct{}, 10)
	publicCh := make(chan struct{}, 2)
	startBucket := func(ch chan struct{}, interval time.Duration) {
		go func() {
			for {
				time.Sleep(interval)
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		}()
	}
	startBucket(rateCh, 100*time.Millisecond)
	startBucket(syncCh, 100*time.Millisecond)
	startBucket(publicCh, 120*time.Millisecond)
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
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   10 * time.Second,
		},
	}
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

// doRequest 发送私有API请求
func (c *Client) doRequest(method, path string, body interface{}) ([]byte, error) {
	// 全局限流：等待令牌（最多3秒超时，超时返回错误）
	select {
	case <-c.rateLimit:
	case <-time.After(3 * time.Second):
		return nil, fmt.Errorf("限流器超时: 等待3秒未获取令牌，拒绝请求")
	}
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
			lastErr = fmt.Errorf("OKX HTTP %d (path=%s)", resp.StatusCode, path)
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		if len(data) > 0 && (data[0] == '<' || bytes.HasPrefix(bytes.TrimSpace(data), []byte("<!"))) {
			lastErr = fmt.Errorf("OKX返回非JSON响应(疑似代理/网关HTML错误页, %d字节, path=%s)", len(data), path)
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
	select {
	case <-c.syncLimit:
	case <-time.After(3 * time.Second):
		return nil, fmt.Errorf("限流器超时(同步): 等待3秒未获取令牌，拒绝请求")
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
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
	select {
	case <-c.publicLimit:
	case <-time.After(3 * time.Second):
		return nil, fmt.Errorf("限流器超时(公开): 等待3秒未获取令牌，拒绝请求")
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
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
		return ent.insts, nil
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
			break // 解析失败，终止翻页，避免重复拉同一页
		}
		if len(outer.Data) < 100 {
			break
		}
	}

	instruments := parseInstruments(allData)
	if len(instruments) > 0 {
		c.instMu.Lock()
		if c.instCache == nil {
			c.instCache = make(map[instKey]instEntry, 2)
		}
		c.instCache[key] = instEntry{insts: instruments, at: time.Now()}
		c.instMu.Unlock()
		return instruments, nil
	}
	// 全失败, 回退旧缓存
	if hit {
		return ent.insts, nil
	}
	return nil, fmt.Errorf("instrumentsFor %s demo=%v: 拉取失败且无缓存", instType, demo)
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
		log.Printf("[OKX] GetInstruments: 跳过%d个解析失败的合约", skipped)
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

// GetMMR 查该合约 tier1 的维持保证金率（带1小时缓存）。
//
// 强平距离 = 1/杠杆 - mmr。各币 mmr 差异极大（实测 BTC 0.4%、多数山寨 1%、
// BOME/CRWV 2%、个别 5%），硬编码会让强平线算错几个百分点，
// 直接导致止损单挂在强平线外面 = 形同虚设。
// 查不到返回 0.02（保守偏大，宁可止损更紧也别被强平）。
func (c *Client) GetMMR(instID string) float64 {
	c.mmrMu.RLock()
	if v, ok := c.mmrCache[instID]; ok {
		if t, ok2 := c.mmrAt[instID]; ok2 && time.Since(t) < 1*time.Hour {
			c.mmrMu.RUnlock()
			return v
		}
	}
	c.mmrMu.RUnlock()

	uly := strings.TrimSuffix(instID, "-SWAP")
	path := fmt.Sprintf("/api/v5/public/position-tiers?instType=SWAP&tdMode=isolated&uly=%s", uly)
	mmr := 0.02
	if data, err := c.doPublicRequest(path); err == nil {
		var resp struct {
			Code string                   `json:"code"`
			Data []map[string]interface{} `json:"data"`
		}
		if json.Unmarshal(data, &resp) == nil && resp.Code == "0" && len(resp.Data) > 0 {
			if v := getFloat(resp.Data[0], "mmr"); v > 0 {
				mmr = v
			}
		}
	}
	c.mmrMu.Lock()
	c.mmrCache[instID] = mmr
	c.mmrAt[instID] = time.Now()
	c.mmrMu.Unlock()
	return mmr
}

// GetCandles 获取K线数据
func (c *Client) GetCandles(instID, bar string, limit int) ([]Candle, error) {
	path := fmt.Sprintf("/api/v5/market/candles?instId=%s&bar=%s&limit=%d", instID, bar, limit)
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
		candles = append(candles, Candle{
			Ts:     int64(parseFloat(item[0])),
			Open:   parseFloat(item[1]),
			High:   parseFloat(item[2]),
			Low:    parseFloat(item[3]),
			Close:  parseFloat(item[4]),
			Volume: parseFloat(item[5]),
		})
	}
	// OKX返回倒序，反转
	for i, j := 0, len(candles)-1; i < j; i, j = i+1, j-1 {
		candles[i], candles[j] = candles[j], candles[i]
	}
	return candles, nil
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

// GetPendingOrders 获取挂单数量
// GetPendingLimitOrders 获取pending限价单详情
// Transfer 资金划转
func (c *Client) Transfer(ccy, amount, from, to string) error {
	path := "/api/v5/asset/transfer"
	body := map[string]string{"ccy": ccy, "amt": amount, "from": from, "to": to}
	_, err := c.doRequest("POST", path, body)
	return err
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
	path := fmt.Sprintf("/api/v5/public/funding-rate?instId=%s&limit=1", instID)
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
func (c *Client) GetPositions(instType string) ([]Position, error) {
	path := fmt.Sprintf("/api/v5/account/positions?instType=%s", instType)
	data, err := c.doSyncRequest("GET", path)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code string     `json:"code"`
		Data []Position `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "0" {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return resp.Data, nil
}

// PlaceOrder 限价单下单
func (c *Client) PlaceOrder(instID, side, posSide, ordType, sz, px string) (*OrderResult, error) {
	return c.placeOrder(instID, side, posSide, ordType, sz, px, false)
}

// PlaceOrderReduceOnly 带reduceOnly的下单（平仓专用）。
// [2026-08-19 修复P0-2] net模式下不带reduceOnly的平仓方向限价单需要占用新保证金，
// 满仓(isolated全锁死)时可用余额趋零 → 平仓单必然51008(8/19 14:44起CRO实证，
// 循环到停机都挂不出)。reduceOnly=true的平仓单不占用新保证金。
func (c *Client) PlaceOrderReduceOnly(instID, side, ordType, sz, px string) (*OrderResult, error) {
	return c.placeOrder(instID, side, "", ordType, sz, px, true)
}

func (c *Client) placeOrder(instID, side, posSide, ordType, sz, px string, reduceOnly bool) (*OrderResult, error) {
	body := map[string]string{
		"instId":  instID,
		"tdMode":  "isolated",
		"side":    side,
		"posSide": posSide,
		"ordType": ordType,
		"sz":      sz,
	}
	if reduceOnly {
		body["reduceOnly"] = "true"
	}
	if px != "" {
		body["px"] = px
	}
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
	if resp.Code != "0" || len(resp.Data) == 0 {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return &resp.Data[0], nil
}

// CancelOrder 取消订单
func (c *Client) CancelOrder(instID, ordID string) (*OrderResult, error) {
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
	if resp.Code != "0" || len(resp.Data) == 0 {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return &resp.Data[0], nil
}

// GetOrderState 查询单笔订单状态（用于 maker 外侧挂单超时撤单判断）。
// 返回 OKX 订单 state 字段：live=未成交 / filled=已成交 / canceled=已撤销 / partially_filled=部分成交。
func (c *Client) GetOrderState(instID, ordID string) (string, error) {
	path := fmt.Sprintf("/api/v5/trade/order?instId=%s&ordId=%s", instID, ordID)
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		Code string `json:"code"`
		Data []struct {
			State string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", err
	}
	if resp.Code != "0" || len(resp.Data) == 0 {
		return "", fmt.Errorf("OKX API error: %s", string(data))
	}
	return resp.Data[0].State, nil
}

// PlaceTriggerOrder 单向止损单（不含止盈）
//
// 【2026-08-19 Fix】OKX API 字段名修正：
// trigger 单的正确字段名是 triggerPx / orderPx，不是 slTriggerPx / slOrdPx。
// slTriggerPx / slOrdPx 只用于 oco (ordType=oco)。
// 旧代码传错字段名 → OKX 找不到 triggerPx → 返回 51000 "Parameter triggerPx error"。
func (c *Client) PlaceTriggerOrder(instID, side, posSide, sz, slTriggerPx, slOrdPx string) (*AlgoOrderResult, error) {
	body := map[string]string{
		"instId":     instID,
		"tdMode":     "isolated",
		"side":       side,
		"posSide":    posSide,
		"ordType":    "trigger",
		"sz":         sz,
		"triggerPx":  slTriggerPx,
		"orderPx":    slOrdPx,
	}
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
	if resp.Code != "0" || len(resp.Data) == 0 {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return &resp.Data[0], nil
}

// PlaceAlgoOrder OCO止损止盈单
func (c *Client) PlaceAlgoOrder(instID, side, posSide, sz, tpTriggerPx, tpOrdPx, slTriggerPx, slOrdPx string) (*AlgoOrderResult, error) {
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
	}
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
	if resp.Code != "0" || len(resp.Data) == 0 {
		return nil, fmt.Errorf("OKX API error: %s", string(data))
	}
	return &resp.Data[0], nil
}

// CancelAlgos 取消OCO单
func (c *Client) CancelAlgos(algoID, instID string) error {
	body := []map[string]string{
		{"instId": instID, "algoId": algoID},
	}
	data, err := c.doRequest("POST", "/api/v5/trade/cancel-algos", body)
	if err != nil {
		return err
	}
	var resp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return err
	}
	if resp.Code != "0" {
		return fmt.Errorf("OKX API error: %s", string(data))
	}
	return nil
}

// GetPendingAlgos 获取挂起的OCO单
func (c *Client) GetPendingAlgos(instID, ordType string) ([]map[string]interface{}, error) {
	path := fmt.Sprintf("/api/v5/trade/orders-algo-pending?instType=SWAP&instId=%s&ordType=%s", instID, ordType)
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

// GetPendingProtectAlgos 获取挂起的保护单（oco + conditional 两类合并）。
//
// 【2026-08-19 Fix】TP=999（不挂止盈）场景挂的是 conditional 单向止损单，
// 而 OKX orders-algo-pending 的 ordType 一次只能查一种类型。
// 若只查 "oco"：防重检查查不到已挂的 conditional → 重复挂止损；
// 平仓清理撤不到 → 孤儿止损单残留（net 模式下触发会反向开仓）。
// 两类都查、合并返回；仅当两类查询都失败才报错（单类失败返回另一类结果）。
func (c *Client) GetPendingProtectAlgos(instID string) ([]map[string]interface{}, error) {
	oco, err1 := c.GetPendingAlgos(instID, "oco")
	cond, err2 := c.GetPendingAlgos(instID, "conditional")
	if err1 != nil && err2 != nil {
		return nil, err1
	}
	return append(oco, cond...), nil
}

// GetFills 获取成交记录
func (c *Client) GetFills(instID string) ([]Fill, error) {
	path := fmt.Sprintf("/api/v5/trade/fills?instType=SWAP&instId=%s&limit=10", instID)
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

// SetLeverage 设置杠杆
func (c *Client) SetLeverage(instID, lever, mgnMode string) error {
	body := map[string]string{
		"instId":  instID,
		"lever":   lever,
		"mgnMode": mgnMode,
	}
	data, err := c.doRequest("POST", "/api/v5/account/set-leverage", body)
	if err != nil {
		return err
	}
	var resp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return err
	}
	if resp.Code != "0" {
		return fmt.Errorf("OKX API error: %s", string(data))
	}
	return nil
}

// ClosePosition 平仓（sz为空时全量平仓，否则指定数量）
func (c *Client) ClosePosition(instID, mgnMode, posSide string, sz ...string) error {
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
	data, err := c.doRequest("POST", "/api/v5/trade/close-position", body)
	if err != nil {
		return err
	}
	var resp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return err
	}
	if resp.Code != "0" {
		return fmt.Errorf("OKX API error: %s", string(data))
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
		fmt.Sscanf(val, "%f", &f)
		return f
	default:
		return 0
	}
}

// GetTickerPrice 获取单个币种最新价格（REST兜底）
func (c *Client) GetTickerPrice(instID string) (float64, error) {
	data, err := c.doRequest("GET", "/api/v5/market/ticker?instId="+instID, nil)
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
	return price, nil
}
