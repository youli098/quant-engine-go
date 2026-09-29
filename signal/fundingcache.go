package signal

// [2026-09-05] z1 FUND 维数据源: 加载 fetch_funding.py 产出的 .cache_funding_65d.json
// 格式: map[sym][[tsMs, rate], ...] (rate=已结算资金费率, 小数)
// 特征: 最近已结算 rate×1e4 (bps) + 最近9次均值×1e4 —— 对齐训练端 _gather_rate(×1e4)
// 该缓存由每日自动化(fetch_funding 增量)维护; 引擎启动时懒加载一次。

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
)

// 日志辅助函数
// [2026-09-28 修复] 原实现 logInfo 调自己 → 无限递归 → 栈溢出。改为 log.Printf。
func logInfo(module, format string, args ...interface{}) {
	log.Printf("[INFO ] [%s] %s", module, fmt.Sprintf(format, args...))
}
func logWarn(module, format string, args ...interface{}) {
	log.Printf("[WARN ] [%s] %s", module, fmt.Sprintf(format, args...))
}
func logError(module, format string, args ...interface{}) {
	log.Printf("[ERROR] [%s] %s", module, fmt.Sprintf(format, args...))
}

var (
	fundMu      sync.RWMutex
	fundData    map[string][][2]float64 // sym -> [[tsMs, rate],...] 按ts升序
	fundLoaded  bool
	fundLoadErr error
)

func loadFundingOnce() {
	if fundLoaded {
		return
	}
	// [2026-09-12 P1修复 / 2026-09-25 #17] fundLoaded 仍在此处置位(保持"只试一次"语义),
	// 但原实现两条候选路径都失败时**完全静默**。这里确保两路径皆失败后必打告警。
	fundLoaded = true
	for _, p := range []string{
		"scripts/.cache_funding_65d.json",
		"../scripts/.cache_funding_65d.json",
	} {
		b, err := os.ReadFile(p)
		if err != nil {
			// [吞错清理] ①错误补文件路径上下文(os.ReadFile错误自带路径, Unmarshal错误没有)
			fundLoadErr = fmt.Errorf("%s: %w", p, err)
			continue
		}
		var raw map[string][][]float64
		if err := json.Unmarshal(b, &raw); err != nil {
			// [吞错清理] ①错误补文件路径上下文(os.ReadFile错误自带路径, Unmarshal错误没有)
			fundLoadErr = fmt.Errorf("%s: %w", p, err)
			continue // 尝试下一条路径, 不在此 return
		}
		fundData = make(map[string][][2]float64, len(raw))
		for sym, arr := range raw {
			rows := make([][2]float64, 0, len(arr))
			for _, x := range arr {
				if len(x) >= 2 {
					rows = append(rows, [2]float64{x[0], x[1]})
				}
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i][0] < rows[j][0] })
			fundData[sym] = rows
		}
		fundLoadErr = nil
		return
	}
	// 走到这里 = 所有候选路径都失败
	if fundLoadErr != nil {
		logError("fundingcache", "[FUND告警] 资金费率缓存加载失败: %v -> FUND两维将恒为0(训练端该特征有分布=回测实盘不一致)。请检查 scripts/.cache_funding_65d.json 是否存在", fundLoadErr)
	}
}

// FundingDims 返回 (最近已结算rate bps, 最近9次均值 bps); 无数据填0 (中性, 对齐训练端)
func FundingDims(sym string, nowMs int64) (float64, float64) {
	loadFundingOnce()
	fundMu.RLock()
	defer fundMu.RUnlock()
	arr, ok := fundData[sym]
	if !ok || len(arr) == 0 {
		return 0, 0
	}
	// 最后一条 fundingTime <= nowMs (对齐 Python searchsorted(right)-1)
	hi := sort.Search(len(arr), func(i int) bool { return int64(arr[i][0]) > nowMs }) - 1
	if hi < 0 {
		return 0, 0
	}
	lo := hi - 8
	if lo < 0 {
		lo = 0
	}
	s := 0.0
	for k := lo; k <= hi; k++ {
		s += arr[k][1]
	}
	ma := s / float64(hi-lo+1) * 1e4
	return arr[hi][1] * 1e4, ma
}
