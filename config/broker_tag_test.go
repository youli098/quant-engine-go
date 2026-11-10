package config

import (
	"testing"
)

// [2026-11-10 Broker 返佣] 生产 config.json 必须带 broker_tag，且是合法的 Broker Code 形态。
// 为什么钉在 Load 上而不是只钉 deploy_check：deploy_check 只比 JSON 字面量，
// 它证明不了 Go 结构体真的把这个键读进来了（少一个 json tag 就静默丢失 → 订单不带 tag → 返佣恒 0）。
func TestLoad_BrokerTag从生产config读入(t *testing.T) {
	cfg, err := Load("../config.json")
	if err != nil {
		t.Fatalf("加载 config.json 失败: %v", err)
	}
	if cfg.BrokerTag == "" {
		t.Fatal("broker_tag 为空 —— 订单不会携带 Broker Code, 经纪商返佣统计恒为 0")
	}
	if !isAlnum(cfg.BrokerTag) || len(cfg.BrokerTag) > 32 {
		t.Fatalf("broker_tag=%q 不是 1-32 位字母数字, 注入端会忽略它", cfg.BrokerTag)
	}
}

// isAlnum 与 okx.validClOrdID 同口径（这里独立实现，避免 config 包反向依赖 okx）。
func isAlnum(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			continue
		}
		return false
	}
	return true
}