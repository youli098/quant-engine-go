package okx

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// ============ [P0-3] checkOrderResp 幂等白名单不得吞真实拒单 ============

// TestCheckOrderResp_批量幂等白名单不吞真实拒单 [P0-3]
// 批量响应 [51603(幂等), 51008(真实拒单)] 必须报错: 旧实现在第一行命中白名单就
// return nil, 把 51008 保证金不足的真实拒单一起吞掉 → 上层照建本地持仓 → 幽灵仓。
func TestCheckOrderResp_批量幂等白名单不吞真实拒单(t *testing.T) {
	data := []byte(`{"code":"0","data":[
		{"sCode":"51603","sMsg":"order does not exist"},
		{"sCode":"51008","sMsg":"Insufficient balance"}
	]}`)
	err := checkOrderResp(data, "撤单", "51603", "51169")
	if err == nil {
		t.Fatal("[51603,51008] 批量响应必须报错: 幂等白名单不得吞掉同响应后续行的真实拒单(51008)")
	}
	// 契约: 错误串原样带 sCode 供调用方 strings.Contains 分支
	if !strings.Contains(err.Error(), "51008") {
		t.Fatalf("错误串必须带真实拒单 sCode=51008, got: %v", err)
	}
	// 真实拒单在非幂等行也要报(顺序无关): [51008, 51603]
	data2 := []byte(`{"code":"0","data":[
		{"sCode":"51008","sMsg":"Insufficient balance"},
		{"sCode":"51603","sMsg":"order does not exist"}
	]}`)
	if err := checkOrderResp(data2, "撤单", "51603", "51169"); err == nil || !strings.Contains(err.Error(), "51008") {
		t.Fatalf("[51008,51603] 也必须报错且带 51008, got: %v", err)
	}
}

// TestCheckOrderResp_全幂等返回nil [P0-3]
// [51169] 单行(或全部行都命中白名单)才允许返回 nil。
func TestCheckOrderResp_全幂等返回nil(t *testing.T) {
	if err := checkOrderResp([]byte(`{"code":"0","data":[{"sCode":"51169","sMsg":"no position"}]}`), "撤单", "51603", "51169"); err != nil {
		t.Fatalf("[51169] 单行应幂等成功返回 nil, got: %v", err)
	}
	// 多行全部幂等 → nil
	all := []byte(`{"code":"0","data":[
		{"sCode":"51603","sMsg":"a"},
		{"sCode":"51169","sMsg":"b"}
	]}`)
	if err := checkOrderResp(all, "撤单", "51603", "51169"); err != nil {
		t.Fatalf("全部行命中幂等白名单应返回 nil, got: %v", err)
	}
	// 无白名单场景: 全 0 成功行 → nil
	ok := []byte(`{"code":"0","data":[{"sCode":"0","sMsg":""},{"sCode":"0","sMsg":""}]}`)
	if err := checkOrderResp(ok, "下单"); err != nil {
		t.Fatalf("全成功行应返回 nil, got: %v", err)
	}
}

// TestCheckOrderResp_空sCode视为格式异常报错 [P0-3]
// 空 sCode = 双层错误码结构缺失, 旧实现按成功放行(响应格式异常被当已成交);
// 现在必须报错留痕, 绝不等于成功。
func TestCheckOrderResp_空sCode视为格式异常报错(t *testing.T) {
	for _, raw := range []string{
		`{"code":"0","data":[{"sCode":"","sMsg":""}]}`,
		`{"code":"0","data":[{"sCode":"","sMsg":""},{"sCode":"","sMsg":""}]}`,
		`{"code":"0","data":[{"sCode":"0","sMsg":""},{"sCode":"","sMsg":""}]}`,
		`{"code":"0","data":[{"ordId":"1"}]}`,
	} {
		if err := checkOrderResp([]byte(raw), "下单"); err == nil {
			t.Fatalf("空sCode/缺sCode 必须判为响应格式异常报错(不当成功): %s", raw)
		}
	}
}

// ============ [P0-3] PlaceTriggerOrder 硬阻断(51205 死路) ============

// TestPlaceTriggerOrder_硬阻断51205 [P0-3]
// trigger+reduceOnly 必被 OKX 拒(51205, 实测4/4), 留档函数必须在函数开头硬阻断:
// 返回含 "51205死路禁止调用" 的错误且【不发出任何请求】。
func TestPlaceTriggerOrder_硬阻断51205(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{{"algoId": "a1", "sCode": "0"}},
		})
	}))
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 5)
	drainBucket(ch, 5)
	c.rateLimit = ch

	_, err := c.PlaceTriggerOrder("BTC-USDT-SWAP", "sell", "long", "1", "90", "89")
	if err == nil {
		t.Fatal("PlaceTriggerOrder 必须被硬阻断返回错误(51205死路禁止调用), 不得照发请求")
	}
	if !strings.Contains(err.Error(), "51205死路禁止调用") {
		t.Fatalf("错误串应含 '51205死路禁止调用' 便于调用方/日志定位, got: %v", err)
	}
	if n := atomic.LoadInt64(&hits); n != 0 {
		t.Fatalf("硬阻断后不得发出任何请求, 实际 %d 次", n)
	}
}

// ============ [P2-②] GetPositions 逐行解析: 单行坏行不拖垮整批 ============

func posTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 5)
	drainBucket(ch, 5)
	c.syncLimit = ch
	return c
}

// TestGetPositions_单行坏行不拖垮整批 [P2-②]
// 批量 3 行, 中间行 pos 垃圾值: 必须丢弃该行+logError, 保留其余 2 行返回。
// 旧实现 []Position 整包 Unmarshal, 一行失败 → 整批报错 → 全部持仓失明。
func TestGetPositions_单行坏行不拖垮整批(t *testing.T) {
	c := posTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{
				{"instId": "GOOD1-USDT-SWAP", "pos": "1.5", "availPos": "1.5"},
				{"instId": "BAD-USDT-SWAP", "pos": "garbage", "availPos": "1"},
				{"instId": "GOOD2-USDT-SWAP", "pos": "-2", "availPos": "-2"},
			},
		})
	})
	ps, err := c.GetPositions("SWAP")
	if err != nil {
		t.Fatalf("单行坏行不得拖垮整批: %v", err)
	}
	if len(ps) != 2 {
		t.Fatalf("应保留 2 条好行(丢弃 1 条坏行), 实际 %d: %+v", len(ps), ps)
	}
	if ps[0].Symbol != "GOOD1-USDT-SWAP" || ps[1].Symbol != "GOOD2-USDT-SWAP" {
		t.Fatalf("保留行顺序/内容不符: %+v", ps)
	}
	if ps[0].Size != 1.5 || ps[1].Size != -2 {
		t.Fatalf("保留行 Size 解析错误: %+v", ps)
	}
}

// TestGetPositions_全部行失败才返回错误 [P2-②]
// 全部行都解析失败还返回空列表 = 谎报"无持仓"(比报错危险), 必须返回错误。
func TestGetPositions_全部行失败才返回错误(t *testing.T) {
	c := posTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{
				{"instId": "BAD1-USDT-SWAP", "pos": "garbage"},
				{"instId": "BAD2-USDT-SWAP", "pos": "also-garbage"},
			},
		})
	})
	if _, err := c.GetPositions("SWAP"); err == nil {
		t.Fatal("全部行解析失败必须返回错误, 不得返回空列表谎报无持仓")
	}
}

// TestGetPositions_非行级字段垃圾值宽松归0不拖批 [P2-②]
// liqPx/mgnRatio 等非行级必需字段垃圾值 → 该字段归 0(按不可用消费)+logWarn 留痕,
// 行本身保留; 不再像旧实现那样整批解析失败。
func TestGetPositions_非行级字段垃圾值宽松归0不拖批(t *testing.T) {
	c := posTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": "0",
			"data": []map[string]string{
				{"instId": "OK-USDT-SWAP", "pos": "3", "availPos": "3", "liqPx": "garbage", "mgnRatio": "oops"},
				{"instId": "OK2-USDT-SWAP", "pos": "-1", "availPos": "-1", "liqPx": "58000", "mgnRatio": "0.01"},
			},
		})
	})
	ps, err := c.GetPositions("SWAP")
	if err != nil {
		t.Fatalf("非行级字段垃圾值不得拖垮整批: %v", err)
	}
	if len(ps) != 2 {
		t.Fatalf("两行都应保留, 实际 %d: %+v", len(ps), ps)
	}
	if ps[0].LiquidPrice != 0 || ps[0].MMR != 0 {
		t.Fatalf("垃圾的 liqPx/mgnRatio 应归0(按不可用消费), got liqPx=%v mgnRatio=%v", ps[0].LiquidPrice, ps[0].MMR)
	}
	if ps[0].Size != 3 || ps[1].Size != -1 {
		t.Fatalf("同行 pos 正常值必须保留: %+v", ps)
	}
	if ps[1].LiquidPrice != 58000 || ps[1].MMR != 0.01 {
		t.Fatalf("好行的 liqPx/mgnRatio 必须正常解析: %+v", ps[1])
	}
}
