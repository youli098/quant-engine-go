package okx

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// 前端选币池子必须用实盘列表，不能跟随当前盘口。
//
// 事故：v1.28.0 让 GetInstruments 跟随 c.demo 带 x-simulated-trading 头（为修
// 51121 拒单）。副作用是 /api/symbols 走同一个 client —— 启动时 client 先
// demo=true、7 秒后才切实盘，前端在这 7 秒内拉列表就只拿到模拟盘的 141 个。
// 用户点「全选」得到 140，看着像前端 bug，实则池子本身错了（实盘有 421 个）。

// instServer 返回一个假 OKX：按有无 x-simulated-trading 头给出不同的合约列表，
// 并记录每种请求的次数（用于验证缓存命中）。
func instServer(t *testing.T) (*httptest.Server, *int, *int) {
	t.Helper()
	var mu sync.Mutex
	liveHits, demoHits := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		demo := r.Header.Get("x-simulated-trading") == "1"
		mu.Lock()
		if demo {
			demoHits++
		} else {
			liveHits++
		}
		mu.Unlock()

		// 实盘 3 个（含 1 个已下架）；模拟盘只有 1 个，且 lotSz/ctVal 与实盘不同
		rows := []map[string]string{
			{"instId": "BTC-USDT-SWAP", "state": "live", "ctVal": "0.01", "lotSz": "0.1", "minSz": "0.1"},
			{"instId": "AAOI-USDT-SWAP", "state": "live", "ctVal": "1", "lotSz": "0.01", "minSz": "0.01"},
			{"instId": "OLD-USDT-SWAP", "state": "suspend", "ctVal": "1", "lotSz": "1", "minSz": "1"},
		}
		if demo {
			rows = []map[string]string{
				{"instId": "AAOI-USDT-SWAP", "state": "live", "ctVal": "1", "lotSz": "1", "minSz": "1"},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": rows})
	}))
	t.Cleanup(srv.Close)
	return srv, &liveHits, &demoHits
}

func newInstClient(t *testing.T, srv *httptest.Server, demo bool) *Client {
	t.Helper()
	c := NewClient("k", "s", "p", "") // 第4参是 proxyURL，不是 demo
	c.SetBaseURL(srv.URL)
	c.SetDemo(demo)
	return c
}

func ids(insts []Instrument) []string {
	out := make([]string, 0, len(insts))
	for _, i := range insts {
		out = append(out, i.InstID)
	}
	return out
}

func TestGetInstrumentsLive_不跟随demo标志(t *testing.T) {
	srv, _, _ := instServer(t)

	for _, demo := range []bool{true, false} {
		t.Run(fmt.Sprintf("client.demo=%v", demo), func(t *testing.T) {
			c := newInstClient(t, srv, demo)

			live, err := c.GetInstrumentsLive("SWAP")
			if err != nil {
				t.Fatalf("GetInstrumentsLive: %v", err)
			}
			if len(live) != 3 {
				t.Fatalf("实盘列表应有 3 个，得到 %d: %v", len(live), ids(live))
			}

			// 交易路径仍跟随 demo：模拟盘只有 1 个
			cur, err := c.GetInstruments("SWAP")
			if err != nil {
				t.Fatalf("GetInstruments: %v", err)
			}
			want := 3
			if demo {
				want = 1
			}
			if len(cur) != want {
				t.Fatalf("demo=%v 时交易路径应有 %d 个，得到 %d: %v",
					demo, want, len(cur), ids(cur))
			}
		})
	}
}

func TestGetInstruments_两盘缓存互不覆盖(t *testing.T) {
	srv, liveHits, demoHits := instServer(t)
	c := newInstClient(t, srv, true) // 模拟盘

	// 交替调用：若共用一份缓存，后一次会覆盖前一次，规格就串了
	for i := 0; i < 3; i++ {
		demoInsts, err := c.GetInstruments("SWAP")
		if err != nil {
			t.Fatal(err)
		}
		liveInsts, err := c.GetInstrumentsLive("SWAP")
		if err != nil {
			t.Fatal(err)
		}
		if len(demoInsts) != 1 || len(liveInsts) != 3 {
			t.Fatalf("第%d轮 缓存串味: demo=%d(want 1) live=%d(want 3)",
				i+1, len(demoInsts), len(liveInsts))
		}
	}
	// 每个盘口只该真正请求一次（其余命中缓存）
	if *demoHits != 1 || *liveHits != 1 {
		t.Fatalf("缓存未生效: demo 请求 %d 次、live 请求 %d 次，各应为 1", *demoHits, *liveHits)
	}

	// 同一合约在两盘的规格必须各自保留（AAOI lotSz 实盘 0.01 / 模拟盘 1）
	lotOf := func(insts []Instrument, id string) float64 {
		for _, i := range insts {
			if i.InstID == id {
				return i.LotSz
			}
		}
		return -1
	}
	d, _ := c.GetInstruments("SWAP")
	l, _ := c.GetInstrumentsLive("SWAP")
	if got := lotOf(d, "AAOI-USDT-SWAP"); got != 1 {
		t.Fatalf("模拟盘 AAOI lotSz 应为 1，得到 %v", got)
	}
	if got := lotOf(l, "AAOI-USDT-SWAP"); got != 0.01 {
		t.Fatalf("实盘 AAOI lotSz 应为 0.01，得到 %v", got)
	}
}

func TestGetTradableSymbolsLive_过滤非live(t *testing.T) {
	srv, _, _ := instServer(t)
	c := newInstClient(t, srv, true)

	live, err := c.GetTradableSymbolsLive("SWAP")
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 2 {
		t.Fatalf("实盘可交易应有 2 个（第3个 state=suspend），得到 %d: %v", len(live), live)
	}
	if live["OLD-USDT-SWAP"] {
		t.Fatal("state=suspend 的合约不该出现在可交易集合里")
	}
	for _, id := range []string{"BTC-USDT-SWAP", "AAOI-USDT-SWAP"} {
		if !live[id] {
			t.Fatalf("%s 应可交易", id)
		}
	}

	// 当前盘口版本仍只看模拟盘
	cur, err := c.GetTradableSymbols("SWAP")
	if err != nil {
		t.Fatal(err)
	}
	if len(cur) != 1 || !cur["AAOI-USDT-SWAP"] {
		t.Fatalf("模拟盘可交易应只有 AAOI，得到 %v", cur)
	}
}

func TestSetDemo_切盘清两份缓存(t *testing.T) {
	srv, liveHits, demoHits := instServer(t)
	c := newInstClient(t, srv, true)

	_, _ = c.GetInstruments("SWAP")     // demo 请求 1
	_, _ = c.GetInstrumentsLive("SWAP") // live 请求 1
	if *demoHits != 1 || *liveHits != 1 {
		t.Fatalf("预热失败: demo=%d live=%d", *demoHits, *liveHits)
	}

	c.SetDemo(false) // 切盘：两份缓存都该作废
	// 切实盘后两个方法用的是同一个 key(live)：第一次真请求，第二次命中缓存
	_, _ = c.GetInstruments("SWAP")
	_, _ = c.GetInstrumentsLive("SWAP")
	if *liveHits != 2 {
		t.Fatalf("切盘应作废 live 缓存并重拉一次（共2次），实际 %d 次", *liveHits)
	}
	if *demoHits != 1 {
		t.Fatalf("切到实盘后不该再请求 demo，实际 %d 次", *demoHits)
	}

	// 同值 SetDemo 不该清缓存
	before := *liveHits
	c.SetDemo(false)
	_, _ = c.GetInstrumentsLive("SWAP")
	if *liveHits != before {
		t.Fatalf("同值 SetDemo 不该作废缓存，请求数从 %d 变成 %d", before, *liveHits)
	}
}

func TestInvalidateInstruments_清两份(t *testing.T) {
	srv, liveHits, demoHits := instServer(t)
	c := newInstClient(t, srv, true)

	_, _ = c.GetInstruments("SWAP")
	_, _ = c.GetInstrumentsLive("SWAP")
	c.InvalidateInstruments()
	_, _ = c.GetInstruments("SWAP")
	_, _ = c.GetInstrumentsLive("SWAP")

	if *demoHits != 2 || *liveHits != 2 {
		t.Fatalf("InvalidateInstruments 应清掉两份: demo=%d live=%d，各应为 2",
			*demoHits, *liveHits)
	}
}

func TestGetInstruments_坏合约不拖垮全部(t *testing.T) {
	// OKX 新上线合约的数值字段可能是空字符串；ctVal 缺失会让张数算错 100~10000 倍，
	// 必须跳过该合约而不是用默认值，也不能让它导致整个响应解析失败。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []map[string]string{
			{"instId": "GOOD-USDT-SWAP", "state": "live", "ctVal": "1", "lotSz": "0.1"},
			{"instId": "NEW-USDT-SWAP", "state": "live", "ctVal": "", "lotSz": ""}, // ctVal 空
			{"instId": "", "state": "live", "ctVal": "1"},                          // instId 空
		}})
	}))
	defer srv.Close()

	c := newInstClient(t, srv, false)
	insts, err := c.GetInstrumentsLive("SWAP")
	if err != nil {
		t.Fatalf("坏合约不该让整个请求失败: %v", err)
	}
	if len(insts) != 1 || insts[0].InstID != "GOOD-USDT-SWAP" {
		t.Fatalf("应只保留 GOOD，得到 %v", ids(insts))
	}
}

func TestGetInstruments_过期后接口故障回退旧缓存(t *testing.T) {
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"code":"50011","msg":"rate limit"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []map[string]string{
			{"instId": "BTC-USDT-SWAP", "state": "live", "ctVal": "0.01", "lotSz": "0.1"},
		}})
	}))
	defer srv.Close()

	c := newInstClient(t, srv, false)
	if _, err := c.GetInstrumentsLive("SWAP"); err != nil {
		t.Fatal(err)
	}

	// 把缓存时间戳拨回 2 小时前（同包测试可直接改私有字段），模拟自然过期。
	// 不能用 InvalidateInstruments —— 它是「规格不可信」语义，故意不留回退余地。
	key := instKey{instType: "SWAP", demo: false}
	c.instMu.Lock()
	ent := c.instCache[key]
	ent.at = ent.at.Add(-2 * time.Hour)
	c.instCache[key] = ent
	c.instMu.Unlock()

	fail = true
	insts, err := c.GetInstrumentsLive("SWAP")
	if err != nil {
		t.Fatalf("过期 + 接口故障时应回退旧缓存而非报错: %v", err)
	}
	if len(insts) != 1 || insts[0].InstID != "BTC-USDT-SWAP" {
		t.Fatalf("回退后应仍有 BTC，得到 %v", ids(insts))
	}
}

func TestInvalidateInstruments_不回退旧缓存(t *testing.T) {
	// 51121 语义：本地规格已被证伪，拿旧规格重试只会每轮都失败。
	// 所以 Invalidate 之后即使接口挂了，也必须报错，不能悄悄用旧规格下单。
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"code":"50011","msg":"rate limit"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": "0", "data": []map[string]string{
			{"instId": "BTC-USDT-SWAP", "state": "live", "ctVal": "0.01", "lotSz": "0.1"},
		}})
	}))
	defer srv.Close()

	c := newInstClient(t, srv, false)
	if _, err := c.GetInstrumentsLive("SWAP"); err != nil {
		t.Fatal(err)
	}
	c.InvalidateInstruments()
	fail = true
	if _, err := c.GetInstrumentsLive("SWAP"); err == nil {
		t.Fatal("Invalidate 后规格不可信，接口故障时必须报错而不是回退旧缓存")
	}
}
