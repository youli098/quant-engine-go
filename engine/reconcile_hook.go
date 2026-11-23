// engine/reconcile_hook.go — [P0-1] 引擎内周期对账 hook
//
// 引擎启动后每 24h 自动跑一次 OKX ↔ trades.db 对账(只读不改账):
//
//	差异 → logWarn("[对账告警]...") + Alertf(RECONCILE) + reports/reconcile_YYYYMMDD.txt
//
// 铁律: 只读对账 + 只打告警。绝不做任何自动停机/熔断/减仓动作。
package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"quant-engine/trade"
)

// 可调参数(测试可调小; 生产保持默认)
var (
	// ReconcileInitialDelay 启动后首次对账延迟(避开启动期 API 高峰)
	ReconcileInitialDelay = 30 * time.Second
	// ReconcileInterval 对账周期 24h
	ReconcileInterval = 24 * time.Hour
	// ReconcileLookback 对账窗口: 只核对最近 72h 的平仓记录(两侧同窗口)
	ReconcileLookback = 72 * time.Hour
)

// StartReconcileHook 启动 24h 周期对账 hook(内部起 goroutine, 立即返回)。
// cfgPath 用于加载 okx_real 密钥段; 报告写到 cfgPath 同目录的 reports/。
func StartReconcileHook(e *Engine, tradeDB *trade.TradeDB, cfgPath string) {
	// 告警聚合通道挂到本引擎: Alertf → addLog(前端可见) + alerts.log
	if e != nil {
		SetAlertSink(e)
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logError("reconcile", "[对账] hook panic(不影响引擎主流程): %v", r)
			}
		}()
		logInfo("reconcile", "[对账] hook 已启动: 每 %s 一次(先真账同步写回, 再对账告警), 首次 %s 后",
			ReconcileInterval, ReconcileInitialDelay)
		timer := time.NewTimer(ReconcileInitialDelay)
		defer timer.Stop()
		for {
			<-timer.C
			runReconcileOnce(tradeDB, cfgPath)
			timer.Reset(ReconcileInterval)
		}
	}()
}

// runReconcileOnce 跑一轮对账: 拉 OKX positions-history ↔ trades.db, 落报告+告警。
// 任何失败只告警不中断引擎。
// demoFlag 读 config.json 的 okx_real.demo(补录行 account 归属用)。读不到=按实盘。
func demoFlag(cfgPath string) bool {
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return false
	}
	var c struct {
		OKXReal struct {
			Demo bool `json:"demo"`
		} `json:"okx_real"`
	}
	if json.Unmarshal(b, &c) != nil {
		return false
	}
	return c.OKXReal.Demo
}

func runReconcileOnce(tradeDB *trade.TradeDB, cfgPath string) {
	if tradeDB == nil {
		logWarn("reconcile", "[对账] trades.db 未初始化, 本轮跳过")
		return
	}
	api, err := trade.LoadOKXAPIFromConfig(cfgPath, "okx_real")
	if err != nil {
		Alertf(AlertReconcile, "[对账告警] 加载 OKX 密钥失败(%s): %v", cfgPath, err)
		return
	}
	since := time.Now().Add(-ReconcileLookback)

	okxTrades, err := api.FetchPositionsHistory()
	if err != nil {
		Alertf(AlertReconcile, "[对账告警] OKX positions-history 拉取失败(重试3次仍失败): %v", err)
		return
	}
	okxTrades = trade.FilterOKXSince(okxTrades, since)

	// [P0 2026-09-29 真账同步] 先治病再验账: 把 OKX positions-history(唯一真账)写回
	//   trades.db(补漏单/修entry_time/修pnl含费口径), 再对账 → 告警只剩真问题。
	account := "live"
	if demoFlag(cfgPath) {
		account = "demo"
	}
	sres, serr := trade.SyncTradesFromOKX(tradeDB, okxTrades, since, trade.DefaultReconcileOptions(), account)
	if serr != nil {
		logWarn("reconcile", "[真账同步] 同步失败(降级为只读对账): %v", serr)
	} else if sres.Updated+sres.Inserted > 0 {
		logInfo("reconcile", "[真账同步] 回写%d笔失真字段, 补录%d笔漏单 (配对%d)", sres.Updated, sres.Inserted, sres.Matched)
	}

	// [P2-⑥ 修复] 必须传 account: 不传=不过滤, live 的 OKX 台账会与 demo/unknown 的
	//   DB 行跨账户混算 → 账户混算告警(两盘漂移混记账本)。与上方 SyncTradesFromOKX 同口径。
	dbTrades, err := tradeDB.LoadTradesForReconcile(since, account)
	if err != nil {
		Alertf(AlertReconcile, "[对账告警] 读取 trades.db 失败: %v", err)
		return
	}

	rep := trade.Reconcile(okxTrades, dbTrades, trade.DefaultReconcileOptions())
	rep.Since = since

	reportPath, werr := trade.WriteReconcileReport(filepath.Join(filepath.Dir(cfgPath), "reports"), rep)
	if werr != nil {
		logWarn("reconcile", "[对账] 报告写入失败: %v", werr)
	}

	if rep.Clean() {
		logInfo("reconcile", "[对账] 无差异: OKX=%d DB=%d 配对=%d (报告: %s)",
			rep.OKXCount, rep.DBCount, rep.MatchedCount, reportPath)
		return
	}
	summary := reconcileSummary(rep, reportPath)
	logWarn("reconcile", "[对账告警] %s", summary)
	Alertf(AlertReconcile, "[对账告警] %s", summary)
}

// ---- [2026-11-21 P0] PENDING_RECONCILE 补价 hook ----
//
// 24h 对账太慢: PENDING 行挂一天 = 当日盈亏统计失真(11-21 实测少算 28%)。本 hook 每
// 10 分钟扫一次, 用 OKX positions-history(真账)按 openAvgPx 锚定回填。无待办时不打网络。
var (
	// PendingBackfillInterval 扫 PENDING 行周期
	PendingBackfillInterval = 10 * time.Minute
	// PendingBackfillLookback 只补最近 48h (更早的交给 24h 完整对账去修)
	PendingBackfillLookback = 48 * time.Hour
	// PendingBackfillInitialDelay 启动后首跑延迟(避开启动期 API 高峰)
	PendingBackfillInitialDelay = 2 * time.Minute
)

// StartPendingBackfillHook 启动 PENDING 补价 goroutine(内部起协程, 立即返回)。
func StartPendingBackfillHook(tradeDB *trade.TradeDB, cfgPath string) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logError("reconcile", "[补价] hook panic(不影响引擎主流程): %v", r)
			}
		}()
		logInfo("reconcile", "[补价] hook 已启动: 每 %s 扫 PENDING_RECONCILE(窗口 %s), 首次 %s 后",
			PendingBackfillInterval, PendingBackfillLookback, PendingBackfillInitialDelay)
		timer := time.NewTimer(PendingBackfillInitialDelay)
		defer timer.Stop()
		for {
			<-timer.C
			runPendingBackfillOnce(tradeDB, cfgPath)
			timer.Reset(PendingBackfillInterval)
		}
	}()
}

// runPendingBackfillOnce 跑一轮补价。任何失败只告警不中断。
func runPendingBackfillOnce(tradeDB *trade.TradeDB, cfgPath string) {
	if tradeDB == nil {
		return
	}
	since := time.Now().Add(-PendingBackfillLookback)
	n, err := tradeDB.CountPendingTrades(since)
	if err != nil {
		logWarn("reconcile", "[补价] 查询 PENDING 行失败: %v", err)
		return
	}
	if n == 0 {
		return // 无待办 → 零网络开销
	}
	logDebug("reconcile", "[补价] 扫描开始: PENDING %d 笔", n)
	api, err := trade.LoadOKXAPIFromConfig(cfgPath, "okx_real")
	if err != nil {
		logWarn("reconcile", "[补价] 加载 OKX 密钥失败: %v", err)
		return
	}
	// [2026-11-23 P0] FetchPositionsHistory 内部最多翻 500 页 × 3 次重试(30s 超时+退避),
	//   一轮最长可达十几小时 —— 实测 22:41 首轮就陷在翻页里, 之后每 10 分钟的 tick 全被堵死,
	//   日志一行都没有(PENDING 行永远补不上)。这里套 2 分钟硬超时, 超时放弃本轮等下轮。
	type fetchRes struct {
		hist []trade.OKXPosition
		err  error
	}
	fch := make(chan fetchRes, 1)
	go func() { h, e := api.FetchPositionsHistory(); fch <- fetchRes{h, e} }()
	var hist []trade.OKXPosition
	select {
	case r := <-fch:
		hist, err = r.hist, r.err
	case <-time.After(2 * time.Minute):
		logWarn("reconcile", "[补价] 拉 positions-history 超时(2min), 放弃本轮(下轮重试)")
		return
	}
	if err != nil {
		logWarn("reconcile", "[补价] 拉 positions-history 失败: %v", err)
		return
	}
	hist = trade.FilterOKXSince(hist, since)
	fixed, unmatched, detail := trade.BackfillPendingTrades(tradeDB, hist, since)
	if fixed == 0 && unmatched == 0 {
		return
	}
	logInfo("reconcile", "[补价] PENDING %d 笔: 回填 %d, 未匹配 %d", n, fixed, unmatched)
	for _, d := range detail {
		logInfo("reconcile", "[补价] %s", d)
	}
}

// reconcileSummary 差异摘要: 计数 + 明细最多 5 条(防刷屏, 完整版在报告文件里)
func reconcileSummary(rep *trade.ReconcileReport, reportPath string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "OKX↔DB 差异 %d 条 [漏单:%d 多单:%d entry偏差:%d 盈亏偏差:%d 强平:%d] OKX=%d DB=%d 配对=%d",
		len(rep.Diffs), rep.Count(trade.DiffMissingInDB), rep.Count(trade.DiffMissingInOKX),
		rep.Count(trade.DiffEntrySkew), rep.Count(trade.DiffPnlMismatch), rep.Count(trade.DiffLiquidation),
		rep.OKXCount, rep.DBCount, rep.MatchedCount)
	shown := 0
	for _, d := range rep.Diffs {
		if shown >= 5 {
			fmt.Fprintf(&b, " ...(其余 %d 条见报告)", len(rep.Diffs)-shown)
			break
		}
		fmt.Fprintf(&b, " | [%s] %s %s", d.Kind, d.Symbol, d.Detail)
		shown++
	}
	if reportPath != "" {
		fmt.Fprintf(&b, " | 报告: %s", reportPath)
	}
	return b.String()
}
