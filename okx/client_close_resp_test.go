package okx

import "testing"

// [2026-11-19 P0] /trade/close-position 的响应判定回归钉。
// 背景：该接口 data 行不返回 sCode，旧实现复用 checkOrderResp 一律判"格式异常失败"，
// 导致成功平仓被判失败 → 幽灵仓 → 孤儿 OCO（CAP algoId 4113346454597009408）。
func TestCheckClosePositionResp(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		inst    string
		wantErr bool
	}{
		{
			name: "实盘真实响应_缺sCode_必须判成功",
			raw:  `{"code":"0","data":[{"clOrdId":"","instId":"CAP-USDT-SWAP","posSide":"net","tag":"4ecf4cd80607BCDE"}],"msg":""}`,
			inst: "CAP-USDT-SWAP", wantErr: false,
		},
		{
			name: "双层错误码_正常成功",
			raw:  `{"code":"0","data":[{"instId":"UVXY-USDT-SWAP","sCode":"0","sMsg":""}],"msg":""}`,
			inst: "UVXY-USDT-SWAP", wantErr: false,
		},
		{
			name: "行内拒绝_51115有挂单_必须失败",
			raw:  `{"code":"0","data":[{"instId":"CAP-USDT-SWAP","sCode":"51115","sMsg":"Position exists"}],"msg":""}`,
			inst: "CAP-USDT-SWAP", wantErr: true,
		},
		{
			name: "外层非0_必须失败",
			raw:  `{"code":"51023","msg":"Position does not exist","data":[]}`,
			inst: "CAP-USDT-SWAP", wantErr: true,
		},
		{
			name: "data为空_必须失败",
			raw:  `{"code":"0","data":[],"msg":""}`,
			inst: "CAP-USDT-SWAP", wantErr: true,
		},
		{
			name: "instId不匹配_必须失败(防串币误判)",
			raw:  `{"code":"0","data":[{"instId":"OTHER-USDT-SWAP"}],"msg":""}`,
			inst: "CAP-USDT-SWAP", wantErr: true,
		},
		{
			name: "非法JSON_必须失败",
			raw:  `not-json`,
			inst: "CAP-USDT-SWAP", wantErr: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := checkClosePositionResp([]byte(c.raw), c.inst)
			if c.wantErr && err == nil {
				t.Fatalf("期望失败但判成功了: %s", c.raw)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("期望成功但判失败: %v (raw=%s)", err, c.raw)
			}
		})
	}
}

// 反证：place-order 的 checkOrderResp 仍必须要求 sCode —— 防止有人把两处合并回一个函数。
func TestCheckOrderRespStillRequiresSCode(t *testing.T) {
	raw := []byte(`{"code":"0","data":[{"ordId":"1"}],"msg":""}`)
	if err := checkOrderResp(raw, "下单"); err == nil {
		t.Fatalf("下单响应缺 sCode 仍必须判失败(防误判成功导致重复开仓)")
	}
}