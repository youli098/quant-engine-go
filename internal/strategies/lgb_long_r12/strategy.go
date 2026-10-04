// Package lgb_long_r12 — rel12 多头策略
package lgb_long_r12

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"

	"quant-engine/internal/contract"
	lgb_long "quant-engine/internal/strategies/lgb_long"
	"quant-engine/signal"
)

// minBars5m 与 feat.go 同源 (ret1152 + 预热).
const minBars5m = 1200

// 滚动分位门常量 — 每币自比 (与回测 grid --roll_q_coin 的引擎端实现一致):
//   门槛 = 该币自己过去 N 根分数的 98 百分位
//   对照: MiMo v2.2.1 的池化门是另一个决策函数, 五窗三亏 (v2.2.1 T5 重跑);
//   自比门四窗正一窗微亏 (exp191_r12q0.99_*: prs1/sl6/tp12/24 → 1.67/0.93/0.92/1.02/0.87).
//   本实现选择自比门 — 需影子盘前向验证.
//
// [2026-09-28 P0] gateWindowBars 8640→500→300: 原值=30天×288根/天, 但 live 是「每次 Evaluate
//   记 1 个样本」而非「每根 bar 记 1 个」。实测 419 币×~12次/5分钟 = 8640 样本需
//   连续跑 ~2.5 天才开门; 期间 0 做多信号。且 perCoinGate 纯内存, 每次重启清零 —
//   用户频繁重启 → 门永远开不了 → "做多信号量少的离谱"。
//   300 样本 = bootstrap 灌 300(1500根缓存step=1) + 0 等待 → 灌完即开门。
//   统计代价: 98 分位的标准差从 ~0.015 升到 ~0.05 (n=8640→300), 可接受。
const (
	gateWindowBars = 300 // [2026-09-29 恢复] 60→300: 60 窗口太短, 门统计噪声大, 垃圾信号易过门/好信号易被拦。回测口径是 300。
	gatePct        = 0.99
	minScoreFloor  = 0.85 // [2026-09-29 rel12up全网格] 0.85=涨日赚钱甜点(涨net+86%); 0.80放量但涨日弱; 0.75起涨日纯亏
)

// perCoinGate 每币独立的分数环形缓冲 (自比滚动分位门).
type perCoinGate struct {
	mu   sync.Mutex
	buf  []float64 // 分数历史 (时间升序, 容量 gateWindowBars)
	next int       // 环形写指针
}

// observe 记录当前分数, 并返回 "p 是否进入自身历史的 99 百分位".
// 因果性: 分位数用【入缓冲之前】的历史计算, 当前分数先比较后入缓冲 ——
// 保证门条件只依赖过去 (不自抬分位).
// 历史不足 gateWindowBars → 预热期, 不开仓.
func (g *perCoinGate) observe(p float64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := len(g.buf)
	if n < gateWindowBars {
		g.push(p)
		return false
	}
	hist := make([]float64, n)
	copy(hist, g.buf)
	sort.Float64s(hist)
	idx := int(float64(n-1) * gatePct)
	thr := hist[idx]
	pass := p >= thr
	g.push(p)
	return pass
}

func (g *perCoinGate) push(p float64) {
	if len(g.buf) < gateWindowBars {
		g.buf = append(g.buf, p)
		return
	}
	g.buf[g.next] = p
	g.next = (g.next + 1) % gateWindowBars
}

// record 只记样本不判门 — 实盘 Evaluate 每次调用积累真实分数分布.
// [2026-09-29 修] 旧实现 observe() 只在 BootstrapGates 被调用, 实盘路径从不记样本
//   → 缓冲灌完即冻结, 门永远开不了. 滚动门启用前先用本通道攒实盘数据.
func (g *perCoinGate) record(p float64) {
	g.mu.Lock()
	g.push(p)
	g.mu.Unlock()
}

// Strategy rel12 多头策略.
type Strategy struct {
	pack  *lgb_long.LGBLongPack
	exec  contract.ExecParams
	floor float64  // 分数下限 [真源=config.flex thr; <=0 走 minScoreFloor 默认]
	ceil  float64  // 分数上限 [A方案 2026-10-01] config.flex thr_hi; 0=无上限。0.85-0.90带=多单赚钱带(拒0.90+狂热尾巴)
	gates sync.Map // symbol → *perCoinGate
}

// New 加载 rel12 模型包 (格式与 lgb_long pack 同构).
func New(packPath string, floor, ceil float64, exec contract.ExecParams) (*Strategy, error) {
	p, err := lgb_long.LoadLGBLongPack(packPath)
	if err != nil {
		return nil, err
	}
	// [2026-09-28] 出场参数以 rel12 真信号源 192 组合×5 窗全组合扫为准:
	//   #1 = SL8/TP8/48根(240min) 连乘5.051。旧"16组合#1=3.11 (SL6/TP6/360min)"信号源
	//   用的是旧 lgb30 模型(corr仅0.61), 换实盘 rel12 后该组合排名#189/192, 作废。
	def := contract.ExecParams{
		SLAtr: 8, SLCapPct: 8, TPAtr: 8,
		MaxHoldMin: 240, StakePct: 0.10,
	}
	if exec.SLAtr <= 0 {
		exec.SLAtr = def.SLAtr
	}
	if exec.SLCapPct <= 0 {
		exec.SLCapPct = def.SLCapPct
	}
	if exec.TPAtr <= 0 {
		exec.TPAtr = def.TPAtr
	}
	if exec.MaxHoldMin <= 0 {
		exec.MaxHoldMin = def.MaxHoldMin
	}
	if exec.StakePct <= 0 {
		exec.StakePct = def.StakePct
	}
	// [2026-09-29 P0 参数真源统一] 历史问题: pack.execution / config.flex / code默认 三处
	//   互相打架(实测 TP8/TP12/TP24 各说各话, 谁生效要读代码)。现行真源= config.flex 的
	//   exec+thr; pack.execution/best_thresholds 降级为"声明值", 只做漂移告警, 不参与生效。
	if pe := p.Exec(); pe.SLAtr > 0 || pe.TPAtr > 0 {
		if pe.SLAtr != exec.SLAtr || pe.SLCapPct != exec.SLCapPct || pe.TPAtr != exec.TPAtr || int(pe.MaxHoldMin) != exec.MaxHoldMin {
			log.Printf("[r12参数] ⚠ pack.execution 与生效参数漂移: pack=SL%g/cap%g/TP%g/H%d 生效=SL%g/cap%g/TP%g/H%d — 以 config.flex 为准, 请更新 pack 声明",
				pe.SLAtr, pe.SLCapPct, pe.TPAtr, pe.MaxHoldMin, exec.SLAtr, exec.SLCapPct, exec.TPAtr, exec.MaxHoldMin)
		}
	}
	if floor <= 0 {
		floor = minScoreFloor
	}
	if th := p.Thresholds; th.LongP > 0 && th.LongP != floor {
		log.Printf("[r12参数] ⚠ pack.best_thresholds.long=%.2f 与生效下限 %.2f 漂移 — 以 config.flex thr 为准", th.LongP, floor)
	}
	s := &Strategy{pack: p, exec: exec, floor: floor, ceil: ceil}
	// [2026-09-27 P0] 恢复门历史 + 周期落盘 — 否则重启清零, 门永远开不了
	s.LoadGates()
	s.startGatePersist()
	return s, nil
}

// BootstrapGates 用历史 K 线缓存批量算评分灌入门缓冲, 启动后立即可用。
// [2026-09-28 P0] 解决 500 样本暖机 3.5 小时问题: 1500 根 5m 缓存 → 300 个历史评分/币,
//   剩余由实时扫描补足。跨重启不丢(gate_persist.go)。
// step=1 每根都算(300样本), gateWindowBars=300 → 灌完即开门。
func (s *Strategy) BootstrapGates(c5m, c1H, c4H map[string][]contract.OHLC) (total, filled int) {
	if s == nil || s.pack == nil {
		return 0, 0
	}
	const step = 1 // [2026-09-29 修] 5→1: 昨日60→300窗口恢复时漏改step, step=5只能灌~60样本/币, 门永远攒不齐300
	var mu sync.Mutex
	var wg sync.WaitGroup
	for sym, bars := range c5m {
		if len(bars) < minBars5m+step {
			continue
		}
		wg.Add(1)
		go func(sym string, bars []contract.OHLC) {
			defer wg.Done()
			b1h := c1H[sym]
			b4h := c4H[sym]
			count := 0
			for i := minBars5m; i < len(bars); i += step {
				nowMs := bars[i].Ts
				feats, ok := ExtractLGBRel12Features(bars[:i+1], b1h, b4h, nowMs, [3]float64{})
				if !ok {
					continue
				}
				p, ok2 := s.pack.PredictLong(feats[:])
				if !ok2 {
					continue
				}
				gv, _ := s.gates.LoadOrStore(sym, &perCoinGate{})
				gate := gv.(*perCoinGate)
				gate.observe(p) // 只灌缓冲, 不在意是否过门
				count++
			}
			mu.Lock()
			total++
			if count >= gateWindowBars {
				filled++
			}
			mu.Unlock()
		}(sym, bars)
	}
	wg.Wait()
	return total, filled
}

func (s *Strategy) Name() string              { return "lgb_long_r12" }
func (s *Strategy) Side() contract.Side       { return contract.SideBuy }
func (s *Strategy) Enabled() bool             { return s != nil && s.pack != nil }
func (s *Strategy) Exec() contract.ExecParams { return s.exec }

// Threshold 每币自比滚动分位门无固定分数阈值; 返回 -1 供摘要识别为 rolling 门
// （禁止返回分位数本身——那是分位数不是分数，会重演「假过阈值」统计）。
func (s *Strategy) Threshold() float64 { return -1 }

// ScoreFloor 默认分数下限 (config.flex 未配 thr 时的回退值)。
func ScoreFloor() float64 { return minScoreFloor }

// Floor 本实例生效下限 (真源=config.flex thr)。
func (s *Strategy) Floor() float64 {
	if s == nil {
		return minScoreFloor
	}
	return s.floor
}

func (s *Strategy) Evaluate(ctx contract.MarketCtx) *contract.Signal {
	if s == nil || s.pack == nil {
		return nil
	}
	if len(ctx.C5m) < minBars5m {
		return nil
	}
	feats30, ok := ExtractLGBRel12Features(ctx.C5m, ctx.C1H, ctx.C4H, ctx.NowMs, ctx.PoolMom)
	if !ok {
		return nil
	}
	p, ok2 := s.pack.PredictLong(feats30[:])
	if !ok2 {
		return nil
	}
	// [2026-09-27 P0] 补 RecordScanProb: 旧实现漏调 → [扫描摘要] 的推理数/最大lp
	//   只反映 lr_short, rel12 的分数完全不可见 → "做多没信号"无法区分是模型没出分
	//   还是滚动门拦住。放在 observe 之前, 门拦住也计入统计。
	signal.RecordScanProb(p, 0)
	// [2026-09-29] 滚动门重开 (rel12up 全网格验证: 门开>门关, g90 验证PF 2.20 vs 裸1.92).
	//   observe() 先比后存(因果), 预热 <300 样本不开仓 (与回测口径一致).
	//   09-28 废门是因为 bootstrap poolMom=0 污染分位线; 现 record/observe 都走真实评分,
	//   环形覆盖 ~300 次评估后污染样本全部替换.
	if p < s.floor {
		return nil
	}
	if s.ceil > 0 && p >= s.ceil {
		return nil // [A方案] 分数带上限: 0.90+狂热尾巴拒(分桶实证=亏钱档)
	}
	// [2026-10-04 做多死锁修复] ceil带宽激活时跳过p99滚动门:
	//   两门数学死锁(饱和分数币p99≈1.0要求p>=1.0, ceil拒p>=0.90 → 永远开不了, 3天2笔=0.07/天vs设计0.5/天)。
	//   带宽[0.85,0.90)本身就是选档(1895x验证), p99门在带宽模式下语义重复且致命。
	//   ceil=0(无带宽模式)时保留p99门(其独立验证配置g90 PF2.20 vs 裸1.92)。
	if s.ceil <= 0 {
		if gv, _ := s.gates.LoadOrStore(ctx.Symbol, &perCoinGate{}); gv != nil {
			if !gv.(*perCoinGate).observe(p) {
				return nil
			}
		}
	}
	sig, err := contract.NewSignal(s.Name(), contract.SideBuy, ctx.Symbol, contract.SideBuy,
		p, s.exec, fmt.Sprintf("rel12 p=%.4f (selfRoll99)", p), ctx.NowMs, ctx.Price)
	if err != nil {
		return nil
	}
	return sig
}

// isMajor 保留给需要判断主流币的调用方 (re-export 自 MiMo 版).
var majors = map[string]bool{
	"BTC": true, "ETH": true, "SOL": true, "BNB": true, "XRP": true,
	"DOGE": true, "ADA": true, "AVAX": true, "LINK": true, "LTC": true,
	"DOT": true, "TRX": true, "SUI": true, "NEAR": true, "APT": true,
	"OP": true, "ARB": true, "TON": true,
}

func isMajor(sym string) bool {
	if i := strings.IndexByte(sym, '-'); i > 0 {
		sym = sym[:i]
	}
	return majors[sym]
}
