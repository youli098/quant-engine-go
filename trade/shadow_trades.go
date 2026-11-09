package trade

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ===== 影子成交明细账本 (2026-11-01) =====
//
// 用户诉求: 前端「最近成交」只显示实盘, 影子账户的成交一笔都看不到 —— 观察模式跑几天,
// 面板上永远是"暂无成交", 而影子其实已经平了几十上百笔。
//
// 为什么不写进 trades.db:
//
//	trades.db 是实盘账 —— /api/trades/stats 的 PF/胜率/累计U、日亏熔断的当日已实现盈亏
//	全都从它算。影子笔混进去 = 用虚拟钱污染真实战绩与风控输入。
//	故影子明细单独落盘 shadow_trades.<acct>.json(与 shadow_state.<acct>.json 同目录、
//	同账户标签), /api/trades 只把它当**另一个字段**返回, 不参与任何统计、不参与任何闸。
//
// 失败模式: 读写失败只打一行日志, 绝不影响开仓/平仓主流程(与影子账本同一条底线)。
//
// [2026-11-09 提高上限 200→2000] 原 200 笔会把历史笔从明细里静默挤掉: 实测 closed=217 而明细只有
// 200 笔, 被裁的 17 笔(10-28 00:51~09:59, 净 -1.76U)只活在 shadow_state 的累计里 →
// "明细求和 vs 权益"永久对不上, 且按配置段切账时最老那批直接消失。
// 2000 笔约 620KB, 前端「最近成交」仍只取 limit 条, 无额外开销。
// 用 var 仅为让测试注入小上限(否则逐笔落盘 2005 次会把单测拖到分钟级), 生产无任何写入路径。
var shadowTradeKeep = 2000

// shadowLedgerStartMs 影子账本的起算时刻(2026-10-28 00:00:00 CST)。
//
// 为什么有这条硬线: 10-27 是影子 bug 期 —— 当天连修四个 P0(幽灵仓被判而删除 / SL-TP 从不触发 /
// 账本累计跨重启归零 / 落盘顺序少一笔), 那天的 8 笔平仓是坏账(合计 -0.21%、PF 0.99)。
// 10-29 09:49 已把它们整体剔除(见 shadow_state.live.json.bak_before_1027_removal_20261029_094937),
// 剔除后账本才与真账对齐: 110 笔 / 合计 +48.0% / PF 1.71。
//
// 任何回填、重载、对外输出都必须在此时刻截断 —— 否则那 8 笔会重新混进来,
// 把 PF 1.71 拉成 1.57、笔数 110 变 118(2026-11-01 实测过)。
const shadowLedgerStartMs int64 = 1793116800000

func shadowTradeInLedger(t ShadowTrade) bool {
	return t.ExitMs >= shadowLedgerStartMs
}

// parseLocalTimeStr 解析账本里的裸时间串。**必须按 time.Local 解析**:
// 写盘时用的是 time.Now()/time.UnixMilli(...).Format(...), 两者都是本机本地时区(CST)。
// 用 time.Parse(默认 UTC) 会把整条时间线整体前移 8 小时 —— 2026-11-09 实测该口径
// 造成 entryTime 与 K 线价差 19%、posts 与 K 线 8 小时错位。
func parseLocalTimeStr(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	if ts, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local); err == nil {
		return ts, true
	}
	return time.Time{}, false
}

// ShadowTrade 一笔已平影子仓(落盘结构; 新增字段一律 omitempty 以兼容旧文件)。
type ShadowTrade struct {
	Symbol    string  `json:"symbol"`
	Side      string  `json:"side"`
	Entry     float64 `json:"entry"`
	Exit      float64 `json:"exit"`
	PnlPct    float64 `json:"pnlPct"` // 价格口径% (含双边手续费, 与实盘 pnl_pct 同口径)
	PnlU      float64 `json:"pnlU"`   // U (pnlPct × 名义)
	Size      float64 `json:"size,omitempty"`
	CtVal     float64 `json:"ctVal,omitempty"`
	Leverage  int     `json:"leverage,omitempty"`
	Reason    string  `json:"reason,omitempty"`
	// [2026-11-09 时区修复] EntryTime/ExitTime 是**本机本地时区**(CST/UTC+8)的裸字符串,
	// 串里没有时区标记 —— 任何消费方(前端、分析脚本、跨机器工具)按 UTC 解析都会整体偏 8 小时
	// (2026-11-09 实测: 96 笔 entryTime 与 K 线价差 19%, 减 8h 后中位价差 0.46%)。
	// 计算/排序/跨进程一律用 EntryMs/ExitMs(UTC 毫秒), 字符串只用于人看。
	EntryTime string  `json:"entryTime,omitempty"`
	ExitTime  string  `json:"exitTime,omitempty"`
	EntryMs   int64   `json:"entryMs,omitempty"` // [2026-11-09] UTC 毫秒, 与 ExitMs 同口径; 旧文件缺失时由 load 回填
	ExitMs    int64   `json:"exitMs,omitempty"`  // 排序用(毫秒), 不依赖字符串比较
}

type shadowTradesJSON struct {
	Trades  []ShadowTrade `json:"trades"`
	SavedAt int64         `json:"savedAt,omitempty"`
}

// shadowTradesPath 与 shadowStatePath 同目录同账户标签, 单测用 SHADOW_STATE_DIR 一起隔离。
func (e *Executor) shadowTradesPath() string {
	name := "shadow_trades." + e.accountTag() + ".json"
	if d := os.Getenv("SHADOW_STATE_DIR"); d != "" {
		return filepath.Join(d, name)
	}
	if e.db != nil {
		if p := e.db.Path(); p != "" {
			return filepath.Join(filepath.Dir(p), name)
		}
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return filepath.Join(filepath.Dir(exe), name)
	}
	return name
}

// recordShadowTradeLocked 追加一笔影子成交并落盘。
// 调用方必须已持 e.mu(与 saveShadowLocked 同一个锁域, 平仓路径里就是那段 Lock 区间)。
func (e *Executor) recordShadowTradeLocked(t ShadowTrade) {
	now := time.Now()
	if t.ExitMs <= 0 {
		t.ExitMs = now.UnixMilli()
	}
	if t.ExitTime == "" {
		t.ExitTime = time.UnixMilli(t.ExitMs).Format("2006-01-02 15:04:05")
	}
	// [2026-11-09 时区修复] EntryMs 缺失时从 EntryTime 按**本地时区**反推, 保证新老记录
	// 都有可比毫秒; 反推失败留 0(宁可缺, 不可错 8 小时)。
	if t.EntryMs <= 0 && t.EntryTime != "" {
		if ts, ok := parseLocalTimeStr(t.EntryTime); ok {
			t.EntryMs = ts.UnixMilli()
		}
	}
	e.shadowTrades = append(e.shadowTrades, t)
	if n := len(e.shadowTrades); n > shadowTradeKeep {
		// 只留最近 N 笔: 前端"最近成交"用不到更多, 文件也不会无限长
		kept := make([]ShadowTrade, shadowTradeKeep)
		copy(kept, e.shadowTrades[n-shadowTradeKeep:])
		e.shadowTrades = kept
	}
	e.saveShadowTradesLocked()
}

func (e *Executor) saveShadowTradesLocked() {
	b, err := json.MarshalIndent(shadowTradesJSON{Trades: e.shadowTrades, SavedAt: time.Now().Unix()}, "", " ")
	if err != nil {
		return
	}
	p := e.shadowTradesPath()
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		logWarn("executor", "[影子成交] 落盘失败(%s): %v", p, err)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		logWarn("executor", "[影子成交] 落盘改名失败(%s): %v", p, err)
	}
}

// loadShadowTradesLocked 启动恢复影子成交明细。文件不存在/损坏 = 从空开始, 不报错阻塞启动。
func (e *Executor) loadShadowTradesLocked() {
	b, err := os.ReadFile(e.shadowTradesPath())
	if err != nil {
		return
	}
	var st shadowTradesJSON
	if err := json.Unmarshal(b, &st); err != nil {
		logWarn("executor", "[影子成交] 历史读取失败(忽略, 从空开始): %v", err)
		return
	}
	kept := make([]ShadowTrade, 0, len(st.Trades))
	for _, t := range st.Trades {
		if shadowTradeInLedger(t) {
			// [2026-11-09 时区修复] 旧文件只有裸字符串: 这里按本地时区补齐 EntryMs,
			// 让所有消费方(含前端与分析脚本)有一份可直接比较的 UTC 毫秒。
			if t.EntryMs <= 0 && t.EntryTime != "" {
				if ts, ok := parseLocalTimeStr(t.EntryTime); ok {
					t.EntryMs = ts.UnixMilli()
				}
			}
			kept = append(kept, t)
		}
	}
	dropped := len(st.Trades) - len(kept)
	e.shadowTrades = kept
	if n := len(e.shadowTrades); n > shadowTradeKeep {
		e.shadowTrades = e.shadowTrades[n-shadowTradeKeep:]
	}
	if dropped > 0 {
		logInfo("executor", "[影子成交] 剔除起算日(%s)之前的 %d 笔 bug 期坏账", time.UnixMilli(shadowLedgerStartMs).Format("2006-01-02"), dropped)
	}
	if len(e.shadowTrades) > 0 {
		logInfo("executor", "[影子成交·恢复] 历史 %d 笔 (文件 %s)", len(e.shadowTrades), e.shadowTradesPath())
	}
}

// GetRecentShadowTrades 最近影子成交(前端「最近成交」用)。
// 形状与 GetRecentTrades 逐键对齐(symbol/side/pnl/pnl_pct/close_reason/exit_time 都是字符串),
//
//	这样前端 merge 后可以用同一套渲染代码; 另加 shadow/source 两个标记位供前端上色与筛选。
//
// 只读 + 只取副本, 不参与任何统计与风控。
func (e *Executor) GetRecentShadowTrades(limit int) []map[string]interface{} {
	e.mu.RLock()
	src := make([]ShadowTrade, 0, len(e.shadowTrades))
	for _, t := range e.shadowTrades {
		if shadowTradeInLedger(t) { // 起算日之前的坏账一律不对外输出
			src = append(src, t)
		}
	}
	e.mu.RUnlock()
	if limit > 0 && len(src) > limit {
		src = src[len(src)-limit:]
	}
	out := make([]map[string]interface{}, 0, len(src))
	for _, t := range src {
		out = append(out, map[string]interface{}{
			"symbol":       t.Symbol,
			"side":         t.Side,
			"entry_price":  t.Entry,
			"exit_price":   t.Exit,
			"pnl":          fmt.Sprintf("%.4f", t.PnlU),
			"pnl_pct":      fmt.Sprintf("%.2f", t.PnlPct),
			"close_reason": t.Reason,
			"exit_time":    t.ExitTime,
			"entry_time":   t.EntryTime,
			"leverage":     t.Leverage,
			"size":         t.Size,
			"shadow":       true,
			"source":       "shadow",
		})
	}
	return out
}
