package config

import (
	"encoding/json"
	"os"
)

// OKXConfig OKX API配置
type OKXConfig struct {
	APIKey     string `json:"api_key"`
	SecretKey  string `json:"secret_key"`
	Passphrase string `json:"passphrase"`
	Demo       bool   `json:"demo"`
}

// Config 系统配置
type Config struct {
	OKX          OKXConfig `json:"okx"`
	OKXReal      OKXConfig `json:"okx_real"`
	Symbols      []string  `json:"symbols"`
	TradeType    string    `json:"trade_type"`
	Proxy        string    `json:"proxy"`
	MaxPositions int       `json:"max_positions"`
	// [2026-12-03] 加密超额床位: >0 时加密币最多可开到该床位数(美股仍受 MaxPositions 限制);
	//   0 = 关闭, 行为与改动前逐位一致。实测(1m/逐根MTM/5-10seeds, 2023-09~2026-10):
	//   4床 $105,834 → 不限(只受保证金) $165,317 (+56%), 区间不重叠, min_eq 276→280, drop10 1.46→1.55。
	MaxPositionsCrypto int `json:"max_positions_crypto"`
	MarginMode   string    `json:"margin_mode"`
	// 均值回归参数
	MRDevThreshold    float64 `json:"mr_dev_threshold"`      // 偏离阈值%
	MRSLPct           float64 `json:"mr_sl_pct"`             // 止损%（兼容旧字段，已废弃：实际SL由ATR自适应）
	MRTPPct           float64 `json:"mr_tp_pct"`             // 止盈%（兼容旧字段，已废弃）
	MRMaxHoldMin      int     `json:"mr_max_hold_min"`       // 最大持仓分钟(兼容旧字段, 未单独指定时做多/做空都用它)
	MRMaxHoldMinLong  int     `json:"mr_max_hold_min_long"`  // 做多最大持仓分钟(真实生效, 引擎HoldMaxMin基数)
	MRMaxHoldMinShort int     `json:"mr_max_hold_min_short"` // 做空最大持仓分钟(真实生效)
	MRFee             float64 `json:"mr_fee"`
	// === ATR自适应SL/TP/DEV倍数（config为唯一权威源，覆盖原signal.go硬编码const）===
	SlAtrMult       float64 `json:"sl_atr_mult"`        // 做空止损 = SlAtrMult × ATR%
	SlAtrMultLong   float64 `json:"sl_atr_mult_long"`   // 做多止损 = SlAtrMultLong × ATR%
	TpAtrMult       float64 `json:"tp_atr_mult"`        // 做多/做空止盈 = TpAtrMult × ATR%
	DevAtrMult      float64 `json:"dev_atr_mult"`       // 做多入场偏离 = DevAtrMult × ATR%
	DevAtrMultShort float64 `json:"dev_atr_mult_short"` // 做空入场偏离 = DevAtrMultShort × ATR%
	AtrFloorLong    float64 `json:"atr_floor_long"`     // 做多ATR准入下限%
	AtrFloorShort   float64 `json:"atr_floor_short"`    // 做空ATR准入下限%
	SlFloorPct      float64 `json:"sl_floor_pct"`       // 止损夹取下限%（防低波动币SL过窄被秒止损）
	// 趋势跟随EMA参数
	EmaFast  float64 `json:"ema_fast"` // 趋势EMA快线周期（默认10）
	EmaSlow  float64 `json:"ema_slow"` // 趋势EMA慢线周期（默认30）
	Leverage int     `json:"leverage"` // 杠杆倍数
	// 仓位规模：按权益百分比分配保证金，随余额自动缩放
	// [2026-09-12 P0-4修复] Risk: 全部"跟钱有关"的运行参数集中于此。
	// 启动时(main.go applyRiskConfig)注入为环境变量默认值 —— env 已设置则不覆盖,
	// 所以 start_veto.bat 仍可临时覆盖, 但**双击 exe 也能拿到正确配置**
	// (此前 VOL_GATE_K/TRADE_HOURS/ALLOW_SHORT 等只活在 bat 里, 不走 bat 启动即静默用默认值,
	//  实测导致波动率门 VOL_GATE_K=0 被静默关闭)。
	// 用 map 而非 struct: 新增参数只改 config.json, 不必改代码。
	Risk map[string]interface{} `json:"risk"`
	// MarginPerPosPct: 每仓目标保证金 = 总权益 × 该百分比
	//   $100权益 × 20% = 每仓$20（旧的"权益50%名义值上限"会把它压到$3.5）
	// MaxAccountLeverage: 全账户名义值总和 / 总权益 的上限，唯一的总敞口刹车
	//   4仓 × $20保证金 × 16x = $1280 名义值 = 11.3倍，设12留一点余量
	MarginPerPosPct  float64 `json:"margin_per_pos_pct"`
	WSCandidateLimit float64 `json:"ws_candidate_limit"` // WS候选订阅上限(单IP推流安全区), 0或负=用默认120
	// ExcludeSymbols: [10-23] 永久排除币种(裸名 XXX 或全名 XXX-USDT-SWAP 均可)。
	// 在 main.go pack.CoinList() 之后直接剔除 → 不评分/不开仓/不订阅WS/前端不显示。
	// 用于反复吃掉大额亏损的妖币(如 IRYS: 7笔-114U)。与运行时 AddBlacklist(临时)无关。
	ExcludeSymbols []string `json:"exclude_symbols"`
	// ObserveOnly [2026-10-24] 观察模式: true = 只打日志(满足全部开仓条件时打 🟢🟢), 不实际开仓/不平仓;
	//   保护单(OCO)识别与挂单照常, OKX 侧 OCO 触发后的记账照常。用于实盘验证期零风险核对信号。
	ObserveOnly bool `json:"observe_only"`
	// AutoStart [2026-11-19] 进程就绪后自动调用 /api/autotrade/start 拉起交易主循环。
	//   背景: 只拉起**进程**不会开始扫描下单 —— 行情 WS 与主循环挂在 eng.Start() 里,
	//   由该接口触发。少了这一步, 进程 active 但 running=false、协程只剩十几个,
	//   面板显示"已停止", 长时间空转不交易(11-10 本机 + 11-19 两次部署已踩三次)。
	//   放在 config 而不是环境变量: 跟着 config.json 走, 换机器/发买家都带着,
	//   不会因为忘了设 AUTO_START 就静默不交易。环境变量 AUTO_START=1 仍可强制打开。
	AutoStart bool `json:"auto_start"`
	// ShadowStartEquity [2026-10-26] 影子账户启动资金(U)。影子不读真实权益, 用自己的资金曲线滚:
	//   0/缺省 = 100U。仓位/保证金/最强风险闸全部按这条曲线算, 与真账户完全隔离。
	ShadowStartEquity  float64 `json:"shadow_start_equity"`
	MaxAccountLeverage float64 `json:"max_account_leverage"`
	// 盘口差价上限%：买卖价差超过此值的币不开仓（开仓即付掉全部边际必亏）。
	// 不写死——中等流动性币(如TTMI 1.265%)会被0.5%误杀，僵尸币(>5%)仍需拦截。
	MaxSpreadPct float64 `json:"max_spread_pct"`
	// [2026-11-09 流动性闸] 开仓前拉 400 档盘口, 算「吃满这一单」的往返滑点;
	// 挂单价用「吃满价」(第一档最优价只能吃到计划的 3%)。
	// [2026-11-11 缩单闸] LiqMaxSlipBP 语义变更: 不再"超阈值拒开", 而是缩单目标线 ——
	// 超线把单子缩到线内最大量开小单, 缩完 < LiqMinNotional 才拒。30 → 回测每笔+0.338% PF1.46
	// (固定50拒开 +0.271% PF1.32; 相对下限 30%/50%/70% 全输, 床位减半压测排序不变)。
	LiqGateOn      bool    `json:"liq_gate_on"`
	LiqMaxSlipBP   float64 `json:"liq_max_slip_bp"`
	LiqMinNotional float64 `json:"liq_min_notional"` // 缩单绝对下限$, 缩到不足此值=拒开; 0/缺省=10
	// [2026-11-11 缩单相对下限] 缩完的名义 / 计划名义 < 此比例 = 拒开(不占床)。默认 0.05。
	//   依据: 0~30% 七档细扫(3年/逐币随量滑点/4床), 5% 是唯一全期总收益不掉(4918→4910, -0.17%)的档,
	//   且每笔 +6.5%、资金利用率 57→63%; 近30天每笔 +0.171→+0.310%(+81%)、PF 1.26→1.55、
	//   段收益 +44.7→+71.1%、回撤 -22.3→-18.3%。30% 起连 2025 年老本行也砍(1195→1161笔)才导致"下限全输"的旧误判。
	//   0 = 关闭相对下限(旧行为, 任何 >$10 的缩单都开)。>1 按 1 处理。
	LiqMinFillPct float64 `json:"liq_min_fill_pct"`
	// [2026-11-17 分腿缩单下限] 美股代币专用缩单相对下限(覆盖上面的通用值)。
	//   依据(三张独立盘口快照 11-10/11-17/逐档取差, 3年4床重放): 美股腿 5%→50% 总收益 -1.9%~+0.2%(噪音),
	//   每笔 +2.4~+7%, 近30天单笔 +24~+51%, MDD 不变(-39.4%~-40.2%); 而美股代币 400 档结构性薄盘
	//   (CGNX $100=15.6bp / $300=41.8bp), 缩到计划 5% 只开出 $72 名义/$18 保证金却占床 6h。
	//   0 = 不启用(美股与其他币共用 liq_min_fill_pct)。>1 按 1。
	LiqMinFillPctStock float64 `json:"liq_min_fill_pct_stock"`
	LiqSnapDir    string  `json:"liq_snap_dir"` // 盘口快照目录, 空 = D:/text/liq_snapshots
	// [2026-11-10 Broker 返佣] OKX 经纪商返佣只认订单请求里的 tag = Broker Code, 空 = 不注入。
	// 只影响统计归因, 不影响成交; 非法值(非 1-32 位字母数字)启动时被忽略并告警。
	BrokerTag string `json:"broker_tag"`
}

// Load 加载配置文件
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{
		MaxPositions:      6,
		MRSLPct:           2.0,
		MRTPPct:           3.0,
		MRMaxHoldMin:      30, // 兼容旧字段默认(若未单独配置long/short则用此值)
		MRMaxHoldMinLong:  30, // [P0 Fix] 对齐回测最优30min(20币OOS PF=1.985)
		MRMaxHoldMinShort: 30, // [P0 Fix] 对齐回测最优30min
		MRFee:             0.0005,
		// ATR自适应参数（config唯一权威源，对齐原signal.go const默认值）
		SlAtrMult:       6.0,  // 做空止损倍数
		SlAtrMultLong:   12.0, // 做多止损倍数
		TpAtrMult:       8.0,  // 止盈倍数
		DevAtrMult:      2.5,  // 做多入场偏离倍数
		DevAtrMultShort: 2.5,  // 做空入场偏离倍数
		AtrFloorLong:    0.35, // 做多ATR准入下限
		AtrFloorShort:   0.25, // 做空ATR准入下限
		SlFloorPct:      3.0,  // 止损夹取下限（防低波动币SL过窄被秒止损；与signal.go const=3.0一致，config可直接覆盖）
		// 趋势跟随EMA参数（对齐独立回测器：快线10/慢线20）
		EmaFast: 10.0, // 趋势EMA快线周期
		EmaSlow: 20.0, // 趋势EMA慢线周期（独立回测器最优20）
		// 每仓保证金 = 总权益的20%（$100权益→每仓$20，4仓共占80%）
		MarginPerPosPct: 0.20,
		// 全账户名义值上限 = 总权益的13倍（4仓×20%×16x = 12.8倍，留一点余量）
		MaxAccountLeverage: 13.0,
		MaxSpreadPct:       1.5, // 盘口差价上限%：放过中等流动性币(TTMI 1.265%)，仍拦僵尸币(>5%)
		// [2026-11-09 流动性闸] 默认开、50bp: 回测(含逐币实测滑点) 笔数−3.6% / 每笔+0.551% / MDD−26.3%
		LiqGateOn:     true,
		LiqMaxSlipBP:  50,
		LiqMinFillPct: 0.05, // [11-11] 缩单相对下限 5%: 低于此比例的单只占床不赚钱(ROK 实盘 4%/保证金$13)
		// [11-17] 美股代币专用下限默认 0 = 不启用(退回共用 5%), 由 config.json 显式开启。
		LiqMinFillPctStock: 0,
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}
