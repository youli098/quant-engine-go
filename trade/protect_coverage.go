package trade

import (
	"math"
	"strings"
	"time"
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

// ProtectMergePlan [2026-10-15 合并式保护] 纯函数: 保护单收敛决策 ——
// 「一个仓位永远一副全仓 OCO」(用户 10-11 W 事故夜定规: 当晚两张 1509+1015 手动
// 合并成一张 2524 全额; 10-12 自动化防线误实现成补挂第二张, 本函数根治)。
// 三态幂等(任何状态跑一轮后 = 恰好一副全仓):
//
//	① 已有一副 sz≈posSz 且无多余 → 都不动(needPlace=false, drops 空);
//	② 已有全仓副 + 多余副(补挂残留/合并撤单失败) → 只撤多余(keep=全仓副);
//	③ 无全仓副(几张凑或单张偏小, 如 17400+340 vs 17738) → 挂一副全仓 + 撤全部旧副。
//
// 计入口径与 ProtectCoverageSz 完全一致(方向平本仓/sz>0/非显式 reduceOnly=false/
// SL 触发价在入场 0.2%~30% 带宽内): 带宽外的孤儿单不算保护也不动它(认领/撤孤儿链管),
// 避免"孤儿占着 keep 名额 → 覆盖却算 0 → 每轮空转"的死循环。
func ProtectMergePlan(rows []map[string]interface{}, posSide string, entryPx, posSz, lotSz float64) (needPlace bool, keepAlgoID string, dropAlgoIDs []string) {
	wantSide := "sell"
	if posSide == "sell" {
		wantSide = "buy"
	}
	posSz = math.Abs(posSz)
	szTol := math.Max(lotSz, posSz*1e-6)
	type protEnt struct {
		id string
		sz float64
	}
	var prots []protEnt
	for _, a := range rows {
		sz, ok := validProtectRow(a, wantSide, entryPx)
		if !ok {
			continue
		}
		prots = append(prots, protEnt{algoStr(a, "algoId"), sz})
	}
	// ①②: 有全仓副 → 保留它, 撤其余。判据: 下限=仓-一手零头(成交/取整零头不算缺口),
	// 上限=1.25×仓(对齐 ValidProtectAlgo ±25% 哲学; 再大=陈旧大单, 换成精确全仓)。
	// 超覆盖单(reduceOnly)触发不超平, 留着安全, 不为零头换单。
	for _, p := range prots {
		if p.sz >= posSz-szTol && p.sz <= posSz*1.25 {
			for _, q := range prots {
				if q.id != p.id {
					dropAlgoIDs = append(dropAlgoIDs, q.id)
				}
			}
			return false, p.id, dropAlgoIDs
		}
	}
	// ③: 无全仓副 → 挂新全仓 + 撤全部旧副
	for _, q := range prots {
		dropAlgoIDs = append(dropAlgoIDs, q.id)
	}
	return true, "", dropAlgoIDs
}

// validProtectRow 保护单口径的公共判定(ProtectCoverageSz/ProtectMergePlan 同源):
// 返回 (sz, true) = 这张算本仓保护。criteria ①~④ 见 ProtectCoverageSz 文档。
func validProtectRow(a map[string]interface{}, wantSide string, entryPx float64) (float64, bool) {
	if strings.ToLower(algoStr(a, "side")) != wantSide {
		return 0, false
	}
	sz, ok := algoFloat(a, "sz")
	if !ok || sz <= 0 {
		return 0, false
	}
	if ro := algoStr(a, "reduceOnly"); ro != "" && strings.ToLower(ro) != "true" {
		return 0, false
	}
	if entryPx > 0 {
		px, okPx := algoFloat(a, "slTriggerPx")
		if !okPx {
			px, okPx = algoFloat(a, "triggerPx")
		}
		if !okPx || px <= 0 {
			return 0, false
		}
		dist := math.Abs(px-entryPx) / entryPx * 100
		if dist < protectAlgoSLMinPct || dist > protectAlgoSLMaxPct {
			return 0, false
		}
	}
	return sz, true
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
	// [2026-10-26 纯影子] 观察模式: 补挂保护单 = 真实下 algo 单, 一律不做
	if observeOnly.Load() {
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
		lotSz := e.lotSzOf(c.sym)
		// [2026-10-15 合并式] 一个仓位永远一副全仓 OCO(用户 10-11 定规)。
		// 三态: 不动 / 只撤多余副 / 挂一副全仓+撤全部旧副; 先挂新后撤旧 = 零裸奔窗口。
		needPlace, keepID, dropIDs := ProtectMergePlan(rows, side, c.entry, posSz, lotSz)
		if !needPlace && len(dropIDs) == 0 {
			e.clearProtectRetry(c.sym)
			continue // 已是一副全仓, 幂等
		}
		if !needPlace {
			// ②已有全仓副, 只撤多余(补挂残留/上次合并撤单失败)
			logWarn("executor", "[补保护] %s 保护%d副非一副(全仓副%s在), 撤多余%d副", c.sym, len(dropIDs)+1, keepID[:min(8, len(keepID))], len(dropIDs))
			e.dropProtectOrders(c.sym, dropIDs)
			e.clearProtectRetry(c.sym)
			continue
		}
		// ③挂一副全仓 + 撤全部旧副。几何: pos_stops 真实触发价优先 → 本地恢复几何 → 兄弟保护单触发价。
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
			logError("executor", "[补保护] %s 需合并全仓保护但无可用SL几何(pos_stops/本地/挂单均缺), 跳过交看门狗", c.sym)
			continue
		}
		logWarn("executor", "[补保护] %s 合并式: 仓%.4g张 保护%d副非全仓, 挂一副全仓OCO(SL=%.6g TP=%.6g)后撤旧",
			c.sym, posSz, len(dropIDs), sl, tp)
		if _, ok := e.mergeProtectFull(c.sym, side, posSz, sl, tp); ok {
			e.clearProtectRetry(c.sym)
		} else {
			d := e.bumpProtectRetry(c.sym)
			logWarn("executor", "[补保护] %s 下次同步周期重试(指数退避%.0fs, ≤30s)", c.sym, d.Seconds())
		}
	}
}

// dropProtectOrders 撤指定保护单(合并式的撤旧腿)。逐张撤, 单张失败只告警不回滚:
// 已挂上的全仓副在, 多余副下一轮收敛会再撤 —— 收敛性靠幂等三态, 不靠单次全成。
func (e *Executor) dropProtectOrders(symbol string, algoIDs []string) {
	for _, id := range algoIDs {
		if id == "" {
			continue
		}
		if err := e.client.CancelAlgos(id, symbol); err != nil {
			logWarn("executor", "[补保护] %s 撤多余保护单%s失败(下轮收敛重试): %v", symbol, id[:min(8, len(id))], err)
		} else {
			logInfo("executor", "[补保护] %s 已撤多余保护单%s", symbol, id[:min(8, len(id))])
		}
	}
}

// mergeProtectFull [2026-10-15 合并式] 挂一副全仓 OCO → 成功后撤掉全部旧副 ——
// 「一个仓位永远一副全仓」(用户 10-11 W 事故夜定规)。零裸奔: 先挂新后撤旧,
// 重叠期保护合计>仓但全部 reduceOnly(触发不超平, OKX 自动收缩多余); 挂失败旧单
// 原地不动 = 任何失败路径都绝不比现状更糟。返回 (algoId, ok): ok=true 且 algoId=""
// = 幂等跳过(并发链已收敛成一副全仓)。
//
// 与 placeOCOWithPrice 的差别: 不走"认领旧单/撤孤儿"查重链 —— 那条链按「整仓保护」
// 口径会把旧单认领复用, 合并语义在这里就是"认领=一副全仓, 旧副全撤"。
// 触发价不动(铁律): 直接用调用方给的 pos_stops/恢复几何原值; TP 腿统一走
// resolveProtectTP(与 placeOCO/placeOCOWithPrice 同款): TP 已越价 / tp=0(占位语义) /
// 取不到现价 → 极远占位TP 双腿 OCO(PlaceTriggerOrder 单腿 trigger 是 51205 死路, 废止) ——
// SL 保护 >> 整单 51277 失败裸奔。
func (e *Executor) mergeProtectFull(symbol, direction string, posSz, sl, tp float64) (string, bool) {
	if posSz <= 0 || sl <= 0 {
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
	// 幂等重查(挂单前): 覆盖校验快照与挂单之间隔着网络往返,
	// 并发链(撤单兜底/看门狗/上一轮合并)可能已收敛成一副全仓。
	rows, ok := e.pendingProtectAlgoRows(symbol)
	if !ok {
		logWarn("executor", "[补保护] %s 挂前重查失败/半份列表, 本轮不动防双挂(下轮重试)", symbol)
		return "", false
	}
	entryPx := 0.0
	e.mu.RLock()
	if p, okp := e.positions[symbol]; okp && p != nil {
		entryPx = p.EntryPrice
	}
	e.mu.RUnlock()
	needPlace, keepID, dropIDs := ProtectMergePlan(rows, direction, entryPx, posSz, lotSz)
	if !needPlace {
		logInfo("executor", "[补保护] %s 并发链已收敛为一副全仓(%s), 只撤多余%d副", symbol, keepID[:min(8, len(keepID))], len(dropIDs))
		e.dropProtectOrders(symbol, dropIDs)
		return "", true
	}

	mkt := 0.0
	if curPx, tErr := e.client.GetTickerPrice(symbol); tErr == nil && curPx > 0 {
		mkt = curPx
	}
	// [P2-③/P0-1/P0-2] TP 腿统一走 resolveProtectTP(唯一语义源), 与 placeOCO/
	//   placeOCOWithPrice 完全同款: tp<=0 / TP越过市价 / 取不到现价 → 极远占位TP双腿OCO。
	//   原两处旧口径全部废止:
	//   ① "钳回市价内侧0.1%"(0.1% 贴身TP 即触发) = 第二套语义;
	//   ② tpAdj==0 走 PlaceTriggerOrder 单腿 trigger = OKX 拒 trigger+reduceOnly(51205)
	//      必败死路(留档勿用), 补保护永远挂不上 → 本仓裸奔。
	anchor := mkt
	if anchor <= 0 {
		anchor = entryPx
	}
	if anchor <= 0 {
		anchor = sl
	}
	tpAdj, realTP := resolveProtectTP(direction, anchor, tp, tickSz, mkt > 0)
	if tpAdj <= 0 {
		logError("executor", "[补保护] %s 无可用挂单锚点(mkt=%v entry=%v), 拒挂保留旧副(保护不失), 交看门狗", symbol, mkt, entryPx)
		return "", false
	}
	if !realTP {
		logInfo("executor", "[补保护] %s 无有效TP(tp=%v), 极远TP占位=%v (trigger+reduceOnly被OKX拒51205, 强制走双腿OCO)", symbol, tp, tpAdj)
	}
	szStr := formatSize(posSz, lotSz) // 全仓张数(合并式: 一副罩全仓)
	slStr := formatPriceTickSz(sl, tickSz)
	tpStr := formatPriceTickSz(tpAdj, tickSz)
	result, err := e.client.PlaceAlgoOrder(symbol, side, "", szStr, tpStr, tpLimitPx(tpAdj, tickSz), slStr, slOrdPxMarket)
	if err != nil {
		logError("executor", "[补保护] %s 全仓保护挂单失败(旧副原地保留, 保护不失): %v", symbol, err)
		return "", false
	}
	logWarn("executor", "[补保护] %s 全仓%.4g张 → 一副全仓OCO(algoId=%s) SL=%s TP=%s(real=%v), 撤旧副%d张",
		symbol, posSz, result.AlgoID, formatPrice(sl), formatPrice(tpAdj), realTP, len(dropIDs))
	// 零裸奔: 新单挂成后再撤旧副; 撤失败不回滚(下一轮三态收敛再撤)
	e.dropProtectOrders(symbol, dropIDs)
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
