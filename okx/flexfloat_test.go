package okx

import (
	"encoding/json"
	"testing"
)

// TestFlexFloat_OKXPosField 验证 OKX pos 字段三种历史漂移格式都能解析：
//   - 裸 number 带小数（"cannot unmarshal number 7.7 into int64"）
//   - 裸 number 负数（"cannot unmarshal number -1.4 into int64"）
//   - 字符串包裹（net 模式偶发 "7" / "-2"）
func TestFlexFloat_OKXPosField(t *testing.T) {
	cases := []struct {
		raw   string
		want  float64
		isErr bool
	}{
		{`7.7`, 7.7, false},
		{`-1.4`, -1.4, false},
		{`0`, 0, false},
		{`"7"`, 7, false},
		{`"-2"`, -2, false},
		{`"1.6"`, 1.6, false},
		{`null`, 0, false},
	}
	for _, c := range cases {
		var f FlexFloat
		err := json.Unmarshal([]byte(c.raw), &f)
		if c.isErr {
			if err == nil {
				t.Errorf("raw=%s 期望报错但成功解析为 %v", c.raw, float64(f))
			}
			continue
		}
		if err != nil {
			t.Errorf("raw=%s 解析失败: %v", c.raw, err)
			continue
		}
		if float64(f) != c.want {
			t.Errorf("raw=%s 解析值=%v 期望=%v", c.raw, float64(f), c.want)
		}
	}
}

// TestPosition_PosFieldUnmarshal 端到端：用真实 OKX positions 响应片段验证
// Position.Pos 不再因类型漂移而让整个 Unmarshal 失败。
func TestPosition_PosFieldUnmarshal(t *testing.T) {
	resp := `{
		"code": "0",
		"data": [
			{"instId":"RE-USDT-SWAP","posSide":"long","pos":"7.7","posSz":"7.7","avgPx":"0.44","lever":"6"},
			{"instId":"BTC-USDT-SWAP","posSide":"short","pos":-1.4,"posSz":"-1.4","avgPx":"60000","lever":"10"}
		]
	}`
	var out struct {
		Code string     `json:"code"`
		Data []Position `json:"data"`
	}
	if err := json.Unmarshal([]byte(resp), &out); err != nil {
		t.Fatalf("整体 Unmarshal 失败（复现原 bug）: %v", err)
	}
	if len(out.Data) != 2 {
		t.Fatalf("期望 2 条持仓, 实际 %d", len(out.Data))
	}
	if float64(out.Data[0].Pos) != 7.7 {
		t.Errorf("pos[0] 期望 7.7, 实际 %v", float64(out.Data[0].Pos))
	}
	if float64(out.Data[1].Pos) != -1.4 {
		t.Errorf("pos[1] 期望 -1.4, 实际 %v", float64(out.Data[1].Pos))
	}
}
