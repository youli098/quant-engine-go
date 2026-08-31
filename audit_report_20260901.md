# Go ML量化交易系统 — 逐行代码审计报告

项目路径: `C:\Users\A\Desktop\text\quant-engine-go\`
审计时间: 2026-09-01
审计范围: 全部13,715行Go代码
模型: LightGBM 3分类35维 / $33本金 / 3-6仓位 / OKX合约

---

## P0 — 严重（可导致即时亏损或系统崩溃）

### P0-1 [engine/engine.go:781] Phase 1 goroutine无锁读positions map
```go
// 有持仓的跳过（平仓由盈利回撤/移动止损/SL/超时负责，不再做信号反转检查）
if _, ok := positions[sym]; ok {
    continue
}
```
- **风险**: `positions` map在Phase 1 goroutine中被读取（line 781），但此时已释放`e.mu`读锁（line 720）。同时`OpenPosition`在同一map上写入（line 490）。虽然单次map读在Go中通常不会崩溃，但**并发读写map是未定义行为**——可能触发`fatal error: concurrent map iteration and map write`导致引擎崩溃。
- **影响**: 主循环崩溃 → 10秒后重启 → 持仓无监控保护（OCO在OKX端仍有效，但盈利回撤/插针保护/超时兜底全部暂停）。
- **修复**: 用`e.executor.GetPositions()`替代直接读map（它内部有锁），或在Phase 1期间保持`e.mu.RLock()`（但会阻塞开仓）。

### P0-2 [engine/engine.go:1281] int()截断导致杠杆偏低
```go
return int(lever)  // lever是float64
```
- **风险**: Go的`int()`对正数向零取整。计算出的`lever = 14.9999`会变成14，而非期望的15。杠杆偏低→保证金占用偏高→同样权益下开仓数减少。
- **影响**: 单笔保证金多用约7%（15→14），在$33本金+20%保证金/仓=$6.6/仓场景下影响有限，但长期累积会降低资金效率。
- **修复**: `return int(math.Round(lever))`

### P0-3 [engine/engine.go:1883-1886] staleSec返回1e9导致nil条目排最前
```go
func staleSec(all map[string]*MarketData, sym string) float64 {
    md := all[sym]
    if md == nil {
        return 1e9  // 31.7年
    }
    return time.Since(md.Timestamp).Seconds()
}
```
- **风险**: 如果`all[sym]`为nil（WS从未推送过该币），返回1e9使其在sortByStale中排到最前面优先REST兜底。但REST兜底也拿不到价格→`px <= 0`→跳过→浪费一次REST调用。更严重的是，如果大量币同时为nil，会占满`maxFallbackPerRound(60)`的配额，导致真正有缓存但过期的币得不到兜底。
- **影响**: WS大面积断流时，REST配额被nil条目浪费，有数据的币无法及时刷新→用过期价开仓→开完即亏。
- **修复**: nil条目返回0（排到最后跳过），或在`freshAllPrices`中提前过滤nil。

### P0-4 [trade/executor.go:158-185] clampSLToLiquidation的minSL=2.0%可能过宽
```go
const minSL = 2.0
if targetSL < minSL {
    targetSL = minSL
}
```
- **风险**: 对于低波动币（ATR=0.3%），2%止损=6.7倍ATR，止损太宽→单笔亏损金额过大。$6.6保证金×2%SL=$0.13名义亏损，虽不大但如果方向判断错误，实际亏损可能远超2%（因为止损是在触发后才市价平仓，有滑点）。
- **影响**: 低波动币止损过宽→单笔亏损超出预期。
- **修复**: minSL应与ATR挂钩，如`max(1.0, sig.AtrPct * 3)`。

---

## P1 — 高（可导致间歇性问题或性能下降）

### P1-1 [engine/engine.go:1869-1881] sortByStale O(n²)冒泡排序
```go
func sortByStale(all map[string]*MarketData, syms []string) {
    for i := 1; i < len(syms); i++ {
        for j := i; j > 0; j-- {
            ti := staleSec(all, syms[j-1])
            tj := staleSec(all, syms[j])
            if ti < tj { ... }
        }
    }
}
```
- **风险**: 当过期币数量大（WS大面积断流时100+），冒泡排序O(n²)耗时显著。400币时比较8万次，约5-10ms。虽不致命但在高频循环中浪费CPU。
- **影响**: 轻微性能开销。
- **修复**: 改为`sort.Slice(syms, func(...) bool)` O(n log n)。

### P1-2 [trade/executor.go:896] goto doneChecking
```go
goto doneChecking:
// ... 
doneChecking:
```
- **风险**: goto跳出了两层循环，虽功能正确但可读性差，后续维护者容易引入bug。
- **影响**: 代码可维护性。
- **修复**: 抽取为辅助函数。

### P1-3 [trade/executor.go:275-278] activeCount计算包含未成交挂单
```go
activeCount := len(e.positions)
if activeCount >= e.maxPos {
    return out, fmt.Errorf("持仓或挂单已满(%d/%d)", activeCount, e.maxPos)
}
```
- **风险**: `e.positions`在`PlaceOrder`成功后立即写入（line 490），此时限价单可能尚未成交。如果3个挂单同时存在，`activeCount=3`，实际OKX仓位=0，但引擎认为已满→停止开仓。
- **影响**: 挂单期间信号量下降，但注释说明这是设计选择（防重复开仓）。
- **状态**: 已知设计权衡，非bug。

### P1-4 [engine/engine.go:637-638] scanMs > 5000空判断
```go
if scanMs > 5000 {
}
```
- **风险**: 如果扫描超过5秒，没有任何告警或降载逻辑。主循环仍按2秒间隔继续下一轮scanCycle，可能导致扫描goroutine堆积。
- **影响**: 高负载时扫描延迟累积。
- **修复**: 加入日志或跳过下一轮。

### P1-5 [engine/engine.go:2009-2013] UpdateSymbols竞态
```go
if len(symbols) > 0 {
    e.ws.Stop()
    // ...
}
```
- **风险**: `UpdateSymbols`在`handleStart`和`handleUpdateSymbols`中被调用，如果用户在引擎运行期间频繁切换币种列表，可能导致WS反复重启→短暂断流。
- **影响**: WS切换期间价格推送中断→所有价格过期→REST兜底风暴。
- **修复**: 加防抖（最小间隔30秒）。

---

## P2 — 中（代码质量/可维护性）

### P2-1 [engine/engine.go:49-50] atomic存储float64的bit pattern
```go
paperBalBits  uint64  // 存储float64的bit pattern
totalEqBits   uint64
```
- **风险**: 用`math.Float64bits`/`frombits`做atomic float64读写是正确的，但代码中多处直接调用`getPaperBal()`/`getTotalEq()`而非通过统一的getter，容易遗漏。
- **影响**: 无直接风险，但维护时易出错。

### P2-2 [engine/engine.go:122-124] magic numbers
```go
minMarginPerPos = 0.50
minNotional     = 5.0
```
- **风险**: 硬编码常量散落在代码中，修改时容易遗漏。
- **影响**: 可维护性。

### P2-3 [trade/executor.go:46-47] pendingCount atomic但未在关键路径使用
```go
pendingCount int32
```
- **风险**: `pendingCount`在OpenPosition中+1，在placeOCO defer中-1。但`activeCount := len(e.positions)`不包含pendingCount，导致挂单期间实际占用仓位被低估。
- **影响**: 与P1-3相关，已知设计权衡。

### P2-4 [engine/engine.go:1540-1568] 插针保护pinMinStopDistPct=1.0%
```go
pinMinStopDistPct = 1.0 // 距止损线不足此比例时不再授予
```
- **风险**: 如果止损线距离很近（<1%），插针保护不会授予。在极端行情下（如1分钟内急涨5%），1%的缓冲可能不够。
- **影响**: 极端行情下插针保护失效。
- **修复**: 根据ATR动态调整。

### P2-5 [engine/engine.go:1891-1903] addLog异步回调
```go
if e.onLog != nil {
    go e.onLog(msg) // 异步推送，不阻塞scanCycle/主循环
}
```
- **风险**: 每条日志都spawn一个goroutine。高频日志（如扫描400币时）会导致大量短命goroutine。
- **影响**: 轻微GC压力。
- **修复**: 用有界goroutine池或批量推送。

---

## 安全审计

### S-1 [main.go:48-49] sanitizeStackString过滤敏感信息
```go
sanitized := sanitizeStackString(string(buf[:n]))
```
- **状态**: 已实现，panic时过滤API Key/Secret。✓

### S-2 [okx/client.go] API Key硬编码在config.json
- **风险**: 如果config.json被泄露（如git误提交），API Key暴露。
- **影响**: 资金安全。
- **修复**: 从环境变量读取。

---

## 性能审计

### PERF-1 [engine/engine.go:100-103] 三个独立API信号量
```go
apiSem   chan struct{} // 全局12
apiSem5m chan struct{} // 6
apiSem1H chan struct{} // 6
```
- **状态**: 已修复（P1-3 Fix），各缓存独立限流。✓

### PERF-2 [engine/engine.go:1659-1709] freshPrice每次调用都加锁
```go
e.wsFreezeMu.Lock()
// ...
e.wsFreezeMu.Unlock()
```
- **风险**: 高频调用时（scanCycle每2秒扫描100+币）锁竞争。
- **影响**: 轻微。

---

## 总结

| 等级 | 数量 | 关键项 |
|------|------|--------|
| P0 | 4 | positions map竞态、int()截断、nil条目浪费配额、minSL过宽 |
| P1 | 5 | 冒泡排序、goto、scanMs空判断、UpdateSymbols竞态 |
| P2 | 5 | magic numbers、pendingCount设计、插针保护阈值 |

**最高优先级修复**:
1. P0-1: Phase 1 goroutine改用`e.executor.GetPositions()`替代直接读map
2. P0-2: `int(lever)` → `int(math.Round(lever))`
3. P0-3: staleSec nil返回0而非1e9

**整体评价**: 代码质量较高，关键路径（开仓/平仓/OCO/风控）有充分的错误处理和竞态防护。主要风险集中在**并发map访问**和**数值精度**两个经典Go陷阱。注释详尽，修复记录清晰，维护良好。
