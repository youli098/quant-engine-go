package trade

import (
	"strings"
	"testing"
)

// 止盈改限价、止损保持市价（用户要求「平仓改成限价单」）。
//
// OKX PlaceAlgoOrder 的 tpOrdPx/slOrdPx："-1" 表示市价委托，其他值表示限价委托价。
//
// 为什么止损不能一起改：止损触发时价格正朝不利方向冲，限价单挂在触发价上
// 根本吃不到，会被一路穿过去 —— 止损形同虚设直到强平。
// 07-30 ACH -3.21 就是止损没执行一路到强平的形态。

func TestTpLimitPx_返回具体价格而非市价标记(t *testing.T) {
	cases := []float64{0.00522091, 1.2345, 63.76, 63995.9091}
	for _, tp := range cases {
		got := tpLimitPx(tp, 0)
		if got == slOrdPxMarket {
			t.Fatalf("tp=%v 的委托价不该是市价标记 %q", tp, slOrdPxMarket)
		}
		if got != formatPrice(tp) {
			t.Errorf("tp=%v → %q，期望 %q（tickSz未知时回退formatPrice）", tp, got, formatPrice(tp))
		}
		if strings.HasPrefix(got, "-") {
			t.Errorf("tp=%v → %q，委托价不该为负", tp, got)
		}
	}
}

func TestTpLimitPx_按tickSz对齐(t *testing.T) {
	// 发往 OKX 的委托价必须对齐 tickSz，否则 51000 Parameter px error
	got := tpLimitPx(61.84723, 0.1)
	if got != "61.8" {
		t.Errorf("tickSz=0.1 → %q，期望 61.8", got)
	}
	got = tpLimitPx(0.00522091, 0.00001)
	if got != "0.00522" {
		t.Errorf("tickSz=0.00001 → %q，期望 0.00522", got)
	}
}

func TestSlOrdPxMarket_必须是市价标记(t *testing.T) {
	// 这个常量是止损保护的最后一道 —— 任何改动都必须显式地推翻本测试
	if slOrdPxMarket != "-1" {
		t.Fatalf("止损委托价必须为 OKX 的市价标记 \"-1\"，当前 %q。"+
			"改成限价会让止损吃不到、一路穿到强平", slOrdPxMarket)
	}
}

func TestOCO_止盈限价止损市价_参数顺序(t *testing.T) {
	// PlaceAlgoOrder(instID, side, posSide, sz, tpTriggerPx, tpOrdPx, slTriggerPx, slOrdPx)
	// 复刻 placeOCO 里的实参构造，确认「限价给了止盈、市价给了止损」没写反。
	const sl, tp, tick = 66.3104, 61.8472, 0.0001
	tpTrigger := formatPriceTickSz(tp, tick)
	tpOrd := tpLimitPx(tp, tick)
	slTrigger := formatPriceTickSz(sl, tick)
	slOrd := slOrdPxMarket

	if tpOrd == slOrdPxMarket {
		t.Error("止盈委托价成了市价 —— maker 优惠拿不到")
	}
	if slOrd != slOrdPxMarket {
		t.Error("止损委托价不是市价 —— 止损可能吃不到")
	}
	if tpTrigger != tpOrd {
		t.Errorf("止盈触发价 %s 与委托价 %s 应相同", tpTrigger, tpOrd)
	}
	if slTrigger == slOrd {
		t.Errorf("止损触发价与委托价不该都是 %s", slTrigger)
	}
	// 做空的止损价在入场价上方、止盈在下方；反了会立刻成交
	if sl <= tp {
		t.Errorf("本例为做空：止损 %v 应高于止盈 %v", sl, tp)
	}
}

func TestFormatPrice_小币不用科学计数法(t *testing.T) {
	// 限价委托价要发给 OKX，科学计数法会被拒（51000 Parameter px error）
	for _, px := range []float64{0.00000123, 0.00502010, 0.0001} {
		got := formatPrice(px)
		if strings.ContainsAny(got, "eE") {
			t.Errorf("px=%v → %q 含科学计数法，OKX 会拒单", px, got)
		}
	}
}

func TestFormatPriceTickSz_非十进制tickSz(t *testing.T) {
	// 旧 decimals 计数把 0.25 算成 1 位 → "61.8" 而非 "61.75" → 51000
	if got := formatPriceTickSz(61.80, 0.25); got != "61.75" {
		t.Errorf("tickSz=0.25 → %q，期望 61.75", got)
	}
	if got := formatPriceTickSz(61.8472, 0.1); got != "61.8" {
		t.Errorf("tickSz=0.1 → %q，期望 61.8", got)
	}
	if got := formatSize(0.076, 0.01); got != "0.07" {
		t.Errorf("lotSz=0.01 size=0.076 → %q，期望 0.07", got)
	}
}

func TestFormatPriceTickSz_禁止科学计数法(t *testing.T) {
	for _, px := range []float64{0.00000123, 0.00502010, 0.0001, 63995.9091} {
		got := formatPriceTickSz(px, 0.00001)
		if strings.ContainsAny(got, "eE") {
			t.Errorf("px=%v tickSz=0.00001 → %q 含科学计数法", px, got)
		}
	}
}
