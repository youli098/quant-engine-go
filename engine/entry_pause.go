package engine

import (
	"os"
	"path/filepath"
)

// entryPaused [2026-12-08] "暂停开仓"开关 —— 只拦**新开仓**这条路径:
//   - 不碰持仓管理: SL/TP/TRAIL/超时判定全部照常(checkL1Stops / WS 回调在 mainLoop 里继续跑);
//   - 不碰平仓: 超时平仓/看门狗强平/手动平仓不受影响;
//   - 与 /api/autotrade/stop 的区别: 那个会把主循环(含监控对账)一起停掉, 持仓只剩交易所 OCO;
//     本开关让引擎完整运行, 只是不开新仓。
//
// 开关来源(任一成立即暂停):
//  1. 环境变量 PAUSE_ENTRY=1
//  2. 可执行文件同目录存在文件 PAUSE_ENTRY(内容不限)
//
// 用文件而不是 config 配置项: 不需要重启引擎, touch/rm 即时生效, 适合"先停几天再开"。
func (e *Engine) entryPaused() bool {
	if os.Getenv("PAUSE_ENTRY") == "1" {
		return true
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "PAUSE_ENTRY")); err == nil {
		return true
	}
	return false
}