package sim

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"quant-engine/internal/risk"
)

// TestSimBtcUpPauseThresholdAligned [2026-11-29 P2] 回测预过滤的 BTC 涨幅阈值必须与生产一致。
//
// 背景: Run() 里的 btcPause 预过滤与 risk.btcUpPauseShortGate 是同一道闸的两份实现
// (公式完全相同), 但回测侧写死阈值、生产侧读 config gates.btc_up_pause_pct。
// 2026-11-11 的取舍说明(见 sim.go Run 内注释)是「保留预过滤但阈值脱钩」——
// 一旦有人改配置, 回测结论会静默失真, 且没有任何报错。
//
// 本测试把「脱钩」变成「一改就红」: 三处(回测常量 / risk 默认值 / 生产 config.json)
// 任意两处不等就失败。
func TestSimBtcUpPauseThresholdAligned(t *testing.T) {
	def := risk.Default()

	if math.Abs(btcUpPausePctHard-def.BtcUpPausePct) > 1e-9 {
		t.Fatalf("回测预过滤阈值 %.4f 与 risk.Default().BtcUpPausePct %.4f 不一致 —— "+
			"回测/生产闸门口径脱钩, 回测结论会静默失真", btcUpPausePctHard, def.BtcUpPausePct)
	}

	if !def.BtcUpPauseShort {
		t.Fatalf("risk.Default().BtcUpPauseShort=false, 但回测预过滤恒开 —— 两侧开关也必须一致")
	}

	// 生产 config.json 的 gates.btc_up_pause_pct(存在才校验: 单测环境可能没有该文件)
	root := filepath.Clean(filepath.Join("..", ".."))
	for _, name := range []string{"config.json", filepath.Join("configs", "config.flex.json")} {
		p := filepath.Join(root, name)
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var c struct {
			Gates map[string]float64 `json:"gates"`
			Risk  map[string]float64 `json:"risk"`
		}
		if json.Unmarshal(raw, &c) != nil {
			continue
		}
		for src, tbl := range map[string]map[string]float64{"gates": c.Gates, "risk": c.Risk} {
			for _, key := range []string{"btc_up_pause_pct", "BTC_UP_PAUSE_PCT"} {
				if v, ok := tbl[key]; ok {
					if math.Abs(v-btcUpPausePctHard) > 1e-9 {
						t.Fatalf("%s 的 %s=%g 与回测常量 %g 不一致 —— 改配置必须同步改 sim.btcUpPausePctHard",
							name+"("+src+")", key, v, btcUpPausePctHard)
					}
					t.Logf("已核对 %s(%s).%s = %g, 与回测常量一致", name, src, key, v)
				}
			}
		}
	}
}
