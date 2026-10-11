package okx

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestGetMMR_负sz取绝对值: net 模式空单 Size 为负(-972), 旧值直传会命中"未知取最高档"
// 兜底 → mmr=46% 垃圾档(2026-10-11 MAGIC 保证金$63 事故根因)。负 sz 必须等价 |sz|。
func TestGetMMR_负sz取绝对值(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":"0","msg":"","data":[
			{"tier":"1","mmr":"0.02","minSz":"0","maxSz":"150000","imr":"0.05","maxLever":"20"},
			{"tier":"2","mmr":"0.46","minSz":"150000","maxSz":"320000","imr":"0.5","maxLever":"2"}]}`)
	}))
	defer ts.Close()
	c := newAuditClient(t, ts)
	pos := c.GetMMR("MAGIC-USDT-SWAP", -972)
	neg := c.GetMMR("MAGIC-USDT-SWAP2", 972)
	if pos != neg {
		t.Fatalf("负 sz 不等价 |sz|: -972→%v vs 972→%v (旧bug: 负数当未知取最高档0.46)", pos, neg)
	}
	if pos > 0.03 {
		t.Fatalf("负 sz 应取 tier1(0.02), got %v", pos)
	}
}

// TestSelectMMR_分层与保守方向 [2026-10-11 P0] 三个语义钉死:
//   ① 按张数取对应档 ② 未知张数取最高档(旧bug: 取 tiers[0]=最小档 → 强平距高估40%)
//   ③ 空表兜底 0.06(保守), 严禁 0.02(激进方向, 低于真实维持率2-6%)
func TestSelectMMR_分层与保守方向(t *testing.T) {
	tiers := []mmrTier{
		{MinSz: 0, MaxSz: 100, MMR: 0.02},
		{MinSz: 100, MaxSz: 2000, MMR: 0.04},
		{MinSz: 2000, MaxSz: 0, MMR: 0.06},
	}
	if got := selectMMR(tiers, 50); got != 0.02 {
		t.Fatalf("小张数应第1档: got=%v", got)
	}
	if got := selectMMR(tiers, 1500); got != 0.04 {
		t.Fatalf("中张数应第2档: got=%v", got)
	}
	if got := selectMMR(tiers, 5000); got != 0.06 {
		t.Fatalf("大张数应第3档: got=%v", got)
	}
	// 未知张数(sz<=0): 必须最高档 = 最短强平距 = 最保守
	if got := selectMMR(tiers, 0); got != 0.06 {
		t.Fatalf("未知张数必须取最高档保守值: got=%v (旧bug返回0.02)", got)
	}
	// 空表: 0.06 保守兜底
	if got := selectMMR(nil, 100); got != 0.06 {
		t.Fatalf("空表兜底应0.06: got=%v", got)
	}
}
