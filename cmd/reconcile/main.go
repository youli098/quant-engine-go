// cmd/reconcile — [P0-1] 手动对账 CLI
//
// 拉 OKX positions-history(真相源) ↔ trades.db 逐笔对账, 打印差异表 + 写 reports/reconcile_YYYYMMDD.txt。
// 只读对账, 绝不改账, 绝不触发任何自动停机/熔断/减仓动作。
//
// 用法:
//
//	reconcile.exe                          # 默认: okx_real 密钥段, 72h 窗口
//	reconcile.exe -hours 24                # 自定义窗口
//	reconcile.exe -section okx             # 用模拟盘密钥段
//	reconcile.exe -sample ledger.json      # 离线自测: 用本地台账 JSON 代替 API
//	reconcile.exe -db D:/x/trades.db -config D:/x/config.json
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"quant-engine/trade"
)

func main() {
	var (
		cfgPath = flag.String("config", exeRelative("config.json"), "config.json 路径(含 okx_real 密钥段+proxy)")
		dbPath  = flag.String("db", exeRelative("trades.db"), "trades.db 路径(只读)")
		section = flag.String("section", "okx_real", "config 密钥段(实盘=okx_real, 模拟=okx)")
		hours   = flag.Int("hours", 72, "对账窗口小时数(两侧按平仓时间过滤)")
		outDir  = flag.String("out", exeRelative("reports"), "报告输出目录")
		sample  = flag.String("sample", "", "离线模式: 从本地台账 JSON 解析(跳过 OKX API)")
		noWrite = flag.Bool("no-write", false, "只打印不写报告文件")
	)
	flag.Parse()

	since := time.Now().Add(-time.Duration(*hours) * time.Hour)

	// ① OKX 侧(真相源)
	var okxTrades []trade.OKXPosition
	if *sample != "" {
		raw, err := os.ReadFile(*sample)
		if err != nil {
			fatalf("读取样例文件失败 %s: %v\n  状态: 离线模式未使用网络", *sample, err)
		}
		ps, err := trade.ParseOKXPositions(raw)
		if err != nil {
			fatalf("解析样例台账失败 %s: %v", *sample, err)
		}
		okxTrades = trade.FilterOKXSince(ps, since)
		fmt.Printf("[来源] 本地台账样例 %s: 解析 %d 条, 窗口内 %d 条\n", *sample, len(ps), len(okxTrades))
	} else {
		api, err := trade.LoadOKXAPIFromConfig(*cfgPath, *section)
		if err != nil {
			fatalf("加载 OKX 密钥失败: %v", err)
		}
		fmt.Printf("[来源] OKX positions-history (section=%s, proxy=%s, UA=%s)\n", *section, api.ProxyURL, api.UserAgent)
		ps, err := api.FetchPositionsHistory()
		if err != nil {
			fatalf("拉取 OKX positions-history 失败(已重试3次): %v\n  状态排查: 网络/代理(127.0.0.1:7890)/User-Agent/密钥权限", err)
		}
		okxTrades = trade.FilterOKXSince(ps, since)
		fmt.Printf("[OKX] 分页拉全 %d 条平仓记录, 窗口内 %d 条\n", len(ps), len(okxTrades))
	}

	// ② trades.db 侧(只读)
	db, err := trade.NewTradeDB(*dbPath)
	if err != nil {
		fatalf("打开 trades.db 失败 %s: %v", *dbPath, err)
	}
	defer db.Close()
	dbTrades, err := db.LoadTradesForReconcile(since)
	if err != nil {
		fatalf("读取 trades.db 失败: %v", err)
	}
	fmt.Printf("[DB] %s 窗口内 %d 条成交记录\n\n", *dbPath, len(dbTrades))

	// ③ 对账
	rep := trade.Reconcile(okxTrades, dbTrades, trade.DefaultReconcileOptions())
	rep.Since = since
	fmt.Print(rep.Format())

	// ④ 报告落盘
	if !*noWrite {
		path, err := trade.WriteReconcileReport(*outDir, rep)
		if err != nil {
			fatalf("写报告失败: %v", err)
		}
		fmt.Printf("\n[报告] 已写入 %s\n", path)
	}
	if !rep.Clean() {
		fmt.Println("[结论] 存在差异(以上 4 类计数非零); 强平标记为信息性提示。")
	} else {
		fmt.Println("[结论] 对账通过, 无差异(强平标记除外)。")
	}
}

// exeRelative exe 目录优先(双击启动时 cwd 不可控), 与 config.json/trades.db 同源
func exeRelative(name string) string {
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return name
}

func fatalf(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, "[错误] "+format+"\n", args...)
	os.Exit(1)
}
