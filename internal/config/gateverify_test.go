package config

import (
	"encoding/json"
	"os"
	"testing"
)

func TestFlexGatesLiveFile(t *testing.T) {
	b, err := os.ReadFile("../../configs/config.flex.json")
	if err != nil {
		t.Fatal(err)
	}
	var f Flex
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	rc := f.Risk()
	t.Logf("ChaseShort=%v ChaseShortPct=%.1f", rc.ChaseShort, rc.ChaseShortPct)
	t.Logf("BtcUpPauseShort=%v LossCooldown=%v", rc.BtcUpPauseShort, rc.LossCooldown)
	t.Logf("BtcDayLongOn=%v MaxLongPos=%d", rc.BtcDayLongOn, rc.MaxLongPos)
	if !rc.ChaseShort || rc.ChaseShortPct != 25 {
		t.Fatalf("chase门未生效(10-24重扫最优25): on=%v pct=%.1f", rc.ChaseShort, rc.ChaseShortPct)
	}
	// [2026-11-07 加密夜开] 只解除加密侧宵禁: us_open_block 三键清空 = 加密币 23:00-06:00 可开。
	//   美股币夜间仍由 us_open_stock_block(20:00-07:00/周末 00:00-24:00) 关死; night_mom24 3% 保留。
	//   (旧钉 23:00-06:00 三键 = 加密侧全夜禁, 11-07 用户拍板解除; 依据见 docs/parameters.md us_open_block 行)
	// [2026-12-03 撤闸] us_open_block 清空 = 21:00-23:00 禁开撤销。
	//   依据(1m/老包3621/5seeds/HOLD1080/s1开/全对齐生产): 禁21-23 期末158,536/最低权益422.9/MDD−27.0%
	//   → 撤闸 期末199,814/最低权益446.2/MDD−27.0%(期末+26%/最低权益+5.5%/MDD持平);
	//   拆开单禁21点−15%、单禁22点−5%。12-01 上闸依据(5m逐小时 21/22 负收益, 3年−0.5%噪声内)
	//   在 HOLD 720→1080 后失效 —— 21-22 点开的单持仓跨夜、吃到隔夜段。
	//   (旧钉 "21:00-23:00" = 12-01 美盘开盘点火闸, 12-03 撤销)
	if rc.UsOpenBlock != "" {
		t.Fatalf("21-23禁开应已撤销(12-03, 应为空): %q", rc.UsOpenBlock)
	}
	if rc.UsOpenBlockSummer != "" || rc.UsOpenBlockWinter != "" || rc.UsOpenBlockWeekend != "" {
		t.Fatalf("加密侧宵禁应已解除(11-07 三键全空): %q %q %q", rc.UsOpenBlockSummer, rc.UsOpenBlockWinter, rc.UsOpenBlockWeekend)
	}
	// [2026-12-06 美股代币全关] 23/5 隔夜盘上线前夜关闭美股代币(三窗全 00:00-24:00)。
	//   依据(12-06 实盘核查): 股票腿实盘 43 笔 -53.15U(每笔 -0.28%) vs 加密 158 笔 -203.26U(-0.32%)
	//   = 无超额; 周一 10:00 起隔夜盘(10:00-17:00 北京)从死盘变活盘, 模型未见过; 且每日 09:00-10:00
	//   暂停窗落在原放行区; 美股代币信号量大(近三天 200+), 会与加密抢保证金(余额仅够 ~4 仓)。
	//   撤销方式: 三键改回 "20:00-07:00"(见 .bak_before_stockoff_1206)。
	if rc.UsOpenStockBlock != "00:00-24:00" {
		t.Fatalf("美股代币应全天禁开(12-06 关闭): %q", rc.UsOpenStockBlock)
	}
	if rc.UsOpenStockBlockSummer != "00:00-24:00" {
		t.Fatalf("美股币夏令窗应全天禁(12-06): %q", rc.UsOpenStockBlockSummer)
	}
	if rc.UsOpenStockBlockWinter != "00:00-24:00" {
		t.Fatalf("美股币冬令窗应全天禁(12-06): %q", rc.UsOpenStockBlockWinter)
	}
	if rc.UsOpenStockBlockWeekend != "00:00-24:00" {
		t.Fatalf("美股币周末全禁未生效: %q", rc.UsOpenStockBlockWeekend)
	}
	if rc.StockPanicBreadthPct != 0.7 {
		t.Fatalf("灾难闸带拒上沿未生效: %.2f", rc.StockPanicBreadthPct)
	}
	// [2026-10-19 灾难闸重判改带拒] 只禁(0.6,0.7]毒带, 两头放行(60-70%两臂皆负=真毒带)
	if rc.StockPanicBreadthLowPct != 0.6 {
		t.Fatalf("灾难闸带拒下沿未生效: %.2f", rc.StockPanicBreadthLowPct)
	}
	if rc.NightMom24Pct != 3.0 || rc.NightMom24Hours != "23:00-06:00" {
		t.Fatalf("night_mom24未生效: %q %.1f", rc.NightMom24Hours, rc.NightMom24Pct)
	}
	if rc.ShortTopProxPct != 0.01 {
		t.Fatalf("贴顶禁空未生效: %.3f", rc.ShortTopProxPct)
	}
	// [2026-10-15 日亏熔断上线] 用户批准"全上": 30%(2年回测扫描30%误伤0/净+32U), 钉子随批准态更新
	if rc.DailyLossHaltPct != 30.0 {
		t.Fatalf("日亏熔断未生效(应30%%): %.1f", rc.DailyLossHaltPct)
	}
	// [2026-10-15 动态空闸] 滚动战绩转负→空单并发收至2(2年回测 26sumF +599→+940%)
	// [2026-10-19 用户拍板关闭] short_dyn_on=false(commit a3f009a, 信号断层期拦截过量), 钉子随批准态更新
	if rc.ShortDynOn || rc.ShortDynCap != 2 || rc.ShortDynWindow != 10 {
		t.Fatalf("动态空闸状态与批准态不符(应off/cap=2/window=10): on=%v cap=%d window=%d", rc.ShortDynOn, rc.ShortDynCap, rc.ShortDynWindow)
	}
	if !rc.LongStockBlock {
		t.Fatal("多单禁美股闸未生效(gates.long_stock_block 应为 true)")
	}
	// [10-24 包A落地] btc闸有意关闭(回测关掉+9%), 改为与 flex 配置一致断言(防tag错配)
	if rc.BtcUpPauseShort != f.Gates.BtcUpPauseOn {
		t.Fatalf("btc_up_pause门与配置不符: 配置=%v 解码=%v", f.Gates.BtcUpPauseOn, rc.BtcUpPauseShort)
	}
	if !rc.LossCooldown {
		t.Fatal("loss_cooldown门未生效")
	}
}
