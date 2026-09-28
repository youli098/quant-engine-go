package engine

// [2026-09-07] CS Universe 全市场1H刷新 —— 修复 CS 截面排名 universe 与训练端不一致
//
// 背景: Python 训练端 feat_zero 的 CS/CTX 特征(init_cross)用 CACHE_1H 全部410币做
// 截面排名; 实盘此前只把扫描池(~108币)的1H喂给 signal.UpdateUniverse1H,
// 排名分母错位 → 同一币的百分位语义完全不同 → 模型概率上尾被压平
// (回测 conf max 0.742 vs 实盘 0.523, 空头信号 9/6 起归零)。
//
// 方案: 独立 goroutine 每小时拉 cs_universe.json 名单内全部币的 1H K线(限流),
// 喂给 signal.UpdateUniverse1H。交易扫描池/下单逻辑零改动, 只修 CS 排名参照系。
// 名单导自 scripts/.cache_1H_60d.json (训练 universe), 与训练严格同源。
// 注意: UpdateUniverse1H 为累加语义, cs1H 终态 = 扫描池 ∪ 名单, 与训练端 410 基本一致。

import (
	"encoding/json"
	"fmt"
	"os"
	"quant-engine/okx"
	"quant-engine/signal"
	"sync/atomic"
	"time"
)

const csUniverseFile = "cs_universe.json"

var _csRefreshing int32

// StartCSUniverseRefresher 引擎启动时调用一次: 立即刷一轮, 之后每小时刷新。
// 名单缺失/为空时只打警告并跳过, CS 退回扫描池旧口径(不阻塞启动)。
func (e *Engine) StartCSUniverseRefresher() {
	syms, err := loadCSUniverse()
	if err != nil { // [非关键] degrade
		logError("cs-universe", "[CS-Universe] 名单加载失败(%v), CS排名继续用扫描池(旧口径)", err)
		return
	}
	logInfo("cs-universe", "[CS-Universe] 启动: %d 币(与训练端 init_cross 同源), 每小时刷新, 首轮约%.0f秒",
		len(syms), float64(len(syms))*0.15)
	go func() {
		// [加速] 延迟启动: CS-Universe 要拉 410 币 1H(历史耗时 5~15 分钟),
		// 与 5m/1H 刷新抢公开令牌会把基础缓存饿死。先让 5m/1H 跑完。
		time.Sleep(3 * time.Minute)
		e.refreshCSUniverse(syms) // 延迟后刷一轮
		t := time.NewTicker(1 * time.Hour)
		for range t.C {
			e.refreshCSUniverse(syms)
		}
	}()
}

func loadCSUniverse() ([]string, error) {
	raw, err := os.ReadFile(csUniverseFile)
	if err != nil { // [非关键] degrade
		return nil, err
	}
	var f struct {
		Universe []string `json:"universe"`
	}
	if err := json.Unmarshal(raw, &f); err != nil { // [非关键] degrade
		return nil, err
	}
	if len(f.Universe) == 0 {
		return nil, fmt.Errorf("名单为空")
	}
	return f.Universe, nil
}

func (e *Engine) refreshCSUniverse(syms []string) {
	if !atomic.CompareAndSwapInt32(&_csRefreshing, 0, 1) {
		return
	}
	defer atomic.StoreInt32(&_csRefreshing, 0)
	t0 := time.Now()
	// [2026-09-25 2-2] 先清停更币再喂。cs1H 是累加语义，退市/停止刷新的币会
	//   永远留在池里拿旧 bar 参与排名（分母被虚高的同时排名还是错的）。
	//   按"最后一根 1H bar 是否早于 48h 前"清，与"谁喂进来的"无关，
	//   不会破坏 扫描池 ∪ CS名单 的并集契约。
	if dropped := signal.PurgeStaleUniverse1H(time.Now().Add(-48 * time.Hour).UnixMilli()); dropped > 0 {
		logInfo("cs-universe", "[CS-Universe] 清理停更币 %d 个(最后1H bar 早于48h前)，排名池已收缩", dropped)
	}
	temp := make(map[string][]okx.Candle, len(syms))
	okN := 0
	for _, sym := range syms {
		// [2026-09-25 2-2] 30 → 200 根。30 根刚好够 ensureTables 的 j>=24，
		//   一点余量都没有：只要本轮刷新晚了一个小时（限流/重启），j 就会掉到
		//   24 以下，该币的 r24 直接缺失、只能拿池中位填 —— 截面质量无声退化。
		//   200 根仍是单页请求(≤300)，不增加任何请求数，纯粹买余量。
		cs, err := e.client.GetCandles(sym, "1H", 200)
		if err == nil && len(cs) >= 25 {
			temp[sym] = cs
			okN++
		}
		time.Sleep(150 * time.Millisecond) // OKX 公共接口限流保护 ~6.7req/s
	}
	if len(temp) > 0 {
		signal.UpdateUniverse1H(temp)
		// [2026-09-16] 同步喂等权市场指数(空单门控). 原先只靠 evaluateML 内 Feed,
		// 满仓/重启后 scanCycle 提前 return → 指数饿死 → GateValue=NaN → 空单静默全挡.
		// CS universe 与训练端同源、覆盖最全, 是独立 Feed 的最佳数据源.
		if e.strategyRouter != nil {
			for sym, cs := range temp {
				e.strategyRouter.FeedMarketIndex(sym, cs)
			}
			logInfo("cs-universe", "[市场指数] CS-Universe 批量喂入完成, 覆盖=%s", e.strategyRouter.MarketIndexDebug())
		}
		// [2026-09-25 2-2] 把"排名池到底有多少币"打出来。
		//   csReadyMinUniverse 已提到 390，池子不够时旧口径只会每 2 分钟打一条
		//   "universe未就绪"，看不到实际 n —— 排障时无从判断是拉不到还是被清理了。
		st := signal.CSUniverseSnapshot(time.Now().UnixMilli())
		logInfo("cs-universe", "[CS-Universe] 刷新完成: %d/%d 币, 耗时%.0fs; 排名池 n=%d (就绪闸 %d, ready=%v)",
			okN, len(syms), time.Since(t0).Seconds(), st.UniverseN, signal.CSReadyMinUniverse(), st.Ready)
	} else {
		logError("cs-universe", "[CS-Universe] 刷新失败: 0/%d 币, 保留旧表", len(syms))
	}
}
