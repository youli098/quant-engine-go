package engine

import (
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// AlertLevel 告警级别
type AlertLevel string

const (
	AlertInfo     AlertLevel = "info"
	AlertWarning  AlertLevel = "warning"
	AlertCritical AlertLevel = "critical"
)

// Alert 告警消息
type Alert struct {
	Level     AlertLevel `json:"level"`
	Message   string     `json:"message"`
	Timestamp time.Time  `json:"timestamp"`
}

// AlertThresholds 告警阈值配置
type AlertThresholds struct {
	MaxDailyLoss  float64 `json:"max_daily_loss"`  // 日最大亏损百分比，默认-5%
	MaxDrawdown   float64 `json:"max_drawdown"`     // 最大回撤百分比，默认20%
	MinWinRate    float64 `json:"min_win_rate"`     // 最低胜率，默认40%
	MaxAPIErrors  int     `json:"max_api_errors"`   // 每分钟最大API错误数，默认10
}

// DefaultThresholds 返回默认阈值
func DefaultThresholds() AlertThresholds {
	return AlertThresholds{
		MaxDailyLoss: -5.0,
		MaxDrawdown:  20.0,
		MinWinRate:   40.0,
		MaxAPIErrors: 10,
	}
}

// Monitor 实时监控器
type Monitor struct {
	mu          sync.RWMutex
	thresholds  AlertThresholds
	dailyPnL    float64       // 当日盈亏
	dailyPnLPct float64       // 当日盈亏百分比
	startEquity float64       // 当日起始权益
	openPos     int           // 当前持仓数
	winRate     float64       // 胜率(滚动20笔)
	drawdown    float64       // 当前回撤%
	apiErrors   int           // 最近一分钟API错误数
	apiErrStart time.Time     // API错误计数窗口起始
	recentAlerts []Alert      // 最近告警记录
	maxAlerts   int           // 最大告警记录数
	thresholdsDefault AlertThresholds // 原始默认阈值，用于对比
}

// NewMonitor 创建监控器
func NewMonitor() *Monitor {
	return &Monitor{
		thresholds:  DefaultThresholds(),
		maxAlerts:   200,
		apiErrStart: time.Now(),
	}
}

// SetThresholds 更新告警阈值
func (m *Monitor) SetThresholds(t AlertThresholds) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.thresholds = t
}

// GetThresholds 获取当前阈值
func (m *Monitor) GetThresholds() AlertThresholds {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.thresholds
}

// UpdateDailyPnL 更新当日盈亏
func (m *Monitor) UpdateDailyPnL(pnl float64, startEquity float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dailyPnL = pnl
	m.startEquity = startEquity
	if startEquity > 0 {
		m.dailyPnLPct = pnl / startEquity * 100
	}
}

// UpdateOpenPositions 更新持仓数
func (m *Monitor) UpdateOpenPositions(count int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.openPos = count
}

// UpdateWinRate 更新胜率(滚动20笔)
func (m *Monitor) UpdateWinRate(rate float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.winRate = rate
}

// UpdateDrawdown 更新回撤
func (m *Monitor) UpdateDrawdown(pct float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drawdown = pct
}

// RecordAPIError 记录一次API错误
func (m *Monitor) RecordAPIError() {
	m.mu.Lock()
	defer m.mu.Unlock()
	// 每分钟重置计数器
	if time.Since(m.apiErrStart) > time.Minute {
		m.apiErrors = 0
		m.apiErrStart = time.Now()
	}
	m.apiErrors++
}

// GetStats 获取监控状态（供API返回）
func (m *Monitor) GetStats() map[string]interface{} {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return map[string]interface{}{
		"daily_pnl":     m.dailyPnL,
		"daily_pnl_pct": m.dailyPnLPct,
		"open_positions": m.openPos,
		"win_rate":       m.winRate,
		"drawdown_pct":   m.drawdown,
		"api_errors":     m.apiErrors,
		"thresholds":     m.thresholds,
	}
}

// GetRecentAlerts 获取最近告警
func (m *Monitor) GetRecentAlerts(limit int) []Alert {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > len(m.recentAlerts) {
		limit = len(m.recentAlerts)
	}
	// 返回最新的limit条（倒序）
	start := len(m.recentAlerts) - limit
	if start < 0 {
		start = 0
	}
	result := make([]Alert, limit)
	copy(result, m.recentAlerts[start:])
	// 反转使最新的在前
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
	return result
}

// addAlert 添加告警到历史
func (m *Monitor) addAlert(a Alert) {
	m.recentAlerts = append(m.recentAlerts, a)
	if len(m.recentAlerts) > m.maxAlerts {
		m.recentAlerts = m.recentAlerts[len(m.recentAlerts)-m.maxAlerts:]
	}
}

// CheckAlerts 评估所有阈值，返回触发的告警列表
func (m *Monitor) CheckAlerts() []Alert {
	m.mu.RLock()
	th := m.thresholds
	// dailyPnLPct := m.dailyPnLPct
		winRate := m.winRate
	apiErrors := m.apiErrors
		m.mu.RUnlock()

	var alerts []Alert
	now := time.Now()

	// 日亏损检查已删除(用户要求)

	// 回撤检查已删除(用户要求)

	// 3. 胜率检查（仅在有足够交易数据时检查）
	if winRate > 0 && winRate < th.MinWinRate {
		alerts = append(alerts, Alert{
			Level:     AlertWarning,
			Message:   fmt.Sprintf("胜率 %.1f%% 低于阈值 %.1f%%", winRate, th.MinWinRate),
			Timestamp: now,
		})
	}

	// 4. API错误率检查
	if apiErrors > th.MaxAPIErrors {
		alerts = append(alerts, Alert{
			Level:     AlertCritical,
			Message:   fmt.Sprintf("API错误率 %d/分钟 超过阈值 %d/分钟", apiErrors, th.MaxAPIErrors),
			Timestamp: now,
		})
	}

	// 5. 持仓数信息已删除(每5秒刷一次太吵)

	// 记录到历史
	m.mu.Lock()
	for _, a := range alerts {
		m.addAlert(a)
	}
	m.mu.Unlock()

	return alerts
}

// SyncFromEngine 从引擎同步监控数据（供scanCycle后调用）
func (m *Monitor) SyncFromEngine(eng *Engine) {
	if eng == nil {
		return
	}
	executor := eng.GetExecutor()
	if executor == nil {
		return
	}

	// 更新持仓数
	positions := executor.GetPositions()
	m.UpdateOpenPositions(len(positions))

	// 更新胜率（滚动20笔）
	total, wins, _, _ := executor.GetTradeStats()
	if total > 0 {
		winRate := float64(wins) / float64(total) * 100
		m.UpdateWinRate(winRate)
	}

	// 更新回撤（基于peakEquity）
	// 【P0修复】必须用 totalEq（总权益），不能用 paperBal（可用余额）——满仓时
	// paperBal 暴跌会让前端显示"回撤 60%"而实际没亏钱。peak 也要用 atomic.LoadUint64
	// 读取，不能裸读 uint64 字段（其他 4 处都用了 atomic，这里原是同类缺陷）。
	currentEq := eng.getTotalEq()
	if currentEq <= 0 {
		currentEq = eng.getPaperBal() // fallback
	}
	peakBits := atomic.LoadUint64(&eng.peakEquity)
	peak := float64FromBits(peakBits)
	if peak > 0 && currentEq < peak {
		drawdown := (peak - currentEq) / peak * 100
		m.UpdateDrawdown(drawdown)
	}

	// 当日盈亏已删除(用户要求)
}

// float64FromBits 从atomic uint64转float64（复用engine的模式）
func float64FromBits(bits uint64) float64 {
	return math.Float64frombits(bits)
}

// BroadcastAlerts 广播告警到前端WS
func (m *Monitor) BroadcastAlerts(ws *FrontendWSServer, alerts []Alert) {
	if ws == nil || len(alerts) == 0 {
		return
	}
	for _, a := range alerts {
		// 日志输出
		logInfo("engine-monitor", "[监控告警] [%s] %s", a.Level, a.Message)
		// 广播到前端WS
		ws.Broadcast("alert", map[string]interface{}{
			"level":     string(a.Level),
			"message":   a.Message,
			"timestamp": a.Timestamp.UnixMilli(),
		})
	}
}
