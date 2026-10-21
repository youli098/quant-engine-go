package engine

// phase2_dir_quota_test.go — [P1-D 2026-10-21] Phase2 方向配额复查 单测。
// 打真实生产类型 phase2DirQuota / dirQuotaCfg (engine_scan.go), 禁止复刻副本。
// 核心场景(必修清单): 一轮 3 个多候选, max_long_pos=2 → 只开 2 个, 第 3 个 continue(不 break)。

import "testing"

// 模拟 scanCycle Phase2 循环的"候选→复查→开仓→计数"节奏, 返回实际开成的方向列表。
func simPhase2Round(q *phase2DirQuota, dirs []string) (opened []string, skipped int) {
	for _, d := range dirs {
		if ok, why := q.allow(d); ok {
			q.opened(d) // 与 scanCycle 成功路径同点维护
			opened = append(opened, d)
		} else {
			if why == "" {
				panic("拦截必须给可读理由")
			}
			skipped++
		}
	}
	return opened, skipped
}

// TestPhase2DirQuota_LongRoundNoOverfill 必加测试: 一轮 3 个多候选只开 2 个。
func TestPhase2DirQuota_LongRoundNoOverfill(t *testing.T) {
	q := newPhase2DirQuota(dirQuotaCfg{maxLong: 2}, 0, 0, nil)
	opened, skipped := simPhase2Round(q, []string{"buy", "buy", "buy"})
	if len(opened) != 2 || skipped != 1 {
		t.Fatalf("一轮3个多候选 max_long_pos=2 应只开2个跳过1: opened=%d skipped=%d", len(opened), skipped)
	}
	// continue 不 break: 被跳过的是该候选本身, 同轮空候选照常竞争
	if ok, _ := q.allow("sell"); !ok {
		t.Fatal("空候选不该被多单配额拦(超配只跳过同向候选)")
	}
}

// TestPhase2DirQuota_CountsExistingPositions 进循环时的存量多单占额。
func TestPhase2DirQuota_CountsExistingPositions(t *testing.T) {
	q := newPhase2DirQuota(dirQuotaCfg{maxLong: 2}, 2, 1, nil) // 已有 2 多 1 空
	opened, skipped := simPhase2Round(q, []string{"buy", "sell", "buy"})
	if skipped != 2 || len(opened) != 1 || opened[0] != "sell" {
		t.Fatalf("存量多单满额后多候选全跳过、空候选照开: opened=%v skipped=%d", opened, skipped)
	}
}

// TestPhase2DirQuota_ZeroMaxUnlimited max_long_pos=0 = 不限(与 maxLongPosGate.Enabled 同语义)。
func TestPhase2DirQuota_ZeroMaxUnlimited(t *testing.T) {
	q := newPhase2DirQuota(dirQuotaCfg{maxLong: 0}, 5, 0, nil)
	opened, skipped := simPhase2Round(q, []string{"buy", "buy", "buy"})
	if len(opened) != 3 || skipped != 0 {
		t.Fatalf("max_long_pos=0 应不限: opened=%d skipped=%d", len(opened), skipped)
	}
}

// TestPhase2DirQuota_ShortDynMirror 空单配额与 shortDynCapGate 逐位同判:
//	收紧(最近window笔均值<0) + 空床位满 → 拦; 均值>=0 / 样本不足 / 开关关 → 不拦。
func TestPhase2DirQuota_ShortDynMirror(t *testing.T) {
	cfg := dirQuotaCfg{maxLong: 2, shortOn: true, shortCap: 2, shortWin: 3}
	cases := []struct {
		name        string
		cfg         dirQuotaCfg
		shortN      int
		recent      []float64
		wantBlocked bool
	}{
		{"收紧+空床位满=拦", cfg, 2, []float64{-1, -1, -1}, true},
		{"收紧+空床位余=放", cfg, 1, []float64{-1, -1, -1}, false},
		{"均值>=0 恢复全开(边界0放行)", cfg, 4, []float64{1, 0, 0}, false},
		{"样本不足 fail-open", cfg, 4, []float64{-5, -5}, false},
		{"窗口只看最近N笔", cfg, 2, []float64{-50, -50, 1, 1, 1}, false},
		{"short_dyn_on=false(现役批准态)恒放", dirQuotaCfg{maxLong: 2, shortOn: false, shortCap: 2, shortWin: 3}, 4, []float64{-1, -1, -1}, false},
		{"cap=0 不限", dirQuotaCfg{maxLong: 2, shortOn: true, shortCap: 0, shortWin: 3}, 4, []float64{-1, -1, -1}, false},
	}
	for _, c := range cases {
		q := newPhase2DirQuota(c.cfg, 0, c.shortN, c.recent)
		ok, why := q.allow("sell")
		if c.wantBlocked && ok {
			t.Errorf("%s: 应拦空候选却放行", c.name)
		}
		if !c.wantBlocked && !ok {
			t.Errorf("%s: 应放行却拦: %s", c.name, why)
		}
		// 多单方向永远不受空单配额影响
		if ok2, _ := q.allow("buy"); !ok2 {
			t.Errorf("%s: 空单配额误伤多候选", c.name)
		}
	}
}

// TestPhase2DirQuota_MixedRoundContinueNotBreak 混排一轮: 多单撞配额后不 break, 后续空候选照常开。
func TestPhase2DirQuota_MixedRoundContinueNotBreak(t *testing.T) {
	q := newPhase2DirQuota(dirQuotaCfg{maxLong: 2}, 0, 0, nil)
	opened, skipped := simPhase2Round(q, []string{"buy", "buy", "buy", "sell", "sell"})
	if got := len(opened); got != 4 {
		t.Fatalf("多单撞配额后不得 break 整轮: 应开4(2多+2空) got=%d opened=%v skipped=%d", got, opened, skipped)
	}
	if opened[2] != "sell" {
		t.Fatalf("第3个候选(多)跳过后第4个(空)必须照开: opened=%v", opened)
	}
}
