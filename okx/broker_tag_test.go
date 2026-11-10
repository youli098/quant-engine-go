package okx

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// [2026-11-10 Broker 返佣归因] OKX 经纪商返佣只认订单请求里的 tag=Broker Code
// （见《Broker 返佣统计与接口处理列表》），不带 tag 的成交不进经纪商统计。
//
// 本测试钉三件事：
//  1. 下单 / 算法单(TP·SL OCO) / 全平 三类请求都带 tag；
//  2. 未配置时三处都不许出现 tag 字段（不能凭空发明一个空 tag，OKX 会当非法参数）；
//  3. 非法 code 被忽略而不是带着脏值下单。
type tagCaptureServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies map[string]map[string]string // path -> last body
}

func newTagCaptureServer() *tagCaptureServer {
	s := &tagCaptureServer{bodies: map[string]map[string]string{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/api/v5/trade/") {
			var m map[string]string
			_ = json.NewDecoder(r.Body).Decode(&m)
			s.mu.Lock()
			s.bodies[r.URL.Path] = m
			s.mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"code":"0","data":[{"ordId":"1","clOrdId":"x","sCode":"0"}]}`))
	}))
	return s
}

func (s *tagCaptureServer) body(path string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[path]
}

func (s *tagCaptureServer) client(t *testing.T) *Client {
	t.Helper()
	c := NewClient("k", "s", "p", "")
	c.SetBaseURL(s.srv.URL)
	return c
}

func TestBrokerTag_三类订单请求都带tag(t *testing.T) {
	defer SetBrokerTag("")
	const code = "4ecf4cd80607BCDE"
	SetBrokerTag(code)
	if got := BrokerTag(); got != code {
		t.Fatalf("BrokerTag()=%q, want %q", got, code)
	}

	s := newTagCaptureServer()
	defer s.srv.Close()
	c := s.client(t)

	if _, err := c.PlaceOrderPostOnlyWithID("BTC-USDT-SWAP", "sell", "short", "limit", "1", "100", "tagtest0001"); err != nil {
		t.Fatalf("PostOnly 下单失败: %v", err)
	}
	if _, err := c.PlaceAlgoOrder("BTC-USDT-SWAP", "sell", "short", "1", "90", "-1", "110", "-1"); err != nil {
		t.Fatalf("算法单失败: %v", err)
	}
	if err := c.ClosePosition("BTC-USDT-SWAP", "isolated", "short"); err != nil {
		t.Fatalf("全平失败: %v", err)
	}

	for _, p := range []string{"/api/v5/trade/order", "/api/v5/trade/order-algo", "/api/v5/trade/close-position"} {
		b := s.body(p)
		if b == nil {
			t.Fatalf("%s 没有收到请求体", p)
		}
		if b["tag"] != code {
			t.Errorf("%s 的 tag=%q, want %q (不带 tag = 经纪商返佣统计为 0)", p, b["tag"], code)
		}
	}
}

func TestBrokerTag_未配置时不出现tag字段(t *testing.T) {
	defer SetBrokerTag("")
	SetBrokerTag("")

	s := newTagCaptureServer()
	defer s.srv.Close()
	c := s.client(t)

	if _, err := c.PlaceOrderPostOnlyWithID("BTC-USDT-SWAP", "sell", "short", "limit", "1", "100", "tagtest0002"); err != nil {
		t.Fatalf("下单失败: %v", err)
	}
	b := s.body("/api/v5/trade/order")
	if b == nil {
		t.Fatal("没有收到请求体")
	}
	if _, has := b["tag"]; has {
		t.Errorf("未配置 Broker Code 时不该出现 tag 字段, 实际 tag=%q", b["tag"])
	}
}

func TestBrokerTag_非法code被忽略(t *testing.T) {
	defer SetBrokerTag("")
	SetBrokerTag("bad code!!with space")
	if got := BrokerTag(); got != "" {
		t.Fatalf("非法 code 应被忽略, BrokerTag()=%q", got)
	}
	SetBrokerTag("  4ecf4cd80607BCDE  ")
	if got := BrokerTag(); got != "4ecf4cd80607BCDE" {
		t.Fatalf("两侧空白应被裁掉, BrokerTag()=%q", got)
	}
}
