package main

import (
	"fmt"
	"math"
)

// 验证 ADX 计算需要多少根
func main() {
	// adxSeries 要求 n >= period*2+2 = 30 (for period=14)
	// 但要收敛到稳定值需要更多根
	// DetectState 用 1H 数据，需要 n1 >= 50
	
	// 回测器 liveWin=300 根 5m = 25 根 1H → 不够50根
	// liveWin=600 根 5m = 50 根 1H → 刚好够
	
	fmt.Println("ADX(14) requires n >= period*2+2 = 30")
	fmt.Println("DetectState needs n1 >= 50 (1H bars)")
	fmt.Println("liveWin=300 → 25 1H bars → ADX=0")
	fmt.Println("liveWin=600 → 50 1H bars → just enough")
	fmt.Println("")
	
	// 实际上 adxSeries 返回的数组前30根都是0
	// 第31根才开始有值
	// 但要稳定需要更多
	
	// 问题根源：regime 引擎的 ADX 用的是完整的预热数据（3456根5m=72根4H）
	// DetectState 用的是 tail(cMain, liveWin) 滑动窗口
	// liveWin=600 时只有 50 根 1H，ADX 勉强能算但可能不稳定
	
	fmt.Println("Solution: use 1D ADX (7 1D bars per week) or lower threshold")
	fmt.Println("Or: just use regime engine's state directly (it has full warmup)")
	
	_ = math.Abs(1)
}
