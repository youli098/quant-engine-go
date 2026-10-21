package okx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// [幂等键基建 2026-10-21] clOrdID 注入 / 按 ID 查实三态 / 幂等去重分类 的行为级测试。
//
// 对旧实现全红: 旧 okx/client.go 根本没有 PlaceOrderIOCWithID / PlaceOrderPostOnlyWithID /
// GetOrderByClOrdID / IsDupClOrdID 四个符号(整个包编译失败=红), 且 placeOrderTif 内部
// 恒 newClOrdID() 生成、无法注入调用方 ID —— "调用方 clOrdID 透传"断言在旧码上无从谈起
// (这正是 P0-3 存疑项: 调用方级重试换新 id → 超时假失败后双开双倍仓位)。

// idemOrderServer 幂等基建测试专用 mock:
//   - POST /api/v5/trade/order: 记录 body, 前 failN 次 500, 之后按 postResp 应答;
//   - GET  /api/v5/trade/order: 记录 query, 按 getResp 应答(getStatus!=0 时直接回该状态码);
//   - 其余(instruments 等): 空成功(min-notional 预检 fail-open 路径)。
type idemOrderServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	bodies  []map[string]string
	queries []map[string]string
	postN   int
}

func newIdemOrderServer(failN int, postResp, getResp string, getStatus int) *idemOrderServer {
	s := &idemOrderServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && strings.Contains(r.URL.Path, "/trade/order"):
			var m map[string]string
			_ = json.NewDecoder(r.Body).Decode(&m)
			s.mu.Lock()
			s.bodies = append(s.bodies, m)
			s.postN++
			n := s.postN
			s.mu.Unlock()
			if n <= failN {
				w.WriteHeader(500)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(postResp))
		case r.Method == "GET" && r.URL.Path == "/api/v5/trade/order":
			q := map[string]string{}
			for k, v := range r.URL.Query() {
				if len(v) > 0 {
					q[k] = v[0]
				}
			}
			s.mu.Lock()
			s.queries = append(s.queries, q)
			s.mu.Unlock()
			if getStatus != 0 {
				w.WriteHeader(getStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(getResp))
		default:
			// instruments 等 → 空规格, min-notional 预检走 fail-open
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []interface{}{}})
		}
	}))
	return s
}

func (s *idemOrderServer) close()          { s.srv.Close() }
func (s *idemOrderServer) url() string     { return s.srv.URL }
func (s *idemOrderServer) postBodies() []map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]string, len(s.bodies))
	copy(out, s.bodies)
	return out
}
func (s *idemOrderServer) getQueries() []map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]string, len(s.queries))
	copy(out, s.queries)
	return out
}

func newIdemClient(t *testing.T, s *idemOrderServer) *Client {
	t.Helper()
	c := NewClient("k", "s", "p", "")
	c.SetBaseURL(s.url())
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch
	ch2 := make(chan struct{}, 10)
	drainBucket(ch2, 10)
	c.syncLimit = ch2
	return c
}

const postOK = `{"code":"0","data":[{"ordId":"1","clOrdId":"","sCode":"0","sMsg":""}]}`

// ---- ① clOrdID 注入透传 ----

// 调用方注入的 clOrdID 必须原样进 POST body, 且 doRequest 重试间不漂移。
// 旧实现红: PlaceOrderIOCWithID 不存在; 且 placeOrderTif 恒 newClOrdID(), 调用方无法
// 携带自己的 ID → 调用方级重试必然换新 id → 超时假失败后双开(P0-3 存疑项)。
func TestPlaceOrderIOCWithID_注入clOrdID透传且重试间稳定(t *testing.T) {
	s := newIdemOrderServer(2, postOK, "", 0)
	defer s.close()
	c := newIdemClient(t, s)

	const want = "callerid12345678901234567890123" // 调用方生成的幂等键
	res, err := c.PlaceOrderIOCWithID("BTC-USDT-SWAP", "buy", "long", "limit", "1", "100", want)
	if err != nil {
		t.Fatalf("PlaceOrderIOCWithID: %v", err)
	}
	if res == nil || res.OrderID != "1" {
		t.Fatalf("应返回 OrderResult, got %+v", res)
	}
	bodies := s.postBodies()
	if len(bodies) < 2 {
		t.Fatalf("应有重试记录(前2次500), 实际 %d 次", len(bodies))
	}
	for i, b := range bodies {
		if b["clOrdId"] != want {
			t.Fatalf("第%d次请求 clOrdId=%q, 必须透传调用方 ID %q(重试间不得漂移)", i, b["clOrdId"], want)
		}
		if b["timeInForce"] != "ioc" {
			t.Fatalf("第%d次请求 timeInForce=%q, IOC 路径必须 ioc", i, b["timeInForce"])
		}
	}
}

// PostOnly 路径同样必须透传调用方 clOrdID(带 postOnly=true 标志不丢)。
// 旧实现红: PlaceOrderPostOnlyWithID 不存在, body 里 clOrdId 恒为内部 newClOrdID()。
func TestPlaceOrderPostOnlyWithID_注入clOrdID透传(t *testing.T) {
	s := newIdemOrderServer(0, postOK, "", 0)
	defer s.close()
	c := newIdemClient(t, s)

	const want = "postonlyid012345678901234567890"
	_, err := c.PlaceOrderPostOnlyWithID("BTC-USDT-SWAP", "sell", "short", "limit", "1", "100", want)
	if err != nil {
		t.Fatalf("PlaceOrderPostOnlyWithID: %v", err)
	}
	bodies := s.postBodies()
	if len(bodies) != 1 {
		t.Fatalf("应恰好 1 次下单请求, 实际 %d", len(bodies))
	}
	b := bodies[0]
	if b["clOrdId"] != want {
		t.Fatalf("clOrdId=%q, 必须透传调用方 ID %q", b["clOrdId"], want)
	}
	if b["postOnly"] != "true" {
		t.Fatalf("postOnly=%q, PostOnly 路径标志不得丢", b["postOnly"])
	}
}

// 原方法(不带 ID)委托 WithID 后行为不变: 自动生成非空 clOrdID 且重试间稳定。
// 旧实现此测试是绿的(原行为), 但重构后必须保持 —— 防"顺手"改掉原路径。
func TestPlaceOrderIOC_原方法行为不变自动生成稳定ID(t *testing.T) {
	s := newIdemOrderServer(2, postOK, "", 0)
	defer s.close()
	c := newIdemClient(t, s)

	if _, err := c.PlaceOrderIOC("BTC-USDT-SWAP", "buy", "long", "limit", "1", "100"); err != nil {
		t.Fatalf("PlaceOrderIOC: %v", err)
	}
	bodies := s.postBodies()
	if len(bodies) < 2 {
		t.Fatalf("应有重试记录, 实际 %d", len(bodies))
	}
	first := bodies[0]["clOrdId"]
	if first == "" {
		t.Fatal("自动生成路径缺 clOrdId")
	}
	for i, b := range bodies {
		if b["clOrdId"] != first {
			t.Fatalf("第%d次 clOrdId=%q 与首次 %q 不一致", i, b["clOrdId"], first)
		}
	}
}

// ---- ② GetOrderByClOrdID 三态映射 ----

const (
	getFilled   = `{"code":"0","data":[{"ordId":"1","state":"filled","accFillSz":"3","sCode":"0","sMsg":""}]}`
	getLive     = `{"code":"0","data":[{"ordId":"1","state":"live","accFillSz":"","sCode":"0","sMsg":""}]}`
	getPartial  = `{"code":"0","data":[{"ordId":"1","state":"partially_filled","accFillSz":"1","sCode":"0","sMsg":""}]}`
	getCanceled = `{"code":"0","data":[{"ordId":"1","state":"canceled","accFillSz":"","sCode":"0","sMsg":""}]}`
	getNotFound = `{"code":"1","data":[{"ordId":"","clOrdId":"","sCode":"51603","sMsg":"Order does not exist"}]}`
)

// 三态契约(与 trade 层钉死): 状态映射 state=filled→filled=true;
// live/partially_filled→exists=true filled=false; canceled→exists=true filled=false;
// 查无此单(sCode=51603)→exists=false; 查询失败→err!=nil(未知态, 绝不冒充"不存在")。
// 旧实现红: GetOrderByClOrdID 不存在(旧码只有按 ordId 查的 GetOrderState, 无法按
// 幂等键查实, P0-3 建议B 落不了地)。
func TestGetOrderByClOrdID_三态映射(t *testing.T) {
	cases := []struct {
		name        string
		resp        string
		wantExists  bool
		wantFilled  bool
		wantFillSz  string
		wantErr     bool
	}{
		{"filled→已完全成交", getFilled, true, true, "3", false},
		{"live→存在未成交", getLive, true, false, "", false},
		{"partially_filled→存在未完全成交", getPartial, true, false, "1", false},
		{"canceled→存在未完全成交", getCanceled, true, false, "", false},
		{"sCode=51603→确定不存在", getNotFound, false, false, "", false},
		{"code=0空data→确定不存在", `{"code":"0","data":[]}`, false, false, "", false},
		{"未知state→err未知态", `{"code":"0","data":[{"ordId":"1","state":"weird","accFillSz":"","sCode":"0"}]}`, false, false, "", true},
		{"非51603的sCode→err未知态", `{"code":"1","data":[{"ordId":"","sCode":"50000","sMsg":"oops"}]}`, false, false, "", true},
	}
	for _, tc := range cases {
		s := newIdemOrderServer(0, postOK, tc.resp, 0)
		c := newIdemClient(t, s)
		exists, filled, sz, err := c.GetOrderByClOrdID("BTC-USDT-SWAP", "idem-1")
		s.close()
		if tc.wantErr {
			if err == nil {
				t.Fatalf("%s: 应返回 err(未知态), 实际 (%v,%v,%q,nil)", tc.name, exists, filled, sz)
			}
			if exists || filled {
				t.Fatalf("%s: err 时不得声称 exists/filled", tc.name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: 不应报错: %v", tc.name, err)
		}
		if exists != tc.wantExists || filled != tc.wantFilled || sz != tc.wantFillSz {
			t.Fatalf("%s: got (exists=%v filled=%v sz=%q), want (%v,%v,%q)",
				tc.name, exists, filled, sz, tc.wantExists, tc.wantFilled, tc.wantFillSz)
		}
	}
}

// 查询必须走 GET /api/v5/trade/order?instId=&clOrdId=(按幂等键查, 不是按 ordId)。
// 旧实现红: 无此查询路径。
func TestGetOrderByClOrdID_查询参数instId与clOrdId(t *testing.T) {
	s := newIdemOrderServer(0, postOK, getFilled, 0)
	defer s.close()
	c := newIdemClient(t, s)

	if _, _, _, err := c.GetOrderByClOrdID("BTC-USDT-SWAP", "idem-xyz"); err != nil {
		t.Fatalf("GetOrderByClOrdID: %v", err)
	}
	qs := s.getQueries()
	if len(qs) != 1 {
		t.Fatalf("应恰好 1 次查询, 实际 %d", len(qs))
	}
	if qs[0]["instId"] != "BTC-USDT-SWAP" || qs[0]["clOrdId"] != "idem-xyz" {
		t.Fatalf("查询参数错误: %+v", qs[0])
	}
}

// 查询失败(HTTP 400)必须报 err(未知态), 绝不能返回 exists=false 被调用方当
// "确定不存在"换新 ID 重下 —— 那正是双开事故入口。
// 旧实现红: 无此函数。
func TestGetOrderByClOrdID_查询失败为未知态不冒充不存在(t *testing.T) {
	s := newIdemOrderServer(0, postOK, "", 400)
	defer s.close()
	c := newIdemClient(t, s)

	exists, filled, sz, err := c.GetOrderByClOrdID("BTC-USDT-SWAP", "idem-1")
	if err == nil {
		t.Fatalf("查询失败必须 err(未知态), 实际 (exists=%v filled=%v sz=%q)", exists, filled, sz)
	}
	if exists || filled || sz != "" {
		t.Fatalf("err 时返回值必须零值: (exists=%v filled=%v sz=%q)", exists, filled, sz)
	}
}

// ---- ③ IsDupClOrdID 幂等去重错误分类 ----

// 51016(重复 clOrdId)/文字面 duplicate clOrdId 必须识别为幂等去重信号;
// 其他拒单(51008 保证金不足等)与 nil 不得误判。
// 旧实现红: IsDupClOrdID 不存在, 调用方无法区分"重放被去重"(首单已在交易所)与
// 真失败 → 重放撞 51016 被当失败再换新 id 重下 = 双开。
func TestIsDupClOrdID_分类(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil不误判", nil, false},
		{"sCode=51016=幂等去重", errors.New(`下单失败: sCode=51016 sMsg=Duplicate clOrdId (raw=...)`), true},
		{"大写Duplicate clOrdId文字面", errors.New(`PostOnly下单失败: sCode=51016 sMsg=Duplicate clOrdId`), true},
		{"独立文字面Duplicate clOrdId", errors.New("OKX: Duplicate clOrdId"), true},
		{"51008保证金不足=真失败", errors.New(`下单失败: sCode=51008 sMsg=Insufficient balance`), false},
		{"51121规格不符=真失败", errors.New(`下单失败: sCode=51121 sMsg=sz error`), false},
		{"51004超限=真失败", errors.New(`下单失败: sCode=51004 sMsg=exceed limit`), false},
	}
	for _, tc := range cases {
		if got := IsDupClOrdID(tc.err); got != tc.want {
			t.Fatalf("%s: IsDupClOrdID(%v)=%v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// 端到端幂等断路: 重放同一 clOrdID 下单 → OKX 回 51016 → IsDupClOrdID 识别 →
// 调用方转 GetOrderByClOrdID 查实首单(此处 filled) → 不再重下。
// 旧实现红: 三个符号都不存在, 整条断路无从搭起。
func Test幂等断路_重放51016后查实已成交不再重下(t *testing.T) {
	s := newIdemOrderServer(0,
		`{"code":"0","data":[{"ordId":"","sCode":"51016","sMsg":"Duplicate clOrdId"}]}`,
		getFilled, 0)
	defer s.close()
	c := newIdemClient(t, s)

	const idem = "retryid01234567890123456789012"
	_, err := c.PlaceOrderIOCWithID("BTC-USDT-SWAP", "buy", "long", "limit", "1", "100", idem)
	if err == nil {
		t.Fatal("重放应被 51016 拒")
	}
	if !IsDupClOrdID(err) {
		t.Fatalf("51016 应被分类为幂等去重: %v", err)
	}
	// 撞 51016 = 首单已在交易所 → 查实, 不换新 id 重下
	exists, filled, sz, qerr := c.GetOrderByClOrdID("BTC-USDT-SWAP", idem)
	if qerr != nil || !exists || !filled || sz != "3" {
		t.Fatalf("查实应为已完全成交: exists=%v filled=%v sz=%q err=%v", exists, filled, sz, qerr)
	}
	if n := len(s.postBodies()); n != 1 {
		t.Fatalf("断路后不得再下单, 实际下单 %d 次", n)
	}
}
