package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	osSignal "os/signal"
	"path/filepath"
	"quant-engine/config"
	"quant-engine/engine"
	"quant-engine/okx"
	"quant-engine/signal"
	"quant-engine/trade"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// 日志辅助函数
func logInfo(module, format string, args ...interface{}) {
	log.Printf("[INFO ] [%s] %s", module, fmt.Sprintf(format, args...))
}
func logWarn(module, format string, args ...interface{}) {
	log.Printf("[WARN ] [%s] %s", module, fmt.Sprintf(format, args...))
}
func logError(module, format string, args ...interface{}) {
	log.Printf("[ERROR] [%s] %s", module, fmt.Sprintf(format, args...))
}

// httpSrv 全局 HTTP 服务器句柄: 退出信号处理器需要它来做优雅关停,
// 否则 http.ListenAndServe 永久阻塞, 进程收了信号也退不出去 (P0-3)。
var httpSrv *http.Server

// main 启动顺序 [2026-10-01 修正] —— 以本函数实际代码为准 (README 2.3 的顺序已过时):
//
//	看门狗最先(startProxyWatchdog + watchdogHeartbeat)
//	→ config(config.Load + "注入前快照"日志)
//	→ risk(applyRiskConfig → signal.ReloadRiskParams, 顺序不可换)
//	→ pack(QUANT_SIGNAL=lr: model_pack_mtf7b; ml: v6 模型)
//	→ db(trades.db)
//	→ engine(engine.New + SetDemoMode + SetLREngine/SetMLEngine + 配置指纹)
//	→ bridge(QUANT_V2: v2 桥 SetV2Bridge + 扫描阈值注入)
//	→ reconcile(engine.StartReconcileHook, 每24h只读对账)
//	→ HTTP(:8081, ListenAndServe; 退出走 Shutdown 真退出)
//
// 两点常被记错:
//   - WS 行情订阅【不在】启动路径: 启动只创建 frontendWS 对象挂到 mux 上;
//     真正的行情 WS 订阅/主循环/预热都挂在 eng.Start() 里, 由前端
//     /api/autotrade/start 触发 (handleStart → eng.Start())。
//   - 趋势簿(BTC30d / 每币30d)在 4H 预热【完成后】才灌:
//     seedCoinTrends 挂在 4H 预热 goroutine 的 defer 里, BTC30d 由主循环
//     每分钟的 refreshBtcTrend 首轮拉起 —— 启动瞬间没有趋势簿。
func main() {
	// [2026-10-27 单实例] 必须最先执行: 双开会让两个进程互写 shadow_state.live.json,
	//   导致影子保证金翻倍/仓位互相覆盖(已实测)。日志在下面打开后再提示即可。
	ensureSingleInstance(`Local\quant-engine-go-v2`)
	// 崩溃日志：捕获所有panic写入文件
	logFile, _ := os.OpenFile(exeRelative("engine.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if logFile != nil {
		log.SetOutput(io.MultiWriter(newConsoleWriter(), logFile)) // [2026-09-29] stdout 加语义彩色圆点(开仓绿/平仓红/告警黄), engine.log 保持纯文本
		defer logFile.Close()
	}

	startProxyWatchdog()   // [2026-09-29] 代理看门狗随引擎而生, 随引擎而灭 (失败不阻塞)
	go watchdogHeartbeat() // [2026-09-29] 看门狗的看门狗: 心跳缺失2分钟自动补拉

	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 4096)
			n := runtime.Stack(buf, false)
			// [P2-5 Fix] 过滤堆栈中的敏感字符串（API Key/Secret/密码），防泄露到日志/stdout
			sanitized := sanitizeStackString(string(buf[:n]))
			errMsg := fmt.Sprintf("[PANIC] %v\n%s\n", r, sanitized)
			logInfo("main", errMsg)
			if logFile != nil {
				logFile.WriteString(errMsg)
			}
			fmt.Println(errMsg)
		}
	}()

	// 信号处理：优雅退出（不直接os.Exit,让defer执行）
	// [2026-10-01 P0-3 关停竞态修复] 旧实现三个问题:
	//   ① http.ListenAndServe 永久阻塞 main, 收到信号后 main 永不返回,
	//     defer(logFile/tradeDB) 全部不执行, 进程退不出去只能被杀;
	//   ② sigCh 只被读一次, 之后信号投进无人消费的 channel 被吞 ——
	//     第二次 Ctrl+C "按了没反应";
	//   ③ 停机与异步开仓流水线无收敛等待, 退出瞬间可能仍有开仓单在路上。
	// 现在: 首个信号 → eng.Stop()(置全局 stop 位) → 有界等待开仓流水线收敛 →
	//   Shutdown HTTP(让 ListenAndServe 返回, main 正常走完, defer 执行, 真退出);
	//   第二个信号 → 立即 os.Exit(1) 强退, 绝不吞。
	sigCh := make(chan os.Signal, 2)
	quitCh := make(chan struct{})
	osSignal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		logInfo("main", "[信号] 收到退出信号，正在停止...")
		go func() { // 第二个 Ctrl+C: 不再被吞, 立即强制退出
			<-sigCh
			logWarn("main", "[信号] 再次收到退出信号, 强制退出(跳过优雅收敛)")
			os.Exit(1)
		}()
		if eng != nil {
			eng.Stop() // [P0-3] 置全局 stop 位(流水线自查) + 落盘缓存 + 持仓警告
			// 退出前等异步开仓流水线收敛(有界: 超时也退, 硬兜底是第二个信号强退)
			if !eng.WaitOpenPipeline(20 * time.Second) {
				logWarn("main", "[信号] 开仓流水线 20s 未收敛, 放弃等待继续退出(可能残留 1 笔在途开仓, 请到 OKX 核对)")
			}
		}
		close(quitCh)
		// 关停 HTTP: ListenAndServe 返回 → main 正常返回 → defer 执行 → 进程真退出
		if httpSrv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if serr := httpSrv.Shutdown(ctx); serr != nil {
				logWarn("main", "[信号] HTTP优雅关停失败: %v (强制关闭)", serr)
				_ = httpSrv.Close()
			}
		}
	}()

	logInfo("main", "[启动] 引擎启动中...")
	// [2026-09-11] 启动配置dump: 让"双击exe是否生效"可直接从日志核对
	//   (今晚为找 TB_CAP_MIN 考古2小时, 根因就是模型/参数无 provenance)
	//
	// ⚠️⚠️ [2026-09-14 重要] 本行是**注入前快照**, 不要拿它当"配置是否生效"的验收点!
	//   它跑在 applyRiskConfig(第98行) 与 signal.ReloadRiskParams(第103行) **之前**, 所以:
	//     - SHORT_COIN_MOM 等包级变量显示的是 signal 包的**默认值**(-6.0), 不是 config.json 的 -8
	//     - VOL_GATE_K 等 env 类参数显示的是 env 未设置时的占位默认值(0), 不是 config.json 的 2.5
	//   实证 2026-09-14 18:33:28 启动日志: 本行 SHORT_COIN_MOM=-6.0 / VOL_GATE_K=0,
	//   而紧接着的 "[配置] risk 段生效 17 项" 行是 -8 / 2.5 —— 两者并不矛盾, 后者才是注入结果。
	//   真正的验收点请看: ReloadRiskParams 之后打印的 "[启动] 参数复核(注入后)" 那一行。
	{
		or := func(v, d string) string {
			if v == "" {
				return d
			}
			return v
		}
		logInfo("main", "[启动] 生效参数(注入前快照, 勿据此判断生效): HOLD_SCALE=%s TP_ATR=%s MIN_DEV_ATR=%.2f SHORT_COIN_MOM=%.1f LONG_GATE_R24=%.0f TRADE_HOURS=%s ALLOW_SHORT=%v SHORT_REGIME_PCT=%.1f VETO_H4_MOM_PCT=%.1f VOL_GATE_K=%s",
			or(os.Getenv("HOLD_SCALE"), "0.75"), or(os.Getenv("TP_ATR"), "1"),
			signal.MinDevAtr, signal.ShortCoinMom, signal.LongGateR24,
			or(os.Getenv("TRADE_HOURS"), "6-23"), signal.ShortEnabled, signal.ShortRegimePct, signal.VetoH4MomPct,
			or(os.Getenv("VOL_GATE_K"), "0"))
	}

	var err error
	cfg, err = config.Load(exeRelative("config.json"))
	if err == nil {
		applyRiskConfig(cfg) // [P0-4] 先注入 risk 默认值, 后续所有 env 读取才会拿到正确参数
		// [2026-09-14 修复] signal 包有 14 个参数在**包初始化**时读 env, 早于上面这行注入,
		// 因此它们只会拿到默认值(config.json 对它们无效)。这里注入完成后重新读一遍。
		// 实证: SHORT_COIN_MOM 配置 -8 但进程内一直是 -6 —— 四窗回测支持的改动没上线。
		// 必须在 applyRiskConfig 之后调用, 顺序不能调换。
		signal.ReloadRiskParams()
		// [2026-09-14] 注入+重载之后的**唯一可信验收点**。
		//   上面那行是注入前快照, 会永远显示默认值(-6.0 / 0), 曾被我误当成验收标准。
		//   这里在 ReloadRiskParams 之后重新打印包级变量的实际值 + env 值, 两者应一致。
		logInfo("main", "[启动] 参数复核(注入后·以此为准): SHORT_COIN_MOM=%.1f SHORT_REGIME_PCT=%.1f "+
			"VETO_H4_MOM_PCT=%.1f MIN_DEV_ATR=%.2f SL_ABS_CAP=%.1f ALLOW_SHORT=%v | "+
			"env: SHORT_COIN_MOM=%s VOL_GATE_K=%s MAX_RISK_PCT=%s TRADE_HOURS_BUY=%s TRADE_HOURS_SELL=%s",
			signal.ShortCoinMom, signal.ShortRegimePct, signal.VetoH4MomPct, signal.MinDevAtr,
			signal.SLAbsCap, signal.ShortEnabled,
			os.Getenv("SHORT_COIN_MOM"), os.Getenv("VOL_GATE_K"), os.Getenv("MAX_RISK_PCT"),
			os.Getenv("TRADE_HOURS_BUY"), os.Getenv("TRADE_HOURS_SELL"))
	}
	if err != nil {
		log.Fatalf("配置加载失败: %v", err)
	}

	// [2026-09-25 P0 实盘恢复] 原来启动恒 SetDemo(true): 前端保存 API Key 的实盘切换
	//   只活在内存里, 重启静默弹回模拟盘 —— 用户以为实盘在跑, 实际在 demo 上交易。
	//   实证 15:59: demo 资金被 OKX 回收, 余额 $6.93→$0.00, 而实盘 key 一直躺在 config 的
	//   okx_real 段(demo=false, 前端保存实盘时写入)却从不被启动路径加载。
	//   改为: okx_real 有 key 且 demo=false → 启动即恢复实盘(与运行时切换 handleSaveAPIKey
	//   同一套凭据); 其余情况维持 demo 安全默认。当前模式打显眼日志, 不再静默。
	useReal := cfg.OKXReal.APIKey != "" && !cfg.OKXReal.Demo
	if useReal {
		client = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
		client.SetDemo(false)
		realClient = client
		logWarn("main", "[模式] ★★★ 实盘模式(恢复自上次保存: okx_real.demo=false) —— 真实资金, 下单即真单 ★★★")
	} else {
		client = okx.NewClient(cfg.OKX.APIKey, cfg.OKX.SecretKey, cfg.OKX.Passphrase, cfg.Proxy)
		client.SetDemo(true) // 默认模拟盘，防止初始化时查到实盘持仓
		if cfg.OKXReal.APIKey != "" {
			realClient = okx.NewClient(cfg.OKXReal.APIKey, cfg.OKXReal.SecretKey, cfg.OKXReal.Passphrase, cfg.Proxy)
			realClient.SetDemo(false)
		} else {
			realClient = client
		}
		logWarn("main", "[模式] 模拟盘模式(okx_real.demo=%v; 在前端保存实盘API Key并重启后自动恢复实盘)", cfg.OKXReal.Demo)
	}
	wsManager = engine.NewWSManager(cfg.Proxy)
	sigEngine := signal.NewEngine(cfg.MRDevThreshold, cfg.MRSLPct, cfg.MRTPPct, cfg.MRFee,
		cfg.SlAtrMult, cfg.SlAtrMultLong, cfg.TpAtrMult, cfg.DevAtrMult, cfg.DevAtrMultShort,
		cfg.AtrFloorLong, cfg.AtrFloorShort, cfg.SlFloorPct)
	sigEngine.SetClient(client)   // [2026-08-13 B2] 注入 OKX client 供 OBI 实时因子使用(默认 LONG_OBI_MIN=0 关闭)
	sigEngine.SetOIClient(client) // [2026-08-13 测量期] 注入 OKX client 供 OI/多空比因子(仅打日志不拦截)
	// [2026-10-29 影子冷却跨重启] SetObserveOnly 必须早于 NewExecutor:
	//   NewExecutor 内部 LoadRiskState → riskStatePath 按 observeOnly 选择文件名
	//   (观察模式读 shadow_risk.<acct>.json, 实盘读 risk_state.<acct>.json)。
	//   原先在 NewExecutor 之后设置 → 加载时 observeOnly 仍是 false → 观察模式会读实盘冷却文件。
	// [2026-10-24 观察模式] config.json observe_only=true → 只打日志不开仓/不平仓, 保护单照常
	trade.SetObserveOnly(cfg.ObserveOnly)
	// [2026-11-09 流动性闸] 必须在扫描启动前注入(与 SetObserveOnly 同一时序要求)。
	// [2026-11-11 缩单闸] LiqMaxSlipBP 语义=缩单线(超线缩单不拒开), LiqMinNotional=缩单绝对下限。
	trade.SetLiqGate(cfg.LiqGateOn, cfg.LiqMaxSlipBP, cfg.LiqSnapDir, cfg.LiqMinNotional)
	trade.SetLiqMinFillPct(cfg.LiqMinFillPct)
	// [2026-11-17 分腿缩单下限] 美股代币专用下限(0 = 回落通用值, 行为不变)。
	trade.SetLiqMinFillPctStock(cfg.LiqMinFillPctStock)
	// [2026-11-10 Broker 返佣] 订单携带 tag=Broker Code; 不注入则经纪商后台统计恒为 0。
	okx.SetBrokerTag(cfg.BrokerTag)
	executor := trade.NewExecutor(client, cfg.MaxPositions, cfg.MRFee, cfg.MRSLPct, cfg.MRTPPct, cfg.MRMaxHoldMinLong, cfg.MRMaxHoldMinShort, cfg.MaxSpreadPct)
	// [2026-10-26 纯影子] 观察模式 = 交易所写操作全禁(fail-closed): 下单/撤单/挂OCO/改杠杆/加保证金/划转
	okx.SetShadowNoWrite(cfg.ObserveOnly)
	// [2026-10-26 影子虚拟资金] 影子账户不读真实权益, 用配置的虚拟启动资金(默认100U)
	trade.SetShadowStartEquity(cfg.ShadowStartEquity)
	// [2026-10-26] 影子持仓跨重启: 启动即装回(非观察模式 no-op)
	executor.RestoreShadowPositions()
	if cfg.ObserveOnly {
		logWarn("main", "🟢🟢 [观察模式] 已启用(config.json observe_only=true): 不开仓 / 不主动平仓 / 交易所写操作全禁(下单·撤单·OCO·杠杆·保证金·划转); 满足全部开仓条件时打 [观察·满足全部开仓条件] 绿圆圈日志")
	}
	// [2026-11-09 流动性闸] 启动状态行(验收看这一行: 开关 + 缩单线 + 下限 + 快照目录)
	// [2026-11-11 缩单闸] 超线不再拒开: 缩到线内最大量开小单, 缩完 < liq_min_notional 才拒。
	if cfg.LiqGateOn {
		snap := cfg.LiqSnapDir
		if snap == "" {
			snap = "D:/text/liq_snapshots"
		}
		stat := fmt.Sprintf("相对下限=计划x%.1f%%", cfg.LiqMinFillPct*100)
		if cfg.LiqMinFillPctStock > 0 {
			stat = fmt.Sprintf("相对下限=加密x%.1f%% / 美股代币x%.1f%%", cfg.LiqMinFillPct*100, cfg.LiqMinFillPctStock*100)
		}
		logWarn("main", "[流动性闸] 启用: 缩单线=%.0fbp(超线缩单不拒开) 缩单下限=$%.0f %s 盘口=400档 挂单价=吃满价 快照=%s", cfg.LiqMaxSlipBP, cfg.LiqMinNotional, stat, snap)
	} else {
		logWarn("main", "[流动性闸] 未启用(config liq_gate_on=false)")
	}

	// === [2026-09-21 LR接线] QUANT_SIGNAL=lr → mtf7b 策略接管 (exp077_pool 冠军落地) ===
	// 加载必须在 engine.New 之前: 币池替换(117→419)要在预热/WS 订阅启动前生效,
	// 避免 UpdateSymbols 的 Stop/Restart 竞态 (UpdateSymbols 注释里的启动竞态教训)。
	// [2026-09-21 P0-1] 默认 lr: 双击 exe 不再需要手动设 QUANT_SIGNAL 环境变量。
	//   审查根因: 环境变量门槛使冠军包在双击启动时静默失效, 走回 zbt60-zero34 旧线。
	//   显式设置 QUANT_SIGNAL=ml 可回旧 v6 线 (兼容保留)。
	// [2026-09-21 P0-2] lrEng 用包级变量 (var 块), 此处不再局部声明——
	//   局部声明会 shadow 包级, handleStart/handleUpdateSymbols 看到的恒为 nil。
	signalMode := strings.ToLower(strings.TrimSpace(os.Getenv("QUANT_SIGNAL")))
	if signalMode == "" {
		signalMode = "lr"
	}
	// [加速] v2 开启时跳过旧路 LGB 22MB 重复加载 (v2 桥自己会载)
	v2On := strings.ToLower(os.Getenv("QUANT_V2")) != "0"
	if signalMode == "lr" {
		pack, lerr := signal.LoadLRPack(exeRelative("model_pack_mtf7b.json"))
		if lerr != nil {
			log.Fatalf("[LR] 模型包加载失败: %v", lerr)
		}
		lrEng = signal.NewLREngine(pack)
		// [2026-09-24 分侧] LGB 多头通道; 缺包则只做空 (fail-closed longs)
		if v2On {
			// v2 桥负责多头，旧 LGB 包不必载入（省 22MB JSON 解析）
			logWarn("main", "[LGB多头] v2桥接管，跳过旧包重复加载")
		}
		// [合并] 旧 lgb_long 已移除, 由 lgb_long_r12 接管
		// 持仓上限对齐训练端: hold 240min; HOLD_SCALE=1 (训练端无此缩放,
		// 0.75 默认会把空单超时缩到 180min ≠ 训练 240min = 训练-服务偏斜)
		// [2026-09-21 P0-3] 改为无条件覆盖: applyRiskConfig(main.go L106) 先把
		//   config.risk 全段 Setenv(含 HOLD_SCALE=0.75), 原先 `if os.Getenv(...)==""`
		//   守卫永远不成立 → executor.go:2149 拿到 0.75 → 空单兜底 240×0.75=180min
		//   ≠ 训练 240min。LR 模式下训练参数优先级最高, 必须压过 risk 段注入值。
		os.Setenv("MAX_HOLD_MIN", fmt.Sprintf("%d", pack.Execution.MaxHoldMin))
		os.Setenv("HOLD_SCALE", "1.0")
		// 币池 117 → pack 全量 (排序后的 419 币; Phase-2 币序排序同源)
		cfg.Symbols = pack.CoinList()
		// [10-23] 永久排除币种: 从池子里直接剔除(不评分/不开仓/不订阅WS/前端不显示)
		if len(cfg.ExcludeSymbols) > 0 {
			ex := make(map[string]bool, len(cfg.ExcludeSymbols)*2)
			for _, x := range cfg.ExcludeSymbols {
				u := strings.ToUpper(strings.TrimSpace(x))
				if u == "" {
					continue
				}
				ex[u] = true
				// [10-23 修复] 同时登记裸名: 配置写全名(IRYS-USDT-SWAP)时,
				// 下面的比较用裸名(bare=IRYS) → 只存全名会永远零命中(已实证)。
				if i := strings.IndexByte(u, '-'); i > 0 {
					ex[u[:i]] = true
				}
			}
			kept := make([]string, 0, len(cfg.Symbols))
			dropped := make([]string, 0, 4)
			for _, sym := range cfg.Symbols {
				bare := sym
				if i := strings.IndexByte(sym, '-'); i > 0 {
					bare = sym[:i]
				}
				if ex[strings.ToUpper(bare)] {
					dropped = append(dropped, sym)
					continue
				}
				kept = append(kept, sym)
			}
			cfg.Symbols = kept
			if len(dropped) > 0 {
				logInfo("main", "[排除币] 已剔除 %d 个: %v (config.exclude_symbols)", len(dropped), dropped)
			} else {
				logWarn("main", "[排除币] exclude_symbols=%v 在池中零命中, 检查拼写", cfg.ExcludeSymbols)
			}
		}
		logInfo("main", "[LR] mtf7b 接线: %d 币 | 门槛 多p>=%.2f / 空p<%.2f | [pack声明值·不参与几何] SL%.0f×ATR(cap%.0f%%) TP%.0f×ATR hold%dmin —— 实际几何=config.flex strategies.*.exec(见 v2桥 就绪日志)",
			pack.CoinCount(), pack.Thresholds.LongP, pack.Thresholds.ShortPLong,
			pack.Execution.SLAtr, pack.Execution.SLCapPct, pack.Execution.TPAtr,
			pack.Execution.MaxHoldMin)
	}

	// 初始化交易记录数据库
	logInfo("main", "[启动] 打开 trades.db ...")
	tradeDB, err := trade.NewTradeDB(exeRelative("trades.db"))
	if err != nil {
		logError("main", "[警告] trades.db初始化失败: %v", err)
	} else {
		executor.SetDB(tradeDB)
		defer tradeDB.Close()
	}
	logInfo("main", "[启动] 创建引擎(拉取合约列表)...")
	eng = engine.New(client, wsManager, sigEngine, executor, cfg.Symbols, cfg.MaxPositions, 10, cfg.MRFee,
		cfg.MarginPerPosPct, cfg.MaxAccountLeverage, int(cfg.WSCandidateLimit))
	// [2026-12-03] 加密超额床位: >0 时加密币可开到该床位数(美股仍受 max_positions)。0=关闭。
	eng.SetMaxPosCrypto(cfg.MaxPositionsCrypto)
	// [2026-12-03 P0] 执行层必须同步拿到同一个上限: OpenPosition 里的「持仓或挂单已满」是最后一道
	// 硬闸, 只改 engine 会出现「引擎放行→执行层静默拒单」(加密超额床位实测就是这样失效的)。
	executor.SetMaxPosCrypto(cfg.MaxPositionsCrypto)
	logInfo("main", "[配置] 加密超额床位 max_positions_crypto=%d (0=关闭; >0 时加密币可开到该床位数, 美股仍受 max_positions=%d 限制)",
		cfg.MaxPositionsCrypto, cfg.MaxPositions)
	// [2026-09-25 实盘恢复] 与上方 client 的启动模式保持一致:
	//   okx_real.demo=false 时恢复实盘(SetDemoMode 内部会联动 WS 行情源切实盘端点)
	eng.SetDemoMode(!useReal)

	// === [架构接线] v2 可插拔策略桥 (internal/strategies + risk.Pipeline) ===
	if v2On {
		logInfo("main", "[v2桥] 加载策略包...")
		if v2, verr := engine.NewV2BridgeFromFlex(exeRelative("configs/config.flex.json")); verr != nil {
			logError("main", "[v2桥] 加载失败, 回退旧路径: %v", verr)
		} else {
			eng.SetV2Bridge(v2)
			// [2026-09-25 修复] v2 路径此前从不注入扫描摘要阈值(旧分支被 if v2On 跳过),
			//   统计门槛停在 0.00 ⇒ [扫描摘要] 的「过阈值 N 次」恒真、纯属噪音。
			//   这里补上, 使摘要的统计口径与实际开仓判定同源。
			//   注: lr_short 侧语义是 p < 阈值才做空, 而 scanstats 用 sp >= st 判"过阈值",
			//   该侧计数口径仍不准 —— 只影响诊断计数, 不影响任何交易决策, 暂不改动。
			//   lt<0 = 滚动分位门哨兵 (lgb_long_r12), 必须注入让 scanstats 跳过该侧比较;
			//   若用 lt>0 做守卫, 哨兵永远注不进去 → 长侧退回 0.00/0.50 假统计。
			if lt, st := v2.Thresholds(); lt != 0 || st != 0 {
				signal.SetScanThresholds(lt, st)
				logInfo("main", "[v2桥] 扫描摘要阈值已注入 long=%.4f short=%.4f (long<0=滚动门)", lt, st)
			}
			logInfo("main", "[v2桥] 生产扫描走 internal/strategies (lr=%v lgb=%v)", v2.Active(), true)
		}
	}

	logInfo("main", "[启动诊断] lrEng=%v, 进入 SetLREngine...", lrEng != nil)
	if lrEng != nil {
		eng.SetLREngine(lrEng)
		logInfo("main", "[启动诊断] SetLREngine 完成")
		eng.SetScanTopN(0)
		logInfo("main", "[启动诊断] SetScanTopN 完成, 进入 v6 加载判断...")
	}

	// === [2026-08-26] 回退到 v6 模型 (35特征/3分类) ===
	// 严谨OOS对比: v38 全面不如 v6 (in-sample 全输; OOS v38 PF=3.01/76.2%/53币 vs v6 PF=4.74/83.0%/278币)
	// [2026-09-21 P2-7] 两处修复:
	//   ① 路径 exeRelative 化 — 原裸相对路径依赖工作目录, 双击 exe 时 cwd 可能是任意目录
	//     (重试 10 次最长 ~100s 全白等)。exeRelative exe 目录优先, 与 config.json 同源。
	//   ② LR 模式跳过整个加载循环 — LR 不依赖 v6, 白等毫无意义。
	mlModelPath := exeRelative("scripts/ml_v6_results/model_v6.json")
	mlThreshPath := exeRelative("scripts/ml_v6_results/thresholds_go.json")
	const mlMaxRetry = 10
	var mlEng *signal.MLEngine
	if signalMode == "lr" {
		// [2026-09-21 P2-7] LR 模式不加载 v6: MR 兜底路径将无 ML (LR 独占决策, 无影响)
		logWarn("main", "[ML] LR 模式: 跳过 v6 模型加载 (LR 不依赖 v6)")
	} else {
		for attempt := 1; attempt <= mlMaxRetry; attempt++ {
			loaded, err := signal.LoadMLEngine(mlModelPath)
			if err != nil {
				logError("main", "[ML] 模型加载失败 (第%d/%d次): %v", attempt, mlMaxRetry, err)
			} else if terr := loaded.LoadPerCoinThresholds(mlThreshPath); terr != nil {
				logError("main", "[ML] per-coin阈值加载失败 (第%d/%d次): %v", attempt, mlMaxRetry, terr)
			} else {
				mlEng = loaded
				break
			}
			backoff := time.Duration(attempt) * time.Second
			if backoff > 10*time.Second {
				backoff = 10 * time.Second
			}
			logWarn("main", "[ML] %v 后重试...", backoff)
			time.Sleep(backoff)
		}
		if mlEng == nil {
			log.Fatalf("[ML] 致命错误: 重试%d次仍无法加载v6模型, 拒绝以旧MR策略启动。\n"+
				"  请检查文件是否存在且完整:\n    %s\n    %s",
				mlMaxRetry, mlModelPath, mlThreshPath)
		}
	}
	if mlEng != nil {
		eng.SetMLEngine(mlEng)
	}

	// [2026-09-14] 配置指纹: 写入 trades.db 的 cfg_hash 列。
	// 动机: Version 只等于 git describe(纯代码), 而本项目"模型/阈值运行时读, 换模型只需重启",
	//   所以换 model_v6.json、改 thresholds_go.json、改 config.json 的 risk 段, 都不会改变 Version。
	//   实测 82 个 version 值里只有 21 个含 live 交易, 且同一 version 内混过多种口径
	//   => "拉最后一个版本号看 PF"不可行, 必须按 (version, cfg_hash) 双键分组。
	// [2026-09-21 LR接线] LR 模式下 pack 文件纳入指纹
	var extraHash []string
	if lrEng != nil {
		extraHash = append(extraHash, exeRelative("model_pack_mtf7b.json"))
	}
	cfgHash := computeCfgHash(mlModelPath, mlThreshPath, cfg, extraHash...)
	eng.SetCfgHash(cfgHash)
	logInfo("main", "[配置指纹] cfg_hash=%s (模型+阈值+risk段 sha256前12位, 写入trades.db)", cfgHash)
	if mlEng != nil {
		logInfo("main", "[ML] %s模型加载成功: %d特征 → 策略路由已切到ML决策", mlEng.Version(), mlEng.FeatureCount())
	}

	// [2026-09-12 P0-6修复] 特征维度路由的启动期硬性断言。
	//   隐患: Go 只有 34维(feat_zero) 与 46维(mom46) 两条特征提取路由。
	//   若载入 62维趋势模型 -> 走 else 分支只提取 46 列 -> Predict 判维度不足
	//   -> 返回中性值 -> 永不出信号 = "引擎在跑但永不开仓"的静默停机(只打一条日志后永久安静)。
	//   趋势线已证伪(v4前视 / v5 PF<1 / 五分类公平口径差5.4倍), 相关模型已隔离到 trend_model/_dead/。
	//   此处做启动断言: 任何无路由的维数一律拒绝启动, 不再给"静默停机"的机会。
	//   [2026-09-21 LR接线] LR 模式下 v6 可缺失, 断言仅对实际加载的 mlEng 生效。
	if mlEng != nil {
		if n := mlEng.FeatureCount(); n != 34 && n != 46 {
			log.Fatalf("[ML] 致命错误: 模型特征维数=%d, 但引擎只有 34(feat_zero) 与 46(mom46) 两条路由。\n"+
				"  装载此模型将导致: 提取维度不匹配 -> 全部返回中性值 -> 永不出信号(静默停机)。\n"+
				"  请改用 34/46 维模型, 或先为该维数实现特征路由。模型文件: %s", n, mlModelPath)
		}
	}

	// 创建前端WS服务对象（挂到主mux上，同一个端口8081）
	// [2026-10-01 注释修正] 这里只是创建对象+挂路由, 不是启动行情WS订阅 ——
	//   行情 WS 订阅/主循环在 eng.Start() 里, 由前端 /api/autotrade/start 触发。
	frontendWS = engine.NewFrontendWSServer("")
	eng.SetFrontendWS(frontendWS)

	// 设置日志回调：日志实时推送到前端WS
	eng.SetOnLog(func(msg string) {
		frontendWS.BroadcastLog(msg)
	})
	engine.StartReconcileHook(eng, tradeDB, exeRelative("config.json"))  // [P0-1] 每24h自动对账(只读+只告警, 绝不自动动作)
	engine.StartPendingBackfillHook(tradeDB, exeRelative("config.json")) // [2026-11-21 P0] 每10min补价 PENDING_RECONCILE(fills 落库延迟导致)
	// [2026-11-24] 挤空监测器: 纯观测(独立 WS + 只读持仓), env SQUEEZE_MON=1 才启动。
	//   不改任何交易逻辑; WS 断开只打 WARN, 与 ws_manager 完全隔离。
	engine.StartSqueezeMonitor(eng, cfg.Proxy)

	// 启动价格广播到前端WS（独立于引擎）
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logError("main", "[广播PANIC] %v", r)
			}
		}()
		for {
			select {
			case <-quitCh:
				return
			default:
			}
			time.Sleep(1 * time.Second)
			allPrices := wsManager.GetAllPrices()
			if len(allPrices) > 0 {
				ticks := make(map[string]interface{}, len(allPrices))
				for sym, md := range allPrices {
					ticks[sym] = map[string]interface{}{
						"symbol":       sym,
						"price":        md.Price,
						"open_24h":     md.Open24h,
						"high_24h":     md.High24h,
						"low_24h":      md.Low24h,
						"volume_24h":   md.Vol24h,
						"change_pct":   md.ChangePct,
						"turnover_24h": md.Turnover24h,
						"timestamp":    md.Timestamp.UnixMilli(),
					}
				}
				frontendWS.BroadcastTick(ticks)
			}
		}
	}()

	mux := http.NewServeMux()

	// 引擎控制
	mux.HandleFunc("/api/autotrade/status", handleStatus)
	mux.HandleFunc("/api/shadow", handleShadow)             // [2026-10-29] 影子账户结构化快照(前端面板)
	mux.HandleFunc("/api/positions", handlePositionsReport) // [2026-10-29] 账户+持仓总快照(影子/实盘通吃)
	mux.HandleFunc("/api/autotrade/start", handleStart)
	mux.HandleFunc("/api/autotrade/stop", handleStop)
	mux.HandleFunc("/api/autotrade/log", handleLog)
	mux.HandleFunc("/api/autotrade/scan", handleScan)
	mux.HandleFunc("/api/autotrade/signals", handleSignals)
	mux.HandleFunc("/api/autotrade/update-symbols", handleUpdateSymbols)
	mux.HandleFunc("/api/autotrade/switch-mode", handleSwitchMode)
	// 诊断接口: 暴露WS价格缓存币数 + 引擎扫描池币数(验证推送完整性用, 常驻)
	mux.HandleFunc("/api/debug/cache-count", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]interface{}{
			"price_cache_count": eng.WSManager().GetCachedSymbolCount(),
			"scan_pool_count":   eng.SymbolCount(),
			"mode":              map[bool]string{true: "demo", false: "live"}[eng.IsDemo()],
		})
	})

	// 账户
	mux.HandleFunc("/api/account/balance", handleBalance)
	mux.HandleFunc("/api/account/balance/full", handleBalanceFull)
	mux.HandleFunc("/api/account/positions", handlePositions)
	mux.HandleFunc("/api/account/funding", handleFunding)
	mux.HandleFunc("/api/account/orders", handleOrders)
	mux.HandleFunc("/api/account/trades", handleTrades)
	mux.HandleFunc("/api/account/resync", handleResync)

	// 数据
	mux.HandleFunc("/api/symbols", handleSymbols)
	mux.HandleFunc("/api/symbols/spot", handleSymbolsSpot)
	mux.HandleFunc("/api/symbols/contract", handleSymbolsContract)
	mux.HandleFunc("/api/data/tickers", handleTickers)
	mux.HandleFunc("/api/data/realtime/", handleRealtime)
	mux.HandleFunc("/api/data/historical/", handleHistorical)

	// 组合/监控/ML
	mux.HandleFunc("/api/portfolio", handlePortfolio)
	mux.HandleFunc("/api/monitor/stats", handleMonitorStats)
	mux.HandleFunc("/api/ml/stats", handleMLStats)
	mux.HandleFunc("/api/model/symbols", handleModelSymbols) // [2026-09-03] 暴露模型PF>=1.4权威名单(=symbols_v6.json pf14, 200币), 前端分类取top200用
	mux.HandleFunc("/api/symbols/all", handleSymbolsAll)     // [2026-09-03] OKX全量可交易SWAP合约(~453), 前端"全选"扫描全部币
	mux.HandleFunc("/api/alerts", handleAlerts)
	mux.HandleFunc("/api/watchdog/log", handleWatchdogLog) // [2026-09-29] 代理看门狗事件并入引擎日志流
	mux.HandleFunc("/api/trades", handleTradeHistory)
	mux.HandleFunc("/api/trades/stats", handleTradeStats)
	mux.HandleFunc("/api/trades/analysis", handleTradeAnalysis)

	// 合约
	mux.HandleFunc("/api/contract/info", handleContractInfo)
	mux.HandleFunc("/api/contract/funding-rate", handleFundingRate)

	// 交易
	mux.HandleFunc("/api/trade", handleTrade)
	mux.HandleFunc("/api/trade/contract", handleTradeContract)
	mux.HandleFunc("/api/setup/status", handleSetupStatus)
	mux.HandleFunc("/api/setup/keys", handleSetupKeys)
	mux.HandleFunc("/api/trade/cancel", handleTradeCancel)
	mux.HandleFunc("/api/trade/contract/close", handleTradeContractClose)
	mux.HandleFunc("/api/account/transfer", handleTransfer)
	mux.HandleFunc("/api/account/sell-all", handleSellAll)

	// 静态文件（禁用缓存）
	// [2026-09-21 P2-8] exeRelative: 双击 exe 时 cwd 可能是任意目录, ./frontend 会 404
	fs := http.FileServer(http.Dir(exeRelative("frontend")))
	mux.HandleFunc("/ws", frontendWS.Handler())
	mux.Handle("/", noCacheMiddleware(fs))

	// [2026-11-20 P1] 只绑回环地址。8081 上挂 52 个零鉴权控制接口
	// (autotrade/stop、trade/contract 下单、contract/close 平仓、account/sell-all、
	//  setup/keys 覆盖密钥、account/transfer 划转), 绑 0.0.0.0 时安全全靠 UFW 一条
	// 放行表拦着 —— ufw reset / 换机重装 / 加错规则即全站裸奔, 外部扫到就能停单下单。
	// 18767 战情板与 18770 MCP 都走 127.0.0.1:8081, 改绑不影响任何链路。
	addr := "127.0.0.1:8081"
	logInfo("main", "HTTP服务器启动 %s", addr)
	logInfo("main", "前端页面: http://localhost:8081")
	logInfo("main", "WebSocket: ws://localhost:8081/ws")

	// [2026-11-19] AUTO_START=1: 进程就绪后自动拉起交易主循环。
	//
	//   背景: systemctl restart / 双击 exe 只拉起**进程**; 行情订阅与主循环挂在
	//   eng.Start() 里, 由前端 /api/autotrade/start 触发。少了这一步, 进程 active、
	//   协程只有十几个、面板显示"已停止", 长时间空转不交易 —— 11-10 本机、
	//   11-19 两次部署已踩三次。systemd 的 ExecStartPost 方案会阻塞启动
	//   (脚本最坏 120s > 默认 TimeoutStartSec 90s, 直接把 unit 打成 failed),
	//   故改为引擎自调用同一 HTTP 接口: 复用全部解析/白名单/降级逻辑, 无副作用。
	//
	//   重试 90 次 × 2s = 3 分钟(4H 预热与缓存加载期间接口可能尚未就绪)。
	if cfg.AutoStart || os.Getenv("AUTO_START") == "1" {
		go func() {
			client := &http.Client{Timeout: 5 * time.Second}
			for i := 0; i < 90; i++ {
				time.Sleep(2 * time.Second)
				req, rerr := http.NewRequest("POST", "http://127.0.0.1:8081/api/autotrade/start", strings.NewReader("{}"))
				if rerr != nil {
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				resp, derr := client.Do(req)
				if derr != nil {
					continue
				}
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					logInfo("main", "[AUTO_START] 已自动启动交易主循环 (第%d次尝试, resp=%s)", i+1, strings.TrimSpace(string(body)))
					return
				}
				if resp.StatusCode == http.StatusBadRequest {
					// 参数解析失败等 4xx 不是"没就绪", 重试无意义
					logWarn("main", "[AUTO_START] 启动接口返回 %d: %s (停止重试)", resp.StatusCode, strings.TrimSpace(string(body)))
					return
				}
			}
			logWarn("main", "[AUTO_START] 重试 90 次仍未启动主循环, 需手动 POST /api/autotrade/start")
		}()
	}

	// 自动打开浏览器
	go func() {
		time.Sleep(500 * time.Millisecond)
		openBrowser("http://localhost:8081")
	}()
	// [2026-10-01 P0-3] http.Server 化: ListenAndServe 永久阻塞 → 收信号后由
	//   信号处理器 Shutdown, 使本函数能正常返回(defer 执行, 真退出)。
	httpSrv = &http.Server{Addr: addr, Handler: originGuard(mux)}
	// 启动期间(上面那一长串初始化中)就来了退出信号: 信号处理器已 close(quitCh),
	//   但彼时 httpSrv 还是 nil 关停不到 —— 这里补一刀, 不再开监听直接退出。
	select {
	case <-quitCh:
		logInfo("main", "[退出] 启动期间已收到退出信号, 不再监听 %s", addr)
		return
	default:
	}
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("HTTP服务器失败: %v", err)
	}
	logInfo("main", "[退出] HTTP服务器已关闭, 引擎进程正常退出")
}

// openBrowser 自动打开浏览器
func openBrowser(url string) {
	var cmd string
	var args []string
	cmd = "cmd"
	args = []string{"/c", "start", url}
	exec.Command(cmd, args...).Start()
}

// originGuard 阻断跨源浏览器请求。[2026-09-13 P0-1 安全加固]
// 此前控制面(含下单接口)零鉴权且无源校验: 任意网页都能借用户浏览器向
// localhost:8081 发 POST 下单(CSRF/DNS-rebinding 类攻击)。
// 浏览器跨源请求必带 Origin 头 —— 非同源(本机 8081)一律 403;
// 非浏览器客户端(curl/脚本)无 Origin 头, 不受影响; 本机前端页面同源, 不受影响。
func originGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" {
			// [2026-09-13 P0-2 审计二改] 精确同源比对: 剥掉 scheme 后必须与 Host 完全一致。
			// 原实现 HasSuffix(o, r.Host) 在 DNS rebinding 下(Origin与Host同为攻击者域名)可绕过。
			h := o
			if strings.HasPrefix(h, "https://") {
				h = strings.TrimPrefix(h, "https://")
			} else if strings.HasPrefix(h, "http://") {
				h = strings.TrimPrefix(h, "http://")
			}
			if i := strings.Index(h, "/"); i >= 0 {
				h = h[:i]
			}
			if h != r.Host && h != "localhost:8081" && h != "127.0.0.1:8081" {
				http.Error(w, "cross-origin request blocked", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// === 引擎控制 ===

func exeRelative(name string) string {
	base := ""
	if exe, err := os.Executable(); err == nil {
		base = filepath.Dir(exe)
	}
	if base != "" {
		if p := filepath.Join(base, name); func() bool { _, e := os.Stat(p); return e == nil }() {
			return p
		}
	}
	if _, err := os.Stat(name); err == nil {
		return name
	}
	if base != "" {
		return filepath.Join(base, name)
	}
	return name
}

var startTime = time.Now()

// applyRiskConfig [2026-09-12 P0-4修复] 把 config.json 的 risk 段注入为环境变量默认值。
// 语义: env 已设置 -> 不覆盖(bat 优先级更高); env 为空 -> 用 config 值。
// 动机: 此前 VOL_GATE_K / TRADE_HOURS / ALLOW_SHORT 等只写在 start_veto.bat 里,
//
//	双击 exe 启动即静默回落默认值 —— 实测导致波动率门 VOL_GATE_K=0 被关闭(事件脉冲防护消失)
//	而日志无任何提示。现在"跟钱有关的参数"以 config.json 为权威源。
//
// 注意: 仅对"调用时读 env"的参数生效(如 VOL_GATE_K/TRADE_HOURS/HOLD_SCALE/TP_ATR 等);
//
//	少数在包级 init 时读取的参数(如 signal.MinDevAtr / SlAbsCap)仍需 bat 或后续改造。
func applyRiskConfig(cfg *config.Config) {
	if cfg == nil || len(cfg.Risk) == 0 {
		logInfo("main", "[配置] config.json 无 risk 段, 全部参数取 env/默认值")
		return
	}
	keys := make([]string, 0, len(cfg.Risk))
	for k := range cfg.Risk {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var applied, skipped []string
	for _, k := range keys {
		if os.Getenv(k) != "" {
			skipped = append(skipped, fmt.Sprintf("%s=%s", k, os.Getenv(k)))
			continue
		}
		var sv string
		switch t := cfg.Risk[k].(type) {
		case string:
			sv = t
		case bool:
			sv = strconv.FormatBool(t)
		case float64:
			if t == math.Trunc(t) {
				sv = strconv.FormatInt(int64(t), 10)
			} else {
				sv = strconv.FormatFloat(t, 'f', -1, 64)
			}
		default:
			sv = fmt.Sprintf("%v", t)
		}
		os.Setenv(k, sv)
		applied = append(applied, fmt.Sprintf("%s=%s", k, sv))
	}
	logInfo("main", "[配置] risk 段生效 %d 项: %s", len(applied), strings.Join(applied, " "))
	// [2026-12-06 用户拍板] 杠杆固定档 —— 启动唯一验收真值点(改口径/回滚都以本行为准)。
	//   LEVER_FIX>0(默认4): calcDynamicLeverage 与余额/持仓数/波动率三因子解耦, 直接返回该档;
	//   止损放不下的单仍由 trade/executor.go 的 openLeverageCap(SL%,mmr) 在执行层封顶(SL25%→3x)。
	if lfv := os.Getenv("LEVER_FIX"); lfv != "" {
		logInfo("main", "[配置] 杠杆档 LEVER_FIX=%s (0=回退旧动态公式 4~15x; 止损放不下的单由执行层封顶)", lfv)
	} else {
		logInfo("main", "[配置] 杠杆档 LEVER_FIX=4 (默认固定4x; 0=回退旧动态公式 4~15x; 止损放不下的单由执行层封顶)")
	}
	// [2026-12-04 保证金口径] 启动即打印 —— 这是唯一验收真值点。
	//   保证金模式下 TRAIL_ARM_PCT / TRAIL_GAP_PCT / TRAIL_REL_* / TRAIL_P_SPLIT 全部不参与判定,
	//   若只靠下面那几行价格口径日志, 会把"已切到保证金口径"看成一堆互相矛盾的旧参数。
	if mv, _ := strconv.ParseFloat(os.Getenv("TRAIL_MARGIN_MODE"), 64); mv > 0 {
		mArm, _ := strconv.ParseFloat(os.Getenv("TRAIL_ARM_MARGIN_PCT"), 64)
		mGap, _ := strconv.ParseFloat(os.Getenv("TRAIL_GAP_MARGIN_PP"), 64)
		logWarn("main", "[配置] TRAIL 出场=保证金口径 margin%.0f%%-gap%.1fpp: 武装=浮盈/保证金 >= %.1f%%(杠杆优先用 名义/真实保证金 反算, 不受 Leverage 记录错误影响), 平仓=从峰值保证金回落 %.1f 个百分点; 价格口径键(TRAIL_ARM_PCT/TRAIL_GAP_PCT/REL_*/P_SPLIT)全部不参与; 回滚=risk.TRAIL_MARGIN_MODE 改 0",
			mArm, mGap, mArm, mGap)
	}
	// [TRAIL 2026-10-28] 启动即打印追踪止损开关状态。缺这两行时无法从日志判断 TRAIL 到底有没有生效 —— 参数缺省=0=关闭, 而关闭状态下不会产生任何 [TRAIL] 业务日志, 等于静默。
	trailArmEnv, trailGapEnv := os.Getenv("TRAIL_ARM_PCT"), os.Getenv("TRAIL_GAP_PCT")
	// [2026-12-04 保证金口径] 下面两行(启用状态 + p分层)原先无条件读价格口径旧键, 在保证金模式下会打出
	// 「浮盈达10%后启动/回落0.1%即平」和「强单用10%启动线」—— 与上一行「保证金口径 margin16%-gap2.0pp」
	// 自相矛盾, 属"日志与实盘漂移"。保证金模式下改打真实生效值, 并明说价格键不参与。
	if mOnV, _ := strconv.ParseFloat(os.Getenv("TRAIL_MARGIN_MODE"), 64); mOnV > 0 {
		mArm, _ := strconv.ParseFloat(os.Getenv("TRAIL_ARM_MARGIN_PCT"), 64)
		mGap, _ := strconv.ParseFloat(os.Getenv("TRAIL_GAP_MARGIN_PP"), 64)
		logWarn("main", "[配置] 追踪止损 TRAIL=启用【保证金口径】保证金浮盈达 %.1f%% 后启动 / 从峰值保证金回落 %.1f 个百分点即平(价格口径键 TRAIL_ARM_PCT=%s TRAIL_GAP_PCT=%s 不参与)",
			mArm, mGap, trailArmEnv, trailGapEnv)
		logInfo("main", "[配置] TRAIL p分层=保证金模式下不生效 (TRAIL_P_SPLIT=%q TRAIL_ARM_PCT_STRONG=%q 均为价格口径旧键; 要分层请等保证金口径的 strong 档实现)",
			os.Getenv("TRAIL_P_SPLIT"), os.Getenv("TRAIL_ARM_PCT_STRONG"))
	} else if trailArmEnv == "" || trailArmEnv == "0" || trailGapEnv == "" || trailGapEnv == "0" {
		logInfo("main", "[配置] 追踪止损 TRAIL=关闭 (TRAIL_ARM_PCT=%q TRAIL_GAP_PCT=%q; 在 config.json risk 段加这两个键即启用, 无需重新编译)", trailArmEnv, trailGapEnv)
	} else {
		logWarn("main", "[配置] 追踪止损 TRAIL=启用 浮盈达%s%%后启动/从最优价回落%s%%即平 —— 实盘仓与影子仓同一份实现", trailArmEnv, trailGapEnv)
		// [2026-11-07 p分层TRAIL] 分层档位必须进启动日志(日志验收真值点; 缺这行=无法判断分层是否生效)
		splitEnv, strongEnv := os.Getenv("TRAIL_P_SPLIT"), os.Getenv("TRAIL_ARM_PCT_STRONG")
		if splitEnv == "" || splitEnv == "0" || strongEnv == "" || strongEnv == "0" {
			logInfo("main", "[配置] TRAIL p分层=关闭 (TRAIL_P_SPLIT=%q TRAIL_ARM_PCT_STRONG=%q; 在 config.json risk 段配置两键即启用)", splitEnv, strongEnv)
		} else {
			logWarn("main", "[配置] TRAIL p分层=启用 LR信号 p<=%s 的强单用 %s%%启动线(让利润跑), 其余单维持 %s%% —— 实盘仓与影子仓同一份实现", splitEnv, strongEnv, trailArmEnv)
		}
	}
	// [2026-11-24] TRAIL 出场模式: abs(绝对回撤) / rel(盈利回撤 峰值百分比)
	// [2026-11-28] 动态回撤启用时必须打印动态公式 —— 否则启动日志写死"30%"而实盘走动态公式,
	//   启动日志(验收真值点)与实盘漂移, 会误导排障。
	if mv, _ := strconv.ParseFloat(os.Getenv("TRAIL_MARGIN_MODE"), 64); mv > 0 {
		// [2026-12-04] 保证金口径已在上面打过专线日志; 这里再打价格口径的 abs/rel 会让人以为旧参数仍在生效。
	} else if mode := os.Getenv("TRAIL_GAP_MODE"); mode == "rel" || mode == "REL" || mode == "relative" {
		rg, _ := strconv.ParseFloat(os.Getenv("TRAIL_REL_GAP"), 64)
		r0, _ := strconv.ParseFloat(os.Getenv("TRAIL_REL_DYN_R0"), 64)
		dk, _ := strconv.ParseFloat(os.Getenv("TRAIL_REL_DYN_K"), 64)
		dlo, _ := strconv.ParseFloat(os.Getenv("TRAIL_REL_DYN_LO"), 64)
		if r0 > 0 && dk > 0 && dlo > 0 {
			logWarn("main", "[配置] TRAIL 出场=盈利回撤【动态】: 回撤比例 = %.2f - %.2f*峰值浮盈%% (地板 %.2f), 兜底固定 %.0f%%; 绝对 gap %s%% 已停用; 回滚=删 risk.TRAIL_REL_DYN_* 四键",
				r0, dk, dlo, rg*100, trailGapEnv)
		} else {
			logWarn("main", "[配置] TRAIL 出场=盈利回撤: 回撤峰值浮盈的 %.0f%%(保留 %.0f%%), 绝对 gap %s%% 已停用; 回滚=config risk.TRAIL_GAP_MODE 改 abs",
				rg*100, (1-rg)*100, trailGapEnv)
		}
	} else {
		logInfo("main", "[配置] TRAIL 出场=绝对回撤 %s%% (TRAIL_GAP_MODE=%q; 盈利回撤未启用)", trailGapEnv, mode)
	}
	// [2026-11-24] 并行影子: 实盘每开一仓, 同时按同一笔真实下单参数建一个影子仓,
	//   用于同期对照「引擎 WS 判定 vs OKX OCO(mark)」。默认关。
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("SHADOW_PARALLEL"))); v == "1" || v == "true" || v == "yes" {
		logWarn("main", "[配置] 并行影子=启用: 影子用【自己的 4 床独立扫描】(同一信号流/同一配置/同一时段), 只写本地表不碰资金不下单 —— 用于把「影子止损率 vs 实盘止损率」拆成选单差异+出场差异(OKX OCO mark vs 引擎 WS last); 关闭=config risk.SHADOW_PARALLEL 置 0")
	} else {
		logInfo("main", "[配置] 并行影子=关闭 (SHADOW_PARALLEL=%q)", v)
	}
	if len(skipped) > 0 {
		logInfo("main", "[配置] 被 env 覆盖(优先级更高): %s", strings.Join(skipped, " "))
	}
}

// computeCfgHash 计算配置指纹: sha256(模型 + 阈值 + risk段) 的前 12 位十六进制。
//
// [2026-09-14] 用于 trades.db 的 cfg_hash 列。为什么不能只用 Version:
//
//	Version = git describe, 纯代码版本; 而本项目模型/阈值/风控都是**运行时读文件**,
//	换模型只需重启、改阈值改两个 json、改风控改 config.json —— 都不产生新提交。
//	=> 同一个 Version 下可能跑过好几种完全不同的系统(实证: v1.63.3-109-g516c28e 那 43 笔
//	   横跨 09-13~09-14, 把 VETO 修复前后的交易混在一组)。
//
// 实现要点:
//   - 文件按字节哈希(不做 JSON 解析), 这样注释/格式变化也会体现出来 —— 宁可多分组不可漏分组。
//   - 读不到时写入 "TAG:ERR" 占位, 保证 hash 仍然稳定可区分, 不会因读失败而全部撞成同一个值。
//   - risk 段按键排序后序列化, 消除 map 迭代顺序带来的不确定性。
func computeCfgHash(modelPath, threshPath string, cfg *config.Config, extra ...string) string {
	h := sha256.New()
	readInto := func(p, tag string) {
		b, err := os.ReadFile(p)
		if err != nil {
			h.Write([]byte(tag + ":ERR"))
			return
		}
		h.Write([]byte(tag + ":"))
		h.Write(b)
	}
	readInto(modelPath, "MODEL")
	readInto(threshPath, "THR")
	// [2026-09-21 LR接线] LR 模式下把 model_pack/meta_pack 纳入指纹
	// (换 LR 系数或换 Meta 树 ⇒ cfg_hash 必变, 否则 (version, cfg_hash) 双键分组失真)
	for i, p := range extra {
		readInto(p, fmt.Sprintf("EXTRA%d", i))
	}
	if cfg != nil && len(cfg.Risk) > 0 {
		keys := make([]string, 0, len(cfg.Risk))
		for k := range cfg.Risk {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var sb strings.Builder
		sb.WriteString("RISK:")
		for _, k := range keys {
			fmt.Fprintf(&sb, "%s=%v;", k, cfg.Risk[k])
		}
		h.Write([]byte(sb.String()))
	} else {
		h.Write([]byte("RISK:EMPTY"))
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// loadModelPf14Symbols 读取模型筛选产出的 PF>=1.4 币种列表 (scripts/ml_v6_results/symbols_v6.json)
// [2026-08-31 修复] 引擎白名单改用模型348币, 不再用config硬编码200币(与模型交集仅151导致砍币)
func loadModelPf14Symbols() []string {
	// 从可执行文件所在目录回溯到 scripts/ml_v6_results/symbols_v6.json
	exePath, err := os.Executable()
	if err != nil {
		return nil
	}
	base := filepath.Dir(exePath) // quant-engine-go/
	candidates := []string{
		filepath.Join(base, "scripts", "ml_v6_results", "symbols_v6.json"),
		filepath.Join(base, "ml_v6_results", "symbols_v6.json"),
	}
	var data []byte
	for _, p := range candidates {
		if d, e := os.ReadFile(p); e == nil {
			data = d
			break
		}
	}
	if data == nil {
		return nil
	}
	var parsed struct {
		Pf14 []string `json:"pf14"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil
	}
	return parsed.Pf14
}

// handleModelSymbols 暴露模型筛选的 PF>=1.4 权威币种列表(=symbols_v6.json pf14, 当前200币)。
// [2026-09-03] 前端"pf14/ML分类"从此拉取, 保证与后端扫描池一致(单一数据源), 不再读旧的 smart_coins.json(117币)。
