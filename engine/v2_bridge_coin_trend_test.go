package engine

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-engine/internal/contract"
	"quant-engine/internal/risk"
	"quant-engine/internal/strategies/lr_short"
	"quant-engine/okx"
)

// [P0-1/S3 集成 2026-10-01] 本币30d趋势接线端到端:
//   coinTrendBook.update → SetCoinTrendProvider → buildCtx.Coin30dOK → lr_short.pickThr 双涨收紧 thrUp。
//   回归背景: SetCoinTrendProvider 全仓 0 调用 → coinTrendFn 恒 nil → Coin30dOK 恒 false
//   → upBoth 恒 false → 双涨收紧 (thrUp) 永不触发 (S3 裁判整体失效)。
//   模型 w=0/b=-1.5 → p=sigmoid(-1.5)=0.1824 恰落在判别窗 [thrUp=0.15, thr=0.30):
//   基准门槛放行、双涨收紧拦截 —— 信号有无之差只能来自 upBoth, 无第二解释。

const (
	coinTrendTestSym  = "TEST-USDT-SWAP"
	coinTrendTestB    = -1.5 // p = sigmoid(-1.5) ≈ 0.1824
	coinTrendTestThr  = 0.30
	coinTrendTestThrU = 0.15
)

// writeCoinTrendLRPack 写临时 LR 模型包 (w 全 0 → p=sigmoid(b), 与特征数值解耦)。
func writeCoinTrendLRPack(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pack.json")
	body := `{
	  "version": "t",
	  "thresholds": {"long_p": 0, "short_p_long": 0.3},
	  "execution": {"sl_atr": 8, "sl_cap_pct": 8, "tp_atr": 16, "max_hold_min": 360, "stake": 0.1, "max_pos": 5},
	  "models": {"TEST-USDT-SWAP": {"w": [0,0,0,0,0,0,0], "b": -1.5}}
	}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// synth5mCoinTrend 300 根已收盘 5m bar (确定性正弦游走: zscore sd>0, ATR>0, RSI 有限)。
func synth5mCoinTrend(n int) []okx.Candle {
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	out := make([]okx.Candle, n)
	for i := range out {
		c := 100 * (1 + 0.01*math.Sin(float64(i)/3) + 0.005*math.Sin(float64(i)/11))
		out[i] = okx.Candle{Ts: base + int64(i)*300000, Open: c, High: c * 1.002, Low: c * 0.998, Close: c, Volume: 1}
	}
	return out
}

// synth4hCoinTrend n 根 4H bar, 末根 Ts=nowMs-4h (feat 只用开盘<=now-4h 的已收盘 bar, j>=18)。
func synth4hCoinTrend(nowMs int64, n int) []okx.Candle {
	out := make([]okx.Candle, n)
	for k := range out {
		c := 100 * (1 + 0.01*math.Sin(float64(k)/2))
		out[k] = okx.Candle{Ts: nowMs - int64(n-k)*4*3600000, Open: c, High: c * 1.003, Low: c * 0.997, Close: c, Volume: 1}
	}
	return out
}

func TestCoinTrendWiringTightensThrUp(t *testing.T) {
	st, err := lr_short.New(writeCoinTrendLRPack(t), coinTrendTestThr, 0, coinTrendTestThrU,
		contract.ExecParams{SLAtr: 8, SLCapPct: 8, TPAtr: 16, MaxHoldMin: 360, StakePct: 0.1})
	if err != nil {
		t.Fatal(err)
	}
	b := &V2Bridge{lr: st, pipe: risk.NewPipeline(risk.Config{}), regimeRet: map[string]float64{}}
	book := &coinTrendBook{}
	b.SetCoinTrendProvider(book.get) // P0-1 接线 (SetV2Bridge 同款注入)
	b.SetBtcTrend(0.05, true)        // BTC30d 涨段

	c5m := synth5mCoinTrend(300)
	nowMs := c5m[len(c5m)-1].Ts
	c4H := synth4hCoinTrend(nowMs, 30)
	px := c5m[len(c5m)-1].Close

	// ① 未灌币趋势 → 未知 (fail-open 口径的输入端)
	if _, ok := b.coinTrendFn(coinTrendTestSym); ok {
		t.Fatalf("未灌必须 ok=false")
	}

	// ② 灌入本币30d趋势 → Coin30dOK=true (P0-1 接线生效, 走生产同一条 buildCtx 灌入路径)
	book.update(coinTrendTestSym, 0.05, true)
	ctx := b.buildCtx(coinTrendTestSym, px, c5m, nil, c4H, [3]float64{}, nowMs)
	if !ctx.Coin30dOK {
		t.Fatalf("灌入币趋势后 Coin30dOK 必须=true (接线未生效?)")
	}
	if ctx.Coin30dChg != 0.05 {
		t.Fatalf("Coin30dChg=%.3f want 0.05", ctx.Coin30dChg)
	}
	if !ctx.Btc30dOK || ctx.Btc30dChg != 0.05 {
		t.Fatalf("BTC 趋势须透传: ok=%v chg=%.3f", ctx.Btc30dOK, ctx.Btc30dChg)
	}

	// ③ 双涨 (BTC涨 且 本币涨) → pickThr 收紧 thrUp=0.15: p≈0.1824 ≥ 0.15 拦截
	if sig := b.Evaluate(coinTrendTestSym, px, c5m, nil, c4H, [3]float64{}); sig != nil {
		t.Fatalf("双涨必须收紧 thrUp=%.2f 拦 p≈0.182: %+v", coinTrendTestThrU, sig)
	}

	// ④ 本币非涨 (跌) → 非双涨 → 基准 thr=0.30 放行出空单
	book.update(coinTrendTestSym, -0.01, true)
	sig := b.Evaluate(coinTrendTestSym, px, c5m, nil, c4H, [3]float64{})
	if sig == nil {
		t.Fatalf("非双涨必须走基准 thr=%.2f 放行 (p≈0.182)", coinTrendTestThr)
	}
	if sig.Direction != "sell" {
		t.Fatalf("lr_short 只出空单: %s", sig.Direction)
	}

	// ⑤ 本币趋势未知 (ok=false) → fail-open 按非涨, 不收紧
	book.update(coinTrendTestSym, 0.05, false)
	if sig := b.Evaluate(coinTrendTestSym, px, c5m, nil, c4H, [3]float64{}); sig == nil {
		t.Fatalf("趋势未知必须 fail-open 走基准")
	}

	// ⑥ 仅本币涨、BTC 非涨 → 不构成双涨 → 不收紧
	book.update(coinTrendTestSym, 0.05, true)
	b.SetBtcTrend(-0.02, true)
	if sig := b.Evaluate(coinTrendTestSym, px, c5m, nil, c4H, [3]float64{}); sig == nil {
		t.Fatalf("单边涨不构成双涨, 必须走基准")
	}
}

// [P0-7 2026-10-01] 多头共识闸 (g1LongBlock ③) 不得硬依赖 lr 实例:
//   lr 缺失 → logWarn + score 自证放行 (旧实现 lrPOK 恒 false → 多头全灭);
//   lr 在场 → 维持 fail-closed 原语义。
func TestLrConsensusDegradesWithoutLr(t *testing.T) {
	sigL := &contract.Signal{Score: 0.74}

	// lr 缺失: score 自证 (0.74 ≥ g1ConsensusMin=0.6) → 放行
	b := &V2Bridge{}
	p, ok := b.lrConsensus(sigL, 0, false)
	if !ok || p != sigL.Score {
		t.Fatalf("lr 缺失必须 score 自证放行: p=%.3f ok=%v", p, ok)
	}
	// 端到端: 自证结果过 ③ (非 21-23 点 + BTC30d 涨段)
	b.SetBtcTrend(0.05, true)
	t10 := time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC).UnixMilli()
	cP, cOK := b.lrConsensus(sigL, 0, false)
	if why := b.g1LongBlock(t10, cP, cOK, false, false); why != "" {
		t.Fatalf("lr 缺失+score 自证必须放行, got %q", why)
	}
	// 自证 score 低于共识线仍拦 (0.55 < 0.6): 自证≠无门槛
	weak := &contract.Signal{Score: 0.55}
	cP, cOK = b.lrConsensus(weak, 0, false)
	if why := b.g1LongBlock(t10, cP, cOK, false, false); why == "" {
		t.Fatalf("score 0.55 < %.2f 必须拦", g1ConsensusMin)
	}

	// lr 在场: 透传原语义 (缺分 fail-closed / 低分过③拦 / 过线放行)
	b2 := &V2Bridge{lr: &lr_short.Strategy{}}
	if p, ok := b2.lrConsensus(sigL, 0, false); ok || p != 0 {
		t.Fatalf("lr 在场必须透传 fail-closed: p=%.3f ok=%v", p, ok)
	}
	p, ok = b2.lrConsensus(sigL, 0.59, true)
	if !ok || p != 0.59 {
		t.Fatalf("lr 在场必须透传原值: p=%.3f ok=%v", p, ok)
	}
	if why := b.g1LongBlock(t10, p, ok, false, false); why == "" {
		t.Fatalf("lr p=0.59 < %.2f 必须拦 (共识不放水)", g1ConsensusMin)
	}
	if p, ok := b2.lrConsensus(sigL, 0.7, true); !ok || p != 0.7 {
		t.Fatalf("lr 在场必须透传原值: p=%.3f ok=%v", p, ok)
	}
}
