package config

import (
	"encoding/json"
	"os"
	"testing"
)

func TestFlexGatesLiveFile(t *testing.T) {
	b, err := os.ReadFile("../../configs/config.flex.json")
	if err != nil { t.Fatal(err) }
	var f Flex
	if err := json.Unmarshal(b, &f); err != nil { t.Fatal(err) }
	rc := f.Risk()
	t.Logf("ChaseShort=%v ChaseShortPct=%.1f", rc.ChaseShort, rc.ChaseShortPct)
	t.Logf("BtcUpPauseShort=%v LossCooldown=%v", rc.BtcUpPauseShort, rc.LossCooldown)
	t.Logf("BtcDayLongOn=%v MaxLongPos=%d", rc.BtcDayLongOn, rc.MaxLongPos)
	if !rc.ChaseShort || rc.ChaseShortPct != 20 { t.Fatal("chase门未生效") }
	if rc.UsOpenStockBlock != "21:20-23:00" || rc.UsOpenBlock != "23:00-06:00" { t.Fatalf("夜段保险丝/美股币闸未生效: %q %q", rc.UsOpenStockBlock, rc.UsOpenBlock) }
	if rc.NightMom24Pct != 3.0 || rc.NightMom24Hours != "23:00-06:00" { t.Fatalf("night_mom24未生效: %q %.1f", rc.NightMom24Hours, rc.NightMom24Pct) }
	if !rc.BtcUpPauseShort { t.Fatal("btc_up_pause门未生效") }
	if !rc.LossCooldown { t.Fatal("loss_cooldown门未生效") }
}
