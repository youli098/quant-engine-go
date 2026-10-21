package okx

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// newAuditClient 返回指向 srv 的客户端。速率桶在 NewClient 里已启动，
// 测试里调用方按需替换 rateLimit/syncLimit/publicLimit 以便精确计数。
func newAuditClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c := NewClient("k", "s", "p", "")
	c.SetBaseURL(srv.URL)
	return c
}

// drainBucket 清空令牌桶并放满 n 个令牌，便于「每 attempt 消耗 1 令牌」的断言。
func drainBucket(ch chan struct{}, n int) {
	for {
		select {
		case <-ch:
		default:
			for i := 0; i < n; i++ {
				select {
				case ch <- struct{}{}:
				default:
				}
			}
			return
		}
	}
}

// ---- #3 限速令牌必须在 attempt 循环内 ----

func TestRateLimit_TokenPerAttempt_doRequest(t *testing.T) {
	var hits int32
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(500)
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	// 只给 3 个令牌：若每次 attempt 消耗 1 个，3 次重试正好耗尽。
	ch := make(chan struct{}, 3)
	drainBucket(ch, 3)
	c.rateLimit = ch

	_, _ = c.doRequest("GET", "/api/v5/account/balance", nil)

	mu.Lock()
	got := hits
	mu.Unlock()
	if got != 3 {
		t.Fatalf("doRequest 应重试 3 次, 实际 %d", got)
	}
	if left := len(ch); left != 0 {
		t.Fatalf("每次 attempt 应消耗 1 令牌, 3 次后应剩 0, 实际剩 %d（令牌在循环外取）", left)
	}
}

func TestRateLimit_TokenPerAttempt_doPublicRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 3)
	drainBucket(ch, 3)
	c.publicLimit = ch

	_, _ = c.doPublicRequest("/api/v5/market/ticker?instId=BTC-USDT-SWAP")

	if left := len(ch); left != 0 {
		t.Fatalf("doPublicRequest 每次 attempt 应消耗 1 令牌, 3 次后应剩 0, 实际剩 %d", left)
	}
}

func TestRateLimit_TokenPerAttempt_doSyncRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 3)
	drainBucket(ch, 3)
	c.syncLimit = ch

	_, _ = c.doSyncRequest("GET", "/api/v5/account/positions?instType=SWAP")

	if left := len(ch); left != 0 {
		t.Fatalf("doSyncRequest 每次 attempt 应消耗 1 令牌, 3 次后应剩 0, 实际剩 %d", left)
	}
}

// ---- #4/#45 下单必须带 clOrdId，且重试间稳定 ----

// orderCaptureServer 记录每次 POST /api/v5/trade/order 的 body，前 failN 次返回 500。
// instruments 等 GET 辅助请求不记录（min-notional 预检会先查规格）。
func orderCaptureServer(failN int, bodies *[]map[string]string, mu *sync.Mutex) *httptest.Server {
	var n int
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/trade/order") {
			// 规格查询（min-notional 预检）→ 返回空规格，不拦截
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []interface{}{}})
			return
		}
		var m map[string]string
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		*bodies = append(*bodies, m)
		n++
		cur := n
		mu.Unlock()
		if cur <= failN {
			w.WriteHeader(500)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"ordId": "1", "sCode": "0", "sMsg": ""}},
		})
	}))
}

func TestPlaceOrderPostOnly_ClOrdId稳定且非空(t *testing.T) {
	var bodies []map[string]string
	var mu sync.Mutex
	srv := orderCaptureServer(2, &bodies, &mu)
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	_, err := c.PlaceOrderPostOnly("BTC-USDT-SWAP", "buy", "long", "limit", "1", "100")
	if err != nil {
		t.Fatalf("PlaceOrderPostOnly: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 2 {
		t.Fatalf("应有重试记录, 实际 %d 次请求", len(bodies))
	}
	first := bodies[0]["clOrdId"]
	if first == "" {
		t.Fatal("body 缺 clOrdId")
	}
	for i, b := range bodies {
		if b["clOrdId"] != first {
			t.Fatalf("第%d次请求 clOrdId=%q 与首次 %q 不一致（重试间必须稳定）", i, b["clOrdId"], first)
		}
	}
}

func TestPlaceOrder_ClOrdId稳定且非空(t *testing.T) {
	var bodies []map[string]string
	var mu sync.Mutex
	srv := orderCaptureServer(2, &bodies, &mu)
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	_, err := c.PlaceOrder("BTC-USDT-SWAP", "buy", "long", "limit", "1", "100")
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 2 {
		t.Fatalf("应有重试记录, 实际 %d 次请求", len(bodies))
	}
	first := bodies[0]["clOrdId"]
	if first == "" {
		t.Fatal("body 缺 clOrdId")
	}
	for i, b := range bodies {
		if b["clOrdId"] != first {
			t.Fatalf("第%d次请求 clOrdId=%q 与首次 %q 不一致", i, b["clOrdId"], first)
		}
	}
}

// ---- #5 instruments 半页不得污染缓存 ----

func TestInstruments_半页失败不覆盖旧缓存(t *testing.T) {
	var mu sync.Mutex
	page := 0
	// 第1轮: 完整 2 页 → 写入全量缓存
	// 第2轮: 第1页成功、第2页失败 → 不得覆盖
	fail2nd := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after := r.URL.Query().Get("after")
		mu.Lock()
		p := page
		mu.Unlock()
		if !fail2nd {
			// 第一次调用: 两页
			if after == "" {
				rows := make([]map[string]string, 0, 100)
				for i := 0; i < 100; i++ {
					rows = append(rows, map[string]string{
						"instId": fmt.Sprintf("A%03d-USDT-SWAP", i), "state": "live",
						"ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1",
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
				return
			}
			rows := []map[string]string{
				{"instId": "Z999-USDT-SWAP", "state": "live", "ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1"},
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
			return
		}
		// 第二轮: 第一页成功(全量里有 old- 前缀标识), 第二页失败
		if after == "" {
			rows := []map[string]string{
				{"instId": "NEW1-USDT-SWAP", "state": "live", "ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1"},
			}
			// 不足 100 条也会写缓存? 只有全量成功才写。这里 1 条 = 完整一页(<100 即结束)。
			// 为了让「第二页失败」发生，需要第一页满 100 条触发翻页。
			rows = make([]map[string]string, 0, 100)
			for i := 0; i < 100; i++ {
				rows = append(rows, map[string]string{
					"instId": fmt.Sprintf("NEW%03d-USDT-SWAP", i), "state": "live",
					"ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
			return
		}
		w.WriteHeader(500)
		_ = p
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	full, err := c.GetInstrumentsLive("SWAP")
	if err != nil {
		t.Fatalf("首轮应成功: %v", err)
	}
	if len(full) != 101 {
		t.Fatalf("首轮应有 101 个合约, 实际 %d", len(full))
	}

	// 让缓存过期
	key := instKey{instType: "SWAP", demo: false}
	c.instMu.Lock()
	ent := c.instCache[key]
	ent.at = ent.at.Add(-2 * time.Hour)
	c.instCache[key] = ent
	c.instMu.Unlock()

	mu.Lock()
	fail2nd = true
	mu.Unlock()

	got, err := c.GetInstrumentsLive("SWAP")
	if err != nil {
		t.Fatalf("半页失败应回退旧缓存: %v", err)
	}
	if len(got) != 101 {
		t.Fatalf("应回退旧全量 101 个, 实际 %d（半页污染了缓存）", len(got))
	}
	// 确认缓存仍是旧全量
	c.instMu.RLock()
	now := c.instCache[key].insts
	c.instMu.RUnlock()
	if len(now) != 101 {
		t.Fatalf("缓存应仍是旧全量 101 个, 实际 %d", len(now))
	}
}

func TestInstruments_无旧缓存半页失败返回err(t *testing.T) {
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		cur := n
		mu.Unlock()
		if r.URL.Query().Get("after") == "" {
			rows := make([]map[string]string, 0, 100)
			for i := 0; i < 100; i++ {
				rows = append(rows, map[string]string{
					"instId": fmt.Sprintf("P%03d-USDT-SWAP", i), "state": "live",
					"ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
			return
		}
		_ = cur
		w.WriteHeader(500)
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	_, err := c.GetInstrumentsLive("SWAP")
	if err == nil {
		t.Fatal("无旧缓存 + 半页失败 应返回 error, 而不是半页数据")
	}
}

// ---- #13 GetMMR 失败不写缓存 ----

func TestGetMMR_失败不写缓存(t *testing.T) {
	var mu sync.Mutex
	fail := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		f := fail
		mu.Unlock()
		if f {
			w.WriteHeader(500)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"mmr": "0.005"}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	_ = c.GetMMR("BTC-USDT-SWAP")

	c.mmrMu.RLock()
	_, cached := c.mmrCache["BTC-USDT-SWAP"]
	c.mmrMu.RUnlock()
	if cached {
		t.Fatal("GetMMR 失败时不应写缓存（0.02 被缓存 1h 会让强平距离算错）")
	}

	// 恢复后应能拿到真实 mmr 并缓存
	mu.Lock()
	fail = false
	mu.Unlock()
	v := c.GetMMR("BTC-USDT-SWAP")
	if v != 0.005 {
		t.Fatalf("恢复后应返回 0.005, 实际 %v", v)
	}
	c.mmrMu.RLock()
	_, cached = c.mmrCache["BTC-USDT-SWAP"]
	c.mmrMu.RUnlock()
	if !cached {
		t.Fatal("成功后应写缓存")
	}
}

// ---- #20 GetTickerPrice 拒绝 0 价 ----

func TestGetTickerPrice_拒绝0价(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"last": "0"}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	_, err := c.GetTickerPrice("BTC-USDT-SWAP")
	if err == nil {
		t.Fatal("价格为 0 时应返回 error, 而不是 0 价")
	}
}

func TestGetTickerPrice_解析失败返回err(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"last": "abc"}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	_, err := c.GetTickerPrice("BTC-USDT-SWAP")
	if err == nil {
		t.Fatal("价格解析失败时应返回 error")
	}
}

// ---- #21 GetCandles 丢弃未收盘 ----

func TestGetCandles_丢弃未收盘bar(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// OKX candles: [ts,o,h,l,c,vol,volCcy,volCcyQuote,confirm]
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": [][]interface{}{
				{"1700000060000", "1", "2", "0.5", "1.5", "10", "10", "10", "1"}, // 已收盘
				{"1700000000000", "1", "2", "0.5", "1.5", "10", "10", "10", "0"}, // 未收盘
			},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	cs, err := c.GetCandles("BTC-USDT-SWAP", "1m", 10)
	if err != nil {
		t.Fatalf("GetCandles: %v", err)
	}
	if len(cs) != 1 {
		t.Fatalf("应只保留已收盘 1 根, 实际 %d", len(cs))
	}
	if cs[0].Ts != 1700000060000 {
		t.Fatalf("保留的应是 confirm=1 那根, 实际 ts=%d", cs[0].Ts)
	}
}

// [P2 修复] confirm 字段位置漂移: 不再假设下标 8, range 扫描定位。
func TestGetCandles_confirm字段漂移仍过滤(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": [][]interface{}{
				// OKX 返回倒序(新→旧), 解析后反转为正序。7 列旧格式 confirm 在下标 6
				// (原 len>=9 判定会漏检 → 未收盘 bar 混入)
				{"1700000120000", "1", "2", "0.5", "1.5", "10", "1"},
				// 无 confirm 列(仅6列) → 无从判断, 按已收盘保留
				{"1700000060000", "1", "2", "0.5", "1.5", "10"},
				{"1700000000000", "1", "2", "0.5", "1.5", "10", "0"},
			},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	cs, err := c.GetCandles("BTC-USDT-SWAP", "1m", 10)
	if err != nil {
		t.Fatalf("GetCandles: %v", err)
	}
	if len(cs) != 2 {
		t.Fatalf("7列 confirm=0 那根应被滤掉, 无 confirm 列的保留, 实际 %d 根", len(cs))
	}
	if cs[0].Ts != 1700000060000 || cs[1].Ts != 1700000120000 {
		t.Fatalf("保留的 ts 应为 1700000060000/1700000120000, 实际 %d/%d", cs[0].Ts, cs[1].Ts)
	}
}

// ---- #22 GetPendingAlgos 翻页 ----

func TestGetPendingAlgos_翻页拉全量(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after := r.URL.Query().Get("after")
		var rows []map[string]string
		if after == "" {
			for i := 0; i < 100; i++ {
				rows = append(rows, map[string]string{"algoId": fmt.Sprintf("A%03d", i), "ordType": "oco"})
			}
		} else {
			for i := 0; i < 5; i++ {
				rows = append(rows, map[string]string{"algoId": fmt.Sprintf("B%03d", i), "ordType": "oco"})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	got, err := c.GetPendingAlgos("BTC-USDT-SWAP", "oco")
	if err != nil {
		t.Fatalf("GetPendingAlgos: %v", err)
	}
	if len(got) != 105 {
		t.Fatalf("应翻页拉全量 105 条, 实际 %d", len(got))
	}
}

// ---- #23 CancelAlgos 校验 sCode ----

func TestCancelAlgos_sCode失败报错(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"algoId": "x", "sCode": "51000", "sMsg": "rejected"}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	if err := c.CancelAlgos("x", "BTC-USDT-SWAP"); err == nil {
		t.Fatal("data[].sCode != 0 时应报错, 不能当成功")
	}
}

// ---- #24/#53 裸数字兼容 ----

func TestPosition_裸数字可解析(t *testing.T) {
	raw := `{"instId":"BTC-USDT-SWAP","posSide":"long","pos":7.7,"posSz":7.7,"avgPx":60000,"lever":10,"liqPx":1,"markPx":2,"upl":3,"margin":4,"mgnRatio":0.01}`
	var p Position
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("裸数字解析失败: %v", err)
	}
	if p.Size != 7.7 || p.AvgPrice != 60000 || p.Leverage != 10 || p.MMR != 0.01 {
		t.Fatalf("解析值不符: %+v", p)
	}
}

func TestFill_裸数字可解析(t *testing.T) {
	raw := `{"tradeId":"t","ordId":"o","instId":"BTC-USDT-SWAP","side":"buy","fillPx":1.5,"fillSz":2,"fee":0.01,"ts":1700000000000}`
	var f Fill
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatalf("裸数字解析失败: %v", err)
	}
	if f.Price != 1.5 || f.Size != 2 || f.Timestamp != 1700000000000 {
		t.Fatalf("解析值不符: %+v", f)
	}
}

func TestBalance_裸数字可解析(t *testing.T) {
	raw := `{"totalEq":100.5,"details":[{"ccy":"USDT","eq":90.5,"cashBal":80.5,"availBal":70.5}]}`
	var b Balance
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		t.Fatalf("裸数字解析失败: %v", err)
	}
	if b.TotalEq != 100.5 || len(b.Details) != 1 || b.Details[0].AvailBal != 70.5 {
		t.Fatalf("解析值不符: %+v", b)
	}
}

// ---- #46 GetCandles 非法 bar ----

func TestGetCandles_非法bar返回err(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("非法 bar 不应发起请求, got %s", r.URL.RawQuery)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []interface{}{}})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	if _, err := c.GetCandles("BTC-USDT-SWAP", "bogus", 10); err == nil {
		t.Fatal("非法 bar 应返回 error")
	}
}

// ---- #47 GetFundingRate 不带 limit ----

func TestGetFundingRate_路径无limit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query().Get("limit"); q != "" {
			t.Errorf("funding-rate 不应带 limit 参数, got limit=%s", q)
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"instId": "BTC-USDT-SWAP", "fundingRate": "0.0001"}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	if _, err := c.GetFundingRate("BTC-USDT-SWAP"); err != nil {
		t.Fatalf("GetFundingRate: %v", err)
	}
}

// ---- #48 Client.Close 应能停掉限速桶 goroutine ----

func TestClient_Close可停止令牌桶(t *testing.T) {
	c := NewClient("k", "s", "p", "")
	c.Close()
	c.Close() // 幂等
}

// ---- #49 缓存返回副本 ----

func TestInstruments_缓存返回副本(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows := []map[string]string{
			{"instId": "BTC-USDT-SWAP", "state": "live", "ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1"},
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	a, err := c.GetInstrumentsLive("SWAP")
	if err != nil {
		t.Fatal(err)
	}
	a[0].InstID = "MUTATED"

	b, err := c.GetInstrumentsLive("SWAP")
	if err != nil {
		t.Fatal(err)
	}
	if b[0].InstID == "MUTATED" {
		t.Fatal("缓存返回了共享切片, 调用方修改污染缓存")
	}
}

// ---- #51 最小名义 5 USDT ----

func TestPlaceOrder_名义不足5USDT被拒(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// instruments 查询
		if strings.Contains(r.URL.Path, "instruments") {
			rows := []map[string]string{
				{"instId": "BTC-USDT-SWAP", "state": "live", "ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1"},
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
			return
		}
		t.Error("名义不足不应发起下单请求")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"ordId": "1", "sCode": "0"}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	// 1 张 * 0.01 BTC * 100 USDT = 1 USDT < 5
	_, err := c.PlaceOrder("BTC-USDT-SWAP", "buy", "long", "limit", "1", "100")
	if err == nil {
		t.Fatal("名义 1 USDT < 5 应被拒绝")
	}
	if !strings.Contains(err.Error(), "名义") && !strings.Contains(err.Error(), "5") {
		t.Fatalf("错误应说明名义不足, got: %v", err)
	}
}

// ---- #54 FlexFloat 垃圾串必须报错拒收 [2026-10-11 F组① 修正] ----
//
// 旧断言把 fail-open 固化成预期(垃圾串不报错、归 0 继续)。FlexFloat 覆盖 pos 等
// 风控字段: 垃圾值静默归 0 = 活仓被当空仓/强平距高估(实测有仓位强平线算错的事故)。
// 新语义: 格式漂移(string/number/带小数)仍兼容; 真解析不了必须报错, 不许归 0 继续算。
func TestFlexFloat_垃圾串必须报错不归0(t *testing.T) {
	var f FlexFloat
	err := json.Unmarshal([]byte(`"garbage"`), &f)
	if err == nil {
		t.Fatalf("垃圾串必须报错拒收(不许归0继续算), got f=%v err=nil", float64(f))
	}
	if f != 0 {
		t.Fatalf("解析失败后不得写入任何值, got %v", float64(f))
	}
	// 空串/裸 null = 字段未提供(OKX 常态), 仍按 0 处理不报错
	for _, raw := range []string{`""`, `null`} {
		var f2 FlexFloat
		if err := json.Unmarshal([]byte(raw), &f2); err != nil || f2 != 0 {
			t.Fatalf("raw=%s 应按未提供归0不报错, got f=%v err=%v", raw, float64(f2), err)
		}
	}
}

// TestPosition_行级关键字段垃圾值必须报错 [2026-10-11 F组①]
// [P2-② 修订] pos/posSz 是「有没有仓/多大仓」的判定根基, 垃圾值必须报错拒收
// (由 GetPositions 逐行丢弃该行, 不许归 0 把活仓当空仓);
// liqPx/mgnRatio/avgPx/markPx/availPos 等非行级必需字段降级宽松解析(参照
// lever/upl/margin): 垃圾值归 0 + logWarn 留痕 —— 旧语义「整包失败」会让单行
// 任意字段垃圾值拖垮整批 GetPositions → 全部持仓失明(比单字段不可用危险得多)。
func TestPosition_行级关键字段垃圾值必须报错(t *testing.T) {
	// 行级关键字段(pos/posSz)垃圾值 → 报错(逐行解析时该行被丢弃)
	for _, raw := range []string{
		`{"instId":"BTC-USDT-SWAP","posSide":"long","pos":"garbage"}`,
		`{"instId":"BTC-USDT-SWAP","posSide":"long","posSz":"garbage"}`,
	} {
		var p Position
		if err := json.Unmarshal([]byte(raw), &p); err == nil {
			t.Fatalf("pos/posSz 垃圾值必须报错拒收(不许归0把活仓当空仓): %s → %+v", raw, p)
		}
	}
	// 非行级必需字段垃圾值 → 归 0 + logWarn 留痕, 不报错不拖垮整行/整批 [P2-②]
	for _, tc := range []struct {
		raw string
		get func(Position) float64
	}{
		{`{"instId":"BTC-USDT-SWAP","posSide":"long","pos":"3","availPos":"garbage"}`, func(p Position) float64 { return p.AvailPos }},
		{`{"instId":"BTC-USDT-SWAP","posSide":"long","pos":"3","avgPx":"garbage"}`, func(p Position) float64 { return p.AvgPrice }},
		{`{"instId":"BTC-USDT-SWAP","posSide":"long","pos":"3","liqPx":"garbage"}`, func(p Position) float64 { return p.LiquidPrice }},
		{`{"instId":"BTC-USDT-SWAP","posSide":"long","pos":"3","markPx":"garbage"}`, func(p Position) float64 { return p.MarkPrice }},
		{`{"instId":"BTC-USDT-SWAP","posSide":"long","pos":"3","mgnRatio":"garbage"}`, func(p Position) float64 { return p.MMR }},
	} {
		var p Position
		if err := json.Unmarshal([]byte(tc.raw), &p); err != nil {
			t.Fatalf("非行级必需字段垃圾值应宽松归0不报错(P2-② 不拖垮整批): %s → err=%v", tc.raw, err)
		}
		if v := tc.get(p); v != 0 {
			t.Fatalf("非行级必需字段垃圾值应归0(按不可用消费): %s → %v", tc.raw, v)
		}
		if p.Size != 3 {
			t.Fatalf("同行 pos 正常值必须保留: %s → %+v", tc.raw, p)
		}
	}
	// 空串/缺失 = 字段未提供 → 0 且不报错(OKX 常态: 未成交 avgPx=""、无强平价 liqPx="")
	var p Position
	if err := json.Unmarshal([]byte(`{"instId":"BTC-USDT-SWAP","posSide":"long","pos":"3","avgPx":"","liqPx":""}`), &p); err != nil {
		t.Fatalf("字段未提供(空串)不应报错: %v", err)
	}
}

// TestGetMMR_tier垃圾值必须走保守0_06 [2026-10-11 F组①]
// mmr/minSz/maxSz 垃圾值 = 整表不可信 → 拒收整表(不缓存), GetMMR 走保守 0.06。
// 不许静默归 0 跳行继续(丢高档 mmr → 强平距高估 = 激进方向)。
func TestGetMMR_tier垃圾值必须走保守0_06(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{
				{"minSz": "0", "maxSz": "100", "mmr": "garbage"},
				{"minSz": "100", "maxSz": "0", "mmr": "0.05"},
			},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	pch := make(chan struct{}, 10)
	drainBucket(pch, 10)
	c.publicLimit = pch

	v := c.GetMMR("G-USDT-SWAP")
	if v != 0.06 {
		t.Fatalf("tier mmr 垃圾值必须走保守 0.06(不许归0继续), got %v", v)
	}
	c.mmrMu.RLock()
	_, cached := c.mmrCache["G-USDT-SWAP"]
	c.mmrMu.RUnlock()
	if cached {
		t.Fatal("tier 表含垃圾值时不得缓存(0.06/低档mmr 被缓存1h会把强平距算错)")
	}
}

// ---- #43 instrumentsFor 接入公开限速桶 ----

func TestInstruments_走公开限速桶(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows := []map[string]string{
			{"instId": "BTC-USDT-SWAP", "state": "live", "ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1"},
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 2)
	drainBucket(ch, 2)
	c.publicLimit = ch

	if _, err := c.GetInstrumentsLive("SWAP"); err != nil {
		t.Fatal(err)
	}
	if left := len(ch); left != 1 {
		t.Fatalf("instrumentsFor 应消耗 1 个公开令牌, 剩余应为 1, 实际 %d（绕过了 publicLimit）", left)
	}
}

// ---- #14 doPublicRequest 识别 50011 并退避重试 ----

func TestDoPublicRequest_50011重试(t *testing.T) {
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		cur := n
		mu.Unlock()
		if cur <= 2 {
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "50011", "msg": "rate limit"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []interface{}{}})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.publicLimit = ch

	_, err := c.doPublicRequest("/api/v5/market/ticker?instId=BTC-USDT-SWAP")
	if err != nil {
		t.Fatalf("50011 应退避重试后成功: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if n != 3 {
		t.Fatalf("应识别 50011 并重试至第3次成功, 实际请求 %d 次", n)
	}
}

// ---- #45 算法单带 clOrdId ----

func TestAlgoOrder_带clOrdId(t *testing.T) {
	var bodies []map[string]string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "order-algo") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []interface{}{}})
			return
		}
		var m map[string]string
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		bodies = append(bodies, m)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"algoId": "a1", "sCode": "0"}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	// [P0-3] PlaceTriggerOrder 已硬阻断(51205死路), 不再发算法单请求;
	// clOrdId 断言改用两笔 PlaceAlgoOrder(两个不同逻辑单)。
	if _, err := c.PlaceAlgoOrder("BTC-USDT-SWAP", "sell", "long", "1", "105", "106", "88", "87"); err != nil {
		t.Fatalf("PlaceAlgoOrder#1: %v", err)
	}
	if _, err := c.PlaceAlgoOrder("BTC-USDT-SWAP", "sell", "long", "1", "110", "111", "90", "89"); err != nil {
		t.Fatalf("PlaceAlgoOrder#2: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("应有 2 次算法单请求, 实际 %d", len(bodies))
	}
	for i, b := range bodies {
		if b["clOrdId"] == "" {
			t.Fatalf("第%d个算法单缺 clOrdId", i)
		}
	}
	if bodies[0]["clOrdId"] == bodies[1]["clOrdId"] {
		t.Fatal("不同逻辑单的 clOrdId 不应相同")
	}
}

// ---- #50 parseFloat [2026-10-11 F组① 修正] 风控字段必须走 parseFloatStrict ----
//
// 旧断言把 fail-open 固化成预期(垃圾值/nil/未知类型全归 0)。新语义:
// 风控字段(mmr/liqPx/markPx/avgPx/pos/size)解析点用 parseFloatStrict, 垃圾值必须
// 报错或走保守分支, 不许归 0 继续算; 宽松版 parseFloat 仅限非风控字段(candles/
// 盘口深度), 且其行会被调用方的 >0 校验丢弃, 不进入任何计算。
func TestParseFloatStrict_垃圾值必须报错不归0(t *testing.T) {
	// 垃圾串/未知类型/NaN: 必须报错, 不许归 0
	for _, v := range []interface{}{"not-a-number", struct{}{}, "NaN", "Inf", true} {
		got, err := parseFloatStrict(v)
		if err == nil {
			t.Fatalf("parseFloatStrict(%v) 必须报错(不许归0继续), got %v", v, got)
		}
		if got != 0 {
			t.Fatalf("解析失败不得返回蒙混值, got %v", got)
		}
	}
	// getFloatStrict 同语义: 键在值垃圾 → 报错
	if _, err := getFloatStrict(map[string]interface{}{"mmr": "garbage"}, "mmr"); err == nil {
		t.Fatal("getFloatStrict 垃圾值必须报错")
	}
	// 正常串/裸数字照常解析
	if v, err := parseFloatStrict("3.14"); err != nil || v != 3.14 {
		t.Fatalf("正常串应解析: v=%v err=%v", v, err)
	}
	if v, err := parseFloatStrict(float64(2.5)); err != nil || v != 2.5 {
		t.Fatalf("裸数字应解析: v=%v err=%v", v, err)
	}
	// 未提供(缺失/null/空串) → 0 且不报错: 0 是「不可用」标记而非真值,
	// 由调用方按不可用消费(如 GetMMR 失败走保守 0.06、liqPx 缺失告警不猜值)
	for _, v := range []interface{}{nil, ""} {
		if got, err := parseFloatStrict(v); err != nil || got != 0 {
			t.Fatalf("未提供应返回 (0,nil): v=%v got=%v err=%v", v, got, err)
		}
	}
	if got, err := getFloatStrict(map[string]interface{}{"a": 1}, "mmr"); err != nil || got != 0 {
		t.Fatalf("缺失键应返回 (0,nil): got=%v err=%v", got, err)
	}
}

// ---- #52 TLS 最低 1.2 ----

func TestNewClient_TLS最低1_2(t *testing.T) {
	c := NewClient("k", "s", "p", "")
	defer c.Close()
	tr, ok := c.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatal("Transport 应为 *http.Transport")
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("MinVersion 应 >= TLS1.2, got %v", tr.TLSClientConfig)
	}
}

// ---- GetOrderBook 返回 size 数组（非任务，只校验注释语义不被误改）----

func TestGetOrderBook_返回size数组(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]interface{}{
				{
					"bids": [][]string{{"100.5", "12.3"}, {"100.4", "1.0"}},
					"asks": [][]string{{"100.6", "3.2"}},
				},
			},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	bids, asks, err := c.GetOrderBook("BTC-USDT-SWAP", 2)
	if err != nil {
		t.Fatal(err)
	}
	// b[1] 是 size —— OBI 用的就是 size，这里只锁住语义
	if len(bids) != 2 || bids[0] != 12.3 {
		t.Fatalf("bids 应为 size 数组 [12.3, 1.0], got %v", bids)
	}
	if len(asks) != 1 || asks[0] != 3.2 {
		t.Fatalf("asks 应为 size 数组 [3.2], got %v", asks)
	}
}
