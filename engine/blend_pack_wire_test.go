package engine

import (
	"encoding/json"
	"os"
	"testing"

	"quant-engine/internal/config"
	"quant-engine/internal/strategies/lr_short"
)

// TestBlendPackWired 生产配置的 blend_pack 必须能真正加载(路径/维度都对),
// 否则引擎只会打一条 warn 然后静默回退单模型 —— 那是最难发现的失效。
func TestBlendPackWired(t *testing.T) {
	b, err := os.ReadFile("../configs/config.flex.json")
	if err != nil {
		t.Skip("无 config.flex.json, 跳过")
	}
	var d struct {
		Strategies map[string]config.Strat `json:"strategies"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	s, ok := d.Strategies["lr_short"]
	if !ok {
		t.Fatal("配置里没有 lr_short")
	}
	if s.BlendPack == "" {
		t.Skip("blend_pack 为空(集成关闭), 跳过")
	}
	pk, err := lr_short.LoadV4Pack("../" + s.BlendPack)
	if err != nil {
		t.Fatalf("blend_pack 加载失败: %v (配置值=%s)", err, s.BlendPack)
	}
	if pk.Count() < 300 {
		t.Fatalf("v4 包币数异常: %d", pk.Count())
	}
	base, err := lr_short.LoadLRPack("../model_pack_A_1024.json")
	if err != nil {
		t.Fatalf("基础包加载失败: %v", err)
	}
	nb := len(base.CoinList())
	if nb < 300 {
		t.Fatalf("基础包币数异常: %d", nb)
	}
	t.Logf("集成就绪: base=%d 币 v4=%d 币 thr=%.2f", nb, pk.Count(), s.Thr)
}