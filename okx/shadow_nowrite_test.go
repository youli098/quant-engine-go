package okx

import (
	"errors"
	"testing"
)

// TestShadowNoWriteBlocksAllWrites [2026-10-26 纯影子] 行为级回归:
// observe_only=true 时任何交易所写操作必须在发出网络请求前被 fail-closed 挡回。
// 做法: 用一个没有 apiKey/HTTP client 的空 Client —— 若守卫失效, 调用会走到网络层并返回
// 别的错误(或 panic), 断言 err 必须是 ErrShadowNoWrite 才能证明"根本没发出去"。
func TestShadowNoWriteBlocksAllWrites(t *testing.T) {
	c := &Client{}
	SetShadowNoWrite(true)
	defer SetShadowNoWrite(false)

	checks := []struct {
		name string
		call func() error
	}{
		{"PlaceOrder", func() error { _, err := c.PlaceOrder("BTC-USDT-SWAP", "sell", "short", "limit", "1", "100"); return err }},
		{"PlaceOrderReduceOnly", func() error { _, err := c.PlaceOrderReduceOnly("BTC-USDT-SWAP", "buy", "limit", "1", "100"); return err }},
		{"PlaceOrderPostOnly", func() error { _, err := c.PlaceOrderPostOnly("BTC-USDT-SWAP", "sell", "short", "limit", "1", "100"); return err }},
		{"PlaceOrderIOC", func() error { _, err := c.PlaceOrderIOC("BTC-USDT-SWAP", "sell", "short", "ioc", "1", "100"); return err }},
		{"PlaceOrderIOCWithID", func() error {
			_, err := c.PlaceOrderIOCWithID("BTC-USDT-SWAP", "sell", "short", "ioc", "1", "100", "qe1")
			return err
		}},
		{"CancelOrder", func() error { _, err := c.CancelOrder("BTC-USDT-SWAP", "1"); return err }},
		{"PlaceAlgoOrder", func() error {
			_, err := c.PlaceAlgoOrder("BTC-USDT-SWAP", "sell", "short", "1", "90", "90", "110", "110")
			return err
		}},
		{"PlaceTriggerOrder", func() error {
			_, err := c.PlaceTriggerOrder("BTC-USDT-SWAP", "sell", "short", "1", "110", "110")
			return err
		}},
		{"CancelAlgos", func() error { return c.CancelAlgos("1", "BTC-USDT-SWAP") }},
		{"SetLeverage", func() error { return c.SetLeverage("BTC-USDT-SWAP", "10", "isolated") }},
		{"AddPositionMargin", func() error { return c.AddPositionMargin("BTC-USDT-SWAP", 1) }},
		{"ClosePosition", func() error { return c.ClosePosition("BTC-USDT-SWAP", "isolated", "net") }},
		{"Transfer", func() error { return c.Transfer("USDT", "1", "6", "18") }},
	}
	for _, ck := range checks {
		if err := ck.call(); !errors.Is(err, ErrShadowNoWrite) {
			t.Fatalf("%s: want ErrShadowNoWrite, got %v (守卫失效=真单会发出去)", ck.name, err)
		}
	}
}

// TestShadowNoWriteOff 关闭后守卫必须放行(否则影子开不回真交易)。
func TestShadowNoWriteOff(t *testing.T) {
	SetShadowNoWrite(false)
	defer SetShadowNoWrite(false)
	if ShadowNoWrite() {
		t.Fatal("SetShadowNoWrite(false) 未生效")
	}
	c := &Client{}
	if err := c.SetLeverage("BTC-USDT-SWAP", "10", "isolated"); errors.Is(err, ErrShadowNoWrite) {
		t.Fatal("关闭影子后仍被写闸拦截")
	}
}