package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// [幂等键基建+闸边界+陈旧项入档 2026-10-21] deploy_check 加钉 / docs 入档 的守卫测试。
//
// 对旧实现会红: 旧 deploy_check.py 的 REGISTRY 没有 PlaceOrderIOCWithID / GetOrderByClOrdID /
// inHours a==b 三颗钉, 旧 docs/parameters.md §3 没有陈旧项说明 —— 下面的字符串断言在
// 旧文件上直接失败。运行态复核(FAIL=0 且 PASS≥138)在 python 可用时执行。

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// 测试运行在 scripts/ 下
	return filepath.Dir(wd)
}

func TestDeployCheckPins_新钉在REGISTRY中(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "deploy_check.py"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, pin := range []string{
		`func \(c \*Client\) PlaceOrderIOCWithID`, // 开盘单可注入clOrdID
		`func \(c \*Client\) GetOrderByClOrdID`,   // 查实三态
		`func IsDupClOrdID\(err error\) bool`,     // 幂等去重分类
		`if a == b \{\s*return false, false`,      // inHours a==b fail-closed
		`champion_note 内文 tp16/TP12 是过时口径`,        // docs 陈旧项①
		`镜像断裂`,                                                                 // docs 陈旧项②
		`func TrailArmForScore`,                                                // [11-07 p分层] 逻辑唯一出处
		`if pos\.TrailArmPct > 0`,                                              // [11-07 p分层] trailStep 本仓档覆盖
		`risk.TRAIL_P_SPLIT=0.32`,                                              // [11-07 p分层] 阈值钉
		`gates.short_pump_mom24_pct=45.0`,                                      // [11-07] 拉盘闸改回45钉
		`risk.ATR_MIN_STOCK=0.2`,                                               // [11-12] 美股代币独立 ATR 地板
		`risk\.IsStockToken\(c\.symbol\)`,                                      // [11-12] ATR 分币类接线
		`MaxCorrelation:\s+0\.85,`,                                             // [11-12] 相关性闸 0.70->0.85
		`e\.trailStep\(pos, trailPx\)`,                                         // [11-19] TRAIL 价源=WS last
		`pos\.Side == "buy" && px <= pos\.StopLoss`,                            // [11-19] 止损判定仍用 markPx
		`e\.checkPositionPriceEx\(&posCopy, md\.Price, trailPx, trailPx\)`,     // [11-19] 三价接线
		`func \(e \*Executor\) SaveTrailState`,                                 // [11-20] 实盘TRAIL落盘
		`func \(e \*Executor\) LoadTrailState`,                                 // [11-20] 实盘TRAIL读回
		`TrailBest:\s+trailBest`,                                               // [11-20] 恢复仓接线
		`rec\.TrailBest, rec\.TrailArmed, rec\.TrailArmPct = old\.`,            // [11-20] 覆盖时继承
		`e\.executor\.SaveTrailState\(pos\.Symbol, best, armed, tArm\)`,         // [11-20/11-29] trailStep 落盘(armed 透传)
		`var btcUpPausePctHard = 2\.0`,                             // [11-29 P2] 回测阈值具名
		`TRAIL峰值交叉校验`,                                             // [11-29 P3-2] 峰值交叉校验
		`ExtremesInit`,                                                 // [11-29 P3-3] 首值起算
		`func \(e \*Executor\) SaveHighestPnl`,                                 // [11-20] 最高浮盈落盘
		`func \(e \*Executor\) LoadHighestPnl`,                                 // [11-20] 最高浮盈读回
		`highestPnl, highOK := e\.LoadHighestPnl`,                              // [11-20] 恢复仓接线
		`priceStr\(posCopy\.EntryPrice\), priceStr\(trailPx\)`,                 // [11-20] 监控行 last 口径
		`highNew-pos\.HighestPnl >= 0\.1`,                                      // [11-20] 节流 0.1pp
		`func maxDevRefPx`,                                                     // [11-20] 偏离闸基准纯函数
		`func devFromRefPx`,                                                    // [11-20] 不利偏离纯函数
		`maxDevRefPx\(sig\.RefPx, currentPrice, os\.Getenv\("MAX_DEV_REF"\)\)`, // [11-20] 接线+回退开关
		`func peakStatePath`,                                                   // [11-20] 峰值落盘路径
		`e\.restorePeak\(\)`,                                                   // [11-20] 启动恢复
		`maybePersistPeak\(peakNew, now\)`,                                   // [11-20/11-25] 峰值节流落盘入口
		`savePeakState\(peak, now\)`,                                         // [11-25] 衰减后落盘(旧 currentEq,resetAt 已废)
		`func decayPeak`,                                                      // [11-25] 峰值连续衰减纯函数
		`func updatePeak`,                                                     // [11-25] 衰减+与当前权益取大
		`func \(e \*Engine\) sigVolBurst`,                                     // [11-25 观测] 成交量倍数纯函数
		`e\.volTag\(c\.sig\.Symbol\)`,                                            // [11-25 观测] 信号/下单行带 vol
		`func brakeStatusOf`,                                                  // [11-25 修] 刹车状态纯函数
		`func \(e \*Engine\) ShadowBrakeStatus`,                         // [11-25 修] 影子自己的刹车
		`"brake": e\.ShadowBrakeStatus\(`,                                 // [11-25 修] API shadow 块带 brake
		`func \(e \*Executor\) ShadowForceCloseTimeout`,                   // [11-25 修] 影子超时第二驱动点
		`e\.executor\.ShadowForceCloseTimeout\(\&spCopy, smd\.Price\)`, // [11-25 修] WS 循环接线
	} {
		if !strings.Contains(src, pin) {
			t.Fatalf("deploy_check.py REGISTRY 缺钉(旧脚本=红): %s", pin)
		}
	}
}

func TestDocsParameters_陈旧项已入档且pack未动(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "docs", "parameters.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	for _, needle := range []string{
		"champion_note 内文 tp16/TP12 是过时口径",
		"以字段值 12/36 为准",
		"镜像断裂",
		"启用前必须先对齐两侧",
	} {
		if !strings.Contains(doc, needle) {
			t.Fatalf("docs/parameters.md 缺陈旧项入档文本(旧文档=红): %s", needle)
		}
	}
	// pack 文件本身不得被改(champion_note 陈旧只入档): mtf7b 的 champion_note 仍是原文
	packRaw, err := os.ReadFile(filepath.Join(root, "model_pack_mtf7b.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(packRaw), "exp179") {
		t.Fatal("model_pack_mtf7b.json champion_note 原文被改动(铁律: 只入档 docs, 不改 pack)")
	}
}

// 运行态复核: python 可用时跑全量 deploy_check, FAIL=0 且 PASS 数不低于 138。
func TestDeployCheck_运行全绿PASS数不低于138(t *testing.T) {
	root := repoRoot(t)
	py, err := exec.LookPath("python")
	if err != nil {
		py, err = exec.LookPath("py")
		if err != nil {
			t.Skip("python 不可用, 跳过运行态复核(静态钉断言仍在)")
		}
	}
	cmd := exec.Command(py, filepath.Join(root, "scripts", "deploy_check.py"))
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	text := string(out)
	m := regexp.MustCompile(`OVERALL: [^\n]*\(PASS=(\d+) WARN=(\d+) FAIL=(\d+)`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("deploy_check 输出无 OVERALL 行(exit err=%v): %s", err, tail(text))
	}
	if m[3] != "0" {
		t.Fatalf("deploy_check 必须 FAIL=0, 实际 FAIL=%s: %s", m[3], tail(text))
	}
	pass, _ := strconv.Atoi(m[1])
	if pass < 138 {
		t.Fatalf("deploy_check PASS=%d, 不低于 138(基线138+新增钉)", pass)
	}
}

func tail(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > 25 {
		lines = lines[len(lines)-25:]
	}
	return strings.Join(lines, "\n")
}
