package lr_short

import (
	"log"
	"strings"
	"testing"

	"quant-engine/internal/contract"
)

// evalCtx 同 bar 评估上下文(复用 goodHist 健康历史)。
func evalCtx() contract.MarketCtx {
	c5m, c4H, nowMs := goodHist()
	return contract.MarketCtx{Symbol: "BTC-USDT-SWAP", NowMs: nowMs, Price: 100, C5m: c5m, C4H: c4H}
}

// TestBoundaryInclusiveEmit [P2-10] 边界口径以实现为准: 出线 ⇔ p<=thr(含边界), p==thr 出信号。
//
//	w=全0,b=0 的包恒出 p=sigmoid(0)=0.5, 拿它对 thr 做 ± 边界探针。
//	同时钉死: p==thr 同 bar 不得再打 [LR空·近线拒绝](旧条件 p>=thr 造成同bar双日志)。
func TestBoundaryInclusiveEmit(t *testing.T) {
	pack := writeLRPack(t, `{
	  "version": "t",
	  "thresholds": {"long_p": 0, "short_p_long": 0.3},
	  "execution": {"sl_atr": 8, "sl_cap_pct": 8, "tp_atr": 16, "max_hold_min": 360, "stake": 0.1, "max_pos": 5},
	  "models": {"BTC-USDT-SWAP": {"w": [0,0,0,0,0,0,0], "b": 0}}
	}`)
	ctx := evalCtx()

	// p==thr==0.5 → 出线(含边界)
	var buf strings.Builder
	oldOut := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() { log.SetOutput(oldOut); log.SetFlags(oldFlags) }()

	s, err := New(pack, 0.5, 0, 0, contract.ExecParams{})
	if err != nil {
		t.Fatal(err)
	}
	if sig := s.Evaluate(ctx); sig == nil {
		t.Fatal("p==thr 必须出线(含边界, 与过线计数同口径; 旧注释'p==thr 拒绝'已作废)")
	}
	out := buf.String()
	if strings.Contains(out, "近线拒绝") {
		t.Fatalf("p==thr 出线时不得再打[近线拒绝](同bar双日志), got:\n%s", out)
	}
	// [10-23 日志治理] 出线日志已静音(可观察性改由 v2桥 [仅差时段] 提供), 断言改为"一条都不打"
	if n := strings.Count(out, "LR空·出线"); n != 0 {
		t.Fatalf("出线日志应已静音, got %d 条:\n%s", n, out)
	}

	// p>thr → 拒 (0.5 > 0.49)
	buf.Reset()
	s2, err := New(pack, 0.49, 0, 0, contract.ExecParams{})
	if err != nil {
		t.Fatal(err)
	}
	if sig := s2.Evaluate(ctx); sig != nil {
		t.Fatalf("p>thr 必须拒, got %v", sig)
	}
	// [10-23 日志治理] 近线拒绝日志已静音, 断言改为"不得再打"
	if strings.Contains(buf.String(), "近线拒绝") {
		t.Fatalf("近线拒绝日志应已静音, got:\n%s", buf.String())
	}

	// p<thr → 出线 (0.5 < 0.51)
	s3, err := New(pack, 0.51, 0, 0, contract.ExecParams{})
	if err != nil {
		t.Fatal(err)
	}
	if sig := s3.Evaluate(ctx); sig == nil {
		t.Fatal("p<thr 必须出线")
	}
}
