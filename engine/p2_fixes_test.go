package engine

// p2_fixes_test.go — [P2-①④⑤ 2026-10-21] lr_long 排序键 / 僵尸回退删除 / funding-LR 固定优先级 单测。
// 全部打真实生产函数(sortSigResults / evalLong / pickShortSig), 禁止复刻副本。

import (
	"os"
	"reflect"
	"regexp"
	"testing"
	"time"

	"quant-engine/internal/contract"
	"quant-engine/internal/strategies/lgb_long"
	"quant-engine/internal/strategies/lgb_long_r12"
	"quant-engine/signal"
)

// TestSortSigResults_LRLongSeq [P2-①] lr_long 候选排序键 = 币序 Seq(与 LR 空侧同一分支),
// 不是标准化异常度、也不是伪名 "LGB_long" 时代的字典序抢床。
func TestSortSigResults_LRLongSeq(t *testing.T) {
	mkLRL := func(sym string, seq int, dev float64) sigResult {
		r := mkCand(sym, dev, 1.0)
		r.sig.Strategy = lrLongStrategyName // 真实策略名(旧硬编码 "LGB_long" 已删)
		r.sig.Seq = seq
		return r
	}
	// 异常度与 Seq 故意反向: 若仍走异常度降序, 排出 L3,L2,L1
	cands := []sigResult{mkLRL("L3", 3, 0.1), mkLRL("L1", 1, 99.0), mkLRL("L2", 2, 5.0)}
	sortSigResults(cands)
	if want := []string{"L1", "L2", "L3"}; !reflect.DeepEqual(candSyms(cands), want) {
		t.Fatalf("lr_long 组应按币序 Seq 升序: got=%v want=%v", candSyms(cands), want)
	}
}

// TestSortSigResults_LRLongAfterLR 混排: LR 空组("LR_mtf7b")字典序在 lr_long 前 ——
// 满仓竞争时空腿(利润主腿)先占床, 多空按设计序而非完成序/字典序随机抢床。
func TestSortSigResults_LRLongAfterLR(t *testing.T) {
	mk := func(sym, strategy string, seq int, dev float64) sigResult {
		r := mkCand(sym, dev, 1.0)
		r.sig.Strategy = strategy
		r.sig.Seq = seq
		return r
	}
	cands := []sigResult{
		mk("LONG1", lrLongStrategyName, 1, 99.0),
		mk("SHORT2", signal.LRStrategyName, 2, 0.1),
		mk("LONG2", lrLongStrategyName, 2, 0.1),
		mk("SHORT1", signal.LRStrategyName, 1, 99.0),
	}
	sortSigResults(cands)
	if want := []string{"SHORT1", "SHORT2", "LONG1", "LONG2"}; !reflect.DeepEqual(candSyms(cands), want) {
		t.Fatalf("混排应为 空组(Seq升序)→多组(Seq升序): got=%v want=%v", candSyms(cands), want)
	}
}

// TestPickShortSig_LRPriority [P2-⑤] 空头双源仲裁固定优先级: lr_short 主腿优先,
// funding_short 只补缺 —— 不再做跨量纲 Score 比较(概率 vs 费率极端度)。
func TestPickShortSig_LRPriority(t *testing.T) {
	lr := &contract.Signal{Strategy: "LR_mtf7b", Side: contract.SideSell, Symbol: "X", Score: 0.10}
	fund := &contract.Signal{Strategy: "funding_short", Side: contract.SideSell, Symbol: "X", Score: 0.99}
	if got := pickShortSig(lr, fund); got != lr {
		t.Fatalf("lr_short 必须固定优先(funding Score=0.99 > LR 0.10 也不许挤掉主腿), got=%v", got.Strategy)
	}
	if got := pickShortSig(nil, fund); got != fund {
		t.Fatal("LR 未出线时 funding_short 补缺")
	}
	if got := pickShortSig(nil, nil); got != nil {
		t.Fatal("双缺席应返回 nil")
	}
	if got := pickShortSig(lr, nil); got != lr {
		t.Fatal("funding 缺席时 LR 原样返回")
	}
}

// TestEvalLongNoZombieFallback [P2-④] 僵尸回退删除: 多头唯一来源 = lr_long(b.lrl)。
// lrl 缺席时即使 lgb_long/lgb_long_r12 实例在场也必须拒绝出单(旧代码在此回退它们)。
func TestEvalLongNoZombieFallback(t *testing.T) {
	ctx := contract.MarketCtx{
		Symbol: "X-USDT-SWAP",
		NowMs:  time.Now().UnixMilli(),
		C5m:    make([]contract.OHLC, 150),
	}
	b := &V2Bridge{
		lgb: &lgb_long.Strategy{},     // 僵尸腿在场(零值 stub, 旧代码会调它的 Evaluate)
		r12: &lgb_long_r12.Strategy{}, // 僵尸腿在场
	}
	if sig := b.evalLong(ctx); sig != nil {
		t.Fatalf("lrl 缺席必须拒绝出单, 不许回退 lgb_long/r12: got %+v", sig)
	}
	// 行为钉之外再加源码钉: 零值 stub 下"调用了但返回 nil"测不出来, 故钉死回退调用不许复活。
	src, err := os.ReadFile("v2_bridge.go")
	if err != nil {
		t.Fatalf("读 v2_bridge.go 失败: %v", err)
	}
	if regexp.MustCompile(`b\.(lgb|r12)\.Evaluate\(`).Match(src) {
		t.Fatal("v2_bridge.go 重新出现了 lgb/r12 僵尸回退调用(b.lgb/b.r12.Evaluate) —— 多头唯一来源必须是 b.lrl")
	}
}
