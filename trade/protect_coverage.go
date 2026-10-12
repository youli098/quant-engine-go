package trade

import (
	"math"
	"strings"
	"time"

	"quant-engine/okx"
)

// protect_coverage.go — 保护单覆盖校验 + 缺口自动补挂 [2026-10-12 W-USDT-SWAP 裸奔事故]。
//
// 事故回放: W 部分成交 1944/3834 张, 剩余限价单撤单 3 次全失败, 只留下一条 P0 告警
// 「补成交将无OCO保护,需人工核查」再无后续动作; 剩余 1890 张随后成交 → 交易所持仓
// 3834 张, 保护单只罩住 1944 张, 1890 张裸奔无止损, 拉到 -34.5% 靠 360min 超时兜底
// 才平, 多亏 ~$13。
//
// 修法(补缺不重写, 不动止损几何/ValidProtectAlgo/placeOCOWithPrice主路径/各gate):
//  1. 覆盖校验: 逐仓比对 交易所持仓张数(abs) vs 交易所侧保护单(OCO/SL, reduceOnly)
//     总张数 —— 张数口径必须以交易所为准, 本地 p.Size 在补成交场景就是事故里那份
//     过时小值(1944), 拿它比永远看不到缺口。缺口 > lotSz → 立即为缺口部分补挂同款
//     OCO(同一 SL/TP 触发价, 沿用 pos_stops/恢复几何, reduceOnly)。
//  2. 补挂幂等: 挂单前重查, 已有挂单中「同向+同触发价+张数≈缺口」的不重挂
//     (HasSameSidePriceOrder); 补挂失败按指数退避(5s起翻倍, ≤30s)在下一轮同步周期重试。
//  3. 撤单失败路径(部分成交撤剩余单 3 次全失败)从告警了事升级为: 后台持续重试撤单
//     (≤5次/退避) + 一旦发现被撤方成交张数变化立即触发覆盖校验补保护
//     (见 retryCancelAndGuard)。

const (
	// protectCoverageInterval 全量覆盖校验节流: 主循环 2s 一轮, 每轮全查太费私有令牌。
	protectCoverageInterval = 30 * time.Second
	// protectRetryMin / protectRetryMax 补挂失败的指数退避: 5s 起翻倍, 封顶 30s。
	protectRetryMin = 5 * time.Second
	protectRetryMax = 30 * time.Second
)

// ProtectCoverageGap 纯函数: 保护缺口 = 持仓张数 − 保护单覆盖张数。
// 向下对齐 lotSz(不足一手的零头是取整噪声, 不值得补挂), 永不为负。
// 事故口径: (3834, 1944, 1) → 1890; (3834, 3834, 1) → 0; (3834, 0, 1) → 3834。
func ProtectCoverageGap(posSz, protectSz, lotSz float64) float64 {
	posSz = math.Abs(posSz)
	if posSz <= 0 || protectSz >= posSz {
		return 0
	}
	gap := posSz - protectSz
	if lotSz > 0 {
		gap = math.Floor(gap/lotSz+1e-9) * lotSz
	}
	if gap <= 0 {
		return 0
	}
	return gap
}

// NeedProtectReplenish 缺口是否值得补挂: 必须超过一手(>lotSz), 零头噪声不动。
func NeedProtectReplenish(gap, lotSz float64) bool {
	return gap > lotSz
}

// ProtectCoverageSz 纯函数: 统计挂单里能为本仓提供 SL 侧保护的总张数。
//
// 计入口径(全部满足):
//   - ①方向 = 平掉本仓(空单保护 = buy, 多单 = sell) —— 与 ValidProtectAlgo ①同;
//   - ②sz 可解析且 > 0;
//   - ③SL/计划触发价距入场价 0.2%~30%(与 ValidProtectAlgo ③同带宽; 触发价离谱 =
//     孤儿旧单, 当它有保护 = 本仓照样裸奔);
//   - ④非显式 reduceOnly=false(引擎保护单全部 reduceOnly=true, 见 PlaceAlgoOrder)。
//
// 与 ValidProtectAlgo 的差别: 不做 ±25% 单张张数校验 —— 那是「整仓认领」口径;
// 覆盖口径按张数累加(1944+1890 两张各罩一段, 都算保护)。ValidProtectAlgo 本身不动。
func ProtectCoverageSz(rows []map[string]interface{}, posSide string, entryPx float64) float64 {
	wantSide := "sell"
	if posSide == "sell" {
		wantSide = "buy"
	}
	sum := 0.0
	for _, a := range rows {
		if strings.ToLower(algoStr(a, "side")) != wantSide {
			continue
		}
		sz, ok := algoFloat(a, "sz")
		if !ok || sz <= 0 {
			continue
		}
		if ro := algoStr(a, "reduceOnly"); ro != "" && strings.ToLower(ro) != "true" {
			continue
		}
		if entryPx > 0 {
			px, okPx := algoFloat(a, "slTriggerPx")
			if !okPx {
				px, okPx = algoFloat(a, "triggerPx") // PlaceTriggerOrder 的 trigger 单字段
			}
			if !okPx || px <= 0 {
				continue
			}
			dist := math.Abs(px-entryPx) / entryPx * 100
			if dist < protectAlgoSLMinPct || dist > protectAlgoSLMaxPct {
				continue
			}
		}
		sum += sz
	}
	return sum
}

// HasSameSidePriceOrder 纯函数(补挂幂等去重): 已有挂单里是否已存在
// 「同向 + 同触发价 + 张数≈gapSz」的补挂单 —— 有则不重挂。
//
// 张数必须参与比较: 补挂单按设计与原 OCO 同向同触发价(同一 SL/TP), 只看"同价同向"
// 会把缺口补挂永远挡死(原单本身就是同价同向); 张数≈缺口才说明"缺口这段已经补过了"
// —— 典型场景是 TOCTOU: 覆盖校验的查询快照还没看到并发链刚挂上的补挂单。
func HasSameSidePriceOrder(rows []map[string]interface{}, posSide string, slPx, gapSz, pxTol, szTol float64) bool {
	wantSide := "sell"
	if posSide == "sell" {
		wantSide = "buy"
	}
	for _, a := range rows {
		if strings.ToLower(algoStr(a, "side")) != wantSide {
			continue
		}
		px, ok := algoFloat(a, "slTriggerPx")
		if !ok {
			px, ok = algoFloat(a, "triggerPx")
		}
		if !ok || px <= 0 {
			continue
		}
		if math.Abs(px-slPx) > pxTol {
			continue
		}
		sz, ok := algoFloat(a, "sz")
		if ok && math.Abs(sz-gapSz) <= szTol {
			return true
		}
	}
	return false
}

// CheckProtectCoverage 覆盖校验节流入口(30s 一轮), 由 CheckNakedPositions 每轮带调。
// 主循环 2s 一轮, 全量校验每轮跑太费私有令牌; 30s 与持仓同步周期同频。
func (e *Executor) CheckProtectCoverage() {
	if e == nil || e.client == nil {
		return
	}
	e.protectCovMu.Lock()
	if time.Since(e.protectCovLast) < protectCoverageInterval {
		e.protectCovMu.Unlock()
		return
	}
	e.protectCovLast = time.Now()
	e.protectCovMu.Unlock()
	e.CheckProtectCoverageNow(nil)
}

// CheckProtectCoverageNow 立即对指定 symbols(nil = 全部本地持仓)做覆盖校验 + 缺口补挂。
// 查询失败/补挂失败一律不打扰主路径: 记日志 + 指数退避(≤30s)等下一轮。
func (e *Executor) CheckProtectCoverageNow(symbols []string) {
	if e == nil || e.client == nil {
		return
	}
	type covCand struct {
		sym, side string
		entry     float64
		sl, tp    float64
		filledAt  time.Time
	}
	// 锁内只收集候选(纯内存), 网络调用全在锁外。
	var cands []covCand
	e.mu.RLock()
	for sym, p := range e.positions {
		if p == nil || !p.Filled || p.Closing || p.OCOManaging {
			// OCOManaging: placeOCO 主链正在管理, 不跟它抢(锁外也不双挂)
			continue
		}
		if len(symbols) > 0 {
			hit := false
			for _, s := range symbols {
				if s == sym {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		filledAt := p.FilledAt
		if filledAt.IsZero() {
			filledAt = p.EntryTime
		}
		cands = append(cands, covCand{sym, p.Side, p.EntryPrice, p.StopLoss, p.TakeProfit, filledAt})
	}
	e.mu.RUnlock()
	if len(cands) == 0 {
		return
	}

	// 交易所持仓张数(一次查全部): 覆盖口径以交易所为准。
	positions, err := e.client.GetPositions("SWAP")
	if err != nil {
		logWarn("executor", "[补保护] 查OKX持仓失败, 本轮跳过(下轮重试): %v", err)
		return
	}
	exSzOf := make(map[string]float64, len(positions))
	for _, ps := range positions {
		sz := float64(ps.Pos)
		if sz == 0 {
			sz = ps.Size
		}
		if ps.Symbol != "" && sz != 0 {
			exSzOf[ps.Symbol] = sz
		}
	}

	for _, c := range cands {
		if time.Now().Before(e.protectRetryUntil(c.sym)) {
			continue // 补挂失败退避中(5s→30s), 到点自动重试
		}
		exSz, okEx := exSzOf[c.sym]
		if !okEx {
			continue // 交易所无仓(已平/幽灵记录): 同步清理路径管, 不归覆盖校验
		}
		posSz := math.Abs(exSz)
		// 方向以交易所符号为准(net 模式 pos<0 = 空单)
		side := c.side
		if exSz < 0 {
			side = "sell"
		} else {
			side = "buy"
		}
		rows, okRows := e.pendingProtectAlgoRows(c.sym)
		if !okRows {
			logWarn("executor", "[补保护] %s 查保护单失败/半份列表, 本轮跳过(下轮重试)", c.sym)
			continue
		}
		protectSz := ProtectCoverageSz(rows, side, c.entry)
		lotSz := e.lotSzOf(c.sym)
		gap := ProtectCoverageGap(posSz, protectSz, lotSz)
		if !NeedProtectReplenish(gap, lotSz) {
			e.clearProtectRetry(c.sym)
			continue // 覆盖完整(或零头噪声)
		}
		// 补挂几何: pos_stops 真实触发价优先 → 本地恢复几何 → 兄弟保护单触发价。
		// 全程只"取", 不重算不动铁律。
		sl, tp := c.sl, c.tp
		if s, t, ok := e.LoadPosStopsAt(c.sym, c.filledAt); ok {
			sl, tp = s, t
		}
		if sl <= 0 {
			for _, r := range rows {
				if px, ok := algoFloat(r, "slTriggerPx"); ok && px > 0 {
					sl = px
					tp, _ = algoFloat(r, "tpTriggerPx")
					break
				}
			}
		}
		if sl <= 0 {
			logError("executor", "[补保护] %s 缺口%.4g张但无可用SL几何(pos_stops/本地/挂单均缺), 跳过交看门狗", c.sym, gap)
			continue
		}
		logWarn("executor", "[补保护] %s 仓%.4g张 保护%.4g张 缺口%.4g张, 补挂同款OCO(SL=%.6g TP=%.6g)",
			c.sym, posSz, protectSz, gap, sl, tp)
		if _, ok := e.placeGapProtect(c.sym, side, gap, sl, tp); ok {
			e.clearProtectRetry(c.sym)
		} else {
			d := e.bumpProtectRetry(c.sym)
			logWarn("executor", "[补保护] %s 下次同步周期重试(指数退避%.0fs, ≤30s)", c.sym, d.Seconds())
		}
	}
}

// placeGapProtect 为缺口张数补挂同款 OCO/SL 单(同 SL/TP 触发价, reduceOnly)。
//
// 与 placeOCOWithPrice 的差别: 不走"认领旧单/撤孤儿"查重链 —— 那条链按「整仓保护」
// 口径会把已有 1944 张旧单认领成"缺口 1890 张已有保护"直接复用(reused), 缺口永远
// 补不上。这里只做补挂幂等: 挂单前重查, 已有「同向+同触发价+张数≈缺口」的不重挂。
//
// 触发价不动(铁律): 直接用调用方给的 pos_stops/恢复几何原值; 仅 TP 已越过市价时按
// 主路径同款降级(贴回市价内侧 0.1%, 仍不合法/取不到现价则只挂 SL)——SL 保护 >>
// 整单 51277 失败裸奔。返回 (algoId, ok): ok=true 且 algoId="" = 幂等跳过(已有人挂)。
func (e *Executor) placeGapProtect(symbol, direction string, gap, sl, tp float64) (string, bool) {
	if gap <= 0 || sl <= 0 {
		return "", false
	}
	unlock := e.lockOCOPlace(symbol)
	defer unlock()

	lotSz := e.lotSzOf(symbol)
	tickSz := e.tickSzOf(symbol)
	side := "sell"
	if direction == "sell" {
		side = "buy"
	}
	// 幂等查重(挂单前重查): 覆盖校验的查询快照与挂单之间隔着网络往返,
	// 并发链(撤单兜底/看门狗/上一轮补挂)可能已把缺口单挂上。
	rows, ok := e.pendingProtectAlgoRows(symbol)
	if !ok {
		logWarn("executor", "[补保护] %s 挂前查重失败/半份列表, 本轮不挂防双挂(下轮重试)", symbol)
		return "", false
	}
	pxTol := math.Max(tickSz, sl*1e-8)
	if HasSameSidePriceOrder(rows, direction, sl, gap, pxTol, math.Max(lotSz, gap*1e-9)) {
		logInfo("executor", "[补保护] %s 已有同价同向补挂单(缺口%.4g张), 不重挂", symbol, gap)
		return "", true
	}

	mkt := 0.0
	if curPx, tErr := e.client.GetTickerPrice(symbol); tErr == nil && curPx > 0 {
		mkt = curPx
	}
	tpAdj := tp
	if tpAdj > 0 {
		if mkt <= 0 {
			logWarn("executor", "[补保护] %s 取不到现价, 放弃TP只挂SL(防51277整单失败)", symbol)
			tpAdj = 0
		} else if direction == "sell" && tpAdj >= mkt {
			tpAdj = mkt * 0.999
			if tpAdj >= mkt {
				tpAdj = 0
			}
		} else if direction == "buy" && tpAdj <= mkt {
			tpAdj = mkt * 1.001
			if tpAdj <= mkt {
				tpAdj = 0
			}
		}
	}
	szStr := formatSize(gap, lotSz)
	slStr := formatPriceTickSz(sl, tickSz)
	var result *okx.AlgoOrderResult
	var err error
	if tpAdj > 0 {
		tpStr := formatPriceTickSz(tpAdj, tickSz)
		result, err = e.client.PlaceAlgoOrder(symbol, side, "", szStr, tpStr, tpLimitPx(tpAdj, tickSz), slStr, slOrdPxMarket)
	} else {
		result, err = e.client.PlaceTriggerOrder(symbol, side, "", szStr, slStr, slOrdPxMarket)
	}
	if err != nil {
		logError("executor", "[补保护] %s 补挂失败: %v", symbol, err)
		return "", false
	}
	logWarn("executor", "[补保护] %s 缺口%.4g张 → 补挂OCO(algoId=%s) SL=%s TP=%s",
		symbol, gap, result.AlgoID, formatPrice(sl), formatPrice(tpAdj))
	return result.AlgoID, true
}

// retryCancelAndGuard [2026-10-12 W-USDT-SWAP 裸奔事故] 部分成交后剩余限价单撤单失败
// 的后台兜底。旧逻辑撤 3 次全失败只打 P0 告警了事(W 事故: 剩余 1890 张后来成交,
// 裸奔到 -34.5% 才被 360min 超时兜底平掉):
//   - ① 后台继续重试撤单, 最多 5 次, 指数退避(2s 起翻倍, 封顶 30s;
//     cancelRetryBaseDur 测试可注入小值);
//   - ② 每轮先查 GetOrderState: 被撤方成交张数变化(accFillSz 增加/已成交) → 立即触发
//     保护覆盖校验(补保护)为新增缺口补挂同款 OCO —— 补成交永远在 fills 匹配的 60s
//     盲区外, 只有订单自身 accFillSz 能看见它;
//   - ③ 单子已终态(filled/canceled)即停; 5 次撤单全失败 → 升级告警 + 最终补一次
//     覆盖校验兜底(缺口会被自动补保护, 不再依赖人工核查)。
func (e *Executor) retryCancelAndGuard(symbol, ordID string, baseFill float64) {
	defer func() {
		if r := recover(); r != nil {
			logError("executor", "[补保护] %s 撤单兜底panic: %v", symbol, r)
		}
	}()
	backoff := e.cancelRetryBase()
	const maxAttempts = 5
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		time.Sleep(backoff)
		if state, accFill, _, err := e.client.GetOrderState(symbol, ordID); err == nil {
			grown := accFill > baseFill
			if grown {
				logWarn("executor", "[部分成交] %s 剩余限价单又成交 %.4g→%.4g张(盲区补成交), 立即触发覆盖校验补保护",
					symbol, baseFill, accFill)
				baseFill = accFill
			}
			if state == "filled" || state == "canceled" {
				if state == "filled" {
					logWarn("executor", "[部分成交] %s 剩余限价单已全部成交(累计%.4g张), 立即触发覆盖校验补保护", symbol, accFill)
					e.CheckProtectCoverageNow([]string{symbol})
				} else {
					logInfo("executor", "[部分成交] %s 剩余限价单已撤销(%s), 撤单兜底结束", symbol, state)
				}
				return
			}
			if grown {
				e.CheckProtectCoverageNow([]string{symbol})
			}
		}
		if _, cerr := e.client.CancelOrder(symbol, ordID); cerr == nil {
			logWarn("executor", "[部分成交] %s 后台重试撤单成功(第%d次), 剩余限价单已撤", symbol, attempt)
			return
		}
		logWarn("executor", "[部分成交] %s 后台撤单第%d次仍失败, 继续退避重试(≤%d次)", symbol, attempt, maxAttempts)
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
	logError("executor", "[P0告警] %s 剩余限价单后台撤单%d次全失败, 补成交风险仍在 → 最终触发覆盖校验兜底(缺口将自动补保护)", symbol, maxAttempts)
	e.CheckProtectCoverageNow([]string{symbol})
}

// cancelRetryBase 撤单兜底退避基数: 生产 2s; 测试注入 cancelRetryBaseDur 小值避免慢测。
func (e *Executor) cancelRetryBase() time.Duration {
	e.protectCovMu.Lock()
	defer e.protectCovMu.Unlock()
	if e.cancelRetryBaseDur > 0 {
		return e.cancelRetryBaseDur
	}
	return 2 * time.Second
}

// protectRetryUntil 补挂失败退避的放行时刻(零值 = 立即可试)。
func (e *Executor) protectRetryUntil(sym string) time.Time {
	e.protectCovMu.Lock()
	defer e.protectCovMu.Unlock()
	return e.protectRetryAt[sym]
}

// bumpProtectRetry 累计一次补挂失败: 指数退避 5s 起翻倍, 封顶 30s, 返回本次退避时长。
func (e *Executor) bumpProtectRetry(sym string) time.Duration {
	e.protectCovMu.Lock()
	defer e.protectCovMu.Unlock()
	if e.protectRetryAt == nil {
		e.protectRetryAt = make(map[string]time.Time)
	}
	if e.protectRetryDur == nil {
		e.protectRetryDur = make(map[string]time.Duration)
	}
	d := e.protectRetryDur[sym] * 2
	if d < protectRetryMin {
		d = protectRetryMin
	}
	if d > protectRetryMax {
		d = protectRetryMax
	}
	e.protectRetryDur[sym] = d
	e.protectRetryAt[sym] = time.Now().Add(d)
	return d
}

// clearProtectRetry 覆盖恢复完整/补挂成功后清退避状态(下次立即可试)。
func (e *Executor) clearProtectRetry(sym string) {
	e.protectCovMu.Lock()
	defer e.protectCovMu.Unlock()
	delete(e.protectRetryAt, sym)
	delete(e.protectRetryDur, sym)
}
