// engine/audit.go — 交易审计日志
// [2026-09-28 重构] 每笔开/平仓记录完整决策链: 信号分、阈值、参数、滑点、耗时。
// 输出: JSONL 文件(audit_YYYYMMDD.jsonl), 可用 jq/Python 分析。
package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// AuditEvent 审计事件
type AuditEvent struct {
	Ts        int64   `json:"ts"`         // 毫秒时间戳
	Type      string  `json:"type"`       // open / close / reject / timeout / signal
	Symbol    string  `json:"symbol"`
	Side      string  `json:"side"`       // buy / sell
	Price     float64 `json:"price"`      // 成交价或信号价
	Size      float64 `json:"size"`       // 张数
	Margin    float64 `json:"margin"`     // 保证金(USD)
	Leverage  int     `json:"leverage"`
	Score     float64 `json:"score"`      // 信号分
	Strategy  string  `json:"strategy"`   // lgb_long_r12 / lr_short / lgb_long
	AtrPct    float64 `json:"atr_pct"`
	SLPct     float64 `json:"sl_pct"`     // 止损 %
	TPPct     float64 `json:"tp_pct"`     // 止盈 %
	PnL       float64 `json:"pnl"`        // 已实现盈亏(平仓时)
	PnLPct    float64 `json:"pnl_pct"`    // 已实现盈亏 %(平仓时)
	Reason    string  `json:"reason"`     // 开仓理由 / 平仓原因
	OrderId   string  `json:"order_id"`
	Slippage  float64 `json:"slippage"`   // 滑点(bp), 信号价 vs 成交价
	HoldBars  int     `json:"hold_bars"`  // 持仓 bar 数(平仓时)
	Extra     map[string]interface{} `json:"extra,omitempty"`
}

// AuditLogger 审计日志写入器
type AuditLogger struct {
	mu     sync.Mutex
	f      *os.File
	enc    *json.Encoder
	path   string
	count  int
}

// NewAuditLogger 创建审计日志器, 文件按天滚动
func NewAuditLogger(dir string) (*AuditLogger, error) {
	if err := os.MkdirAll(dir, 0755); err != nil { // [非关键] degrade
		return nil, err
	}
	a := &AuditLogger{path: dir}
	if err := a.openToday(); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *AuditLogger) openToday() error {
	if a.f != nil {
		a.f.Close()
	}
	name := filepath.Join(a.path, fmt.Sprintf("audit_%s.jsonl", time.Now().Format("20060102")))
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	a.f = f
	a.enc = json.NewEncoder(f)
	return nil
}

// Log 记录一条审计事件
func (a *AuditLogger) Log(ev AuditEvent) {
	if a == nil || ev.Type == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if ev.Ts == 0 {
		ev.Ts = time.Now().UnixMilli()
	}
	// 按天滚动
	expected := filepath.Join(a.path, fmt.Sprintf("audit_%s.jsonl", time.Now().Format("20060102")))
	if a.path != "" && a.f != nil {
		if a.f.Name() != expected {
			a.openToday()
		}
	}
	if a.enc != nil {
		a.enc.Encode(ev)
		a.count++
	}
}

// LogOpen 记录开仓
func (a *AuditLogger) LogOpen(symbol, side, strategy string, price, size, margin float64, leverage int, score, atrPct, slPct, tpPct float64, orderId, reason string) {
	a.Log(AuditEvent{
		Type: "open", Symbol: symbol, Side: side, Price: price,
		Size: size, Margin: margin, Leverage: leverage,
		Score: score, Strategy: strategy, AtrPct: atrPct,
		SLPct: slPct, TPPct: tpPct, OrderId: orderId, Reason: reason,
	})
}

// LogClose 记录平仓
func (a *AuditLogger) LogClose(symbol, side string, entryPrice, exitPrice float64, pnl, pnlPct float64, reason string, holdBars int) {
	slippage := 0.0
	if entryPrice > 0 {
		slippage = (exitPrice - entryPrice) / entryPrice * 10000 // bp
	}
	a.Log(AuditEvent{
		Type: "close", Symbol: symbol, Side: side, Price: exitPrice,
		PnL: pnl, PnLPct: pnlPct, Reason: reason,
		Slippage: slippage, HoldBars: holdBars,
	})
}

// LogReject 记录拒绝/拦截
func (a *AuditLogger) LogReject(symbol, side, reason string, score float64) {
	a.Log(AuditEvent{
		Type: "reject", Symbol: symbol, Side: side,
		Score: score, Reason: reason,
	})
}

// Count 已记录事件数
func (a *AuditLogger) Count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.count
}

// Close 关闭
func (a *AuditLogger) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f != nil {
		a.f.Close()
		a.f = nil
	}
}
