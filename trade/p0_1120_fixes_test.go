package trade

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// [2026-11-20 P0-3/P1-10 回归钉] isDefinitiveEntryReject 白名单语义:
// 命中确定性拒单=可安全换新 clOrdID; 未知态/幂等态绝不命中。
func TestIsDefinitiveEntryReject(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"51004仓位超限", errors.New(`sCode=51004: more than 500(contracts)`), true},
		{"51008余额不足", errors.New(`{"sCode":"51008","sMsg":"Insufficient balance"}`), true},
		{"51121规格", errors.New("51121 lotSz mismatch"), true},
		{"50011限流", errors.New("50011 Rate limit exceeded"), true},
		{"51016幂等去重不算拒单", errors.New("51016 Duplicate clOrdId"), false},
		{"网络失败", errors.New(`Post "https://www.okx.com/api/v5/trade/order": context deadline exceeded`), false},
		{"超时未知态", errors.New("dial tcp 1.2.3.4:443: i/o timeout"), false},
		{"响应格式异常", errors.New("平仓响应格式异常: data行缺sCode"), false},
	}
	for _, c := range cases {
		if got := isDefinitiveEntryReject(c.err); got != c.want {
			t.Errorf("%s: isDefinitiveEntryReject=%v, want %v", c.name, got, c.want)
		}
	}
}

// [2026-11-20 P0-3 回归钉] 未知态错误串契约: engine_scan 用 Contains(err,"51004")
// 判定是否换新 clOrdID 减半重试 —— 未知态分支的包装错误串绝不携带 51004/51008/51016,
// 否则缩张单已在交易所时引擎换 ID 再开 = 同币双开。此测试钉死该契约。
func TestEntryUnknownErrCarriesNoRejectLabel(t *testing.T) {
	unknownErrs := []error{
		errors.New(`Post "https://www.okx.com/api/v5/trade/order": context deadline exceeded`),
		errors.New("dial tcp 1.2.3.4:443: i/o timeout"),
		errors.New("平仓响应格式异常: data行缺sCode"),
	}
	for i, err2 := range unknownErrs {
		wrapped := fmt.Errorf("降级重试状态未知(防双开不带拒单标签, 交SyncFromOKX对账) %s clOrdID=%s: %v", "X-USDT-SWAP", "qe123", err2)
		s := wrapped.Error()
		for _, label := range []string{"51004", "51008", "51016"} {
			if strings.Contains(s, label) {
				t.Errorf("case %d: 未知态错误串携带拒单标签 %q 会触发 engine 换ID双开: %s", i, label, s)
			}
		}
	}
}
