package engine

import (
	"strings"
	"testing"
)

// [2026-10-22 ④] 单笔名义硬顶 MAX_NOTIONAL_X_EQUITY 行为级回归。
//
// 背景: 风险闸按"等风险"配仓(每张最坏亏损 = price×ctVal×SL%×RISK_SLIP_K),
// 止损被地板压到 2%~5% 的低波动币 → 名义自动放大到 1.67~4 倍权益,
// 实盘 2026-10-19~22 那批巨亏单(SHAZ $998 / DOOD $539 / IRYS $487)全是这一档。
//
// 判据(2 年×419 币×三种穿仓口径扫描): k=1.0 对多腿 ±2pp/2 年、空腿 -1%/年 ≈ 零成本保险;
// k<=0.8 多腿 -20%(全面降仓) → 默认 1.0, 严禁 0.8 以下。
//
// 本测试钉死四条行为, 防止将来改动把硬顶变成"静默失效"(本项目历史事故模式):
//  1. 名义超顶 → 必削到 权益×k 以内且仍放行
//  2. 名义未超顶 / 恰好等于顶 → 一个字都不动(正常波动币零影响)
//  3. k<=0 → 完全关闭(可回滚)
//  4. 削后跌破 min_notional → fail-closed 拒开, 不硬开碎片单
func TestPerTradeRiskGate_NotionalCap(t *testing.T) {
	const eq = 336.0 // 实盘当前权益量级; MAX_RISK_PCT=0.12 → 单笔最坏风险预算 $40.32

	// ① 超顶必削: SL=4.8%(ATR≈0.3% 档) → 风险闸放行(最坏$36<=$40.32), 名义$500 > $336 顶
	t.Run("超顶必削到顶内", func(t *testing.T) {
		t.Setenv("MAX_RISK_PCT", "0.12")
		t.Setenv("RISK_SLIP_K", "1.5")
		t.Setenv("MAX_NOTIONAL_X_EQUITY", "1.0")
		e := mkGateEngine(1, 1, 1)
		size, ok := e.perTradeRiskGate(gateSym, 4.8, 1, 10, 500, 5, eq, 5)
		if !ok {
			t.Fatal("硬顶削减后仍应放行(只砍不加, 不拒单)")
		}
		if n := size * 1 * 1; n > eq*1.0+1e-9 {
			t.Fatalf("名义硬顶失效: 名义$%.2f > 上限$%.0f", n, eq)
		}
		if size != 336 {
			t.Errorf("应按上限精确削到 336 张(lot=1): got %g", size)
		}
		if len(e.logs) == 0 || !strings.Contains(strings.Join(e.logs, "\n"), "[名义硬顶]") {
			t.Errorf("必须打 [名义硬顶] 日志行(验收线: 运行时真触发), logs=%v", e.logs)
		}
	})

	// ② 未超顶/恰好等于顶 → 不动 (SL=8% 的币名义恰好 1.0 倍权益)
	t.Run("未超顶零影响", func(t *testing.T) {
		t.Setenv("MAX_RISK_PCT", "0.12")
		t.Setenv("RISK_SLIP_K", "1.5")
		t.Setenv("MAX_NOTIONAL_X_EQUITY", "1.0")
		e := mkGateEngine(1, 1, 1)
		if size, ok := e.perTradeRiskGate(gateSym, 8, 1, 10, 300, 5, eq, 5); !ok || size != 300 {
			t.Fatalf("名义$300 <= 顶$336 必须原样放行: size=%g ok=%v", size, ok)
		}
		if size, ok := e.perTradeRiskGate(gateSym, 8, 1, 10, 336, 5, eq, 5); !ok || size != 336 {
			t.Fatalf("名义恰好等于顶(边界)不得再削: size=%g ok=%v", size, ok)
		}
	})

	// ③ k<=0 关闭: 老行为完全保留(回滚开关)
	t.Run("k等于0关闭", func(t *testing.T) {
		t.Setenv("MAX_RISK_PCT", "0.12")
		t.Setenv("RISK_SLIP_K", "1.5")
		t.Setenv("MAX_NOTIONAL_X_EQUITY", "0")
		e := mkGateEngine(1, 1, 1)
		if size, ok := e.perTradeRiskGate(gateSym, 4.8, 1, 10, 500, 5, eq, 5); !ok || size != 500 {
			t.Fatalf("k=0 必须完全关闭硬顶: size=%g ok=%v", size, ok)
		}
	})

	// ④ 削后跌破 min_notional → 拒开(fail-closed, 不硬开碎片单)
	t.Run("削后跌破下限拒开", func(t *testing.T) {
		t.Setenv("MAX_RISK_PCT", "0.12")
		t.Setenv("RISK_SLIP_K", "1.5")
		t.Setenv("MAX_NOTIONAL_X_EQUITY", "1.0")
		e := mkGateEngine(1, 1, 1)
		// 权益 $15 → 顶 $15; 风险闸先削到 25 张; 硬顶再削到 15 张 → 名义$15 < minNotional $20
		if size, ok := e.perTradeRiskGate(gateSym, 4.8, 1, 10, 500, 5, 15, 20); ok {
			t.Fatalf("硬顶削后名义$%g 低于 min_notional $20 必须拒开, 不得硬开碎片单", size)
		}
	})

	// ⑤ 风险闸与硬顶串联不打架: SL=8% size400 → 风险闸削到336 → 硬顶边界不再二次削
	t.Run("风险闸后硬顶不重复削", func(t *testing.T) {
		t.Setenv("MAX_RISK_PCT", "0.12")
		t.Setenv("RISK_SLIP_K", "1.5")
		t.Setenv("MAX_NOTIONAL_X_EQUITY", "1.0")
		e := mkGateEngine(1, 1, 1)
		size, ok := e.perTradeRiskGate(gateSym, 8, 1, 10, 400, 5, eq, 5)
		if !ok || size != 336 {
			t.Fatalf("风险闸削到 336 后硬顶应恰好持平: size=%g ok=%v", size, ok)
		}
	})
}