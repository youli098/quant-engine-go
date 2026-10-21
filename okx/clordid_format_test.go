package okx

import (
	"strings"
	"testing"
)

// ============ [2026-10-22 事故回归钉] OKX clOrdId 字符集约束 ============
//
// 事故现场(engine.log 2026/10/22 06:00-06:05):
//
//	clOrdId="qe-1792620332995295900-3" → sCode=51000 "Parameter clOrdId error"
//	06:00 开盘后首两轮 4/4 开仓全灭(单测只验 ID 透传, 交易所侧字符集校验从未覆盖)。
//
// OKX 约束: 1-32 位, 只允许大小写字母与数字; '-' '_' '.' 空格等一律 51000。

// TestValidClOrdID_OKX字符集约束 判定函数的边界(长度 1/32/33, 字符集 字母/数字/连字符/下划线/点/空格)。
func TestValidClOrdID_OKX字符集约束(t *testing.T) {
	good := []string{
		"1",                          // 最短
		"qe1792620332995295900000123", // 现役格式(27 位)
		strings.Repeat("a", 32),       // 上限 32
		"AbC123xyz",                   // 混大小写字母+数字
	}
	for _, s := range good {
		if !validClOrdID(s) {
			t.Fatalf("合法 clOrdID 被误拒: %q", s)
		}
	}
	bad := []string{
		"qe-1792620332995295900-3", // ← 事故原样: 连字符
		"ab_c",                    // 下划线
		"a.b",                     // 点
		"a b",                     // 空格
		"",                        // 空
		strings.Repeat("a", 33),   // 超长
		"-",                       // 单连字符
		"qe1792\n",                // 换行
	}
	for _, s := range bad {
		if validClOrdID(s) {
			t.Fatalf("非法 clOrdID 被放行: %q —— 发到 OKX 必回 51000", s)
		}
	}
}

// TestPlaceOrderIOCWithID_非法ID本地拒单不发请求 fail-fast: 非法 ID 必须在本地拦下。
//
//	理由: 发出去只会换回 51000, 白吃私有交易限流桶, 且把"格式 bug"伪装成"交易所下单失败"。
func TestPlaceOrderIOCWithID_非法ID本地拒单不发请求(t *testing.T) {
	s := newIdemOrderServer(0, postOK, "", 0)
	defer s.close()
	c := newIdemClient(t, s)

	_, err := c.PlaceOrderIOCWithID("BTC-USDT-SWAP", "buy", "long", "limit", "1", "100",
		"qe-1792620332995295900-3") // 事故原样
	if err == nil {
		t.Fatal("含连字符的 clOrdID 必须本地拒单(OKX 会回 51000)")
	}
	if !strings.Contains(err.Error(), "clOrdID") {
		t.Fatalf("错误信息必须点名 clOrdID, got: %v", err)
	}
	if n := len(s.postBodies()); n != 0 {
		t.Fatalf("非法 clOrdID 不得发出请求, 实际发了 %d 次", n)
	}
}

// TestPlaceOrderPostOnlyWithID_非法ID本地拒单不发请求 PostOnly 入口同约束(挂单路径)。
func TestPlaceOrderPostOnlyWithID_非法ID本地拒单不发请求(t *testing.T) {
	s := newIdemOrderServer(0, postOK, "", 0)
	defer s.close()
	c := newIdemClient(t, s)

	_, err := c.PlaceOrderPostOnlyWithID("BTC-USDT-SWAP", "sell", "short", "limit", "1", "100",
		"qe-1792620332995295900-4")
	if err == nil {
		t.Fatal("PostOnly 路径非法 clOrdID 必须本地拒单")
	}
	if n := len(s.postBodies()); n != 0 {
		t.Fatalf("非法 clOrdID 不得发出请求, 实际发了 %d 次", n)
	}
}

// TestGetOrderByClOrdID_非法ID本地拒单不查询 查单入口同约束 —— 超时裁决若拿非法 ID 去查,
//
//	OKX 回 51000 会被误判成"未知态", 直接把开仓卡死在"不重下防双开"分支。
func TestGetOrderByClOrdID_非法ID本地拒单不查询(t *testing.T) {
	s := newIdemOrderServer(0, postOK, "", 0)
	defer s.close()
	c := newIdemClient(t, s)

	exists, filled, acc, err := c.GetOrderByClOrdID("BTC-USDT-SWAP", "qe-1792620332995295900-3")
	if err == nil {
		t.Fatalf("非法 clOrdID 查单必须报错, got exists=%v filled=%v acc=%q", exists, filled, acc)
	}
	if !strings.Contains(err.Error(), "clOrdID") {
		t.Fatalf("错误信息必须点名 clOrdID, got: %v", err)
	}
	if n := len(s.getQueries()); n != 0 {
		t.Fatalf("非法 clOrdID 不得发出查单请求, 实际发了 %d 次", n)
	}
}

// TestOKXAutoClOrdID_格式合规 okx 包自产的 ID(未注入时回退)同样必须过字符集校验 ——
//
//	防"修了 trade 侧又漏了 okx 侧"的一半修复。
func TestOKXAutoClOrdID_格式合规(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		id := newClOrdID()
		if !validClOrdID(id) {
			t.Fatalf("okx 自产 clOrdID 不合规: %q", id)
		}
		if seen[id] {
			t.Fatalf("okx 自产 clOrdID 重复: %q", id)
		}
		seen[id] = true
	}
}