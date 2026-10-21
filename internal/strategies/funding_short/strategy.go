// Package funding_short — 资金费率极端做空策略 (新信息源第一枪, 2026-10-10)
//
// 信号: 最近一次【已结算】资金费率 >= thr (默认 0.001 = 0.1%/8h, 年化 >110% 的多头拥挤)
//       → 做空 (拥挤多头排队离场 = 下跌燃料)
//
// 回测依据 (long-up-regime-lab/scripts/funding_3checks.py, 加密限定+白天窗+对齐出场):
//   thr=0.10%: 前半 +0.82%/笔 64%WR, 后半 +0.56%/笔 62%WR, 与 LR 空单重叠 0%
//   剂量反应单调 0.10→0.15 越高越赚; 样本 48 笔 (费率史 6.5 个月) — 上线后影子日志攒样本复查
//
// 严谨三条 (血泪规矩):
//   ① 边界含等号: rate >= thr (回测口径 rate>=thr 含边界, 严禁 > 造成计数/决策口径分裂)
//   ② 每费率周期只触发一次: fired[symbol] = fundingTime, 同一结算周期绝不重复发信号
//   ③ 数据防陈旧 fail-closed: 缓存 >30 分钟未刷 = 不开仓 (费率是结算事实, 过期事实不交易)
package funding_short

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"quant-engine/internal/contract"
)

// newSignal 信号构建入口(可注入, 测试用): 与 contract.NewSignal 同签名。
//
//	[P2-8] 注入失败实现即可验证 fired 回滚路径(与 FetchFn 注入同一测试惯例)。
var newSignal = contract.NewSignal

// FetchFn 拉取某合约最近一次已结算费率 (可注入假实现做行为级测试)
type FetchFn func(instId string) (rate float64, fundingTime int64, err error)

type fundInfo struct {
	Rate float64
	Ft   int64 // fundingTime (结算时刻, 毫秒)
	At   time.Time
}

// Strategy 费率极端做空 (side 锁死 sell — 命名约定 *_short, strategySideOf 自动识别)
type Strategy struct {
	thr  float64
	exec contract.ExecParams
	fetch FetchFn

	mu    sync.Mutex
	cache map[string]fundInfo
	fired map[string]int64 // symbol -> 已触发的 fundingTime (确认=NewSignal 成功后生效, 见 Evaluate)
	seen  map[string]bool  // 队列去重
	queue chan string

	sigFail atomic.Int64 // [P2-8] 信号构建失败计数(计数告警; 回滚不烧周期, 但持续失败必须可见)
}

// New thr=费率阈值(小数, 0.001=0.1%/8h, 含边界); fetch=nil 时用 DefaultFetch
func New(thr float64, exec contract.ExecParams, fetch FetchFn) *Strategy {
	if thr <= 0 {
		thr = 0.001
	}
	if fetch == nil {
		fetch = DefaultFetch()
	}
	s := &Strategy{
		thr: thr, exec: exec, fetch: fetch,
		cache: map[string]fundInfo{}, fired: map[string]int64{}, seen: map[string]bool{},
		queue: make(chan string, 1024),
	}
	go s.worker()
	return s
}

func (s *Strategy) Name() string          { return "funding_short" }
func (s *Strategy) Side() contract.Side   { return contract.SideSell }
func (s *Strategy) Enabled() bool         { return s != nil }
func (s *Strategy) Exec() contract.ExecParams { return s.exec }
func (s *Strategy) Threshold() float64    { return s.thr }

// Evaluate 每次扫描被调: 缓存命中即判, 缺数据异步补拉并放行 nil (不阻塞扫描)
func (s *Strategy) Evaluate(ctx contract.MarketCtx) *contract.Signal {
	if s == nil || ctx.Symbol == "" {
		return nil
	}
	info, ok := s.lookup(ctx.Symbol)
	if !ok {
		return nil
	}
	// ③ 防陈旧 fail-closed: 超过 30 分钟的费率数据不开仓
	if time.Since(info.At) > 30*time.Minute {
		return nil
	}
	// ① 边界含等号 (与回测 rate >= thr 严格一致)
	if !(info.Rate >= s.thr) {
		return nil
	}
	// ② 每费率周期只触发一次: fired 的【生效】写入以 NewSignal 成功为准(失败 delete 回滚+计数告警),
	//   本结算周期不因一次信号构建失败被烧掉(下轮可重试)。此处先置占位仅防并发扫描同周期双发。
	s.mu.Lock()
	if s.fired[ctx.Symbol] == info.Ft {
		s.mu.Unlock()
		return nil
	}
	s.fired[ctx.Symbol] = info.Ft // 占位(P2-8: 成功即生效, 失败回滚)
	s.mu.Unlock()

	score := math.Min(info.Rate/(2*s.thr), 1.0)
	reason := fmt.Sprintf("费率=%.4f%%/8h >= %.3f%% (fundingTime=%d)", info.Rate*100, s.thr*100, info.Ft)
	logInfo("funding_short", "[费率信号] %s %s score=%.3f", ctx.Symbol, reason, score)
	sig, err := newSignal(s.Name(), contract.SideSell, ctx.Symbol, contract.SideSell,
		score, s.exec, reason, ctx.NowMs, ctx.Price)
	if err != nil {
		// [P2-8] fired 回滚: 信号没真正出 = 本周期不算已触发, 撤销占位让下轮可重试; 计数告警留痕。
		s.mu.Lock()
		if s.fired[ctx.Symbol] == info.Ft {
			delete(s.fired, ctx.Symbol)
		}
		s.mu.Unlock()
		n := s.sigFail.Add(1)
		logWarn("funding_short", "[费率信号] %s 信号构建失败(累计%d次, fired已回滚不烧周期): %v", ctx.Symbol, n, err)
		return nil
	}
	return sig
}

func (s *Strategy) lookup(sym string) (fundInfo, bool) {
	s.mu.Lock()
	info, ok := s.cache[sym]
	stale := !ok || time.Since(info.At) > 3*time.Minute
	if stale && !s.seen[sym] {
		s.seen[sym] = true
		select {
		case s.queue <- sym:
		default: // 队列满不阻塞
			s.seen[sym] = false
		}
	}
	s.mu.Unlock()
	return info, ok
}

// worker 单协程限速补拉 (2 req/s — 引擎共享 OKX 公共限速桶, 严禁抢)
func (s *Strategy) worker() {
	for sym := range s.queue {
		instId := sym
		if len(instId) < 5 || instId[len(instId)-5:] != "-SWAP" {
			instId = sym + "-USDT-SWAP"
		}
		rate, ft, err := s.fetch(instId)
		s.mu.Lock()
		s.seen[sym] = false
		if err == nil {
			s.cache[sym] = fundInfo{Rate: rate, Ft: ft, At: time.Now()}
		}
		s.mu.Unlock()
		if err != nil {
			logWarn("funding_short", "[费率拉取] %s 失败: %v", instId, err)
		}
		time.Sleep(500 * time.Millisecond) // 2 req/s
	}
}

// DefaultFetch OKX 公共接口: funding-rate-history 取最近一条已结算费率 (与回测口径同源)
// 代理: QUANT_FUND_PROXY 环境变量可覆盖, 默认 http://127.0.0.1:7890 (引擎惯例)
func DefaultFetch() FetchFn {
	proxy := os.Getenv("QUANT_FUND_PROXY")
	if proxy == "" {
		proxy = "http://127.0.0.1:7890"
	}
	tr := &http.Transport{}
	if pu, err := url.Parse(proxy); err == nil {
		tr.Proxy = http.ProxyURL(pu)
	}
	cli := &http.Client{Transport: tr, Timeout: 15 * time.Second}
	return func(instId string) (float64, int64, error) {
		u := "https://www.okx.com/api/v5/public/funding-rate-history?instId=" + instId + "&limit=1"
		req, _ := http.NewRequest("GET", u, nil)
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := cli.Do(req)
		if err != nil {
			return 0, 0, err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var r struct {
			Code string `json:"code"`
			Data []struct {
				FundingRate string `json:"fundingRate"`
				FundingTime string `json:"fundingTime"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return 0, 0, err
		}
		if r.Code != "0" || len(r.Data) == 0 {
			return 0, 0, fmt.Errorf("okx code=%s rows=%d", r.Code, len(r.Data))
		}
		var rate float64
		var ft int64
		fmt.Sscanf(r.Data[0].FundingRate, "%g", &rate)
		fmt.Sscanf(r.Data[0].FundingTime, "%d", &ft)
		return rate, ft, nil
	}
}

func logInfo(tag, format string, args ...interface{}) {
	log.Printf("[INFO ] [%s] %s", tag, fmt.Sprintf(format, args...))
}
func logWarn(tag, format string, args ...interface{}) {
	log.Printf("[WARN ] [%s] %s", tag, fmt.Sprintf(format, args...))
}
