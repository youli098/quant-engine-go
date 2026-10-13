package trade

import (
	"math"
	"testing"
)

// ---- RequiredMarginRate: 反解对拍(与钳链同一份数学) ----

// TestRequiredMarginRate_对拍钳链 [2026-10-11 铁律] 反解出的保证金率必须让回测止损
// 完整通过钳链(不被收窄), 且是"最低"满足点(再降 0.5% 保证金率就收窄)。
func TestRequiredMarginRate_对拍钳链(t *testing.T) {
	for _, mmr := range []float64{0.004, 0.02, 0.06} {
		for _, slWant := range []float64{2.0, 4.5, 8.0} {
			m := RequiredMarginRate(slWant, mmr)
			lev := int(math.Ceil(1.0 / m))
			if !StopFitsAt(lev, slWant, mmr) {
				t.Fatalf("mmr=%.3f slWant=%.1f: 反解 m=%.4f(lev=%d) 止损未完整表达", mmr, slWant, m, lev)
			}
			// 最低性: 保证金率减 0.5%(验证杠杆=ceil(1/(m-0.005)) 更高一档)应放不下
			if m > 0.006 {
				levLow := int(math.Ceil(1.0 / (m - 0.005)))
				if StopFitsAt(levLow, slWant, mmr) {
					t.Fatalf("mmr=%.3f slWant=%.1f: m=%.4f 非最低(%.4f 已够, lev=%d)", mmr, slWant, m, m-0.005, levLow)
				}
			}
		}
	}
}

// TestMarginTopUp_算术 名义杠杆高时须补保证金, 低杠杆时补 0。
func TestMarginTopUp_算术(t *testing.T) {
	// 名义15x = 初始保证金 6.67%; slWant=8%/mmr=2% 需 ~16.7%(lev6) → 补 ~10% 名义
	need, topUp := MarginTopUp(1000, 15, 8.0, 0.02)
	if need <= 150 || need >= 200 {
		t.Fatalf("8%%止损/mmr2%%所需保证金应约16.7%%名义: got=%v", need)
	}
	if topUp <= 0 {
		t.Fatalf("15x 名义必须补保证金: topUp=%v", topUp)
	}
	// 2x 名义 = 初始 50% → 绰绰有余
	_, topUp2 := MarginTopUp(1000, 2, 8.0, 0.02)
	if topUp2 != 0 {
		t.Fatalf("2x 名义不该补保证金: topUp=%v", topUp2)
	}
}

// mockEnsurer 记录调用的假客户端。
type mockEnsurer struct {
	mmr        float64
	mmrBySz    func(sz float64) float64 // 可选: 按张数返回档位 mmr(测"带张数查档"用)
	lastSz     float64                  // GetMMR 收到的张数(断言透传)
	addFail    bool
	leverFail  bool
	addCalls   int
	leverCalls int
	lastAddAmt float64
	lastLevSet string
}

func (m *mockEnsurer) GetMMR(instID string, targetSz ...float64) float64 {
	sz := 0.0
	if len(targetSz) > 0 {
		sz = targetSz[0]
	}
	m.lastSz = sz
	if m.mmrBySz != nil {
		return m.mmrBySz(sz)
	}
	return m.mmr
}
func (m *mockEnsurer) AddPositionMargin(instID string, amt float64) error {
	m.addCalls++
	m.lastAddAmt = amt
	if m.addFail {
		return errTest
	}
	return nil
}
func (m *mockEnsurer) SetLeverage(instID, lever, mgnMode string) error {
	m.leverCalls++
	m.lastLevSet = lever
	if m.leverFail {
		return errTest
	}
	return nil
}

type errTestT struct{}

func (errTestT) Error() string { return "mock fail" }

var errTest = errTestT{}

// TestEnsureStopMargin_单发链条 [2026-10-12 用户定序] 一次性算清: ①降杠杆(优先, 保证金留着开新仓)
//   ②加保证金 ③告警, 绝不循环副作用、绝不平仓、绝不改窄止损。
//   [数学] 两序保证金等价: 都把保证金提到 notional×m, m=slPct/0.85+3mmr。
func TestEnsureStopMargin_单发链条(t *testing.T) {
	// 场景1: 15x 放不下 8% 止损 → 一次降杠杆成功 → ok, 零加保证金
	m1 := &mockEnsurer{mmr: 0.02}
	eff, ok := EnsureStopMargin(m1, "T-USDT-SWAP", 1000, 100, 15, 8.0)
	if !ok {
		t.Fatal("降杠杆成功应 ok")
	}
	if m1.leverCalls != 1 || m1.addCalls != 0 {
		t.Fatalf("应恰好一次降杠杆零次加保证金(降杠杆优先): add=%d lever=%d", m1.addCalls, m1.leverCalls)
	}
	if !StopFitsAt(eff, 8.0, 0.02) {
		t.Fatalf("结果杠杆 %d 止损仍表达不了", eff)
	}
	// 场景2: 降杠杆失败 → 一次加保证金 → ok
	m2 := &mockEnsurer{mmr: 0.02, leverFail: true}
	eff2, ok2 := EnsureStopMargin(m2, "T-USDT-SWAP", 1000, 100, 15, 8.0)
	if !ok2 || m2.addCalls != 1 {
		t.Fatalf("应加保证金一次并 ok: ok=%v addCalls=%d", ok2, m2.addCalls)
	}
	if !StopFitsAt(eff2, 8.0, 0.02) {
		t.Fatalf("降杠杆后止损仍表达不了: eff=%d", eff2)
	}
	// 场景3: 两招都失败 → ok=false(调用方挂目标止损+告警), 且不平仓/不改窄(函数内无此动作)
	m3 := &mockEnsurer{mmr: 0.02, addFail: true, leverFail: true}
	_, ok3 := EnsureStopMargin(m3, "T-USDT-SWAP", 1000, 100, 15, 8.0)
	if ok3 {
		t.Fatal("两招都失败必须 ok=false")
	}
	if m3.addCalls != 1 || m3.leverCalls != 1 {
		t.Fatalf("单发语义: add=%d lever=%d (不许多打)", m3.addCalls, m3.leverCalls)
	}
	// 场景4: 本来就放得下 → 零操作
	m4 := &mockEnsurer{mmr: 0.02}
	eff4, ok4 := EnsureStopMargin(m4, "T-USDT-SWAP", 1000, 100, 2, 8.0)
	if !ok4 || m4.addCalls != 0 || m4.leverCalls != 0 || eff4 != 2 {
		t.Fatalf("放得下应零操作: ok=%v add=%d lever=%d eff=%d", ok4, m4.addCalls, m4.leverCalls, eff4)
	}
}

// TestEnsureStopMargin_TTMI事故回归 [2026-10-13] mmr 必须带实际张数查档。
//   TTMI 实测: 1.7 张实际档 mmr=3.5%, 7x 下 SL2.4% 放得下(StopFitsAt=True) → 必须零操作;
//   旧码不带张数取顶档 46% → 全判"放不下" → 50%兜底降 2x → 保证金 $93(真实需求 $26.6),
//   可用余额被抽干导致后续开不了仓。
func TestEnsureStopMargin_TTMI事故回归(t *testing.T) {
	mmrBySz := func(sz float64) float64 {
		if sz > 0 {
			return 0.035 // 带张数: 命中实际档(OKX selectMMR 按 [MinSz,MaxSz) 匹配)
		}
		return 0.46 // 不带张数: 取最高档(小仓场景=垃圾档, TTMI 事故形态)
	}
	// 修复后: 带张数 → 实际档 3.5% → 7x 放得下 → 零操作零降杠杆
	m1 := &mockEnsurer{mmrBySz: mmrBySz}
	eff, ok := EnsureStopMargin(m1, "TTMI-USDT-SWAP", 184, 1.7, 7, 2.4)
	if !ok || eff != 7 || m1.leverCalls != 0 || m1.addCalls != 0 {
		t.Fatalf("实际档mmr=3.5%%时7x放得下SL2.4%%, 必须零操作: ok=%v eff=%d add=%d lever=%d",
			ok, eff, m1.addCalls, m1.leverCalls)
	}
	if m1.lastSz != 1.7 {
		t.Fatalf("GetMMR 必须收到实际张数 1.7, got %v", m1.lastSz)
	}
	// net 空单张数为负也必须归一(取绝对值, 防再触发顶档垃圾档)
	m1b := &mockEnsurer{mmrBySz: mmrBySz}
	EnsureStopMargin(m1b, "TTMI-USDT-SWAP", 184, -1.7, 7, 2.4)
	if m1b.lastSz != 1.7 {
		t.Fatalf("负张数必须取绝对值: got %v", m1b.lastSz)
	}
	// 语义保留: 张数真未知(sz=0)仍走最高档保守 → 50%兜底降 2x(旧保守行为不回退)
	m2 := &mockEnsurer{mmrBySz: mmrBySz}
	eff2, ok2 := EnsureStopMargin(m2, "TTMI-USDT-SWAP", 184, 0, 7, 2.4)
	if !ok2 || eff2 != 2 || m2.leverCalls != 1 {
		t.Fatalf("sz=0 未知张数应保持最高档保守(降2x): ok=%v eff=%d lever=%d", ok2, eff2, m2.leverCalls)
	}
}
