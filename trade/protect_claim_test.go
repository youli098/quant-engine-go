package trade

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"quant-engine/okx"
)

// protect_claim_test.go — [2026-10-11 P1 孤儿保护单] 认领/复用/撤旧挂新的行为级测试。
// 用 httptest 仿真 OKX REST(客户端 SetBaseURL 专为测试留的口), 全程无真实网络。

// mockOKX 最小 OKX 仿真: 持仓行/保护单行可配, 撤单可配成败, 记录撤单/挂单次数。
// [补保护 2026-10-12] 扩展: 挂单请求体留痕(断言补挂 sz/side/触发价/reduceOnly)、
// 挂单可配失败(补挂退避重试路径)、挂出的单自动"落进"algoRows(仿真交易所挂单即可见,
// 幂等验证用)、GetOrderState 状态队列(撤单兜底的成交张数变化检测)、
// algoRowsOnce(仅首次查询返回, 仿真覆盖校验查询快照与挂单之间的 TOCTOU)。
type mockOKX struct {
	mu           sync.Mutex
	posRows      []map[string]interface{} // /account/positions 返回
	algoRows     []map[string]interface{} // orders-algo-pending(oco) 返回
	algoRowsOnce []map[string]interface{} // 仅首次 orders-algo-pending(oco) 查询返回, 之后用 algoRows
	cancelOK     bool
	placeErr     bool // 挂单接口返回失败
	orderPlaceOK bool // POST /trade/order(普通限价/平仓单)是否成功
	closePosErr  bool // POST /trade/close-position 是否失败
	cancelN      int
	placeN       int
	placed       []map[string]string // 挂单请求体留痕
	orderStates  []map[string]string // /trade/order 逐次返回(state/accFillSz), 取完重复最后一项
}

func (m *mockOKX) counts() (cancelN, placeN int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancelN, m.placeN
}

// placedBodies 取挂单请求体快照。
func (m *mockOKX) placedBodies() []map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]map[string]string, len(m.placed))
	copy(out, m.placed)
	return out
}

// startMockOKX 起仿真服务器并返回指向它的 OKX 客户端。
func startMockOKX(t *testing.T, m *mockOKX) *okx.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(v interface{}) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
		empty := map[string]interface{}{"code": "0", "data": []interface{}{}}
		switch r.URL.Path {
		case "/api/v5/account/positions":
			m.mu.Lock()
			rows := m.posRows
			m.mu.Unlock()
			write(map[string]interface{}{"code": "0", "data": rows})
		case "/api/v5/trade/orders-algo-pending":
			m.mu.Lock()
			var rows []map[string]interface{}
			if r.URL.Query().Get("ordType") == "oco" {
				if m.algoRowsOnce != nil {
					rows = m.algoRowsOnce
					m.algoRowsOnce = nil
				} else {
					rows = m.algoRows
				}
			}
			m.mu.Unlock()
			if r.URL.Query().Get("ordType") == "oco" {
				write(map[string]interface{}{"code": "0", "data": rows})
			} else {
				write(empty) // conditional 类空
			}
		case "/api/v5/trade/cancel-algos":
			m.mu.Lock()
			m.cancelN++
			ok := m.cancelOK
			m.mu.Unlock()
			if !ok {
				write(map[string]interface{}{"code": "50000", "msg": "cancel failed"})
				return
			}
			write(map[string]interface{}{"code": "0", "data": []map[string]string{
				{"algoId": "orphan-1", "sCode": "0"},
			}})
		case "/api/v5/trade/cancel-order":
			m.mu.Lock()
			m.cancelN++
			ok := m.cancelOK
			m.mu.Unlock()
			if !ok {
				write(map[string]interface{}{"code": "50000", "msg": "cancel failed"})
				return
			}
			write(map[string]interface{}{"code": "0", "data": []map[string]string{
				{"ordId": "mock-ord", "sCode": "0"},
			}})
		case "/api/v5/trade/order":
			if r.Method == "POST" {
				// 普通下单/限价平仓单(PlaceOrderReduceOnly 等): 可配成败(P1-A 失败分支测试)
				m.mu.Lock()
				ok := m.orderPlaceOK
				m.mu.Unlock()
				if !ok {
					write(map[string]interface{}{"code": "51000", "msg": "mock place order rejected"})
				} else {
					write(map[string]interface{}{"code": "0", "data": []map[string]string{
						{"ordId": "mock-ord-place", "sCode": "0"},
					}})
				}
				return
			}
			m.mu.Lock()
			var st map[string]string
			if len(m.orderStates) > 0 {
				st = m.orderStates[0]
				if len(m.orderStates) > 1 {
					m.orderStates = m.orderStates[1:]
				}
			}
			m.mu.Unlock()
			if st == nil {
				write(empty) // 查不到单: GetOrderState 报错, 调用方按"状态未知"处理
			} else {
				write(map[string]interface{}{"code": "0", "data": []map[string]string{st}})
			}
		case "/api/v5/trade/close-position":
			m.mu.Lock()
			fail := m.closePosErr
			m.mu.Unlock()
			if fail {
				write(map[string]interface{}{"code": "0", "data": []map[string]string{
					{"sCode": "51000", "sMsg": "mock close-position rejected"},
				}})
			} else {
				write(map[string]interface{}{"code": "0", "data": []map[string]string{
					{"sCode": "0"},
				}})
			}
		case "/api/v5/trade/order-algo":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			m.placeN++
			n := m.placeN
			fail := m.placeErr
			m.mu.Unlock()
			if fail {
				write(map[string]interface{}{"code": "0", "data": []map[string]string{
					{"algoId": "", "sCode": "51000", "sMsg": "mock place rejected"},
				}})
				return
			}
			slPx := body["slTriggerPx"]
			if slPx == "" {
				slPx = body["triggerPx"] // trigger 单的 SL 触发价字段
			}
			m.mu.Lock()
			m.placed = append(m.placed, body)
			// 挂出的单立即"落进"pending 列表(仿真交易所): 幂等验证靠它
			m.algoRows = append(m.algoRows, map[string]interface{}{
				"algoId":      fmt.Sprintf("new-%d", n),
				"instId":      body["instId"],
				"side":        body["side"],
				"sz":          body["sz"],
				"slTriggerPx": slPx,
				"reduceOnly":  "true",
			})
			m.mu.Unlock()
			write(map[string]interface{}{"code": "0", "data": []map[string]string{
				{"algoId": fmt.Sprintf("new-%d", n), "sCode": "0"},
			}})
		case "/api/v5/market/ticker":
			write(map[string]interface{}{"code": "0", "data": []map[string]string{{"last": "0.63"}}})
		default:
			// instruments / position-tiers / fills / orders-pending / 加保证金等: 一律空数据
			write(empty)
		}
	}))
	t.Cleanup(srv.Close)
	cli := okx.NewClient("test-key", "test-secret", "test-pass", "")
	cli.SetBaseURL(srv.URL)
	t.Cleanup(cli.Close)
	return cli
}

// claimTestPos 一张空单持仓(保护单应为平空的买方向), 入场 0.63。
func claimTestPos(openT time.Time) *Position {
	return &Position{
		Symbol:     "CLAIMTEST-USDT-SWAP",
		Side:       "sell",
		EntryPrice: 0.63,
		Size:       100,
		StopLoss:   0.65,
		TakeProfit: 0.55,
		EntryTime:  openT,
		Filled:     true,
	}
}

// TestPlaceOCOWithPrice_合法保护单复用 [⑤] 四重校验通过的旧单必须复用(reused=true), 不重挂。
func TestPlaceOCOWithPrice_合法保护单复用(t *testing.T) {
	m := &mockOKX{cancelOK: true}
	m.algoRows = []map[string]interface{}{{
		"algoId": "ok-1", "instId": "CLAIMTEST-USDT-SWAP",
		"side": "buy", "sz": "100", "slTriggerPx": "0.65", "cTime": "1728600000000",
	}}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	openT := time.UnixMilli(1728590000000)
	e.positions["CLAIMTEST-USDT-SWAP"] = claimTestPos(openT)

	id, reused, _ := e.placeOCOWithPrice("CLAIMTEST-USDT-SWAP", "sell", 100, 0.65, 0.55)
	if !reused || id != "ok-1" {
		t.Fatalf("合法保护单应复用(reused=true, id=ok-1), got id=%q reused=%v", id, reused)
	}
	if cancelN, placeN := m.counts(); cancelN != 0 || placeN != 0 {
		t.Fatalf("复用时不得撤旧/挂新, cancelN=%d placeN=%d", cancelN, placeN)
	}
}

// TestPlaceOCOWithPrice_孤儿单撤旧挂新 [⑤] 校验不过(张数偏差>25%)不得复用:
// 撤掉孤儿单换挂本仓 OCO。
func TestPlaceOCOWithPrice_孤儿单撤旧挂新(t *testing.T) {
	m := &mockOKX{cancelOK: true}
	m.algoRows = []map[string]interface{}{{
		"algoId": "orphan-1", "instId": "CLAIMTEST-USDT-SWAP",
		"side": "buy", "sz": "130", "slTriggerPx": "0.65", "cTime": "1728600000000",
	}} // sz 70 vs 仓位 100 = 偏差30% > 25% → 孤儿
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e.positions["CLAIMTEST-USDT-SWAP"] = claimTestPos(time.UnixMilli(1728590000000))

	id, reused, _ := e.placeOCOWithPrice("CLAIMTEST-USDT-SWAP", "sell", 100, 0.65, 0.55)
	if reused {
		t.Fatalf("孤儿单不得复用, got id=%q", id)
	}
	if id != "new-1" {
		t.Fatalf("撤旧后应挂新OCO(new-1), got id=%q", id)
	}
	if cancelN, placeN := m.counts(); cancelN != 1 || placeN != 1 {
		t.Fatalf("应撤孤儿1次+挂新1次, got cancelN=%d placeN=%d", cancelN, placeN)
	}
}

// TestPlaceOCOWithPrice_撤孤儿失败failClosed [⑤] 撤失败=双单风险:
// 标 NeedsStopGuard 且不挂新单(fail-closed)。
func TestPlaceOCOWithPrice_撤孤儿失败failClosed(t *testing.T) {
	m := &mockOKX{cancelOK: false}
	m.algoRows = []map[string]interface{}{{
		"algoId": "orphan-1", "instId": "CLAIMTEST-USDT-SWAP",
		"side": "buy", "sz": "130", "slTriggerPx": "0.65", "cTime": "1728600000000",
	}}
	cli := startMockOKX(t, m)
	e := NewExecutor(cli, 5, 0.0005, 2, 3, 120, 120, 1.5)
	e.positions["CLAIMTEST-USDT-SWAP"] = claimTestPos(time.UnixMilli(1728590000000))

	id, reused, _ := e.placeOCOWithPrice("CLAIMTEST-USDT-SWAP", "sell", 100, 0.65, 0.55)
	if id != "" || reused {
		t.Fatalf("撤孤儿失败必须不挂新单(fail-closed), got id=%q reused=%v", id, reused)
	}
	if _, placeN := m.counts(); placeN != 0 {
		t.Fatalf("撤失败后不得挂新单(孤儿还在=双单反向开仓风险), placeN=%d", placeN)
	}
	if !e.positions["CLAIMTEST-USDT-SWAP"].NeedsStopGuard {
		t.Fatal("撤失败必须标 NeedsStopGuard 交看门狗")
	}
}
