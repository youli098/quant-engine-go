package okx

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestProtectOrders_触发基准mark [2026-10-11 防扫针] 保护单触发基准钉死:
//   trigger 单 triggerPxType=mark | OCO slTriggerPxType=mark + tpTriggerPxType=last
// 背景: 最新价触发会被薄盘口单交易所扎针扫掉(CHIP 10-11 白亏10.9U); 强平按标记价判,
// SL 与强平同基准更安全。TP 显式钉 last 防 OKX 默认值漂移。
func TestProtectOrders_触发基准mark(t *testing.T) {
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

	if _, err := c.PlaceTriggerOrder("BTC-USDT-SWAP", "sell", "long", "1", "90", "89"); err != nil {
		t.Fatalf("PlaceTriggerOrder: %v", err)
	}
	if _, err := c.PlaceAlgoOrder("BTC-USDT-SWAP", "sell", "long", "1", "110", "111", "90", "89"); err != nil {
		t.Fatalf("PlaceAlgoOrder: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("应有 2 次算法单请求, 实际 %d", len(bodies))
	}
	if bodies[0]["triggerPxType"] != "mark" {
		t.Errorf("trigger 单触发基准应为 mark, 实际 %q", bodies[0]["triggerPxType"])
	}
	if bodies[1]["slTriggerPxType"] != "mark" {
		t.Errorf("OCO 止损触发基准应为 mark, 实际 %q", bodies[1]["slTriggerPxType"])
	}
	if bodies[1]["tpTriggerPxType"] != "last" {
		t.Errorf("OCO 止盈触发基准应为 last, 实际 %q", bodies[1]["tpTriggerPxType"])
	}
}
