package okx

import (
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// 1-3 SetLeverage：外层 code=0 但 sCode≠0 必须算失败
// ---------------------------------------------------------------------------

func TestSetLeverageResp_成功(t *testing.T) {
	raw := `{"code":"0","msg":"","data":[{"lever":"20","mgnMode":"isolated","instId":"BTC-USDT-SWAP","posSide":"net","sCode":"0","sMsg":""}]}`
	if err := setLeverageRespError([]byte(raw)); err != nil {
		t.Fatalf("sCode=0 应为成功，实际报错: %v", err)
	}
}

// TestSetLeverageResp_外层code0但sCode非0
//
// 这是本次修复的核心：旧代码只判外层 code，这一路会返回 nil。
// executor 的开仓降档链靠 strings.Contains(err, "59102") 触发，
// 一旦这里漏判，杠杆超限就既不降档也不报错，直接下单吃 51008。
func TestSetLeverageResp_外层code0但sCode非0(t *testing.T) {
	raw := `{"code":"0","msg":"","data":[{"lever":"20","mgnMode":"isolated","instId":"MSFT-USDT-SWAP","posSide":"net","sCode":"59102","sMsg":"Leverage exceeds the maximum allowed"}]}`
	err := setLeverageRespError([]byte(raw))
	if err == nil {
		t.Fatal("外层code=0但sCode=59102 必须判失败，否则降档链不会触发")
	}
	// 契约：executor 用 Contains(err, "59102") 判断是否降档，串里必须带 sCode
	if !strings.Contains(err.Error(), "59102") {
		t.Fatalf("错误串必须带 sCode 供降档链匹配，实际: %v", err)
	}
}

func TestSetLeverageResp_外层code非0(t *testing.T) {
	raw := `{"code":"1","msg":"Operation failed.","data":[{"sCode":"59102","sMsg":"..."}]}`
	if err := setLeverageRespError([]byte(raw)); err == nil {
		t.Fatal("外层code=1 必须判失败")
	}
}

// TestSetLeverageResp_data为空按成功
//
// 有意 fail-open：set-leverage 正常一定回一条明细；若哪天返回结构变了，
// 宁可按成功放行，也不能把所有开仓全卡死。风险由上层 51008 兜底。
func TestSetLeverageResp_data为空按成功(t *testing.T) {
	raw := `{"code":"0","msg":"","data":[]}`
	if err := setLeverageRespError([]byte(raw)); err != nil {
		t.Fatalf("data为空且code=0 应按成功处理(防卡死全部开仓)，实际: %v", err)
	}
}

func TestSetLeverageResp_非法JSON(t *testing.T) {
	if err := setLeverageRespError([]byte(`<html>502 Bad Gateway</html>`)); err == nil {
		t.Fatal("非法JSON 必须报错")
	}
}
