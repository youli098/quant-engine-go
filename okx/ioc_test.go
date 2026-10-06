package okx

import (
	"sync"
	"testing"
)

// [2026-10-06 IOC入场] 入场单必须带 timeInForce=ioc(立即成交或取消, 绝不排队)。
// 根治逆向选择: 排队单只在价格逆向时成交=赢单全漏(实测45%成交率, 漏的全是赢单),
// IOC 立即撮合; px=对手价±滑点窗为价格上限, 薄盘口超出窗口自动取消不被咬。
func TestPlaceOrderIOC_SendsTimeInForceIOC(t *testing.T) {
	var bodies []map[string]string
	var mu sync.Mutex
	srv := orderCaptureServer(0, &bodies, &mu)
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	_, err := c.PlaceOrderIOC("BTC-USDT-SWAP", "sell", "short", "limit", "1", "100")
	if err != nil {
		t.Fatalf("PlaceOrderIOC: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("无下单请求记录")
	}
	b := bodies[0]
	if b["timeInForce"] != "ioc" {
		t.Fatalf("timeInForce=%q, 必须为 ioc", b["timeInForce"])
	}
	if b["ordType"] != "limit" {
		t.Fatalf("ordType=%q, 必须为 limit(IOC限价, 价格上限保护)", b["ordType"])
	}
	if b["clOrdId"] == "" {
		t.Fatal("缺 clOrdId(幂等键)")
	}
}

// PlaceOrder(非IOC路径)不得误带 timeInForce — 保证其他调用方(平仓/减仓)行为不变。
func TestPlaceOrder_NoTimeInForceByDefault(t *testing.T) {
	var bodies []map[string]string
	var mu sync.Mutex
	srv := orderCaptureServer(0, &bodies, &mu)
	defer srv.Close()

	c := newAuditClient(t, srv)
	ch := make(chan struct{}, 10)
	drainBucket(ch, 10)
	c.rateLimit = ch

	_, err := c.PlaceOrder("BTC-USDT-SWAP", "sell", "short", "limit", "1", "100")
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("无下单请求记录")
	}
	if v, ok := bodies[0]["timeInForce"]; ok && v != "" {
		t.Fatalf("PlaceOrder 不应带 timeInForce, 实际 %q", v)
	}
}
