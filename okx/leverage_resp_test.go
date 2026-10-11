package okx

import (
	"errors"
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

// TestSetLeverageResp_data为空必须报错 [2026-10-11 F组② 修正]
//
// 旧断言把 fail-open 固化成预期(data 为空按成功放行, 自认"结构变了宁可放行")。
// set-leverage 正常一定回一条明细; 空 data = 杠杆到底设没设上无法确认, 按成功放行
// 的后果: 杠杆没设上却继续按新杠杆算张数下单 → 保证金敞口对不上/直接吃 51008。
// 新语义: 必须报错拒收(sentinel ErrSetLeverageNoData), 由调用方 fail-closed ——
// trade/executor 对非 59102 错误重试 2 次后终止开仓, 不会静默带错杠杆下单。
func TestSetLeverageResp_data为空必须报错(t *testing.T) {
	for _, raw := range []string{
		`{"code":"0","msg":"","data":[]}`,
		`{"code":"0","msg":"","data":null}`,
	} {
		err := setLeverageRespError([]byte(raw))
		if err == nil {
			t.Fatalf("data为空且code=0 无法确认杠杆已设置, 必须报错(不许静默当成功): %s", raw)
		}
		if !errors.Is(err, ErrSetLeverageNoData) {
			t.Fatalf("应返回可判定的 ErrSetLeverageNoData 供调用方分支, got: %v", err)
		}
		// 契约: executor 按 strings.Contains(err, "59102") 触发降档链;
		// 本错误不得携带 59102, 只能走"重试后终止开仓"的 fail-closed 路径。
		if strings.Contains(err.Error(), "59102") {
			t.Fatalf("不得携带 59102(会误触发降档链): %v", err)
		}
	}
}

func TestSetLeverageResp_非法JSON(t *testing.T) {
	if err := setLeverageRespError([]byte(`<html>502 Bad Gateway</html>`)); err == nil {
		t.Fatal("非法JSON 必须报错")
	}
}
