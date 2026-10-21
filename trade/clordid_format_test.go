package trade

import (
	"regexp"
	"testing"
)

// ============ [2026-10-22 事故回归钉] 逻辑单 clOrdID 必须满足 OKX 字符集 ============
//
// 事故: newClOrdID 生成 "qe-<nanos>-<seq>"(含两个连字符) → OKX 每单回
// sCode=51000 "Parameter clOrdId error", 2026-10-22 06:00 开盘后首两轮 4/4 开仓全灭。
// 根因: 该路径前一天深夜才加(幂等断路), 单测全程 mock 注入 placeIOCWithID,
// 交易所侧的真实格式校验没有任何一关能拦住 → 只有实弹才炸。
//
// 本测试钉死: 1-32 位、只含大小写字母/数字、2000 次生成无重复(幂等键不得碰撞)。

var okxClOrdIDRe = regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`)

func TestNewClOrdID_OKXFormatAndUnique(t *testing.T) {
	seen := make(map[string]bool, 2048)
	for i := 0; i < 2000; i++ {
		id := newClOrdID()
		if !okxClOrdIDRe.MatchString(id) {
			t.Fatalf("clOrdID 不满足 OKX 约束(1-32 位字母数字, 不含 '-' '_' '.'): %q", id)
		}
		if seen[id] {
			t.Fatalf("clOrdID 重复(幂等键碰撞 → 合法单被 51016 去重拒): %q", id)
		}
		seen[id] = true
	}
}

// TestNewClOrdID_事故格式回归 显式钉死旧格式不再出现 —— 防止有人"为了可读性"把连字符加回来。
func TestNewClOrdID_事故格式回归(t *testing.T) {
	const legacyPrefix = "qe-"
	for i := 0; i < 200; i++ {
		if id := newClOrdID(); len(id) >= len(legacyPrefix) && id[:len(legacyPrefix)] == legacyPrefix {
			t.Fatalf("旧带连字符格式复发(OKX 51000 Parameter clOrdId error): %q", id)
		}
	}
}