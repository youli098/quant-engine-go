package risk

import (
	"testing"

	"quant-engine/internal/contract"
)

// ===== [10-22 招二形态闸 longRegimeGate] 行为测试 =====
//
// 语义: 只拦 lr_long 的 SideBuy; 且仅当【震荡市】(ctx.BtcER3 <= erThr)
//       且 本币当日累计亏损/权益*100 >= lossPct 时拦。其余一律放行(fail-open)。
//
// 回测依据(多单 3675 笔, 真实成本-10bp):
//   固定off(现役) +785.0% / +21.36bp
//   ER3<=0.35 + 日限4% = +892.2% / +25.10bp
//   早段 +23.24->+26.32, 晚段 +10.59->+18.15  (两时代同向)
// 空单侧反证: 固定off 最好(+2223.8), 任何切换版 -12% 以上 => 本闸绝不能碰空单。

// regimeGate 标准配置: ER<=0.35 = 震荡市, 本币日亏 >= 4% 权益 → 禁多
func regimeGate() longRegimeGate {
	return longRegimeGate{on: true, erThr: 0.35, lossPct: 4.0}
}

// regimeSt 造组合快照: 指定 IOST 当日累计亏损(U) 与权益(U)
func regimeSt(loss, eq float64) *PortfolioState {
	m := map[string]float64{}
	if loss != 0 {
		m["IOST-USDT-SWAP"] = loss
	}
	return &PortfolioState{Equity: eq, SymDayLossU: m}
}

// regimeCtx 造行情快照: 指定 BTC ER(3日) 与有效标志
func regimeCtx(er float64, ok bool) contract.MarketCtx {
	return contract.MarketCtx{BtcER3: er, BtcER3OK: ok}
}

// 1) 关闸必须放行
func TestLongRegimeGate_关闸放行(t *testing.T) {
	g := longRegimeGate{on: false, erThr: 0.35, lossPct: 4}
	if ok, why := g.Allow(buySig(), regimeSt(99, 100), regimeCtx(0.01, true)); !ok {
		t.Fatalf("关闸必须放行, 实际拦: %s", why)
	}
}

// 2) 空单零影响 —— 最严重回归路径(空单侧回测已证伪, 碰了就亏钱)
func TestLongRegimeGate_空单零影响(t *testing.T) {
	// 把条件全打成必拦状态: 极度震荡(ER=0.001) + 本币日亏 99% 权益
	if ok, why := regimeGate().Allow(sellSig(), regimeSt(99, 100), regimeCtx(0.001, true)); !ok {
		t.Fatalf("空单被拦 = 严重回归(本闸只作用于 lr_long), 实际: %s", why)
	}
}

// 3) 非 lr_long 的多单策略放行(如旧 lgb_long / 手动腿)
func TestLongRegimeGate_非lr_long策略放行(t *testing.T) {
	sig := &contract.Signal{Side: contract.SideBuy, Symbol: "IOST-USDT-SWAP", Strategy: "lgb_long_r12"}
	if ok, why := regimeGate().Allow(sig, regimeSt(99, 100), regimeCtx(0.001, true)); !ok {
		t.Fatalf("非 lr_long 多单不该被本闸拦, 实际: %s", why)
	}
}

// 4) 趋势市(ER > 阈值)放行 —— 趋势市里同币重开是赚钱的(早段 -22% 的反证)
func TestLongRegimeGate_趋势市放行(t *testing.T) {
	if ok, why := regimeGate().Allow(buySig(), regimeSt(99, 100), regimeCtx(0.90, true)); !ok {
		t.Fatalf("趋势市(ER=0.90>0.35)必须放行, 实际拦: %s", why)
	}
}

// 5) 震荡市但本币当日无亏损 → 放行
func TestLongRegimeGate_震荡市无亏损放行(t *testing.T) {
	if ok, why := regimeGate().Allow(buySig(), regimeSt(0, 100), regimeCtx(0.10, true)); !ok {
		t.Fatalf("本币当日无亏损必须放行, 实际拦: %s", why)
	}
}

// 6) 震荡市 + 亏损未到阈值 → 放行
//    10 元 / 340 权益 = 2.94% < 4%
func TestLongRegimeGate_亏损未到阈值放行(t *testing.T) {
	if ok, why := regimeGate().Allow(buySig(), regimeSt(10, 340), regimeCtx(0.10, true)); !ok {
		t.Fatalf("亏损2.94%%<4%% 必须放行, 实际拦: %s", why)
	}
}

// 7) 震荡市 + 亏损超阈值 → 拦
//    20 元 / 340 = 5.88% >= 4%
func TestLongRegimeGate_亏损超阈值拦(t *testing.T) {
	ok, why := regimeGate().Allow(buySig(), regimeSt(20, 340), regimeCtx(0.10, true))
	if ok {
		t.Fatal("亏损5.88%%>=4%% 必须拦, 实际放行")
	}
	if why == "" {
		t.Fatal("拦截必须给出可读原因")
	}
}

// 8) 边界: 正好等于阈值 → 拦 (生产用 >= , 与回测 `day_loss >= limit` 一致)
//    17 元 / 340 = 5.0%  ->  用 4.0% 阈值时明确越过; 再用精确等号验证:
//    13.6 / 340 = 4.000% 恰好等于阈值 → 必须拦
func TestLongRegimeGate_边界正好等于阈值拦(t *testing.T) {
	ok, _ := regimeGate().Allow(buySig(), regimeSt(13.6, 340), regimeCtx(0.10, true))
	if ok {
		t.Fatal("亏损恰好=4.000% 必须拦(回测口径为 >=), 实际放行")
	}
}

// 9) ER 未知(fail-open) —— 预热期不能把多单全灭
func TestLongRegimeGate_ER未知放行(t *testing.T) {
	if ok, why := regimeGate().Allow(buySig(), regimeSt(99, 100), regimeCtx(0, false)); !ok {
		t.Fatalf("BtcER3OK=false 必须 fail-open, 实际拦: %s", why)
	}
}

// 10) 权益为 0/负(无数据) → 放行
func TestLongRegimeGate_权益异常放行(t *testing.T) {
	for _, eq := range []float64{0, -5} {
		if ok, why := regimeGate().Allow(buySig(), regimeSt(99, eq), regimeCtx(0.10, true)); !ok {
			t.Fatalf("权益=%.0f 必须 fail-open, 实际拦: %s", eq, why)
		}
	}
}

// 11) 亏损表 nil → 放行
func TestLongRegimeGate_亏损表nil放行(t *testing.T) {
	st := &PortfolioState{Equity: 340}
	if ok, why := regimeGate().Allow(buySig(), st, regimeCtx(0.10, true)); !ok {
		t.Fatalf("SymDayLossU=nil 必须 fail-open, 实际拦: %s", why)
	}
}

// 12) 亏损表里没有该币 → 放行
func TestLongRegimeGate_缺币放行(t *testing.T) {
	st := &PortfolioState{Equity: 340, SymDayLossU: map[string]float64{"OTHER-USDT-SWAP": 99}}
	if ok, why := regimeGate().Allow(buySig(), st, regimeCtx(0.10, true)); !ok {
		t.Fatalf("缺本币记录必须 fail-open, 实际拦: %s", why)
	}
}

// 13) 参数缺失(0)视为未配置 → 放行
func TestLongRegimeGate_参数缺失放行(t *testing.T) {
	for _, g := range []longRegimeGate{
		{on: true, erThr: 0, lossPct: 4},
		{on: true, erThr: 0.35, lossPct: 0},
	} {
		if ok, why := g.Allow(buySig(), regimeSt(99, 100), regimeCtx(0.001, true)); !ok {
			t.Fatalf("参数缺失必须放行, 实际拦: %s", why)
		}
	}
}

// 14) 今日(10-22) GRVT 真实画像: 第一笔止损 -16.59U / 权益 $340 = 4.88%
//     震荡市(ER=0.003) 下, 第二笔(10:47 重开, 又亏 -33.14U)必须被拦住。
func TestLongRegimeGate_今日GRVT真实画像(t *testing.T) {
	st := &PortfolioState{Equity: 340, SymDayLossU: map[string]float64{"GRVT-USDT-SWAP": 16.59}}
	sig := &contract.Signal{Side: contract.SideBuy, Symbol: "GRVT-USDT-SWAP", Strategy: "lr_long"}
	ok, why := regimeGate().Allow(sig, st, regimeCtx(0.003, true))
	if ok {
		t.Fatal("GRVT 第一笔亏 4.88%(>=4%) 且震荡市, 第二笔必须被拦; 实际放行 -> 今天会重演 -33.14U")
	}
	t.Logf("拦下 GRVT 第二笔: %s", why)
}

// 15) 同一画像但趋势市(ER=0.90) → 放行(这是刻意设计: 趋势市不启用本规则)
func TestLongRegimeGate_今日GRVT趋势市放行(t *testing.T) {
	st := &PortfolioState{Equity: 340, SymDayLossU: map[string]float64{"GRVT-USDT-SWAP": 16.59}}
	sig := &contract.Signal{Side: contract.SideBuy, Symbol: "GRVT-USDT-SWAP", Strategy: "lr_long"}
	if ok, why := regimeGate().Allow(sig, st, regimeCtx(0.90, true)); !ok {
		t.Fatalf("趋势市不该启用本规则, 实际拦: %s", why)
	}
}

// 16) Pipeline 集成: 闸必须在真实 Pipeline 中注册并生效(防"写了没接线")
func TestLongRegimeGate_Pipeline接线(t *testing.T) {
	cfg := Config{}
	cfg.LongRegimeOn = true
	cfg.LongERThr = 0.35
	cfg.LongDayLossPct = 4.0
	p := NewPipeline(cfg)
	st := &PortfolioState{Equity: 340, Held: map[string]bool{}, CdUntil: map[string]int64{},
		SymDayLossU: map[string]float64{"IOST-USDT-SWAP": 20}}
	sig := &contract.Signal{Side: contract.SideBuy, Symbol: "IOST-USDT-SWAP", Strategy: "lr_long"}
	ok, why := p.Check(sig, st, regimeCtx(0.10, true), false)
	if ok {
		t.Fatalf("Pipeline 未接线 longRegimeGate? 震荡市+日亏5.88%% 应被拦, 实际放行. 全部拦截原因: %v", why)
	}
}