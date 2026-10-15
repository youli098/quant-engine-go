package trade

import "testing"

// mkProt 构造一张"算保护"的挂单行(方向/sz/触发价全合法)。
func mkProt(id, side string, sz, slPx float64) map[string]interface{} {
	return map[string]interface{}{"algoId": id, "side": side, "sz": sz, "slTriggerPx": slPx, "reduceOnly": "true"}
}

// TestProtectMergePlan_三态收敛 [2026-10-15 合并式] 纯函数表驱动:
// ①一副全仓=不动 ②全仓+多余=只撤多余 ③几张凑/偏小=挂全仓+撤全部。
// 反例: 方向错/reduceOnly=false/触发价离谱(孤儿)不计入口径。
func TestProtectMergePlan_三态收敛(t *testing.T) {
	const entry = 0.00905736 // ACT 案例入场价
	const posSz = 17738.0
	const lot = 1.0
	// SL 触发价 0.008332: 距入场 8.0%, 在 0.2%~30% 带宽内 = 合法保护
	const slPx = 0.008332

	cases := []struct {
		name      string
		rows      []map[string]interface{}
		needPlace bool
		keepID    string
		dropN     int
	}{
		{"①一副全仓=不动", []map[string]interface{}{
			mkProt("FULL", "sell", posSz, slPx),
		}, false, "FULL", 0},
		{"②全仓+多余副=只撤多余", []map[string]interface{}{
			mkProt("FULL", "sell", posSz, slPx),
			mkProt("GAP1", "sell", 340, slPx),
		}, false, "FULL", 1},
		{"③ACT实案17400+340凑不齐=挂全仓+撤两副", []map[string]interface{}{
			mkProt("P1", "sell", 17400, slPx),
			mkProt("P2", "sell", 340, slPx),
		}, true, "", 2},
		{"③单张偏小=挂全仓+撤1副", []map[string]interface{}{
			mkProt("P1", "sell", 17400, slPx),
		}, true, "", 1},
		{"零头容差: 17740≈17738(超覆盖,reduceOnly不超平)=不动", []map[string]interface{}{
			mkProt("FULL", "sell", 17740, slPx),
		}, false, "FULL", 0},
		{"陈旧大单(2.5×仓>1.25上限)=换精确全仓", []map[string]interface{}{
			mkProt("STALE", "sell", 44345, slPx),
		}, true, "", 1},
		{"反向单(平对手仓)不计口径", []map[string]interface{}{
			mkProt("B1", "buy", posSz, slPx),
		}, true, "", 0},
		{"显式reduceOnly=false不计口径", []map[string]interface{}{
			map[string]interface{}{"algoId": "R0", "side": "sell", "sz": posSz, "slTriggerPx": slPx, "reduceOnly": "false"},
		}, true, "", 0},
		{"触发价离谱(孤儿,距入场>30%)不计口径也不动它", []map[string]interface{}{
			mkProt("ORPH", "sell", posSz, entry*2), // 距离约 100%
		}, true, "", 0},
		{"空列表=挂全仓", []map[string]interface{}{}, true, "", 0},
	}
	for _, c := range cases {
		need, keep, drops := ProtectMergePlan(c.rows, "buy", entry, posSz, lot) // 仓位侧 buy(ACT 式多单) → 保护单是 sell
		if need != c.needPlace || keep != c.keepID || len(drops) != c.dropN {
			t.Fatalf("%s: got (need=%v keep=%q drops=%v) want (need=%v keep=%q dropN=%d)",
				c.name, need, keep, drops, c.needPlace, c.keepID, c.dropN)
		}
		// 幂等收敛断言: ③跑完(挂全仓+撤旧)后的状态 = 一副全仓 → 复跑必须"不动"
		if c.needPlace {
			merged := []map[string]interface{}{mkProt("NEW", "sell", posSz, slPx)}
			need2, keep2, drops2 := ProtectMergePlan(merged, "buy", entry, posSz, lot)
			if need2 || keep2 != "NEW" || len(drops2) != 0 {
				t.Fatalf("%s: 收敛后复跑应不动, got (need=%v keep=%q drops=%v)", c.name, need2, keep2, drops2)
			}
		}
	}
}
