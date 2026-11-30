// engine/v2_bridge.go — 把 internal/strategies + risk.Pipeline 接到生产扫描主循环。
// 出口仍是 signal.Signal，executor/仓位/日志零改动。[架构接线]
package engine

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"quant-engine/internal/config"
	"quant-engine/internal/contract"
	"quant-engine/internal/risk"
	"quant-engine/internal/strategies/extreme_dip_long"
	"quant-engine/internal/strategies/funding_short"
	"quant-engine/internal/strategies/lgb_long"
	"quant-engine/internal/strategies/lgb_long_r12"
	"quant-engine/internal/strategies/lr_long"
	"quant-engine/internal/strategies/lr_short"
	"quant-engine/okx"
	"quant-engine/signal"
	"strings"
)

// V2Bridge 生产侧 v2 策略桥: 可插拔策略 → risk.Pipeline → signal.Signal
type V2Bridge struct {
	funding *funding_short.Strategy // [10-10 新信息源] 费率极端做空 (独立第二枪, 与LR重叠0%)
	lgb     *lgb_long.Strategy
	r12     *lgb_long_r12.Strategy
	lr      *lr_short.Strategy
	lrl     *lr_long.Strategy // [X21 2026-10-22] LR兼职做多 (0.65-0.90带, SL16/TP24/180min)
	// edl [10-29] BTC 极端崩盘接刀做多 (低频事件腿, 一年5-6次)。与 lrl 完全独立: 有信号时优先返回。
	edl  *extreme_dip_long.Strategy
	pipe *risk.Pipeline
	// riskCfg [P1-D 2026-10-21] 构造时固化的 gates→risk.Config(与 pipe 同源)。
	//   Phase2 方向配额复查(max_long_pos / short_dyn_*)从此透传 —— 与 Phase1 闸同一真源,
	//   不给 engine 开第二配置通道(双结构体双源漂移教训)。
	riskCfg risk.Config

	// [2026-09-25 3-16] 风控门输入。此前 Pipeline.Check 拿到的是写死快照，
	//   loss_cooldown / btc_up_pause_short 两道 config 里开着的门形同虚设。
	stateFn     func() risk.PortfolioState
	stateMu     sync.Mutex
	stateCache  *risk.PortfolioState
	stateCached time.Time

	// [10-23 仅差时段清单] 同币同bar去重(夜间冻结币会每10秒重复出线, 防刷屏)
	tmu   sync.Mutex
	tseen map[string]bool

	// [2026-09-30 质量包] 池 regime 簿: 每币过去24h收益(trailing, 5m已收盘bar),
	//   逐币评估时顺手登记, 取全池中位数 = 涨/跌regime (与 short-opt-lab 回测同口径)。
	regimeMu  sync.Mutex
	regimeRet map[string]float64

	// [2026-10-01 G1] BTC30d 因果趋势 (engine/btc_trend.go 灌入):
	//   >0=涨段 → 多头放行前置 (g1LongBlock ②)。
	//   [事故档案] 空头【不】硬禁 —— G1"涨段空头禁开"已删, 照抄即复发架空事故;
	//   空头方向性裁判 = lr_short.pickThr 双涨(BTC30d涨 且 本币30d涨)收紧 thrUp。
	//   ok=false → 多头fail-closed/空头fail-open。
	btcMu  sync.RWMutex
	btcChg float64
	btcOK  bool
	// [10-22 招二形态闸] BTC 日线 Kaufman ER(3日): 高=单边趋势, 低=来回震荡。
	//   由 refreshBtcTrend 同一次日线拉取顺带算出并灌入, 无额外请求。
	btcER3   float64
	btcER3OK bool
	// [10-22 山寨阴跌闸] BTC 6h 涨跌幅(百分点, engine/btc_trend.go refreshBtc6h 灌入)。
	//   ok=false(预热/拉取失败) → longCrashGate fail-open(不拦), 与 StockBreadthOK 同惯例。
	btc6Mu  sync.RWMutex
	btc6Pct float64
	btc6OK  bool
	// [10-29 extreme_dip_long] BTC 24h 涨跌幅(百分点, engine/btc_trend.go refreshBtc24h 灌入)。
	//   ok=false(预热/拉取失败) → 该策略 fail-closed 不出单 (数据盲区不接刀)。
	btc24Mu  sync.RWMutex
	btc24Pct float64
	btc24OK  bool

	// [S3 2026-10-01] 每币30d趋势供给器 (engine.coinTrendBook 注入)。
	coinTrendFn func(sym string) (float64, bool)
	// [灾难闸 2026-10-11] 美股币板块广度供给器 (engine/stock_breadth.go 注入)。
	stockBreadthFn func(int64) (float64, bool)
}

// SetCoinTrendProvider 注入每币趋势供给 (engine/coin_trend.go)。
func (b *V2Bridge) SetCoinTrendProvider(fn func(string) (float64, bool)) {
	if b == nil {
		return
	}
	b.coinTrendFn = fn
}

// SetStockBreadthProvider [灾难闸 2026-10-11] 注入美股币板块广度供给 (engine/stock_breadth.go)。
func (b *V2Bridge) SetStockBreadthProvider(fn func(int64) (float64, bool)) {
	if b == nil {
		return
	}
	b.stockBreadthFn = fn
}

// DailyLossHaltPct [日亏熔断 2026-10-12] 熔断阈值(%, 0=off)透传: engine 触发判定与闸同源(config.flex.json
// gates.daily_loss_halt_pct → risk.Config → Pipeline), 不给 engine 开第二配置通道。
func (b *V2Bridge) DailyLossHaltPct() float64 {
	if b == nil || b.pipe == nil {
		return 0
	}
	return b.pipe.DailyLossHaltPct()
}

// DirQuota [P1-D 2026-10-21] Phase2 方向配额参数透传: (max_long_pos, short_dyn_on, short_dyn_cap, short_dyn_window)。
//
//	真源 = config.flex.json gates.* → risk.Config → 本方法(与 Phase1 闸 maxLongPosGate/shortDynCapGate 同一份配置),
//	engine Phase2 循环内的方向配额复查只读此值, 禁止另开第二配置通道。
func (b *V2Bridge) DirQuota() (maxLong int, shortOn bool, shortCap, shortWindow int) {
	if b == nil {
		return 0, false, 0, 0
	}
	return b.riskCfg.MaxLongPos, b.riskCfg.ShortDynOn, b.riskCfg.ShortDynCap, b.riskCfg.ShortDynWindow
}

// SetBtcTrend 引擎侧趋势簿灌入 (refreshBtcTrend 成功后调用)。
func (b *V2Bridge) SetBtcTrend(chg float64, ok bool) {
	if b == nil {
		return
	}
	b.btcMu.Lock()
	b.btcChg, b.btcOK = chg, ok
	b.btcMu.Unlock()
}

// SetBtcER3 [10-22 招二形态闸] 引擎侧 BTC 日线 ER(3日) 灌入 (refreshBtcTrend 成功后调用)。
func (b *V2Bridge) SetBtcER3(er float64, ok bool) {
	if b == nil {
		return
	}
	b.btcMu.Lock()
	b.btcER3, b.btcER3OK = er, ok
	b.btcMu.Unlock()
}

// SetBtc6h [10-22] 引擎侧 6h 簿灌入 (refreshBtc6h 成功后调用)。
func (b *V2Bridge) SetBtc6h(pct float64, ok bool) {
	if b == nil {
		return
	}
	b.btc6Mu.Lock()
	b.btc6Pct, b.btc6OK = pct, ok
	b.btc6Mu.Unlock()
}

// SetBtc24h [10-29] BTC 24h 涨跌幅(百分点) 注入 — engine.refreshBtc24h 调用。
func (b *V2Bridge) SetBtc24h(pct float64, ok bool) {
	if b == nil {
		return
	}
	b.btc24Mu.Lock()
	b.btc24Pct, b.btc24OK = pct, ok
	b.btc24Mu.Unlock()
}

// g1ConsensusMin [E34] LR 共识门槛: 副模型 p_up 必须 >= 此值才放多单 ("必须赞成", 非"不反对")。
const g1ConsensusMin = 0.6

// g1LongBlock G1 多头三闸 (dl-profit-lab E21 因果回测: 0.80笔/天 +0.132%/笔 PF1.39
//
//	6/9段 最差-0.18% B条款过线)。返回 ""=放行, 否则=拦截原因。
//	① 北京 21-23 点禁多 (E19 分桶: 21-23 多单n=63全亏, PF<1)
//	② BTC30d 涨段才开多 (只涨段; 未知 fail-closed)
//	③ LR 双模型共识 p_up>=0.6 (g1ConsensusMin, E34 "必须赞成"; 两模型特征独立, 共识降错误相关)
func (b *V2Bridge) g1LongBlock(nowMs int64, lrP float64, lrOK bool, exemptBtc30d bool, exemptConsensus bool) string {
	// [X25 归因 2026-10-22] exemptBtc30d: LR兼职做多腿豁免 BTC30d 涨段闸 (逐闸回测: 该闸挡掉的
	//   单合计+411pp/+29bp每笔且两时代同向 = 砍"跌日反弹"正肉 → 仅对 lr_long 豁免; 21-23/共识照查。
	// [P3 边缘注] 21-23 闸按【bar Ts】的小时判定 (nowMs=最后已收盘 5m bar 的 Ts), 不是墙钟:
	//   边缘 bar 归属由 Ts 落点决定 —— Ts=20:55 算 20 点(放行), Ts∈[21:00,23:00) 禁,
	//   Ts=23:00 起放行; 相对墙钟最多滞后一根 bar(5min), 与回测按 bar 时间分桶同口径。
	//   Asia/Shanghai 固定 UTC+8 无夏令时, 无 DST 跳变。
	h := time.UnixMilli(nowMs).In(risk.AsiaShanghai).Hour()
	if h == 21 || h == 22 {
		return fmt.Sprintf("北京%d点在21-23禁多时段", h)
	}
	if !exemptBtc30d {
		b.btcMu.RLock()
		chg, ok := b.btcChg, b.btcOK
		b.btcMu.RUnlock()
		if !ok {
			return "BTC30d趋势未知(预热中) fail-closed"
		}
		if chg <= 0 {
			return fmt.Sprintf("BTC30d非涨段(%+.2f%%) 只涨段开多", chg*100)
		}
	}
	// [10-29 extreme_dip_long] 崩盘接刀腿豁免 LR 共识: 极端崩盘时 LR 必然看空(p_up 低),
	//   照查共识该腿永不触发(等于没接)。21-22 禁多闸仍保留(时段是独立风险, 不豁免)。
	if exemptConsensus {
		return ""
	}
	if !lrOK {
		return "LR共识缺失(同bar未出分) fail-closed"
	}
	// [E34 2026-10-01] 共识门槛 0.5→0.6 ("不反对即过"→"必须赞成"): 训练段利润翻倍(+16→31%),
	//   测试段+123→130%, 每笔+0.092→0.100%, 安全垫基本不动(-0.25→-0.30%)。全指标无伤。
	if lrP < g1ConsensusMin {
		return fmt.Sprintf("LR共识不通过(p_up=%.4f<%.2f)", lrP, g1ConsensusMin)
	}
	return ""
}

// SetPortfolioStateProvider 注入组合快照供给器（引擎侧实现，见 portfolioStateForGates）。
func (b *V2Bridge) SetPortfolioStateProvider(fn func() risk.PortfolioState) {
	b.stateFn = fn
}

// portfolioState 取组合快照，1 秒 TTL 缓存。
//
// 为什么要缓存：Evaluate 对 419 个币逐个调用，每次都去 executor 加锁复制
// 持仓表+冷却表会把扫描拖慢一个量级，而门控只需要"当前这一刻"的状态，
// 1 秒的陈旧度对"是否已持有/是否在冷却"这类判断毫无影响。
func (b *V2Bridge) portfolioState() *risk.PortfolioState {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	if b.stateFn == nil {
		return &risk.PortfolioState{Held: map[string]bool{}, CdUntil: map[string]int64{}}
	}
	if b.stateCache != nil && time.Since(b.stateCached) < time.Second {
		return b.stateCache
	}
	s := b.stateFn()
	b.stateCache = &s
	b.stateCached = time.Now()
	return b.stateCache
}

// NewV2BridgeFromFlex 从 config.flex.json 加载策略与风控门。
// model 路径相对 baseDir（通常为 exe 目录）解析。
// 任一策略加载失败则该侧关闭；两边都关返回 err。
func NewV2BridgeFromFlex(flexPath string) (*V2Bridge, error) {
	cfg, err := config.Load(flexPath)
	if err != nil { // [非关键] degrade
		return nil, err
	}
	// 模型路径相对 config 所在目录的上级（configs/ → 项目根）或 exe 目录
	baseDir := filepath.Dir(flexPath)
	if filepath.Base(baseDir) == "configs" {
		baseDir = filepath.Dir(baseDir)
	}
	resolve := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(baseDir, p)
	}
	rc := cfg.Risk() // [P1-D] 与 pipe 同一份 risk.Config, 固化给 DirQuota 透传
	b := &V2Bridge{pipe: risk.NewPipeline(rc), riskCfg: rc, regimeRet: map[string]float64{}}

	// [P1-G 2026-10-21 VOL_GATE_K 单源化] 打印生效值并钉死真源(不改任何数值):
	//   唯一真源 = config.json risk.VOL_GATE_K(启动时 applyRiskConfig 注入 env, 现役 2.5),
	//   engine_scan.go 的波动率门只认 envFloat("VOL_GATE_K") 这一处;
	//   config.flex.json gates.vol_gate_k 是**已废弃占位**(现役 0), 不参与任何判定 —— 双源并存的混淆由此消除。
	logInfo("v2-bridge", "[启动][VOL_GATE_K] 生效值=%.2f (唯一真源=config.json risk.VOL_GATE_K→env; config.flex.json gates.vol_gate_k=%.2f 为已废弃占位, 不参与判定, 勿改勿删)",
		envFloat("VOL_GATE_K", 0), cfg.Gates.VolGateK)

	if s := cfg.Strategies["lr_short"]; s.Enabled {
		e := contract.ExecParams{
			SLAtr: s.Exec.SLAtr, SLCapPct: s.Exec.SLCapPct, TPAtr: s.Exec.TPAtr,
			MaxHoldMin: s.Exec.MaxHoldMin, StakePct: cfg.Account.StakePct,
		}
		st, err := lr_short.New(resolve(s.Model), s.Thr, s.ThrStrong, s.ThrUp, e)
		if err != nil { // [非关键] degrade
			logError("v2-bridge", "[v2桥] lr_short 加载失败(该侧关闭): %v", err)
		} else {
			b.lr = st
			if s.BlendPack != "" {
				v4, err4 := lr_short.LoadV4Pack(resolve(s.BlendPack))
				if err4 != nil {
					logError("v2-bridge", "[v2桥] lr_short 集成包加载失败(回退单模型): %v", err4)
				} else {
					st.SetV4(v4)
					logInfo("v2-bridge", "[v2桥] lr_short 集成已启用: p=0.5*(packA+v4) v4币数=%d", v4.Count())
				}
			}
			logInfo("v2-bridge", "[v2桥] lr_short 就绪 coins=%d thr=%.2f thr_strong=%.2f thr_up=%.2f (U2:急跌放宽/涨段仅超高分空单) | 连涨1天禁空=%v(UTC日线)", len(st.CoinList()), st.Threshold(), s.ThrStrong, s.ThrUp, lr_short.Streak1On())
		}
	}
	// [X21 2026-10-22] LR兼职做多: mtf7b P(up)∈[0.65,0.90) 开多 (X21终测+1651.7% vs 现役+703.3%)。
	//   几何=扫参定案 SL16/TP24/180min (反弹落袋型, 与空侧 SL12/TP36 相反, 各走各的 exec)。
	//   打分复用 lr_short 同 bar 缓存 (零重复推理); 21-23/BTC30d/共识 三闸走既有 g1LongBlock 不改。
	if s := cfg.Strategies["lr_long"]; s.Enabled {
		e := contract.ExecParams{
			SLAtr: s.Exec.SLAtr, SLCapPct: s.Exec.SLCapPct, TPAtr: s.Exec.TPAtr,
			MaxHoldMin: s.Exec.MaxHoldMin, StakePct: cfg.Account.StakePct,
		}
		st, err := lr_long.New(b.lr, resolve(s.Model), s.Thr, s.ThrHi, e)
		if err != nil { // [非关键] degrade
			logError("v2-bridge", "[v2桥] lr_long 加载失败(该侧关闭): %v", err)
		} else {
			b.lrl = st
			logInfo("v2-bridge", "[v2桥] lr_long 就绪 band=[%.2f,%.2f) SL=%.1f×ATR TP=%.1f×ATR hold=%dmin (LR高分端兼职做多)",
				s.Thr, s.ThrHi, e.SLAtr, e.TPAtr, e.MaxHoldMin)
		}
	}
	// [10-10 新信息源] 费率极端做空 (回测: thr=0.10% 两半+0.82/+0.56% 每笔, LR重叠0%, 样本48笔影子攒样复查)
	if s := cfg.Strategies["funding_short"]; s.Enabled {
		e := contract.ExecParams{
			SLAtr: s.Exec.SLAtr, SLCapPct: s.Exec.SLCapPct, TPAtr: s.Exec.TPAtr,
			MaxHoldMin: s.Exec.MaxHoldMin, StakePct: cfg.Account.StakePct,
		}
		b.funding = funding_short.New(s.Thr, e, nil)
		logInfo("v2-bridge", "[v2桥] funding_short 就绪 thr=%.4f (含边界>=) SL=%.1f×ATR TP=%.1f×ATR hold=%dmin — 费率>=%0.2f%%/8h做空",
			s.Thr, e.SLAtr, e.TPAtr, e.MaxHoldMin, s.Thr*100)
	}
	// [10-29 extreme_dip_long] BTC 极端崩盘接刀做多 — 低频事件腿(一年5-6次机会)。
	//   回测(OKX 3年 479币): 前20大 + BTC24h<=-8% + 持13h + SL25%(触发率0.1%≈不设止损)
	//     → 全期 1341笔 每笔+3.275% 胜率70% | 验证段(2026-01-15后) 349笔 +3.229% 胜率66%
	//       剔除最好5笔后仍 +2.96% (非肥尾) | 阈值/持有邻域双单调 (-6→-10% / 96→192根)
	//   池子是这个策略的核心: 同形态套全池 419币 = 每笔 -0.59%(小币接刀是毒), 前20大 +3.23%。
	//   几何: 用固定百分比而非 ATR 倍数 —— sl_atr/tp_atr 配天文数字(1e6), 由 sl_cap_pct 钳出
	//     SL=25%, TP>=999 走"不挂止盈"分支; 杠杆由 openLeverageCap 自动落 3.2x
	//     (100/(25/0.85+300*mmr)), 强平距 32.8% > MAE 最坏 26.8%。
	if s := cfg.Strategies["extreme_dip_long"]; s.Enabled {
		e := contract.ExecParams{
			SLAtr: s.Exec.SLAtr, SLCapPct: s.Exec.SLCapPct, TPAtr: s.Exec.TPAtr,
			MaxHoldMin: s.Exec.MaxHoldMin, StakePct: cfg.Account.StakePct,
		}
		st := extreme_dip_long.New(s.Thr, s.Pool, int64(s.Exec.CooldownMin)*60000, e)
		if !st.Enabled() {
			logError("v2-bridge", "[v2桥] extreme_dip_long 池为空(pool 未配或全拼错) → 该腿永不生效(fail-closed)")
		} else {
			b.edl = st
			logWarn("v2-bridge", "[v2桥] extreme_dip_long 就绪 BTC24h<=%.1f%% 池=%d币 SL=%.0f%%(cap) TP>=999(不挂) hold=%dmin 冷却=%dmin — 极端崩盘接刀做多",
				s.Thr, st.PoolSize(), s.Exec.SLCapPct, s.Exec.MaxHoldMin, s.Exec.CooldownMin)
		}
	}
	if s := cfg.Strategies["lgb_long"]; s.Enabled {
		e := contract.ExecParams{
			SLAtr: s.Exec.SLAtr, SLCapPct: s.Exec.SLCapPct, TPAtr: s.Exec.TPAtr,
			MaxHoldMin: s.Exec.MaxHoldMin, StakePct: cfg.Account.StakePct,
		}
		st, err := lgb_long.New(resolve(s.Model), s.Thr, e)
		if err != nil { // [非关键] degrade
			logError("v2-bridge", "[v2桥] lgb_long 加载失败(该侧关闭): %v", err)
		} else {
			b.lgb = st
			logInfo("v2-bridge", "[v2桥] lgb_long 就绪 thr=%.2f", st.Threshold())
		}
	}
	// [2026-09-27] rel12 多头 (1h标签折外模型 + 滚动分位门) — 与 lgb_long 互斥启用:
	//   flex 里 lgb_long.enabled=false 时 r12 接管多头; 两者同开会双信号冲突.
	if s := cfg.Strategies["lgb_long_r12"]; s.Enabled {
		e := contract.ExecParams{
			SLAtr: s.Exec.SLAtr, SLCapPct: s.Exec.SLCapPct, TPAtr: s.Exec.TPAtr,
			MaxHoldMin: s.Exec.MaxHoldMin, StakePct: cfg.Account.StakePct,
		}
		st, err := lgb_long_r12.New(resolve(s.Model), s.Thr, s.ThrHi, e)
		if err != nil { // [非关键] degrade
			logError("v2-bridge", "[v2桥] lgb_long_r12 加载失败(该侧关闭): %v", err)
		} else {
			b.r12 = st
			b.lgb = nil // 互斥: r12 优先, 旧聋门停用
			ep := st.Exec()
			logInfo("v2-bridge", "[v2桥] lgb_long_r12 就绪 — 生效参数表: score_floor=%.2f SL=%.1f×ATR(sl_cap=%.0f%%) TP=%.1f×ATR hold=%dmin stake=%.1f%%",
				st.Floor(), ep.SLAtr, ep.SLCapPct, ep.TPAtr, ep.MaxHoldMin, ep.StakePct*100)
		}
	}
	// [P2-④ 2026-10-21 僵尸腿不计] lgb_long / lgb_long_r12 已停用(config enabled:false), 且其回退
	//   调用已删(多头唯一来源 = lr_long) —— 只配僵尸腿的桥等于永远不出多单, 必须启动即报错, 不许静默扫描。
	if b.lr == nil && b.lrl == nil && b.funding == nil {
		return nil, fmt.Errorf("v2桥: 无可用策略(lgb_long/lgb_long_r12 僵尸腿不计)")
	}
	return b, nil
}

// Active 是否已接通
func (b *V2Bridge) Active() bool {
	return b != nil && (b.lr != nil || b.lrl != nil || b.funding != nil)
}

// Thresholds 返回两侧实际决策阈值, 供扫描摘要统计注入(保持"统计口径 = 决策口径")。
//
//	long = 多头模型 p/score 空间; short = **conf 空间 1-thr** (RecordScanProb 的 sp=1-p), 见函数内注。
//
// [2026-09-25 修复] v2 桥接管后, 唯一会调 signal.SetScanThresholds 的地方
//
//	(main.go 旧 LGB 分支) 被 `if v2On` 跳过, 而 LR 模式又不加载 v6、SetMLEngine 也不执行
//	⇒ 统计阈值恒为 0.00 ⇒ RecordScanProb 里 `lp >= lt || sp >= st` 对任何值都成立
//	⇒ [扫描摘要] 打出「过阈值 2 次」是假的, 误导排查方向(让人以为模型够到了阈值)。
//	日志实证: 2026-09-25 11:25:19 「实际阈值 long=0.00/short=0.00」。
func (b *V2Bridge) Thresholds() (long, short float64) {
	if b == nil {
		return 0, 0
	}
	if b.lrl != nil {
		// [P2-④ 2026-10-21] 多头唯一来源 = lr_long(僵尸回退已删), 统计阈值必须跟决策口径同源:
		//   旧实现报 lgb/r12 的 thr —— 那两条腿永远不会出单, 报它们的阈值=假统计(过阈值计数失真)。
		long = b.lrl.Threshold()
	}
	if b.lr != nil {
		// [P1-9 2026-10-01] 注入 conf 空间的 1-thr, 不是 p 空间的 thr:
		//   lr_short.RecordScanProb(p, 1-p) 的 sp=conf(=1-p), 决策口径是 p<thr ⇔ conf>1-thr。
		//   旧实现把 p 空间 thr=0.30 直接给 conf 比较 → sp>=0.30 几乎恒真
		//   → [扫描摘要] 过阈值虚高 (统计口径≠决策口径)。现注入 1-thr(≈0.70) 对齐。
		short = 1.0 - b.lr.Threshold()
	}
	return long, short
}

// v2NowMs 从 5m K 线推 nowMs（与旧路径同口径: 已收盘最后一根）
func (e *Engine) v2NowMs(c5m []okx.Candle) int64 {
	const barMs5m = 300000
	n := len(c5m)
	if n == 0 {
		return time.Now().UnixMilli()
	}
	if c5m[n-1].Ts+barMs5m > time.Now().UnixMilli() && n >= 2 {
		return c5m[n-2].Ts
	}
	return c5m[n-1].Ts
}

// SetV2Bridge 注入 v2 策略桥（main 启动时调用）
func (e *Engine) SetV2Bridge(b *V2Bridge) {
	e.v2Bridge = b
	// [2026-09-25 3-16] 把真实组合状态喂给风控门。
	//   此前 Pipeline.Check 收到的是写死的 {Held:{}, CdUntil:{}, Equity:10}
	//   → lossCooldownGate 的 "already held"/"in cooldown" 永远不成立,
	//     btcUpPauseShortGate 因为 BtcDayOpen/BtcPrice=0 直接 fail-open 返回 true。
	//   config.flex.json 里这两个门都是 enabled=true, 实际一个都没生效过。
	b.SetPortfolioStateProvider(e.portfolioStateForGates)
	// [S3/P0-1 2026-10-01] 本币30d趋势接线。此前 SetCoinTrendProvider 全仓 0 调用
	//   → b.coinTrendFn 恒 nil → ctx.Coin30dOK 恒 false → upBoth 恒 false
	//   → pickThr 双涨收紧 (thrUp) 永不触发 (S3 裁判整体失效)。在此接线, 同包直取趋势簿。
	b.SetCoinTrendProvider(e.coinTrend.get)
	b.SetStockBreadthProvider(e.StockBreadth24h) // [灾难闸 2026-10-11] 美股币板块广度
	if b.Active() {
		e.addLog("[v2桥] internal/strategies + risk.Pipeline 已接入生产扫描")
		e.addLog("[v2桥] 本币30d趋势已接线 (S3 双涨裁判: BTC30d涨 且 本币30d涨 → thrUp 收紧)")
	}
}

// portfolioStateForGates 组装 risk.Pipeline 各门所需的组合快照。
//
// 调用频率：扫描一轮要对 419 个币逐个 Evaluate，每个都现算快照等于把
// 持仓表+冷却表复制 419 遍。故在 V2Bridge 内按 1 秒 TTL 缓存（见 portfolioState）。
func (e *Engine) portfolioStateForGates() risk.PortfolioState {
	st := risk.PortfolioState{
		Held:       map[string]bool{},
		CdUntil:    map[string]int64{},
		LossStreak: map[string]int{},
	}
	if e.executor != nil {
		st.Held, st.CdUntil, st.LossStreak, st.OpenCount = e.executor.RiskStateSnapshot()
		// [A方案] 多单床位: 统计当前多单数供 maxLongPosGate 用
		for _, p := range e.executor.GetPositions() {
			if p.Side == "buy" {
				st.LongCount++
			}
		}
		// [动态空闸 2026-10-15] 空单床位 + 滚动战绩: 供 shortDynCapGate(与多单床位同一供给路径)
		for _, p := range e.executor.GetPositions() {
			if p.Side == "sell" {
				st.ShortCount++
			}
		}
		st.RecentPnls = e.executor.RecentPnls()
		st.SymDayLossU = e.executor.CoinDayLossU() // [10-22 招二形态闸] 各币当日累计已实现亏损(U)
	}
	st.MaxPos = e.getDynamicMaxPos()
	st.Equity = e.getTotalEq()
	st.PaperBal = e.getPaperBal()
	// BTC 日内涨幅门: 与 internal/sim 同口径 —— 日界取 ts/86400000 (UTC 日),
	//   日内首个可见 bar 的开盘价作 day open。
	st.BtcDayOpen, st.BtcPrice = e.btcDayOpenLast()
	if r, _, _, ok := e.btcVolRatio(); ok {
		st.BtcVolRatio = r
	}
	st.SymChg24h = e.chg24hSnapshot()
	st.SymTopDist24h = e.topDist24hSnapshot() // [贴顶禁空 2026-10-12] 与 SymChg24h 同一供给路径
	if e.executor != nil {
		st.HaltDay = e.executor.DailyLossHaltDay() // [日亏熔断 2026-10-12] 重启后同日仍熔断(risk_state.json 恢复)
	}
	dayPnl, _, _ := e.dayRealizedPnl()
	st.DayPnl = dayPnl // [日亏熔断 2026-10-12] 当日(CST)已实现盈亏, 与告警共用一次DB查询(60s缓存)
	return st
}

// chg24hSnapshot [night_mom24] 各币24h涨幅%, 60s 缓存(广度类指标变化慢)。
// 拉取失败返回 nil → 门 fail-open, 绝不因行情问题卡死交易。
var (
	_chgMu    sync.Mutex
	_chgMap   map[string]float64
	_chgAt    time.Time
	_chgEvery = 60 * time.Second
	// [P2-② 修复] 快照 max-age: 拉取持续失败时旧实现永远返回陈旧 _chgMap,
	//   night_mom24 门拿几小时前的 24h 涨幅做当轮横截面判断 → 静默错信号。
	//   超过 max-age 一律丢弃返 nil(门按 fail-open 走), 并打 WARN 留痕。
	_chgMaxAge = 5 * time.Minute
)

func (e *Engine) chg24hSnapshot() map[string]float64 {
	_chgMu.Lock()
	defer _chgMu.Unlock()
	if _chgMap != nil && time.Since(_chgAt) < _chgEvery {
		return _chgMap
	}
	if e.client != nil {
		m, err := e.client.GetChg24h()
		if err == nil && len(m) > 0 {
			_chgMap, _chgAt = m, time.Now()
			return _chgMap
		}
	}
	// 取不到新数据: 陈旧值超过 max-age 一律丢弃(fail-open 走 nil), 不喂脏横截面
	if _chgMap != nil && time.Since(_chgAt) > _chgMaxAge {
		logWarn("v2-bridge", "[chg24h] 快照陈旧 %.0f 分钟 > %.0f 分钟, 丢弃返回 nil(门 fail-open)",
			time.Since(_chgAt).Minutes(), _chgMaxAge.Minutes())
		return nil
	}
	return _chgMap // 保留旧值/nil(仍在 max-age 内)
}

// topDist24hSnapshot [贴顶禁空 2026-10-12] 各币距 24h 最高价的相对距离 dist=(high24-px)/px (小数),
// 与 chg24hSnapshot 同一供给路径(st.SymChg24h 旁灌入 st.SymTopDist24h), 60s 缓存。
//
//	high24 = cache5m 滚动 288 根(24h)内最高 High; px = 末根 Close(现价口径, 与 btcDayOpenLast 同源)。
//	缺数据的币不入表 → shortTopProxGate 按 fail-open 放行(与 SymChg24h nil 同语义)。
//	[10-01 S3 铁律] 只供数不做拦截 —— 贴顶禁空的裁判唯一在 risk.Pipeline.shortTopProxGate。
var (
	_topMu    sync.Mutex
	_topMap   map[string]float64
	_topAt    time.Time
	_topEvery = 60 * time.Second
)

const topDist24hBars = 288 // 24h = 288 × 5m

func (e *Engine) topDist24hSnapshot() map[string]float64 {
	_topMu.Lock()
	defer _topMu.Unlock()
	if _topMap != nil && time.Since(_topAt) < _topEvery {
		return _topMap
	}
	m := map[string]float64{}
	e._cache5mMu.RLock()
	for sym, cs := range e.cache5m {
		n := len(cs)
		if n == 0 {
			continue
		}
		px := cs[n-1].Close
		if px <= 0 {
			continue
		}
		start := n - topDist24hBars
		if start < 0 {
			start = 0
		}
		hi := 0.0
		for i := start; i < n; i++ {
			if cs[i].High > hi {
				hi = cs[i].High
			}
		}
		if hi <= 0 {
			continue
		}
		m[sym] = (hi - px) / px
	}
	e._cache5mMu.RUnlock()
	if len(m) > 0 {
		_topMap, _topAt = m, time.Now()
	}
	return m
}

// btcDayOpenLast BTC 当日开盘价与最新价。数据不足返回 (0,0) —— 门会 fail-open。
func (e *Engine) btcDayOpenLast() (dayOpen, last float64) {
	const sym = "BTC-USDT-SWAP"
	e._cache5mMu.RLock()
	cs := e.cache5m[sym]
	e._cache5mMu.RUnlock()
	if len(cs) == 0 {
		return 0, 0
	}
	last = cs[len(cs)-1].Close
	if last <= 0 {
		return 0, 0
	}
	dayStart := (cs[len(cs)-1].Ts / 86400000) * 86400000
	for i := range cs {
		if cs[i].Ts >= dayStart && cs[i].Open > 0 {
			dayOpen = cs[i].Open
			break
		}
	}
	if dayOpen <= 0 {
		return 0, last
	}
	return dayOpen, last
}

func candlesToOHLC(cs []okx.Candle) []contract.OHLC {
	out := make([]contract.OHLC, len(cs))
	for i, c := range cs {
		out[i] = contract.OHLC{Ts: c.Ts, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close, Volume: c.Volume, QuoteVol: c.QuoteVol}
	}
	return out
}

// feedRegime 登记该币过去24h收益 (已收盘5m bar: last vs 288根前, 严格无未来函数)。
//
//	首轮扫描逐币登记中位数样本渐长, 二轮起满员; 中位数对部分样本稳健。
func (b *V2Bridge) feedRegime(symbol string, eval []okx.Candle) {
	const back24h = 288 // 24h = 288 × 5m
	if len(eval) < back24h+1 {
		return
	}
	last := eval[len(eval)-1].Close
	base := eval[len(eval)-1-back24h].Close
	if base <= 0 || last <= 0 {
		return
	}
	b.regimeMu.Lock()
	b.regimeRet[symbol] = last/base - 1.0
	b.regimeMu.Unlock()
}

// poolRegime 全池24h收益中位数 (numpy.median 语义: 偶数取中间两数均值; 空簿=0=跌regime默认)。
func (b *V2Bridge) poolRegime() float64 {
	b.regimeMu.Lock()
	vals := make([]float64, 0, len(b.regimeRet))
	for _, v := range b.regimeRet {
		vals = append(vals, v)
	}
	b.regimeMu.Unlock()
	return medianOf(vals)
}

// medianOf 中位数 (空=0)。独立纯函数便于单测。
func medianOf(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// SaveGates 落盘 lgb_long_r12 滚动门状态 (Stop 时调用, 重启免重攒)
func (b *V2Bridge) SaveGates() {
	if b != nil && b.r12 != nil {
		b.r12.SaveGates()
	}
}

// BootstrapGates 用历史 K 线缓存灌入 r12 滚动门缓冲, 启动后立即可用。
func (b *V2Bridge) BootstrapGates(c5m, c1H, c4H map[string][]okx.Candle) (int, int) {
	if b == nil || b.r12 == nil {
		return 0, 0
	}
	m5 := make(map[string][]contract.OHLC, len(c5m))
	for s, cs := range c5m {
		m5[s] = candlesToOHLC(cs)
	}
	m1 := make(map[string][]contract.OHLC, len(c1H))
	for s, cs := range c1H {
		m1[s] = candlesToOHLC(cs)
	}
	m4 := make(map[string][]contract.OHLC, len(c4H))
	for s, cs := range c4H {
		m4[s] = candlesToOHLC(cs)
	}
	return b.r12.BootstrapGates(m5, m1, m4)
}

// buildCtx 组装策略评估上下文。[P0-1] 抽出独立方法: 集成测试与生产 Evaluate 走同一灌入路径
// (coinTrendFn/BTC趋势/regime), 测试观测到的 Coin30dOK 即真路径口径。
func (b *V2Bridge) buildCtx(symbol string, currentPrice float64, eval, c1H, c4H []okx.Candle, poolMom [3]float64, nowMs int64) contract.MarketCtx {
	// [2026-09-30 质量包] 登记本币24h收益并取全池中位 → 喂双门槛 (无未来函数)。
	b.feedRegime(symbol, eval)
	b.btcMu.RLock()
	btcChg, btcOK := b.btcChg, b.btcOK
	btc6Pct, btc6OKv := b.btc6Pct, b.btc6OK // [10-22] 山寨阴跌闸输入
	b.btc24Mu.RLock()
	btc24Pct, btc24OKv := b.btc24Pct, b.btc24OK // [10-29] 极端崩盘接刀输入
	b.btc24Mu.RUnlock()
	btcER3v, btcER3OKv := b.btcER3, b.btcER3OK // [10-22 招二形态闸] 市场形态输入
	b.btcMu.RUnlock()
	coinChg, coinOK := 0.0, false
	if b.coinTrendFn != nil {
		coinChg, coinOK = b.coinTrendFn(symbol)
	}
	sbVal, sbOK := 0.0, false // [灾难闸 2026-10-11] 美股币板块广度
	if b.stockBreadthFn != nil {
		sbVal, sbOK = b.stockBreadthFn(nowMs)
	}
	return contract.MarketCtx{
		Symbol:          symbol,
		NowMs:           nowMs,
		C5m:             candlesToOHLC(eval),
		C1H:             candlesToOHLC(c1H),
		C4H:             candlesToOHLC(c4H),
		PoolMom:         poolMom,
		PoolRet24h:      b.poolRegime(),
		Btc30dChg:       btcChg,
		Btc30dOK:        btcOK,
		Btc6hPct:        btc6Pct,
		Btc6hOK:         btc6OKv,
		Btc24hPct:       btc24Pct,
		Btc24hOK:        btc24OKv,
		BtcER3:          btcER3v,
		BtcER3OK:        btcER3OKv,
		StockBreadth24h: sbVal,
		StockBreadthOK:  sbOK,
		Coin30dChg:      coinChg,
		Coin30dOK:       coinOK,
		Price:           currentPrice,
	}
}

// lrConsensus [P0-7 2026-10-01] 多头共识闸 (g1LongBlock ③) 输入。
//
//	旧实现硬依赖 lr 实例: lr_short 未启用/加载失败 → lrPOK 恒 false → ③恒 fail-closed
//	→ 多头全灭 (缺 lr 配置 ≠ 多头必须死)。降级口径: lr 缺失时 logWarn + score 自证放行 ——
//	多头模型自身 score 已过其阈值 (sigL≠nil 即自证), 以自身 score 充当共识证据;
//	现役多头阈值 lgb 0.74 / r12 0.90 均 > g1ConsensusMin(0.6) → 实际放行。
//	lr 在场时维持 fail-closed 原语义 (同bar出分 + p>=0.6), 不变。
func (b *V2Bridge) lrConsensus(sigL *contract.Signal, lrP float64, lrOK bool) (float64, bool) {
	if b.lr != nil {
		return lrP, lrOK
	}
	score := 0.0
	if sigL != nil {
		score = sigL.Score
	}
	logWarnThrottled("g1-lr-nil", 30*time.Minute, "v2-bridge",
		"[G1多闸] lr 实例缺失(lr_short 未启用/加载失败), LR共识闸降级 score 自证放行 (score=%.4f, 21-23/BTC30d 两闸不变)", score)
	return score, true
}

// evalLong [P2-④ 2026-10-21] 多头唯一来源 = b.lrl (lr_long)。
//
//	[僵尸回退删除] 原 `if sigL == nil { r12/lgb 回退 }` 是死代码+隐患: lgb_long / lgb_long_r12 已按
//	10-22 计划停用(config enabled:false), 回退永不触发 = 僵尸; 一旦有人把 enabled 改回 true, 会静默开出
//	与现役回测口径(几何/阈值/时段全不同)不符的旧多头腿。故删回退: lrl 缺席 → logWarn 拒绝, 不猜不补。
//	行为影响: 仅砍掉"配置复活僵尸腿"这一条非法路径; 现役配置(lr_long 启用)零变化。
func (b *V2Bridge) evalLong(ctx contract.MarketCtx) *contract.Signal {
	// [10-29 extreme_dip_long] 极端崩盘接刀优先: 一年 5-6 次的高置信事件腿, 与 lr_long 常态带制腿
	//   逻辑完全独立(不同触发条件/不同几何/不同持有期)。未启用(enabled=false)时零影响 ——
	//   下面原路径逐字不变。
	if b.edl != nil && b.edl.Enabled() {
		if sig := b.edl.Evaluate(ctx); sig != nil {
			return sig
		}
	}
	if b.lrl == nil {
		logWarnThrottled("v2-lrl-nil", 30*time.Minute, "v2-bridge",
			"[v2桥] lr_long 未加载, 多头侧拒绝出单(僵尸回退已删: lgb_long/lgb_long_r12 不再接替)")
		return nil
	}
	return b.lrl.Evaluate(ctx)
}

// pickShortSig [P2-⑤ 2026-10-21] 空头双源仲裁: lr_short 固定优先, funding_short 只补缺。
//
//	原实现 `sigF.Score > sigS.Score` 是跨量纲比较: LR Score=概率空间(校准后的 p), funding Score=
//	费率极端度(另一套标度) —— 两个不同量纲的数比大小没有意义, 低质 funding 单可凭虚高分挤掉 LR 主腿。
//	现改固定优先级: lr_short 是几何审计口径主腿(SL12/TP36), funding 是独立第二枪, 仅在 LR 未出线时上场。
//	行为影响: LR 与 funding 同 bar 双命中时恒选 LR(旧: 分数高者上, 可能选 funding) —— 报告已标注。
func pickShortSig(lrSig, fundSig *contract.Signal) *contract.Signal {
	if lrSig != nil {
		return lrSig
	}
	return fundSig
}

// Evaluate 走 v2 策略 + Pipeline，返回 executor 可用的 signal.Signal。
// 分侧锁: lr 只 sell / lgb 只 buy; 同币双命中 → 弃单。
func (b *V2Bridge) Evaluate(symbol string, currentPrice float64, c5m, c1H, c4H []okx.Candle, poolMom [3]float64) *signal.Signal {
	if b == nil {
		return nil
	}
	// 与旧路径一致: 丢弃未收盘最后一根
	const barMs5m = 300000
	eval := c5m
	n := len(eval)
	if n > 0 && eval[n-1].Ts+barMs5m > time.Now().UnixMilli() {
		eval = eval[:n-1]
	}
	if len(eval) < 120 {
		return nil
	}
	nowMs := eval[len(eval)-1].Ts
	ctx := b.buildCtx(symbol, currentPrice, eval, c1H, c4H, poolMom, nowMs)

	var sigS, sigL *contract.Signal
	var lrP float64
	var lrPOK bool
	if b.lr != nil {
		sigS = b.lr.Evaluate(ctx)
		lrP, lrPOK = b.lr.LastP(symbol, nowMs) // [G1] 同bar LR p (共识闸)
	}
	sigL = b.evalLong(ctx) // [P2-④ 2026-10-21] 多头唯一来源 = b.lrl; lgb_long/r12 僵尸回退已删
	// [U3 2026-10-01] 多头三闸不变 (21-23禁/BTC30d涨段/LR共识) — 多头裁判维持BTC (E28隔离变量口径)
	if sigL != nil {
		cP, cOK := b.lrConsensus(sigL, lrP, lrPOK) // [P0-7] lr 缺失 → score 自证放行, 不得硬依赖 lr 实例
		isEDL := sigL.Strategy == "extreme_dip_long"
		if why := b.g1LongBlock(nowMs, cP, cOK, sigL.Strategy == "lr_long", isEDL); why != "" {
			logInfo("v2-bridge", "[G1多闸] %s 拦截: %s", symbol, why)
			sigL = nil
		}
	}
	// [S3 2026-10-01] 空单裁判唯一权威 = lr_short.pickThr (双涨收紧 thrUp, 其余放行)。
	//   [事故档案] 此处曾有"BTC涨段硬禁空"兜底块(G1时代), 把 U2/E24 的涨段放行整个架空 —— 已删。
	//   严禁在此层再加方向性拦截; 裁判逻辑改动一律走 pickThr + 单测。
	// 同币双命中 → 弃单（与旧 multi_strategy 一致）
	// [10-10 新信息源] 费率空单与 LR 空单同侧竞争: 同向不冲突, 但优先级固定 lr_short 优先 (见 pickShortSig)。
	if b.funding != nil {
		if sigF := b.funding.Evaluate(ctx); sigF != nil {
			sigS = pickShortSig(sigS, sigF)
		}
	}
	if sigS != nil && sigL != nil {
		logWarn("v2-bridge", "[信号诊断] %s 同币双命中弃单(LR空+多头同时出)", symbol)
		return nil
	}
	cs := sigS
	if cs == nil {
		cs = sigL
	}
	if cs == nil {
		return nil
	}

	// 扫描摘要已由 strategies 在 Predict 后直接 RecordScanProb（P1-6），
	// 此处不再重复计数（避免双倍）。

	// risk.Pipeline 门（串侧/冲突/BTC/冷却/波动）
	// [2026-09-25 3-16] 真实组合快照(1秒TTL缓存) 取代写死的 {Held:{}, Equity:10}
	st := b.portfolioState()
	// [2026-10-04 修复] 传完整 ctx(含C5m): 原来另造空壳 MarketCtx{Symbol,NowMs,Price},
	//   chaseShortGate 读 ctx.C5m 恒空 → momPct 恒 false → 6h>20%追涨拦截形同虚设。
	ok, reason := b.pipe.Check(cs, st, ctx, false)
	if !ok {
		// [10-09] 限流: 5分钟汇总一条, 不逐币刷屏(用户嫌烦)
		gate := reason
		if i := strings.Index(reason, ":"); i > 0 {
			gate = reason[:i]
		}
		gateLogThrottled(gate)
		// [10-23] 只报"仅差时段": 其余闸全过、唯一阻塞是时段闸 → 用户唯一想看的清单
		b.logTimeOnlyBlock(symbol, nowMs, cs, st, ctx)
		return nil
	}

	// 转 signal.Signal: SL/TP 需 ATR%
	atrPct := atrPctFromOHLC(ctx.C5m)
	if atrPct <= 0 {
		logWarn("v2-bridge", "[信号诊断] %s ATR<=0弃单(冻结币/全平K线)", symbol)
		return nil
	}
	ex := cs.Exec
	// [P1-11 2026-10-01] SL 顺序修正: 先地板后 cap —— floor 再 min(cap), 终值恒 ≤ cap。
	//   旧顺序 (cap 后 floor): cap<地板时地板顶破 cap, 实际止损比声明上限还宽。
	//   地板>cap = 配置自相矛盾 → logWarn 留痕 (现役 cap=8 > 地板2.0 无实伤, 防未来配错)。
	const slFloorPct, tpFloorPct = 2.0, 4.0
	sl := ex.SLAtr * atrPct
	// [2026-10-01 E38-D3 止损地板] 旧下限0.2%(P0-3死水日tick对齐)太薄——冻结币(SHLD ATR=0.025%)
	// 到手0.20%贴身止损, 被插针+薄盘口2.5倍穿仓(0.21%止损实亏0.54%)。回测E38: C3+地板1.0/2.0%
	// 训练+46%PF2.23 测试+203%每笔0.284%最差季-0.02%, 全指标碾压无地板版(C3+43/+201), 量零损失。
	if sl < slFloorPct {
		sl = slFloorPct // [2026-10-01 E46-D3 地板抬升] 1.0→2.0%: 8h标签下1.0%≈1.2倍噪音带易被抖掉(用户INFQ案例), 2.0%地板测试+215%每笔0.313%最差季0.00%零亏损季, 量零损失
	}
	if ex.SLCapPct > 0 {
		if slFloorPct > ex.SLCapPct {
			logWarn("v2-bridge", "[v2桥][SL] 地板%.1f%%>cap%.1f%% (配置自相矛盾): floor后min(cap)生效, 终值=%.1f%% —— 请修 config",
				slFloorPct, ex.SLCapPct, ex.SLCapPct)
		}
		if sl > ex.SLCapPct {
			sl = ex.SLCapPct
		}
	}
	tp := ex.TPAtr * atrPct
	// 止盈地板与SL地板配对(保住2:1), 单独抬SL会被迷你止盈反杀(E35教训)。TP 无 cap 字段, 只有地板。
	if tp > 0 && tp < tpFloorPct {
		tp = tpFloorPct // [E46] 止盈地板同比例2.0→4.0%(保2:1盈亏比)
	}

	// [2026-10-27 用户要求'审计太慢了, 代码里排'] 几何自证: 把引擎真实 ATR% 与最终 SL/TP 一起落日志,
	// 之后一文件对账(geom_audit.py), 不必再靠 SL/16 反推或联网重算 ATR。
	geoLogThrottled(symbol, atrPct, sl, tp, ex.SLAtr, ex.TPAtr, slFloorPct, tpFloorPct)

	direction := "buy"
	// [P2-① 2026-10-21] 真实策略名: 多头来自 lr_long, 旧硬编码 "LGB_long" 是伪造名 —— 它使
	//   sortSigResults 的币序(Seq)分支对多头恒失效(LGB_long 组内走异常度), 且 "LGB_long" 字典序
	//   恒小于 "LR_mtf7b" → 多单在满仓竞争时恒抢空床(与"保空单床位"设计相反)。
	strategyName := cs.Strategy
	// [2026-11-03] 超时亏损续期资格: 仅 lr_short。
	//   必须在这里取——下面 `if cs.Side == SideSell` 会把**所有**空单的 Strategy 改写成
	//   signal.LRStrategyName, 之后就无法区分 lr_short 与 funding_short 了。
	//   本标记只放行 360min 空腿; extreme_dip_long(780min 买) / funding_short 一律 false。
	lossExtend := cs.Strategy == "lr_short"
	if strategyName == "" {
		strategyName = lrLongStrategyName
	}
	seq := 0
	// [P1-3] Deviation = 相对已收盘 Close 的原始 % 偏离。
	// 禁止预先 /AtrPct：normDeviation 排序时会再除一次，预除会破坏候选排序量纲。
	dev := 0.0
	refPx := 0.0
	if n := len(ctx.C5m); n > 0 {
		closed := ctx.C5m[n-1].Close
		if closed > 0 {
			dev = (currentPrice - closed) / closed * 100
			refPx = closed
		}
	}
	if cs.Side == contract.SideSell {
		direction = "sell"
		strategyName = signal.LRStrategyName
	}
	// [P2-①] 币序 Seq = pack.SeqOf(sym) (mtf7b 包序): 多空同序 —— sortSigResults 对 lr_long 也走 Seq 分支。
	//   lr_long 与 lr_short 共用同一 mtf7b 包(lr_long 打分即复用 lr_short 同 bar 缓存), 包序同源。
	//   lr_short 缺席时无从取包序 → seq 恒 0(排序退回稳定原序), 仅影响极端降级配置。
	if b.lr != nil {
		seq = b.lr.SeqOf(symbol)
	}

	return &signal.Signal{
		Direction: direction,
		Score:     cs.Score,
		Reason:    fmt.Sprintf("[v2] %s", cs.Reason),
		Price:     currentPrice,
		Symbol:    symbol,
		Deviation: dev,
		AtrPct:    atrPct,
		Strength:  1.0,
		SLPct:     sl,
		TPPct:     tp,
		Strategy:  strategyName,
		Seq:       seq,
		RefPx:     refPx,
		HoldMin:   ex.MaxHoldMin, // [2026-10-21 超时口径修复] 策略声明值进持仓记录(lr_long=180), 不再被全局env 360碾压
		LossExtend: lossExtend,   // [2026-11-03] 仅 lr_short=true, 其余(含 funding_short/extreme_dip_long)一律 false
	}
}

// atrPctFromOHLC Wilder ATR14 / price * 100 — 与特征/回测同源:
// 种子 tr[0]，Wilder k=1/n（委托 lgb_long.AtrPct，禁止 SMA 种子的第二套 ATR）。
func atrPctFromOHLC(cs []contract.OHLC) float64 {
	m := len(cs)
	const n = 14
	if m < n+1 {
		return 0
	}
	h := make([]float64, m)
	l := make([]float64, m)
	c := make([]float64, m)
	for i := 0; i < m; i++ {
		h[i], l[i], c[i] = cs[i].High, cs[i].Low, cs[i].Close
	}
	return lgb_long.AtrPct(h, l, c, n)
}

func absf(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// [10-09] 闸拦截日志限流: 同一闸5分钟内只汇总打一条(拦N个), 治逐币BLOCK刷屏。
var (
	gateLogMu   sync.Mutex
	gateLogLast = map[string]time.Time{}
	gateLogCnt  = map[string]int{}
)

func gateLogThrottled(gate string) {
	gateLogMu.Lock()
	defer gateLogMu.Unlock()
	gateLogCnt[gate]++
	if time.Since(gateLogLast[gate]) < 5*time.Minute {
		return
	}
	logInfo("v2-bridge", "[v2桥][gate] %s 闸 5分钟拦 %d 个", gate, gateLogCnt[gate])
	gateLogCnt[gate] = 0
	gateLogLast[gate] = time.Now()
}

// timeGates [10-23] 时段类闸名: 过了这些闸 = 现在不是时候, 不是这单有毛病。
var timeGates = map[string]bool{
	"us_open_block":       true, // 21:20-23:00 多空全禁
	"us_open_block_dst":   true, // 夏 21:20-06:00 / 冬 22:20-06:00
	"us_open_stock_block": true, // 美股币时段窗
	"short_block_hours":   true, // 06:00-07:00 空禁
	"session":             true, // 交易时段
	"night_mom24":         true, // 夜里 mom24 拉盘禁空
}

// logTimeOnlyBlock 只报"其余闸全过、唯一阻塞是时段闸"的候选。
// 其他被拦原因(ATR低/贴顶/追涨/冷却/配额...)一律不报, 避免刷屏。
func (b *V2Bridge) logTimeOnlyBlock(symbol string, nowMs int64, cs *contract.Signal, st *risk.PortfolioState, ctx contract.MarketCtx) {
	if b == nil || b.pipe == nil || cs == nil {
		return
	}
	blocks := b.pipe.CheckAll(cs, st, ctx, false)
	if len(blocks) == 0 {
		return
	}
	// [10-24 改判] 旧逻辑: 所有闸必须都是时段类才报 → 夜里同时有"冷却/贴顶/ATR"在拦时整条不出,
	//   实测重启后夜间 0 条(冷却 28 币 + night_mom24 17 币交叉), 用户看不到被时间耽误的单。
	//   新逻辑: 只要有【时段类闸】参与就报, 并把其他闸一并列出(标注 "另有")。
	hasTimeGate := false
	var others []string
	for _, blk := range blocks {
		nm := blk
		if i := strings.Index(blk, ":"); i > 0 {
			nm = blk[:i]
		}
		if timeGates[nm] {
			hasTimeGate = true
		} else {
			others = append(others, nm)
		}
	}
	if !hasTimeGate {
		return // 没有任何时段闸参与 → 不是时间问题, 不报
	}
	key := symbol + "|" + strconv.FormatInt(nowMs, 10)
	b.tmu.Lock()
	if b.tseen == nil {
		b.tseen = map[string]bool{}
	}
	if b.tseen[key] {
		b.tmu.Unlock()
		return
	}
	if len(b.tseen) > 4000 {
		b.tseen = map[string]bool{}
	}
	b.tseen[key] = true
	b.tmu.Unlock()
	side := "空"
	if cs.Side == contract.SideBuy {
		side = "多"
	}
	// [10-24 改名] 旧标签 "[夜间拦截]" 与实现早已不符: 只要有【时段类闸】参与就报,
	//   周末美股币 00:00-24:00 全禁窗同样走这里 → 白天也打"夜间拦截", 误导排查。
	//   现按真实语义命名, 与下面 "[仅差时段]" 配对。
	if len(others) > 0 {
		logWarn("v2-bridge", "[时段闸参与] %s %s score=%.4f 时段类: %s | 另有: %s",
			symbol, side, cs.Score, strings.Join(blocks, " | "), strings.Join(others, ","))
	} else {
		logWarn("v2-bridge", "[仅差时段] %s %s score=%.4f 其余闸全过, 仅阻塞: %s",
			symbol, side, cs.Score, strings.Join(blocks, " | "))
	}
}

// geoLogThrottled [2026-10-27] 信号几何日志节流: 同币 15 分钟只打一次。
// 原实现每轮扫描(约5s)对每个候选币都打一遍 → 一小时上千行, 把日志和推送打爆。
var (
	geoLogMu sync.Mutex
	geoLogAt = map[string]int64{}
)

func geoLogThrottled(symbol string, atr, sl, tp, slAtr, tpAtr, slFloor, tpFloor float64) {
	now := time.Now().Unix()
	geoLogMu.Lock()
	if last, ok := geoLogAt[symbol]; ok && now-last < 900 {
		geoLogMu.Unlock()
		return
	}
	geoLogAt[symbol] = now
	geoLogMu.Unlock()
	logWarn("v2-bridge", "[信号几何] %s ATR=%.4f%% SL=%.3f%% TP=%.3f%% (SL_ATR=%.1f TP_ATR=%.1f 地板%.1f/%.1f)",
		symbol, atr, sl, tp, slAtr, tpAtr, slFloor, tpFloor)
}
