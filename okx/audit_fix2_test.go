package okx

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// ============================================================================
// 审计修复回归测试: P0×2 + P1×6 + P2×7
// 每个修复项至少一条 httptest, 锁住行为防回退。
// ============================================================================

// audit2Server: /public/instruments 返回合法规格(名义预检可通过/可测),
// 其余任意请求返回 code=0 + data[0] 带指定 sCode/sMsg —— 模拟 OKX 双层错误码
// 「外层受理成功、明细拒单」的响应形态。
func audit2Server(sCode, sMsg string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/public/instruments") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []map[string]string{
				{"instId": "BTC-USDT-SWAP", "state": "live", "ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1"},
			}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"ordId": "1", "algoId": "1", "sCode": sCode, "sMsg": sMsg}},
		})
	}))
}

// ---- 【P0-A1】6 个入口: code=0 + sCode=51008 必须报错(不能当成功) ----

func TestSCode51008_外层code0下单必须报错(t *testing.T) {
	srv := audit2Server("51008", "Insufficient balance")
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 20)
	drainBucket(ch, 20)
	c.rateLimit = ch
	pch := make(chan struct{}, 20)
	drainBucket(pch, 20)
	c.publicLimit = pch

	// sz=10 张: 名义 10*0.01*100=10 USDT ≥ 5, 预检放行, 错误必须来自 sCode 校验
	cases := []struct {
		name string
		call func() error
	}{
		{"placeOrderTif(PlaceOrder)", func() error {
			_, err := c.PlaceOrder("BTC-USDT-SWAP", "buy", "long", "limit", "10", "100")
			return err
		}},
		{"PlaceOrderPostOnly", func() error {
			_, err := c.PlaceOrderPostOnly("BTC-USDT-SWAP", "buy", "long", "limit", "10", "100")
			return err
		}},
		{"PlaceOrderIOC", func() error {
			_, err := c.PlaceOrderIOC("BTC-USDT-SWAP", "buy", "long", "limit", "10", "100")
			return err
		}},
		// [P0-3] PlaceTriggerOrder 已硬阻断(51205死路, 请求根本不发出),
		// sCode 传播断言不再适用, 由 TestPlaceTriggerOrder_硬阻断51205 专测覆盖。
		{"PlaceAlgoOrder", func() error {
			_, err := c.PlaceAlgoOrder("BTC-USDT-SWAP", "sell", "long", "1", "110", "111", "90", "89")
			return err
		}},
		{"CancelOrder", func() error {
			_, err := c.CancelOrder("BTC-USDT-SWAP", "1")
			return err
		}},
		{"ClosePosition", func() error {
			return c.ClosePosition("BTC-USDT-SWAP", "isolated", "long")
		}},
	}
	for _, tc := range cases {
		err := tc.call()
		if err == nil {
			t.Fatalf("%s: code=0 但 sCode=51008 必须报错(双层错误码), 不能当成功", tc.name)
		}
		// 契约: 调用方 strings.Contains(err, "51008") 分支依赖错误串带 sCode
		if !strings.Contains(err.Error(), "51008") {
			t.Fatalf("%s: 错误串必须带 sCode=51008 供调用方分支匹配, got: %v", tc.name, err)
		}
	}
}

func TestSCode0_正常下单返回成功(t *testing.T) {
	srv := audit2Server("0", "")
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch
	pch := make(chan struct{}, 10)
	drainBucket(pch, 10)
	c.publicLimit = pch

	res, err := c.PlaceOrder("BTC-USDT-SWAP", "buy", "long", "limit", "10", "100")
	if err != nil {
		t.Fatalf("sCode=0 应成功: %v", err)
	}
	if res == nil || res.OrderID != "1" {
		t.Fatalf("应返回 OrderResult, got %+v", res)
	}
}

// ---- 【P0-A1】CancelOrder 幂等语义: 51603/51169 → nil; 51400 必须保留错误串 ----

func TestCancelOrder_51603_51169幂等成功(t *testing.T) {
	for _, sCode := range []string{"51603", "51169"} {
		srv := audit2Server(sCode, "order does not exist / no position")
		c := newAuditClient(t, srv)
		ch := make(chan struct{}, 5)
		drainBucket(ch, 5)
		c.rateLimit = ch

		if _, err := c.CancelOrder("BTC-USDT-SWAP", "1"); err != nil {
			t.Fatalf("sCode=%s 应视为幂等成功(nil), got: %v", sCode, err)
		}
		srv.Close()
	}
}

func TestCancelOrder_51400保留错误串供查fills分支(t *testing.T) {
	srv := audit2Server("51400", "Cancellation failed as the order has been filled, canceled or does not exist.")
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 5)
	drainBucket(ch, 5)
	c.rateLimit = ch

	_, err := c.CancelOrder("BTC-USDT-SWAP", "1")
	if err == nil {
		t.Fatal("51400 不能吞成 nil: 可能其实已成交, trade/executor 依赖 Contains(err,\"51400\") 查 fills 确认(KAITO 8/19 实证)")
	}
	if !strings.Contains(err.Error(), "51400") {
		t.Fatalf("错误串必须保留 51400 供旧分支匹配, got: %v", err)
	}
}

// ---- 【P0-A2】Size 解析真字段 pos(保留符号) + IsActive ----

func TestPosition_Size取pos真字段带符号(t *testing.T) {
	// 真实 OKX /account/positions 响应: 只有 pos, 根本没有 posSz
	raw := `{"instId":"BTC-USDT-SWAP","posSide":"short","pos":"-2.5","availPos":"-2.5","avgPx":"60000"}`
	var p Position
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if p.Size != -2.5 {
		t.Fatalf("Size 必须解析 pos=-2.5(保留符号), 实际 %v", p.Size)
	}
	if !p.IsActive() {
		t.Fatal("pos=-2.5 应为活仓(空头)")
	}
}

func TestPosition_IsActive(t *testing.T) {
	var p Position
	if err := json.Unmarshal([]byte(`{"instId":"A-USDT-SWAP","pos":"0","availPos":"0"}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.IsActive() {
		t.Fatal("pos=0 应为非活仓")
	}
	// 兼容旧 fixture: 只有 posSz 没有 pos
	var q Position
	if err := json.Unmarshal([]byte(`{"instId":"B-USDT-SWAP","posSz":"3"}`), &q); err != nil {
		t.Fatal(err)
	}
	if q.Size != 3 || !q.IsActive() {
		t.Fatalf("pos 缺失时应回退 posSz, got Size=%v", q.Size)
	}
}

// ---- 【P1-①】CancelAlgos 51169 幂等成功; 其余保留原错误串 ----

func TestCancelAlgos_51169幂等成功(t *testing.T) {
	srv := audit2Server("51169", "no position to reduce")
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 5)
	drainBucket(ch, 5)
	c.rateLimit = ch

	if err := c.CancelAlgos("x", "BTC-USDT-SWAP"); err != nil {
		t.Fatalf("51169(OCO已触发/已了结)应幂等成功(nil), got: %v", err)
	}
	// 类型化哨兵已导出且 errors.Is 语义可用
	if ErrAlgoAlreadyDone == nil || !IsAlgoAlreadyDone(ErrAlgoAlreadyDone) {
		t.Fatal("ErrAlgoAlreadyDone 哨兵缺失或 IsAlgoAlreadyDone 分类失效")
	}
	if IsAlgoAlreadyDone(errors.New("other")) {
		t.Fatal("普通错误不应被分类为 already-done")
	}
}

func TestCancelAlgos_其他sCode保留原错误串(t *testing.T) {
	srv := audit2Server("51400", "canceled or does not exist")
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 5)
	drainBucket(ch, 5)
	c.rateLimit = ch

	err := c.CancelAlgos("x", "BTC-USDT-SWAP")
	if err == nil {
		t.Fatal("51400 应保留为 error 供旧 strings.Contains(err,\"51400\") 分支")
	}
	// 原错误串格式必须保留
	if !strings.Contains(err.Error(), "CancelAlgos 被拒") || !strings.Contains(err.Error(), "51400") {
		t.Fatalf("错误串应保留原格式(含 sCode), got: %v", err)
	}
}

// ---- 【P1-②】保护单 body 必须带 reduceOnly=true ----

func TestProtectOrders_带reduceOnly(t *testing.T) {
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
			"data": []map[string]string{{"algoId": "a1", "sCode": "0", "sMsg": ""}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	// [P0-3 硬阻断] trigger 路径必须直接报错且不发请求(51205死路)
	if _, err := c.PlaceTriggerOrder("BTC-USDT-SWAP", "sell", "long", "1", "90", "89"); err == nil {
		t.Fatal("PlaceTriggerOrder 必须被硬阻断返回错误(51205死路禁止调用)")
	}
	if _, err := c.PlaceAlgoOrder("BTC-USDT-SWAP", "sell", "long", "1", "110", "111", "90", "89"); err != nil {
		t.Fatalf("PlaceAlgoOrder: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("trigger 被硬阻断后应只有 1 次保护单请求(OCO), 实际 %d", len(bodies))
	}
	for i, b := range bodies {
		if b["reduceOnly"] != "true" {
			t.Fatalf("第%d个保护单必须带 reduceOnly=true(触发只减仓不开新仓), got %q", i, b["reduceOnly"])
		}
	}
}

// ---- 【P1-③】保护单查询任一类失败即返 err, 不返半份列表 ----

func TestGetPendingProtectAlgos_单类失败返err(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ordType") == "oco" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": "0",
				"data": []map[string]string{{"algoId": "a1", "ordType": "oco"}},
			})
			return
		}
		// conditional 类失败
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "51000", "msg": "boom"})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	got, err := c.GetPendingProtectAlgos("BTC-USDT-SWAP")
	if err == nil {
		t.Fatal("conditional 类查询失败必须整体报错(旧实现静默返回半份 oco 列表)")
	}
	if len(got) != 0 {
		t.Fatalf("失败时不得返回半份列表, got %d 条", len(got))
	}
}

func TestGetAllPendingProtectAlgos_单类失败返err(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ordType") == "oco" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": "0",
				"data": []map[string]string{{"algoId": "a1", "ordType": "oco"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "51000", "msg": "boom"})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	got, err := c.GetAllPendingProtectAlgos()
	if err == nil {
		t.Fatal("conditional 类查询失败必须整体报错")
	}
	if len(got) != 0 {
		t.Fatalf("失败时不得返回半份列表, got %d 条", len(got))
	}
}

// ---- 【P1-④】OrderResult 补 accFillSz/avgPx; GetOrderState 返回成交明细 ----

func TestOrderResult_解析accFillSz与avgPx(t *testing.T) {
	// OKX 数值字段时而字符串时而裸 number, 两种都要能解析
	raw := `{"ordId":"9","sCode":"0","sMsg":"","accFillSz":"1.5","avgPx":"100.5"}`
	var o OrderResult
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		t.Fatalf("字符串数值解析失败: %v", err)
	}
	if o.AccFillSz != 1.5 || o.AvgPx != 100.5 {
		t.Fatalf("accFillSz/avgPx 解析错: %+v", o)
	}
	raw2 := `{"ordId":"9","sCode":"0","sMsg":"","accFillSz":2,"avgPx":10.25}`
	var o2 OrderResult
	if err := json.Unmarshal([]byte(raw2), &o2); err != nil {
		t.Fatalf("裸数值解析失败: %v", err)
	}
	if o2.AccFillSz != 2 || o2.AvgPx != 10.25 {
		t.Fatalf("accFillSz/avgPx 解析错: %+v", o2)
	}
	// 下单响应常规模态: accFillSz="0" avgPx="" 也必须能解析不打崩
	raw3 := `{"ordId":"1","sCode":"0","sMsg":"","accFillSz":"0","avgPx":""}`
	var o3 OrderResult
	if err := json.Unmarshal([]byte(raw3), &o3); err != nil {
		t.Fatalf("空串数值解析失败: %v", err)
	}
}

func TestGetOrderState_返回state与成交明细(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"state": "filled", "accFillSz": "1.5", "avgPx": "100.5"}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 5)
	drainBucket(ch, 5)
	c.rateLimit = ch

	state, accFillSz, avgPx, err := c.GetOrderState("BTC-USDT-SWAP", "1")
	if err != nil {
		t.Fatalf("GetOrderState: %v", err)
	}
	if state != "filled" || accFillSz != 1.5 || avgPx != 100.5 {
		t.Fatalf("返回值不符: state=%q accFillSz=%v avgPx=%v", state, accFillSz, avgPx)
	}
}

// ---- 【P1-⑤】Transfer clientId 幂等键 + 网络/HTTP 错误不盲重试 + code 校验 ----

func TestTransfer_带clientId且不盲重试(t *testing.T) {
	var hits int
	var gotClientID string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]string
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		hits++
		gotClientID = m["clientId"]
		mu.Unlock()
		w.WriteHeader(500) // 响应已到但执行状态未知 → 禁止盲重试
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	err := c.Transfer("USDT", "10", "6", "18")
	if err == nil {
		t.Fatal("HTTP 500 应返回 error")
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Fatalf("资金划转失败不得盲重试(防双花), 应只发 1 次, 实际 %d 次", hits)
	}
	if gotClientID == "" {
		t.Fatal("Transfer 必须带 clientId 幂等键")
	}
}

func TestTransfer_成功与code校验(t *testing.T) {
	code := "0"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": code, "msg": "", "data": []map[string]string{{"transId": "1"}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 5)
	drainBucket(ch, 5)
	c.rateLimit = ch

	if err := c.Transfer("USDT", "10", "6", "18"); err != nil {
		t.Fatalf("code=0 应成功: %v", err)
	}
	code = "59000"
	if err := c.Transfer("USDT", "10", "6", "18"); err == nil {
		t.Fatal("外层 code≠0 必须报错(旧实现丢弃响应体, 划转失败被当成功)")
	}
}

// ---- 【P1-⑥】GetChg24h 补 code 校验 ----

func TestGetChg24h_code非0返err(t *testing.T) {
	code := "51000"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": code, "msg": "bad", "data": []interface{}{},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	pch := make(chan struct{}, 5)
	drainBucket(pch, 5)
	c.publicLimit = pch

	if _, err := c.GetChg24h(); err == nil {
		t.Fatal("code≠0 必须返 err(旧实现把错误响应当空涨跌图返回)")
	}
	code = "0"
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"instId": "BTC-USDT-SWAP", "last": "110", "open24h": "100"}},
		})
	})
	m, err := c.GetChg24h()
	if err != nil {
		t.Fatalf("code=0 应成功: %v", err)
	}
	if v := m["BTC-USDT-SWAP"]; v < 9.99 || v > 10.01 {
		t.Fatalf("涨跌幅应为 10%%, got %v", v)
	}
}

// ---- 【P2-①】GetMMR 按目标 sz 选 tier ----

func TestGetMMR_按目标sz选tier(t *testing.T) {
	var hits int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{
				{"minSz": "0", "maxSz": "100", "mmr": "0.004"},
				{"minSz": "100", "maxSz": "2000", "mmr": "0.005"},
				{"minSz": "2000", "maxSz": "0", "mmr": "0.01"},
			},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	pch := make(chan struct{}, 10)
	drainBucket(pch, 10)
	c.publicLimit = pch

	if v := c.GetMMR("T-USDT-SWAP", 5); v != 0.004 {
		t.Fatalf("5 张应命中 tier1(0.004), got %v", v)
	}
	if v := c.GetMMR("T-USDT-SWAP", 500); v != 0.005 {
		t.Fatalf("500 张应命中 tier2(0.005), got %v", v)
	}
	if v := c.GetMMR("T-USDT-SWAP", 5000); v != 0.01 {
		t.Fatalf("5000 张应命中 tier3(0.01), got %v", v)
	}
	if v := c.GetMMR("T-USDT-SWAP", 100); v != 0.005 {
		t.Fatalf("边界 100 张归上一档(保守取更高 mmr=0.005), got %v", v)
	}
	if v := c.GetMMR("T-USDT-SWAP"); v != 0.01 {
		t.Fatalf("不传 sz 必须取最高档保守值(0.01) [2026-10-11 P0修正], got %v", v)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Fatalf("tier 表应缓存 1 小时(多次选档只打 1 次), 实际 %d 次", hits)
	}
}

// ---- 【P2-②】GetPendingAlgos 翻页失败返 err 不返 partial ----

func TestGetPendingAlgos_翻页失败返err不返partial(t *testing.T) {
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after") == "" {
			rows := make([]map[string]string, 0, 100)
			for i := 0; i < 100; i++ {
				rows = append(rows, map[string]string{"algoId": fmt.Sprintf("A%03d", i)})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
			return
		}
		mu.Lock()
		mu.Unlock()
		w.WriteHeader(500) // 第 2 页失败
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	got, err := c.GetPendingAlgos("BTC-USDT-SWAP", "oco")
	if err == nil {
		t.Fatal("翻页失败必须返 err(旧实现返回半份 100 条被当全量)")
	}
	if len(got) != 0 {
		t.Fatalf("不得返回半份列表, got %d 条", len(got))
	}
}

// ---- 【P2-③】doRequest 对 400/401/403 不重试直接返回 ----

func TestDoRequest_4xx不重试(t *testing.T) {
	for _, status := range []int{400, 401, 403} {
		var hits int
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			w.WriteHeader(status)
		}))

		c := newAuditClient(t, srv)
		ch := make(chan struct{}, 10)
		drainBucket(ch, 10)
		c.rateLimit = ch

		_, err := c.doRequest("GET", "/api/v5/account/balance", nil)
		if err == nil {
			t.Fatalf("HTTP %d 应返回 error", status)
		}
		mu.Lock()
		got := hits
		mu.Unlock()
		if got != 1 {
			t.Fatalf("HTTP %d 是确定性客户端错误, 不应重试, 实际请求 %d 次", status, got)
		}
		srv.Close()
	}
}

// ---- 【P2-④】GetFills 加 ordId/clOrdId 可选过滤 ----

func TestGetFillsByOrder_过滤参数(t *testing.T) {
	var lastQuery string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastQuery = r.URL.RawQuery
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []interface{}{}})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	if _, err := c.GetFillsByOrder("BTC-USDT-SWAP", "ord-1", "cl-1", 50); err != nil {
		t.Fatalf("GetFillsByOrder: %v", err)
	}
	mu.Lock()
	q := lastQuery
	mu.Unlock()
	if !strings.Contains(q, "ordId=ord-1") || !strings.Contains(q, "clOrdId=cl-1") || !strings.Contains(q, "limit=50") {
		t.Fatalf("应带 ordId/clOrdId/limit 过滤参数, got query=%s", q)
	}

	// 不过滤时不得误带参数
	if _, err := c.GetFills("BTC-USDT-SWAP"); err != nil {
		t.Fatalf("GetFills: %v", err)
	}
	mu.Lock()
	q = lastQuery
	mu.Unlock()
	if strings.Contains(q, "ordId=") || strings.Contains(q, "clOrdId=") {
		t.Fatalf("GetFills 不过滤时不应带 ordId/clOrdId, got query=%s", q)
	}
}

// ---- 【P2-⑤】GetPositions 过滤 pos=0&&availPos=0 的空仓行 ----

func TestGetPositions_过滤空仓行(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{
				{"instId": "DEAD-USDT-SWAP", "pos": "0", "availPos": "0"},   // 空仓残留行 → 丢
				{"instId": "LONG-USDT-SWAP", "pos": "1.5", "availPos": "1.5"}, // 活仓
				{"instId": "SHORT-USDT-SWAP", "pos": "-2", "availPos": "0"},  // 活仓(空头)
			},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 5)
	drainBucket(ch, 5)
	c.syncLimit = ch

	ps, err := c.GetPositions("SWAP")
	if err != nil {
		t.Fatalf("GetPositions: %v", err)
	}
	if len(ps) != 2 {
		t.Fatalf("应过滤 pos=0&&availPos=0 行, 只留 2 条, 实际 %d: %+v", len(ps), ps)
	}
	for _, p := range ps {
		if !p.IsActive() {
			t.Fatalf("过滤后不应有非活仓行: %+v", p)
		}
	}
	if ps[0].Size != 1.5 || ps[1].Size != -2 {
		t.Fatalf("Size 应带符号解析: %+v", ps)
	}
}

// ---- 【P2-⑥】instrumentsFor 游标解析失败计入 pagesFailed ----

func TestInstrumentsFor_游标解析失败计入pagesFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 满页 100 条, 尾行是非对象(游标解析必失败) → 必须计入 pagesFailed,
		// 否则 pagesFailed=0 被误判全量成功, 半截表写进 1 小时缓存
		rows := make([]interface{}, 0, 100)
		for i := 0; i < 99; i++ {
			rows = append(rows, map[string]string{
				"instId": fmt.Sprintf("A%03d-USDT-SWAP", i), "state": "live",
				"ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1",
			})
		}
		rows = append(rows, "bad-row-not-an-object")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	pch := make(chan struct{}, 5)
	drainBucket(pch, 5)
	c.publicLimit = pch

	_, err := c.GetInstrumentsLive("SWAP")
	if err == nil {
		t.Fatal("游标解析失败应计入 pagesFailed → 不判全量成功 → 无缓存时应报错")
	}
	c.instMu.RLock()
	_, cached := c.instCache[instKey{instType: "SWAP", demo: false}]
	c.instMu.RUnlock()
	if cached {
		t.Fatal("游标解析失败的半截表不得写入缓存")
	}
}

// ---- 【P2-⑦】PlaceOrderIOC 补名义预检 ----

func TestPlaceOrderIOC_名义不足被拒不发单(t *testing.T) {
	var orderHits int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/public/instruments") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []map[string]string{
				{"instId": "BTC-USDT-SWAP", "state": "live", "ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1"},
			}})
			return
		}
		mu.Lock()
		orderHits++
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"ordId": "1", "sCode": "0", "sMsg": ""}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch
	pch := make(chan struct{}, 10)
	drainBucket(pch, 10)
	c.publicLimit = pch

	// 1 张 * 0.01 BTC * 100 USDT = 1 USDT < 5 → 预检拒绝, 不发交易所
	_, err := c.PlaceOrderIOC("BTC-USDT-SWAP", "buy", "long", "limit", "1", "100")
	if err == nil {
		t.Fatal("IOC 名义 1 USDT < 5 应被预检拒绝")
	}
	mu.Lock()
	defer mu.Unlock()
	if orderHits != 0 {
		t.Fatalf("名义不足不应发起下单请求, 实际 %d 次", orderHits)
	}
}
