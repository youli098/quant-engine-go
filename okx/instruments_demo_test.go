package okx

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// newTestClient 指向本地 httptest 服务器的客户端。
func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := NewClient("k", "s", "p", "")
	c.SetBaseURL(srv.URL)
	return c
}

// 两个盘对同一合约返回不同 lotSz —— 这正是 07-31 的实盘事故：
// AAOI 实盘 lotSz=0.01、模拟盘=1，引擎拿实盘规格往模拟盘下 74.33 张 → 51121。
const liveBody = `{"code":"0","data":[
{"instId":"AAOI-USDT-SWAP","ctVal":"1","ctMult":"1","tickSz":"0.01","lotSz":"0.01","minSz":"0.01","maxLmtSz":"100000000","lever":"20","state":"live","settleCcy":"USDT"},
{"instId":"ONLYLIVE-USDT-SWAP","ctVal":"1","ctMult":"1","tickSz":"0.01","lotSz":"0.1","minSz":"0.1","maxLmtSz":"1000","lever":"10","state":"live","settleCcy":"USDT"},
{"instId":"DEAD-USDT-SWAP","ctVal":"1","ctMult":"1","tickSz":"0.01","lotSz":"1","minSz":"1","maxLmtSz":"1000","lever":"10","state":"suspend","settleCcy":"USDT"}
]}`

const demoBody = `{"code":"0","data":[
{"instId":"AAOI-USDT-SWAP","ctVal":"1","ctMult":"1","tickSz":"0.01","lotSz":"1","minSz":"1","maxLmtSz":"100000000","lever":"20","state":"live","settleCcy":"USDT"}
]}`

func serveByDemoHeader(hits *int, demoHits *int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		*hits++
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("x-simulated-trading") == "1" {
			*demoHits++
			_, _ = w.Write([]byte(demoBody))
			return
		}
		_, _ = w.Write([]byte(liveBody))
	}
}

func lotSzOf(insts []Instrument, id string) (float64, bool) {
	for _, i := range insts {
		if i.InstID == id {
			return i.LotSz, true
		}
	}
	return 0, false
}

// TestGetInstruments_跟随demo带头
//
// 规格是「下单账户」的属性。旧代码故意不带 x-simulated-trading 头以求拿全量列表，
// 结果模拟盘用实盘 lotSz 下单被 OKX 拒（51121）。
func TestGetInstruments_跟随demo带头(t *testing.T) {
	var hits, demoHits int
	c := newTestClient(t, serveByDemoHeader(&hits, &demoHits))

	c.SetDemo(false)
	insts, err := c.GetInstruments("SWAP")
	if err != nil {
		t.Fatalf("实盘 GetInstruments 失败: %v", err)
	}
	if got, ok := lotSzOf(insts, "AAOI-USDT-SWAP"); !ok || got != 0.01 {
		t.Fatalf("实盘 AAOI lotSz 应为 0.01，实际 %v (found=%v)", got, ok)
	}
	if demoHits != 0 {
		t.Fatalf("实盘模式不该带 x-simulated-trading 头，实际带了 %d 次", demoHits)
	}

	c.SetDemo(true)
	insts, err = c.GetInstruments("SWAP")
	if err != nil {
		t.Fatalf("模拟盘 GetInstruments 失败: %v", err)
	}
	if got, ok := lotSzOf(insts, "AAOI-USDT-SWAP"); !ok || got != 1 {
		t.Fatalf("模拟盘 AAOI lotSz 应为 1，实际 %v (found=%v)", got, ok)
	}
	if demoHits != 1 {
		t.Fatalf("模拟盘应带头请求 1 次，实际 %d", demoHits)
	}
}

// TestSetDemo_切盘清缓存
//
// 不清缓存的话切盘后仍拿到另一个盘的规格 —— 这是 51121 死循环的直接原因。
func TestSetDemo_切盘清缓存(t *testing.T) {
	var hits, demoHits int
	c := newTestClient(t, serveByDemoHeader(&hits, &demoHits))

	c.SetDemo(false)
	if _, err := c.GetInstruments("SWAP"); err != nil {
		t.Fatal(err)
	}
	afterFirst := hits

	// 同盘重复调用走缓存，不该再打 API
	if _, err := c.GetInstruments("SWAP"); err != nil {
		t.Fatal(err)
	}
	if hits != afterFirst {
		t.Fatalf("同盘第二次调用应命中缓存，实际又打了 %d 次", hits-afterFirst)
	}

	// 切盘后必须重拉
	c.SetDemo(true)
	insts, err := c.GetInstruments("SWAP")
	if err != nil {
		t.Fatal(err)
	}
	if hits != afterFirst+1 {
		t.Fatalf("切盘后应重拉一次，实际请求数 %d（期望 %d）", hits, afterFirst+1)
	}
	if got, _ := lotSzOf(insts, "AAOI-USDT-SWAP"); got != 1 {
		t.Fatalf("切盘后仍是旧规格 lotSz=%v，缓存没清干净", got)
	}

	// 切回来同样要重拉，且拿到实盘规格
	c.SetDemo(false)
	insts, err = c.GetInstruments("SWAP")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := lotSzOf(insts, "AAOI-USDT-SWAP"); got != 0.01 {
		t.Fatalf("切回实盘后 lotSz 应为 0.01，实际 %v", got)
	}
}

// TestSetDemo_同值不清缓存
//
// SetDemo 在 main.go 里被反复调用（启动/切换/前端请求），
// 同值调用不该白白作废缓存去重打 API。
func TestSetDemo_同值不清缓存(t *testing.T) {
	var hits, demoHits int
	c := newTestClient(t, serveByDemoHeader(&hits, &demoHits))

	c.SetDemo(true)
	if _, err := c.GetInstruments("SWAP"); err != nil {
		t.Fatal(err)
	}
	base := hits

	c.SetDemo(true) // 同值
	c.SetDemo(true)
	if _, err := c.GetInstruments("SWAP"); err != nil {
		t.Fatal(err)
	}
	if hits != base {
		t.Fatalf("同值 SetDemo 不该清缓存，实际多打了 %d 次", hits-base)
	}
}

// TestInvalidateInstruments_强制重拉
//
// 51121 拒单时引擎会调这个，让下一轮拿到正确规格而不是继续用坏的重试。
func TestInvalidateInstruments_强制重拉(t *testing.T) {
	var hits, demoHits int
	c := newTestClient(t, serveByDemoHeader(&hits, &demoHits))

	c.SetDemo(false)
	if _, err := c.GetInstruments("SWAP"); err != nil {
		t.Fatal(err)
	}
	base := hits

	c.InvalidateInstruments()
	if _, err := c.GetInstruments("SWAP"); err != nil {
		t.Fatal(err)
	}
	if hits != base+1 {
		t.Fatalf("作废缓存后应重拉一次，实际请求数 %d（期望 %d）", hits, base+1)
	}
}

// TestGetTradableSymbols_与规格同源且过滤非live
//
// 可扫池子和规格表必须来自同一份数据，否则又会「扫到了但规格是另一个盘的」。
func TestGetTradableSymbols_与规格同源(t *testing.T) {
	var hits, demoHits int
	c := newTestClient(t, serveByDemoHeader(&hits, &demoHits))

	c.SetDemo(false)
	if _, err := c.GetInstruments("SWAP"); err != nil {
		t.Fatal(err)
	}
	base := hits

	tradable, err := c.GetTradableSymbols("SWAP")
	if err != nil {
		t.Fatal(err)
	}
	if hits != base {
		t.Fatalf("GetTradableSymbols 应复用 GetInstruments 缓存，实际多打了 %d 次 API", hits-base)
	}
	if !tradable["AAOI-USDT-SWAP"] || !tradable["ONLYLIVE-USDT-SWAP"] {
		t.Fatalf("live 合约应在可交易集合里: %v", tradable)
	}
	if tradable["DEAD-USDT-SWAP"] {
		t.Fatal("state=suspend 的合约不可下单，必须过滤掉")
	}
	if len(tradable) != 2 {
		t.Fatalf("可交易合约应为 2 个，实际 %d: %v", len(tradable), tradable)
	}
}

func TestGetTradableSymbols_模拟盘只返回模拟盘合约(t *testing.T) {
	var hits, demoHits int
	c := newTestClient(t, serveByDemoHeader(&hits, &demoHits))

	c.SetDemo(true)
	tradable, err := c.GetTradableSymbols("SWAP")
	if err != nil {
		t.Fatal(err)
	}
	if len(tradable) != 1 || !tradable["AAOI-USDT-SWAP"] {
		t.Fatalf("模拟盘只上线 AAOI，实际 %v", tradable)
	}
	if tradable["ONLYLIVE-USDT-SWAP"] {
		t.Fatal("实盘独有的合约不该出现在模拟盘可交易集合（会刷 51001）")
	}
}

// TestGetInstruments_State字段被解析
//
// State 是新加的字段，GetTradableSymbols 的过滤完全依赖它。
func TestGetInstruments_State字段被解析(t *testing.T) {
	var hits, demoHits int
	c := newTestClient(t, serveByDemoHeader(&hits, &demoHits))

	c.SetDemo(false)
	insts, err := c.GetInstruments("SWAP")
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, i := range insts {
		states[i.InstID] = i.State
	}
	if states["AAOI-USDT-SWAP"] != "live" {
		t.Fatalf("AAOI state 应为 live，实际 %q", states["AAOI-USDT-SWAP"])
	}
	if states["DEAD-USDT-SWAP"] != "suspend" {
		t.Fatalf("DEAD state 应为 suspend，实际 %q", states["DEAD-USDT-SWAP"])
	}
}
