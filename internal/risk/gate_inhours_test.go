package risk

import (
	"strings"
	"testing"
	"time"

	"quant-engine/internal/contract"
)

// [P2-5b 2026-10-21] inHours a==b 双义收敛的行为级测试。
//
// 对旧实现红: 旧 inHours 对 a==b(如 "0-0")落入跨午夜分支 h>=a||h<b 恒真 ——
// 静默=全天放行(fail-open), 而 parseHHMMRange 对同样 a==b 早已判非法(P2-5)。
// 同一窗口串两套语义, 坏配置("0-0" 想禁全天却被当全天放行)静默放毒。
// 修复后 a==b → parsed=false(fail-closed), 与 parseHHMMRange 对齐。

func riskHour(h int) time.Time {
	return time.Date(2026, time.October, 21, h, 30, 0, 0, AsiaShanghai)
}

// '0-0' 必须判非法(parsed=false)且不放行。旧实现: (true, true) 全天放行 → 红。
func TestInHours_AEqualB判非法不放行(t *testing.T) {
	for _, spec := range []string{"0-0", "12-12", "24-24", "6-6"} {
		for _, h := range []int{0, 6, 12, 23} {
			ok, parsed := inHours(spec, riskHour(h))
			if parsed {
				t.Fatalf("inHours(%q) 必须 parsed=false(a==b 与 parseHHMMRange 对齐判非法), h=%d 时 parsed=true", spec, h)
			}
			if ok {
				t.Fatalf("inHours(%q) 非法串不得放行, h=%d 时 ok=true(旧码=全天放行 fail-open)", spec, h)
			}
		}
	}
}

// 现役语义不变钉子: '6-23' / '0-24' / '23-6' 在修复前后行为一致。
// (旧实现这些用例是绿的 —— 专防修复过头把 a<b 或跨午夜语义改坏。)
func TestInHours_现有语义不变(t *testing.T) {
	cases := []struct {
		spec string
		h    int
		ok   bool
	}{
		{"6-23", 6, true},
		{"6-23", 12, true},
		{"6-23", 22, true},
		{"6-23", 5, false},
		{"6-23", 23, false}, // [a,b) 含头不含尾
		{"0-24", 0, true},
		{"0-24", 12, true},
		{"0-24", 23, true}, // '0-24' 是 a<b 全天窗, 非 a==b, 不受影响
		{"23-6", 23, true}, // 跨午夜 a>b
		{"23-6", 3, true},
		{"23-6", 6, false},
		{"23-6", 12, false},
	}
	for _, c := range cases {
		ok, parsed := inHours(c.spec, riskHour(c.h))
		if !parsed {
			t.Fatalf("inHours(%q) h=%d 不得判非法", c.spec, c.h)
		}
		if ok != c.ok {
			t.Fatalf("inHours(%q) h=%d = %v, want %v(现役语义不得变)", c.spec, c.h, ok, c.ok)
		}
	}
}

// session 闸整链行为: buy 窗配 '0-0' → 任何时刻都禁开 + 解析失败理由。
// 旧实现: inHours 返回放行 → Allow=true 全天放毒 → 红。
func TestSessionGate_ZeroWindow_全天禁开(t *testing.T) {
	g := sessionGate{on: true, buy: "0-0", sell: "0-0"}
	st := &PortfolioState{}
	sig := &contract.Signal{Symbol: "X", Side: contract.SideBuy}
	for _, h := range []int{0, 12, 23} {
		allow, reason := g.Allow(sig, st, contract.MarketCtx{NowMs: riskHour(h).UnixMilli(), Backtest: true})
		if allow {
			t.Fatalf("h=%d: '0-0' 坏串必须 fail-closed 禁开, 旧码却全天放行", h)
		}
		if !strings.Contains(reason, "解析失败") {
			t.Fatalf("h=%d: 拦截理由应为解析失败, 实际 %q", h, reason)
		}
	}
}

// ValidateWindowSpecs 启动红字: '0-0' 必须进 bad 表(与 parseHHMMRange 的 P2-5 判罚一致)。
// 旧实现: inHours("0-0") parsed=true → 不标红 → 红。
func TestValidateWindowSpecs_AEqualB标红(t *testing.T) {
	bad := ValidateWindowSpecs(Config{SessionBuy: "0-0", SessionSell: "6-23"})
	if _, ok := bad["gates.session_buy"]; !ok {
		t.Fatalf("gates.session_buy='0-0' 应被标红, bad=%v", bad)
	}
	if _, ok := bad["gates.session_sell"]; ok {
		t.Fatalf("gates.session_sell='6-23' 是合法窗, 不得标红, bad=%v", bad)
	}
}
