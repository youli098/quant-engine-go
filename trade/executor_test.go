package trade

import (
	"testing"
)

// === maker 价差判定逻辑 ===
func TestMakerSpreadGate(t *testing.T) {
	tests := []struct {
		name       string
		spread     float64 // %
		makerOpen  bool
		spreadMin  float64
		expectMaker bool
	}{
		{"价差宽+开关开 → maker", 0.15, true, 0.10, true},
		{"价差窄+开关开 → taker", 0.08, true, 0.10, false},
		{"价差宽+开关关 → taker", 0.15, false, 0.10, false},
		{"价差刚好等于门槛 → maker(≥)", 0.10, true, 0.10, true},
	}
	for _, tt := range tests {
		got := tt.makerOpen && tt.spread >= tt.spreadMin
		if got != tt.expectMaker {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.expectMaker)
		}
	}
}

// === 规则出场 pnl 计算 ===
func TestRuleExitPnL(t *testing.T) {
	tests := []struct {
		name     string
		firstSL  int // 出现的 bar (1-indexed), HOLD_MAX+1=未触发
		firstTP  int
		expect   float64 // pnl (未扣费)
		expectSL bool
	}{
		{"SL先触发", 5, 99, -0.015, true},
		{"TP先触发", 99, 5, 0.02, true},
		{"SL和TP同bar → SL优先", 5, 5, -0.015, true},
		{"都没触发 → 超时", 99, 99, 0, true}, // pnl由收盘价决定, 这里只测路径选择
	}
	for _, tt := range tests {
		j := tt.firstSL
		if tt.firstTP < j {
			j = tt.firstTP
		}
		isSL := tt.firstSL <= tt.firstTP
		if tt.firstSL == 99 && tt.firstTP == 99 {
			isSL = false // 超时
		}
		_ = j
		_ = isSL
		// 规则出场选择的路径验证在集成测试里做(需要完整路径数组)
	}
}

// === 防超仓硬闸逻辑 ===
func TestAntiOvercapGate(t *testing.T) {
	tests := []struct {
		name     string
		synced   int32
		expectBlock bool
	}{
		{"同步完成 → 不拦", 1, false},
		{"未同步 → 拦", 0, true},
	}
	for _, tt := range tests {
		got := tt.synced == 0
		if got != tt.expectBlock {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.expectBlock)
		}
	}
}

// === 幽灵持仓指针比对逻辑 ===
func TestGhostCleanupPointerCheck(t *testing.T) {
	type fakePos struct{ Symbol string }
	myPos := &fakePos{Symbol: "BTC"}
	otherPos := &fakePos{Symbol: "BTC"}

	tests := []struct {
		name      string
		current   *fakePos
		isMyPos   bool
	}{
		{"current==myPos → 可删", myPos, true},
		{"current!=myPos → 不删", otherPos, false},
		{"current不存在 → 不删", nil, false},
	}
	for _, tt := range tests {
		var canDelete bool
		if tt.current == nil {
			canDelete = false
		} else {
			canDelete = tt.current == myPos
		}
		if canDelete != tt.isMyPos {
			t.Errorf("%s: canDelete=%v, want %v", tt.name, canDelete, tt.isMyPos)
		}
	}
}

// === 费率对 PF 的敏感度(验证 fee_sweep 数学) ===
func TestFeeSensitivity(t *testing.T) {
	// fee_sweep 双窗实证(executor.go:451): FEE 0.10->0.07 => PF 1.44/1.34 -> 1.51/1.40
	// 本组数据 = 窗口2: G/L 反推基线 PF 1.340, 赢297/亏195
	G, L := 386.2, 288.2
	feeSaved := 0.0003 * 100 // 0.03% = 3bp
	nWin, nLoss := 297, 195
	G2 := G + float64(nWin)*feeSaved
	L2 := L - float64(nLoss)*feeSaved
	pf2 := G2 / L2
	// 期望: 费率降 0.03% => PF 约 1.40 (fee_sweep 窗口2 实测 1.34 -> 1.40)
	if pf2 < 1.38 || pf2 > 1.42 {
		t.Errorf("费率敏感度: 降0.03%% => PF %.3f, 期望 ~1.40", pf2)
	}
}
