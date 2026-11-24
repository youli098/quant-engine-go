package trade

import "testing"

// TestGhostSymsFromSkipsShadow 影子仓绝不能判成幽灵仓。
// 历史事故(2026-10-27): 同步把影子仓当幽灵删掉 → 仓位凭空消失(用户看到"仨变俩")、
// 保证金不释放(2 仓真实 $208 显示 $748)、重启后持仓时间被重置。
func TestGhostSymsFromSkipsShadow(t *testing.T) {
	local := map[string]*Position{
		"DOOD-USDT-SWAP": {Symbol: "DOOD-USDT-SWAP", Shadow: true, ShadowMargin: 125},
		"GRVT-USDT-SWAP": {Symbol: "GRVT-USDT-SWAP", Shadow: true, ShadowMargin: 83},
		"BTC-USDT-SWAP":  {Symbol: "BTC-USDT-SWAP", Shadow: false, Filled: true},  // 真仓, OKX 也没有 → 幽灵
		"ETH-USDT-SWAP":  {Symbol: "ETH-USDT-SWAP", Shadow: false, Filled: true},  // 真仓, OKX 有 → 不是幽灵
	}
	okx := map[string]bool{"ETH-USDT-SWAP": true}

	got := ghostSymsFrom(local, okx)

	if got["DOOD-USDT-SWAP"] || got["GRVT-USDT-SWAP"] {
		t.Fatalf("影子仓被判成幽灵仓了: %v", got)
	}
	if !got["BTC-USDT-SWAP"] {
		t.Fatal("真仓 BTC 不在 OKX 里, 应判幽灵仓")
	}
	if got["ETH-USDT-SWAP"] {
		t.Fatal("ETH 在 OKX 里, 不该判幽灵仓")
	}
	if len(got) != 1 {
		t.Fatalf("幽灵仓数量应为 1, 实际 %d: %v", len(got), got)
	}
}

// TestGhostSymsFromNilSafe nil 元素与空表不应 panic
func TestGhostSymsFromNilSafe(t *testing.T) {
	if r := ghostSymsFrom(nil, nil); len(r) != 0 {
		t.Fatalf("空表应返回空, 得到 %v", r)
	}
	local := map[string]*Position{"X": nil}
	if r := ghostSymsFrom(local, map[string]bool{}); !r["X"] {
		t.Fatal("nil 元素应按非影子处理(判幽灵)")
	}
}
// TestClearPositionsKeepsShadow 启动清理必须保留影子仓。
// 事故链(2026-10-27): RestoreShadowPositions 装回 2 仓 → 引擎 core 启动 ClearPositions
// 把整表清空 → 扫描重新开仓 → 仓位消失/保证金累加/持仓时间重置 同时发生。
func TestClearPositionsKeepsShadow(t *testing.T) {
	// [2026-11-24 分表] 影子仓在 shadowPos, 幽灵记录在 positions —— ClearPositions 只碰后者。
	e := &Executor{
		positions: map[string]*Position{
			"GHOST-USDT-SWAP": {Symbol: "GHOST-USDT-SWAP", Shadow: false},
		},
		shadowPos: map[string]*Position{
			"SHA-USDT-SWAP": {Symbol: "SHA-USDT-SWAP", Shadow: true, ShadowMargin: 120},
		},
	}
	e.ClearPositions()

	if _, ok := e.shadowPos["SHA-USDT-SWAP"]; !ok {
		t.Fatal("影子仓被 ClearPositions 清掉了")
	}
	if _, ok := e.shadowPos["GHOST-USDT-SWAP"]; ok {
		t.Fatal("真仓幽灵记录应该被清掉")
	}
	if len(e.shadowPos) != 1 {
		t.Fatalf("应只保留 1 个影子仓, 实际 %d", len(e.shadowPos))
	}
}
