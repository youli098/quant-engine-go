package trade

import (
	"math"
	"testing"
)

// mkBook 造一侧盘口: prices 从优到劣, 每档 sz 张, ctVal 由调用方决定
func mkBook(prices []float64, sz float64) []LiqLevel {
	out := make([]LiqLevel, 0, len(prices))
	for _, p := range prices {
		out = append(out, LiqLevel{Px: p, PxStr: formatPriceTickSz(p, 1e-8), Sz: sz})
	}
	return out
}

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

// 单档吃满: 滑点必须精确为 0, 挂单价=第一档
func TestRoundTripSlip_单档吃满(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	slip, fill, fillStr, ok := RoundTripSlipBP(book, 100, 1)
	if !ok {
		t.Fatal("应能吃满")
	}
	if slip != 0 {
		t.Fatalf("单档吃满滑点应为 0, 得 %.6fbp", slip)
	}
	if fill != 100 || fillStr == "" {
		t.Fatalf("挂单价应为 100, 得 %.8g (%q)", fill, fillStr)
	}
}

// 多档吃满: 往返 = 单边×2。100×1 + 99×1 = 199/2 = 99.5 → 单边 50bp → 往返 100bp
func TestRoundTripSlip_往返等于单边两倍(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	slip, fill, _, ok := RoundTripSlipBP(book, 150, 1)
	if !ok {
		t.Fatal("应能吃满")
	}
	if !near(slip, 100, 1e-9) {
		t.Fatalf("往返滑点应 100bp, 得 %.6f", slip)
	}
	if fill != 99 {
		t.Fatalf("吃满档位价应为 99, 得 %.8g", fill)
	}
}

// 三档: (100+99+98)/3 = 99 → 单边 100bp → 往返 200bp
func TestRoundTripSlip_三档(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	slip, _, _, ok := RoundTripSlipBP(book, 250, 1)
	if !ok || !near(slip, 200, 1e-9) {
		t.Fatalf("应 200bp, 得 %.6f ok=%v", slip, ok)
	}
}

// ctVal 必须参与美元额计算: 同样张数下 ctVal=100 的深度是 ctVal=1 的 100 倍
// (漏乘会让低价币滑点虚高 4~1000 倍 —— 2026-11-09 实测 ONE ctVal=100 / DOGE=1000)
func TestRoundTripSlip_ctVal换算(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	// ctVal=1: notional 150 要吃到第 2 档 → 4 位小数滑点
	s1, f1, _, ok1 := RoundTripSlipBP(book, 150, 1)
	// ctVal=100: 第一档(100 张×100×100=$1,000,000)就远超 150 → 单档滑点 0
	s2, f2, _, ok2 := RoundTripSlipBP(book, 150, 100)
	if !ok1 || !ok2 {
		t.Fatalf("两口径都应能吃满: %v %v", ok1, ok2)
	}
	if !near(s1, 100, 1e-9) || f1 != 99 {
		t.Fatalf("ctVal=1 应 100bp/99, 得 %.4f/%.8g", s1, f1)
	}
	if s2 != 0 || f2 != 100 {
		t.Fatalf("ctVal=100 应 0bp/100, 得 %.4f/%.8g", s2, f2)
	}
}

// 深度不足: 400 档吃完仍不够 → ok=false 且返回 +Inf (调用方必须 fail-closed)
func TestRoundTripSlip_深度不足(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	slip, _, _, ok := RoundTripSlipBP(book, 400, 1)
	if ok {
		t.Fatal("深度不足必须 ok=false")
	}
	if !math.IsInf(slip, 1) {
		t.Fatalf("深度不足滑点应为 +Inf, 得 %v", slip)
	}
}

// 空盘口/非法参数一律 fail-closed
func TestRoundTripSlip_退化输入(t *testing.T) {
	for _, c := range []struct {
		name     string
		levels   []LiqLevel
		notional float64
		ctVal    float64
	}{
		{"空盘口", nil, 100, 1},
		{"名义为0", mkBook([]float64{100}, 1), 0, 1},
		{"ctVal为0", mkBook([]float64{100}, 1), 100, 0},
		{"最优价非法", []LiqLevel{{Px: 0, PxStr: "0", Sz: 1}}, 100, 1},
		{"全是零数量档", []LiqLevel{{Px: 100, PxStr: "100", Sz: 0}}, 100, 1},
	} {
		if _, _, _, ok := RoundTripSlipBP(c.levels, c.notional, c.ctVal); ok {
			t.Fatalf("%s: 应 ok=false", c.name)
		}
	}
}

// 单调性: 名义越大, 往返滑点不得下降(逐档下压, 只能更差)
func TestRoundTripSlip_随名义单调(t *testing.T) {
	prices := make([]float64, 400)
	for i := range prices {
		prices[i] = 100 - float64(i)*0.05
	}
	book := mkBook(prices, 10)
	last := -1.0
	for n := 100.0; n <= 2000; n += 100 {
		s, _, _, ok := RoundTripSlipBP(book, n, 1)
		if !ok {
			t.Fatalf("名义 %.0f 应能吃满", n)
		}
		if s < last-1e-9 {
			t.Fatalf("名义 %.0f 滑点 %.4f 低于前值 %.4f, 违反单调", n, s, last)
		}
		last = s
	}
}

// 阈值边界语义: 判定用 <= (等于阈值线内, 越过才触发缩单/拒开)
func TestLiqGate_边界与开关(t *testing.T) {
	SetLiqGate(true, 50, "", 10)
	defer SetLiqGate(false, 0, "", 0)
	on, maxBP := LiqGateEnabled()
	if !on || maxBP != 50 {
		t.Fatalf("应 (true,50), 得 (%v,%.2f)", on, maxBP)
	}
	reject := func(slip float64) bool { return slip > maxBP }
	if reject(50) {
		t.Fatal("恰好 50bp 必须放行(<= 语义)")
	}
	if !reject(50.0001) {
		t.Fatal("50.0001bp 必须拒")
	}
}

// 真实生产值钉: 2026-11-09 实测的 12 个坑币在 $970 名义下必须判超线(>阈值, 现役=缩单);
// 加密中位(9.4bp)必须放行。数值来自 lab_liq/slip_coin.npy(400 档实采)。
func TestLiqGate_实盘坑币钉(t *testing.T) {
	SetLiqGate(true, 50, "D:/text/liq_snapshots", 10)
	defer SetLiqGate(false, 0, "", 0)
	_, maxBP := LiqGateEnabled()
	cases := []struct {
		sym  string
		slip float64 // 往返 bp
		want bool    // true=放行
	}{
		{"ROK-USDT-SWAP", 126.7, false},
		{"SHLD-USDT-SWAP", 135.1, false},
		{"OSCR-USDT-SWAP", 148.1, false},
		{"APLD-USDT-SWAP", 40.0, true},
		{"BTC-USDT-SWAP", 1.5, true},
	}
	for _, c := range cases {
		got := c.slip <= maxBP
		if got != c.want {
			t.Fatalf("%s slip=%.1fbp 期望放行=%v 实得=%v", c.sym, c.slip, c.want, got)
		}
	}
}

// 阈值 <=0 = 误配(会把每单缩到0) → SetLiqGate 必须自动关闸, 不能锁死开仓
func TestLiqGate_阈值非法自动关闸(t *testing.T) {
	SetLiqGate(true, 0, "", 0)
	if on, _ := LiqGateEnabled(); on {
		t.Fatal("maxSlipBP<=0 必须自动关闸")
	}
	SetLiqGate(true, -1, "", 0)
	if on, _ := LiqGateEnabled(); on {
		t.Fatal("负数阈值必须自动关闸")
	}
	SetLiqGate(false, 50, "", 0)
}

// ==== [2026-11-11 缩单闸] ShrinkToSlipBP ====
// 盘口: 100/99/98 各 1 张(ctVal=1) → 单档 $100/$99/$98, 累计 100/199/297
// 线内滑点: L1=0bp, L2=100bp, L3=200bp

// 吃满且全程线内 → 原额返回, 滑点=吃满口径
func TestShrink_吃满线内不缩(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	usd, slip, px, pxs := ShrinkToSlipBP(book, 90, 1, 50)
	if !near(usd, 90, 1e-9) || !near(slip, 0, 1e-9) || px != 100 || pxs == "" {
		t.Fatalf("应原额90/0bp/100, 得 %.4f/%.4f/%.8g/%q", usd, slip, px, pxs)
	}
}

// 超线 → 缩到上一档累计额(100), 不能带着超线档硬开
func TestShrink_超线缩到上一档(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	usd, slip, px, _ := ShrinkToSlipBP(book, 150, 1, 50)
	if !near(usd, 100, 1e-9) {
		t.Fatalf("应缩到 $100(第1档累计), 得 %.4f", usd)
	}
	if slip > 50 || px != 100 {
		t.Fatalf("缩后滑点必须 ≤50bp 且挂价=停手档, 得 %.4f/%.8g", slip, px)
	}
}

// 线放宽到 150bp → 第2档(slip=100)线内, 吃满 $150
func TestShrink_线内吃满带滑点(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	usd, slip, px, _ := ShrinkToSlipBP(book, 150, 1, 150)
	if !near(usd, 150, 1e-9) || !near(slip, 100, 1e-9) || px != 99 {
		t.Fatalf("应 150/100bp/99, 得 %.4f/%.4f/%.8g", usd, slip, px)
	}
}

// 深度不足名义但线内 → 返回盘口全部可吃额(调用方拿它去缩单, 不是拒开)
func TestShrink_深度不足返回可吃额(t *testing.T) {
	book := mkBook([]float64{100, 99, 98}, 1)
	usd, slip, _, _ := ShrinkToSlipBP(book, 400, 1, 500)
	if !near(usd, 297, 1e-9) || !near(slip, 200, 1e-9) {
		t.Fatalf("应 297/200bp, 得 %.4f/%.4f", usd, slip)
	}
}

// 退化输入 → (0, +Inf)
func TestShrink_退化输入(t *testing.T) {
	for _, c := range []struct {
		name     string
		levels   []LiqLevel
		notional float64
		ctVal    float64
		maxBP    float64
	}{
		{"空盘口", nil, 100, 1, 50},
		{"名义0", mkBook([]float64{100}, 1), 0, 1, 50},
		{"ctVal0", mkBook([]float64{100}, 1), 100, 0, 50},
	} {
		usd, slip, _, _ := ShrinkToSlipBP(c.levels, c.notional, c.ctVal, c.maxBP)
		if usd != 0 || !math.IsInf(slip, 1) {
			t.Fatalf("%s: 应 (0,+Inf), 得 (%.4f, %v)", c.name, usd, slip)
		}
	}
}

// 恒等式: 缩单额 ≤ 计划名义; 且缩单结果的滑点 ≤ 线
func TestShrink_不变式(t *testing.T) {
	book := mkBook([]float64{100, 99, 98, 97, 96}, 2)
	for _, n := range []float64{50, 120, 300, 800, 2000} {
		for _, mx := range []float64{0, 30, 80, 500} {
			usd, slip, _, _ := ShrinkToSlipBP(book, n, 1, mx)
			if usd > n {
				t.Fatalf("名义%v 线%v: 缩单额 %.4f > 计划", n, mx, usd)
			}
			if usd > 0 && slip > mx {
				t.Fatalf("名义%v 线%v: 缩后滑点 %.4f 超线", n, mx, slip)
			}
		}
	}
}

// ============ [2026-11-11 缩单相对下限] ============
// 实盘钉子: ROK 400 档只能吃 $52 / 计划 $1347 = 3.9% → 必须拒开
//          (否则 $13 保证金占床 6h, 期望收益 $0.26, 还挡掉后续所有候选)
//          ON  只能吃 $633 / 计划 $1301 = 48.6% → 照旧缩单放行
func TestShrinkAllowed_实盘ROK与ON(t *testing.T) {
	for _, c := range []struct {
		name                        string
		shrink, planned, minN, fill float64
		want                        bool
	}{
		{"ROK 4% vs 5%线 → 拒", 52.09, 1347, 10, 0.05, false},
		{"ROK 4% vs 关闭 → 放(旧行为)", 52.09, 1347, 10, 0, true},
		{"ON 49% vs 5%线 → 放", 633, 1301, 10, 0.05, true},
		{"恰好在线上 5% → 放(含等号)", 50, 1000, 10, 0.05, true},
		{"略低于线 4.9% → 拒", 49, 1000, 10, 0.05, false},
		{"绝对下限优先: $8<$10 但占比 80% → 拒", 8, 10, 10, 0.05, false},
		{"缩单额 0 → 拒", 0, 1000, 10, 0.05, false},
		{"计划名义 0 → 不除零, 放行", 100, 0, 10, 0.05, true},
		{"minFill=1(全给): 99% → 拒", 990, 1000, 10, 1.0, false},
	} {
		if got := ShrinkAllowed(c.shrink, c.planned, c.minN, c.fill); got != c.want {
			t.Fatalf("%s: 期望 %v 得 %v", c.name, c.want, got)
		}
	}
}

// SetLiqMinFillPct 夹取: 负→0(关闭), >1→1, NaN→0; 默认(未注入)必须是 0 = 不改旧行为
func TestLiqMinFillPct_存取与夹取(t *testing.T) {
	defer SetLiqMinFillPct(0)
	for _, c := range []struct{ in, want float64 }{
		{0.05, 0.05}, {0, 0}, {-0.3, 0}, {1.8, 1}, {math.NaN(), 0}, {0.0001, 0.0001},
	} {
		SetLiqMinFillPct(c.in)
		if got := LiqMinFillPct(); !near(got, c.want, 1e-12) {
			t.Fatalf("set %v 期望 %v 得 %v", c.in, c.want, got)
		}
	}
}

// [2026-11-17 分腿缩单下限] 美股代币专用值优先(>0), 否则回落通用值; 非美股永远走通用值。
// 实盘钉子: 计划$950 的美股单 —— CGNX 只能吃 $72(7.6%) 在 50% 下必须拒开; $475(50%) 必须放行(含边界)。
func TestLiqMinFillPctFor_分腿(t *testing.T) {
	defer SetLiqMinFillPct(0)
	defer SetLiqMinFillPctStock(0)
	SetLiqMinFillPct(0.05)
	// 1) 未配专用值 → 美股回落通用 5%(向后兼容, 与 11-11 行为逐字一致)
	if got := LiqMinFillPctFor(true); !near(got, 0.05, 1e-12) {
		t.Fatalf("未配置专用值时美股应回落 5%%, 得 %v", got)
	}
	// 2) 配 50% → 美股 50%, 加密仍 5%
	SetLiqMinFillPctStock(0.5)
	if got := LiqMinFillPctFor(true); !near(got, 0.5, 1e-12) {
		t.Fatalf("美股应取专用 50%%, 得 %v", got)
	}
	if got := LiqMinFillPctFor(false); !near(got, 0.05, 1e-12) {
		t.Fatalf("加密必须保持 5%%, 得 %v", got)
	}
	// 3) 夹取: 负→0(回落专用未配置), >1→1, NaN→0
	for _, c := range []struct{ in, want float64 }{{-0.2, 0}, {1.7, 1}, {math.NaN(), 0}} {
		SetLiqMinFillPctStock(c.in)
		if got := LiqMinFillPctStock(); !near(got, c.want, 1e-12) {
			t.Fatalf("stock set %v 期望 %v 得 %v", c.in, c.want, got)
		}
	}
	// 4) 边界行为(生产实型): $72/$950=7.6% 拒; $475/$950=50% 放
	SetLiqMinFillPctStock(0.5)
	if ShrinkAllowed(72, 950, 10, LiqMinFillPctFor(true)) {
		t.Fatal("美股 $72/$950=7.6% 在 50% 下限下必须拒开")
	}
	if !ShrinkAllowed(475, 950, 10, LiqMinFillPctFor(true)) {
		t.Fatal("美股 $475/$950=50% 在 50% 下限下必须放行(含边界)")
	}
	if !ShrinkAllowed(47.5, 950, 10, LiqMinFillPctFor(false)) {
		t.Fatal("加密 $47.5/$950=5% 必须放行(加密下限不受美股配置影响)")
	}
}

// [2026-11-12 可观测] BookDepthStats 回归: 区分「单子太大」与「盘口没量」。
// 生产实证(11-12 11:1x, 400档): ON 计划$1532 线内只吃$229(15%)、三个 2s 读数逐位相同 → 是盘口没量,
// 不是瞬时薄; ROK 同理。本测试钉住诊断口径, 防止有人把档位/厚度算错导致误判。
func TestBookDepthStats_档位与厚度(t *testing.T) {
	// 1) 单档吃满: 100 张 × 1 币/张 × $100 = $10000 够吃 $500
	b1 := mkBook([]float64{100}, 100)
	usd, fl, sl := BookDepthStats(b1, 500, 1, 30)
	if !near(usd, 10000, 1e-6) || fl != 1 || sl != 1 {
		t.Fatalf("单档: usd=%.2f fill=%d shrink=%d, want 10000/1/1", usd, fl, sl)
	}
	// 2) 三档各 1 张: 累计 100 / 199.9 / 299.4; 吃 $150 需第 2 档
	//    第2档 VWAP=99.95 → 10bp(线内30), 第3档 VWAP=99.8 → 40bp(超线) → 线内到第 2 档
	b2 := mkBook([]float64{100, 99.9, 99.5}, 1)
	usd, fl, sl = BookDepthStats(b2, 150, 1, 30)
	if !near(usd, 299.4, 1e-6) {
		t.Fatalf("三档厚度 = %.2f, want 299.40", usd)
	}
	if fl != 2 || sl != 2 {
		t.Fatalf("三档: fill=%d shrink=%d, want 2/2", fl, sl)
	}
	// 3) 400 档全吃完也不够 → fillLevels=0(日志显示 >400档 吃不满)
	b3 := mkBook([]float64{100, 99.9}, 1)
	usd, fl, sl = BookDepthStats(b3, 1e9, 1, 30)
	if fl != 0 {
		t.Fatalf("深度不足: fill=%d, want 0", fl)
	}
	if usd <= 0 || sl < 1 {
		t.Fatalf("深度不足时厚度/档位仍应有效: usd=%.2f shrink=%d", usd, sl)
	}
	// 4) 全线内(极宽线) → shrinkLevels = 总档数
	b4 := mkBook([]float64{100, 99.99, 99.98}, 1)
	_, _, sl = BookDepthStats(b4, 250, 1, 1e9)
	if sl != 3 {
		t.Fatalf("全线内: shrink=%d, want 3(总档数)", sl)
	}
	// 5) 空盘口 → 全 0, 不 panic
	if usd, fl, sl = BookDepthStats(nil, 100, 1, 30); usd != 0 || fl != 0 || sl != 0 {
		t.Fatalf("空盘口应全 0: %v/%v/%v", usd, fl, sl)
	}
	// 6) ctVal 必须乘: 100 张 × 0.01 币/张 × $100 = $100(400档累计), 不是 $10000
	b5 := mkBook([]float64{100}, 100)
	usd, _, _ = BookDepthStats(b5, 50, 0.01, 30)
	if !near(usd, 100, 1e-9) {
		t.Fatalf("ctVal 未乘: usd=%.4f, want 100", usd)
	}
}
