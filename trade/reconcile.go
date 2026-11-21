// trade/reconcile.go — [P0-1] OKX 成交台账 ↔ trades.db 自动对账引擎
//
// 动机: trades.db 不可信(漏单 / entry_time 记成同步时间 / 亏损低估, 实测 ONE 真实
// -3.68U 含强平罚款只记 -1.84)。真相源是 OKX:
//
//	GET /api/v5/account/positions-history?instType=SWAP
//	- realizedPnl = pnl+fee+fundingFee+liqPenalty (含费净盈亏, OKX 文档口径)
//	- cTime      = 真实开仓时刻
//	- uTime      = 平仓时刻 (返回按 uTime 倒序)
//	- type=3     = 强平 (1=部分平仓 2=全部平仓 4=部分强平 5=ADL)
//
// 本文件 = 对账引擎 + trades.db 真账回写辅助。原"本文件只读对账、绝不改账"已不成立
// (UpdateTradeTruth 就在这里, 按 OKX 覆盖 trades.db 失真字段, 由 ledger_sync 调用)——
// 真实铁律: 只改不删(回写仅覆盖 OKX 有真值的失真字段, 永不删除记录),
// 绝不做任何自动停机/熔断/减仓动作; Reconcile() 本身纯只读, 差异只做报告与告警。
package trade

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ============ 差异分类 ============

const (
	DiffMissingInDB  = "MISSING_IN_DB"   // ① 漏单: OKX 有成交, trades.db 无记录
	DiffMissingInOKX = "MISSING_IN_OKX"  // ② 多单: trades.db 有记录, OKX 无成交
	DiffEntrySkew    = "ENTRY_TIME_SKEW" // ③ entry_time 偏差 > 5min
	DiffPnlMismatch  = "PNL_MISMATCH"    // ④ realizedPnl 偏差 > 0.1U
	DiffLiquidation  = "LIQUIDATION"     // ⑤ 强平单 (type=3) 标记
)

// ============ 数据模型 ============

// OKXPosition 一条 OKX positions-history 平仓记录(归一化后)
type OKXPosition struct {
	InstID      string    // 合约, 如 BTC-USDT-SWAP
	Type        string    // 1=部分平仓 2=全部平仓 3=强平 4=部分强平 5=ADL
	CTime       time.Time // 真实开仓时刻
	UTime       time.Time // 平仓时刻
	RealizedPnl float64   // 含费净盈亏 USDT (realizedPnl = pnl+fee+fundingFee+liqPenalty)
	Pnl         float64   // 已实现盈亏(不含费, 原始 pnl 字段)
	Fee         float64   // 手续费
	LiqPenalty  float64   // 强平罚款
	OpenPx      float64   // 开仓价 (台账样例口径)
	ClosePx     float64   // 平仓价
	Direction   string    // long / short
	HoldMin     float64   // 持仓分钟
}

// IsLiquidation 是否强平单 (type=3)
func (p OKXPosition) IsLiquidation() bool { return p.Type == "3" }

// DBTrade 一条 trades.db 成交记录(只读投影)
type DBTrade struct {
	ID          int64
	Symbol      string
	Side        string
	EntryPrice  float64
	ExitPrice   float64
	Size        float64
	PnL         float64
	PnlPct      float64
	Fee         float64
	CloseReason string
	Account     string
	EntryTime   time.Time
	ExitTime    time.Time
}

// Diff 一条对账差异
type Diff struct {
	Kind   string // 上面 5 个常量之一
	Symbol string
	Detail string
	OKX    *OKXPosition // 可能为 nil (多单时)
	DB     *DBTrade     // 可能为 nil (漏单时)
}

// ReconcileReport 结构化差异报告
type ReconcileReport struct {
	GeneratedAt  time.Time
	Since        time.Time // 对账窗口起点(两侧都按平仓时间过滤)
	OKXCount     int       // 窗口内 OKX 平仓记录数
	DBCount      int       // 窗口内 DB 成交记录数
	MatchedCount int       // 成功配对数
	Diffs        []Diff
}

// Count 统计某类差异数量
func (r *ReconcileReport) Count(kind string) int {
	n := 0
	for _, d := range r.Diffs {
		if d.Kind == kind {
			n++
		}
	}
	return n
}

// Summary 各类差异计数
func (r *ReconcileReport) Summary() map[string]int {
	m := map[string]int{}
	for _, d := range r.Diffs {
		m[d.Kind]++
	}
	return m
}

// Clean 是否零差异 (强平标记属信息性, 不计入"脏")
func (r *ReconcileReport) Clean() bool {
	return r.Count(DiffMissingInDB) == 0 && r.Count(DiffMissingInOKX) == 0 &&
		r.Count(DiffEntrySkew) == 0 && r.Count(DiffPnlMismatch) == 0
}

// Format 结构化差异报告(纯文本表格)
func (r *ReconcileReport) Format() string {
	var b strings.Builder
	b.WriteString("=== OKX ↔ trades.db 对账报告 ===\n")
	fmt.Fprintf(&b, "生成时间: %s\n", r.GeneratedAt.Format("2006-01-02 15:04:05 -0700"))
	if !r.Since.IsZero() {
		fmt.Fprintf(&b, "对账窗口: %s 起至今\n", r.Since.Format("2006-01-02 15:04:05"))
	}
	fmt.Fprintf(&b, "OKX 平仓记录: %d  |  DB 成交记录: %d  |  配对成功: %d\n",
		r.OKXCount, r.DBCount, r.MatchedCount)
	fmt.Fprintf(&b, "差异合计: %d  [漏单%s: %d] [多单%s: %d] [entry_time偏差%s: %d] [盈亏偏差%s: %d] [强平%s: %d]\n",
		len(r.Diffs), DiffMissingInDB, r.Count(DiffMissingInDB),
		DiffMissingInOKX, r.Count(DiffMissingInOKX),
		DiffEntrySkew, r.Count(DiffEntrySkew),
		DiffPnlMismatch, r.Count(DiffPnlMismatch),
		DiffLiquidation, r.Count(DiffLiquidation))
	if len(r.Diffs) == 0 {
		b.WriteString("--- 无差异 ---\n")
		return b.String()
	}
	b.WriteString("--- 差异明细 ---\n")
	// 稳定输出顺序: 按 类别 → 合约 → 时间
	diffs := make([]Diff, len(r.Diffs))
	copy(diffs, r.Diffs)
	sort.SliceStable(diffs, func(i, j int) bool {
		if diffs[i].Kind != diffs[j].Kind {
			return diffs[i].Kind < diffs[j].Kind
		}
		return diffs[i].Symbol < diffs[j].Symbol
	})
	for _, d := range diffs {
		fmt.Fprintf(&b, "[%s] %-18s %s\n", d.Kind, d.Symbol, d.Detail)
	}
	return b.String()
}

// ============ 对账核心 ============

// ReconcileOptions 对账容差
type ReconcileOptions struct {
	MatchTolerance     time.Duration // 配对容差: DB exit_time 与 OKX uTime 最大允许偏差
	EntrySkewTolerance time.Duration // ③ 判定阈值: entry_time 偏差
	PnlTolerance       float64       // ④ 判定阈值: realizedPnl 偏差 (USDT)
}

// DefaultReconcileOptions 默认容差。
// 配对窗口取 2h: DB exit_time 也可能滞后(结算/补写), 过窄会把同一笔误判成"漏单+多单"两条。
// entry_time / pnl 判定阈值按需求固定 5min / 0.1U。
func DefaultReconcileOptions() ReconcileOptions {
	return ReconcileOptions{
		MatchTolerance:     2 * time.Hour,
		EntrySkewTolerance: 5 * time.Minute,
		PnlTolerance:       0.1,
	}
}

// ============ 配对 (Reconcile 与 ledger_sync 共用, 口径强制一致) ============

// pxMatch [P2 价格指纹] 两价格是否同一成交价(相对容差 1e-6)。任一方未知(<=0)视为不匹配。
func pxMatch(a, b float64) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	scale := math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
	return math.Abs(a-b) <= 1e-6*scale
}

// pairQuality 配对指纹质量分级(数字小=更可信):
//
//	0 = 价格指纹+盈亏指纹都对上(几乎必是同一笔)
//	1 = 只有价格指纹对上
//	2 = 只有盈亏指纹对上
//	3 = 都没对上(仅时间邻近)
//
// [P2 贪心配对防错配] 同币多笔同窗口时, 纯"平仓时刻最近邻"贪心会拿错行, 而错的行会被
// 真账覆盖(UpdateTradeTruth)= 记账损坏; 先看指纹再看时间。
func pairQuality(okx *OKXPosition, db *DBTrade, opt ReconcileOptions) int {
	px := pxMatch(db.EntryPrice, okx.OpenPx) && pxMatch(db.ExitPrice, okx.ClosePx)
	pnl := abs(db.PnL-okx.RealizedPnl) <= opt.PnlTolerance
	switch {
	case px && pnl:
		return 0
	case px:
		return 1
	case pnl:
		return 2
	}
	return 3
}

// matchOKXDB [P2 贪心配对防错配] OKX 平仓记录 ↔ DB 成交记录配对, 返回 map[okx下标]db下标。
// 候选 = 同合约 + |DB exit_time − OKX uTime| ≤ MatchTolerance; 全局按
// (指纹质量 价格>盈亏, 平仓时刻偏差, 下标) 排序后贪心独占配对 ——
// 同币多笔时优先价格/盈亏指纹而不是谁离得近, 防止 4 笔同币微止损交叉错配。
// 未出现在返回值里的 okx=漏单, 未被占用的 db=多单。
func matchOKXDB(okxTrades []OKXPosition, dbTrades []DBTrade, opt ReconcileOptions) map[int]int {
	type cand struct {
		okxIdx, dbIdx int
		quality       int
		dt            time.Duration
	}
	var cands []cand
	for i := range okxTrades {
		for j := range dbTrades {
			if !symbolEq(dbTrades[j].Symbol, okxTrades[i].InstID) {
				continue
			}
			dt := absDur(dbTrades[j].ExitTime.Sub(okxTrades[i].UTime))
			if dt > opt.MatchTolerance {
				continue
			}
			cands = append(cands, cand{i, j, pairQuality(&okxTrades[i], &dbTrades[j], opt), dt})
		}
	}
	sort.SliceStable(cands, func(a, b int) bool {
		if cands[a].quality != cands[b].quality {
			return cands[a].quality < cands[b].quality
		}
		if cands[a].dt != cands[b].dt {
			return cands[a].dt < cands[b].dt
		}
		if cands[a].okxIdx != cands[b].okxIdx {
			return cands[a].okxIdx < cands[b].okxIdx
		}
		return cands[a].dbIdx < cands[b].dbIdx
	})
	m := make(map[int]int, len(cands))
	usedDB := make([]bool, len(dbTrades))
	for _, c := range cands {
		if _, taken := m[c.okxIdx]; taken || usedDB[c.dbIdx] {
			continue
		}
		m[c.okxIdx] = c.dbIdx
		usedDB[c.dbIdx] = true
	}
	return m
}

// Reconcile 逐笔对账: OKX(真相源) vs trades.db。
// 配对策略 [P2 贪心配对防错配]: 同合约内先按价格/盈亏指纹、再按平仓时刻偏差全局贪心独占配对
// (matchOKXDB, 与 ledger_sync 完全同口径); 未配对 OKX 记录=漏单, 未配对 DB 记录=多单。
func Reconcile(okxTrades []OKXPosition, dbTrades []DBTrade, opt ReconcileOptions) *ReconcileReport {
	if opt.MatchTolerance <= 0 {
		opt.MatchTolerance = DefaultReconcileOptions().MatchTolerance
	}
	if opt.EntrySkewTolerance <= 0 {
		opt.EntrySkewTolerance = DefaultReconcileOptions().EntrySkewTolerance
	}
	if opt.PnlTolerance <= 0 {
		opt.PnlTolerance = DefaultReconcileOptions().PnlTolerance
	}

	rep := &ReconcileReport{GeneratedAt: time.Now(), OKXCount: len(okxTrades), DBCount: len(dbTrades)}
	matched := matchOKXDB(okxTrades, dbTrades, opt)
	usedDB := make([]bool, len(dbTrades))

	for i := range okxTrades {
		okx := &okxTrades[i]
		best, ok := matched[i]
		if !ok {
			rep.Diffs = append(rep.Diffs, Diff{
				Kind:   DiffMissingInDB,
				Symbol: okx.InstID,
				Detail: fmt.Sprintf("OKX平仓 %s pnl=%.4f (type=%s%s) 在 trades.db 无记录",
					fmtTime(okx.UTime), okx.RealizedPnl, okx.Type, liqSuffix(*okx)),
				OKX: okx,
			})
			if okx.IsLiquidation() {
				rep.Diffs = append(rep.Diffs, liqDiff(okx, nil))
			}
			continue
		}
		usedDB[best] = true
		rep.MatchedCount++
		db := &dbTrades[best]

		// ③ entry_time 偏差: DB entry_time 应等于 OKX cTime(真实开仓时刻)
		skew := absDur(db.EntryTime.Sub(okx.CTime))
		if skew > opt.EntrySkewTolerance {
			rep.Diffs = append(rep.Diffs, Diff{
				Kind:   DiffEntrySkew,
				Symbol: okx.InstID,
				Detail: fmt.Sprintf("entry_time偏差 %s: DB=%s OKX=%s (差%.1fmin, DB疑似记成同步/重启时间)",
					fmtTime(okx.UTime), fmtTime(db.EntryTime), fmtTime(okx.CTime), skew.Minutes()),
				OKX: okx, DB: db,
			})
		}
		// ④ realizedPnl 偏差: OKX realizedPnl=含费净盈亏(含强平罚款), DB pnl 可能低估
		dp := db.PnL - okx.RealizedPnl
		if abs(dp) > opt.PnlTolerance {
			rep.Diffs = append(rep.Diffs, Diff{
				Kind:   DiffPnlMismatch,
				Symbol: okx.InstID,
				Detail: fmt.Sprintf("盈亏偏差 %s: DB.pnl=%.4f OKX.realizedPnl=%.4f (差%+.4fU%s)",
					fmtTime(okx.UTime), db.PnL, okx.RealizedPnl, dp, liqSuffix(*okx)),
				OKX: okx, DB: db,
			})
		}
		// ⑤ 强平标记 (信息性, 不代表账错)
		if okx.IsLiquidation() {
			rep.Diffs = append(rep.Diffs, liqDiff(okx, db))
		}
	}

	// ② 多单: DB 有 OKX 无
	for j := range dbTrades {
		if usedDB[j] {
			continue
		}
		db := &dbTrades[j]
		rep.Diffs = append(rep.Diffs, Diff{
			Kind:   DiffMissingInOKX,
			Symbol: db.Symbol,
			Detail: fmt.Sprintf("DB成交(exit %s pnl=%.4f) 在 OKX positions-history 无对应平仓记录",
				fmtTime(db.ExitTime), db.PnL),
			DB: db,
		})
	}
	return rep
}

func liqDiff(okx *OKXPosition, db *DBTrade) Diff {
	d := Diff{Kind: DiffLiquidation, Symbol: okx.InstID, OKX: okx, DB: db}
	d.Detail = fmt.Sprintf("强平单 type=3: 平仓 %s realizedPnl=%.4f liqPenalty=%.4f",
		fmtTime(okx.UTime), okx.RealizedPnl, okx.LiqPenalty)
	if db != nil {
		d.Detail += fmt.Sprintf(" (DB.pnl=%.4f)", db.PnL)
	}
	return d
}

func liqSuffix(p OKXPosition) string {
	if p.IsLiquidation() {
		return ", 强平含罚款"
	}
	return ""
}

func symbolEq(a, b string) bool { return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) }

func abs(d float64) float64 {
	if d < 0 {
		return -d
	}
	return d
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("01-02 15:04:05")
}

// FilterOKXSince 只保留 uTime(平仓时刻) >= since 的记录
func FilterOKXSince(pos []OKXPosition, since time.Time) []OKXPosition {
	if since.IsZero() {
		return pos
	}
	out := make([]OKXPosition, 0, len(pos))
	for _, p := range pos {
		if !p.UTime.Before(since) {
			out = append(out, p)
		}
	}
	return out
}

// ============ OKX API: positions-history 分页拉全 ============

// OKXAPI 只读 OKX 私有接口客户端(仅 positions-history, 与 okx.Client 交易链路完全隔离)
type OKXAPI struct {
	APIKey     string
	Secret     string
	Passphrase string
	BaseURL    string // 默认 https://www.okx.com
	ProxyURL   string // 如 http://127.0.0.1:7890, 空=直连
	UserAgent  string // 必带, 否则 OKX 返回 403
	httpClient *http.Client
	maxPages   int // 分页安全阀, 默认 500
}

// NewOKXAPI 创建只读对账客户端。proxyURL 为空则直连。
func NewOKXAPI(apiKey, secret, passphrase, proxyURL string) *OKXAPI {
	a := &OKXAPI{
		APIKey:     apiKey,
		Secret:     secret,
		Passphrase: passphrase,
		BaseURL:    "https://www.okx.com",
		ProxyURL:   proxyURL,
		UserAgent:  "QuantEngine-Go/1.0",
		maxPages:   500,
	}
	transport := &http.Transport{}
	if proxyURL != "" {
		if u, err := url.Parse(proxyURL); err == nil {
			transport.Proxy = http.ProxyURL(u)
		}
	}
	a.httpClient = &http.Client{Transport: transport, Timeout: 30 * time.Second}
	return a
}

// LoadOKXAPIFromConfig 从 config.json 的密钥段(默认 okx_real)加载实盘对账客户端,
// 代理取顶层 "proxy" 键(缺省 127.0.0.1:7890 直连留空)。
func LoadOKXAPIFromConfig(cfgPath, section string) (*OKXAPI, error) {
	if section == "" {
		section = "okx_real"
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("读取 config 失败 %s: %w", cfgPath, err)
	}
	var cfg map[string]interface{}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("解析 config 失败 %s: %w", cfgPath, err)
	}
	sec, _ := cfg[section].(map[string]interface{})
	if sec == nil {
		return nil, fmt.Errorf("config %s 缺少密钥段 %q", cfgPath, section)
	}
	get := func(m map[string]interface{}, k string) string {
		s, _ := m[k].(string)
		return strings.TrimSpace(s)
	}
	apiKey, secret, pass := get(sec, "api_key"), get(sec, "secret_key"), get(sec, "passphrase")
	if apiKey == "" || secret == "" || pass == "" {
		return nil, fmt.Errorf("config %s 段 %q 密钥不完整(need api_key/secret_key/passphrase)", cfgPath, section)
	}
	proxy := get(cfg, "proxy")
	return NewOKXAPI(apiKey, secret, pass, proxy), nil
}

// FetchPositionsHistory 分页拉全 SWAP 平仓历史(uTime 倒序, after=ts 向前翻页)。
// 失败重试 3 次带指数退避; 403 单独给出 User-Agent/代理排查提示。
func (a *OKXAPI) FetchPositionsHistory() ([]OKXPosition, error) {
	var out []OKXPosition
	after := ""
	for page := 0; page < a.maxPages; page++ {
		q := url.Values{}
		q.Set("instType", "SWAP")
		q.Set("limit", "100")
		if after != "" {
			q.Set("after", after)
		}
		recs, err := a.getPage("/api/v5/account/positions-history?" + q.Encode())
		if err != nil {
			return nil, err
		}
		if len(recs) == 0 {
			break
		}
		lastUTime := ""
		for _, m := range recs {
			p, ok := normalizePos(m)
			if !ok {
				continue
			}
			out = append(out, p)
			lastUTime = strOf(m["uTime"])
		}
		// 翻页游标: uTime(倒序); 游标不前进说明到底/异常, 停止防止死循环
		if lastUTime == "" || lastUTime == after {
			break
		}
		after = lastUTime
		if len(recs) < 100 {
			break
		}
	}
	return out, nil
}

// getPage 单页请求: 3 次重试 + 指数退避(1s/2s/4s)
func (a *OKXAPI) getPage(path string) ([]map[string]interface{}, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(1<<uint(attempt)) * time.Second) // 2s, 4s (第二次起)
		}
		data, err := a.signedGET(path)
		if err != nil {
			lastErr = err
			continue
		}
		var envelope struct {
			Code string                   `json:"code"`
			Msg  string                   `json:"msg"`
			Data []map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			lastErr = fmt.Errorf("解析 OKX 响应失败(疑似代理/网关 HTML 错误页): %w", err)
			continue
		}
		if envelope.Code != "" && envelope.Code != "0" {
			lastErr = fmt.Errorf("OKX 返回错误 code=%s msg=%s", envelope.Code, envelope.Msg)
			// 鉴权/参数类错误重试无意义, 直接返回
			if envelope.Code == "50113" || envelope.Code == "50111" {
				return nil, lastErr
			}
			continue
		}
		return envelope.Data, nil
	}
	return nil, fmt.Errorf("positions-history 拉取失败(重试3次): %w", lastErr)
}

// signedGET HMAC-SHA256 签名 GET (OK-ACCESS-SIGN = base64(hmac(secret, ts+METHOD+path+body)))
func (a *OKXAPI) signedGET(path string) ([]byte, error) {
	ts := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	mac := hmac.New(sha256.New, []byte(a.Secret))
	mac.Write([]byte(ts + "GET" + path + ""))
	sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	req, err := http.NewRequest("GET", a.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("OK-ACCESS-KEY", a.APIKey)
	req.Header.Set("OK-ACCESS-SIGN", sign)
	req.Header.Set("OK-ACCESS-TIMESTAMP", ts)
	req.Header.Set("OK-ACCESS-PASSPHRASE", a.Passphrase)
	// User-Agent 必带: 不带 OKX 直接 403
	req.Header.Set("User-Agent", a.UserAgent)
	req.Header.Set("Cache-Control", "no-cache, no-store")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("网络请求失败(请检查代理 %s 是否可用): %w", a.ProxyURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 403 {
		return nil, fmt.Errorf("OKX HTTP 403: 请检查 User-Agent 是否携带(当前=%q)、代理 %s 出口是否被 OKX 拒绝、API Key 权限是否含 Read", a.UserAgent, a.ProxyURL)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		summary := string(body)
		if len(summary) > 300 {
			summary = summary[:300]
		}
		return nil, fmt.Errorf("OKX HTTP %d body=%s", resp.StatusCode, summary)
	}
	if len(bytes.TrimSpace(body)) > 0 && bytes.TrimSpace(body)[0] == '<' {
		return nil, fmt.Errorf("OKX 返回非 JSON 响应(%d 字节, 疑似代理/网关 HTML 错误页)", len(body))
	}
	return body, nil
}

// ============ 解析 (兼容两种输入: OKX 原始响应 / 台账摘要样例) ============

// ParseOKXPositions 解析平仓记录。兼容:
//  1. OKX 原始响应: {"code":"0","data":[{instId,type,cTime,uTime,realizedPnl,...}]} 或裸 data 数组
//  2. 台账摘要样例: [{sym,type,entry_cst,exit_cst,pnl_net,open_px,close_px,dir,lev,liq_penalty,...}]
//     (如 okx_ledger_0926_0929.json)
func ParseOKXPositions(raw []byte) ([]OKXPosition, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("空响应")
	}
	var recs []map[string]interface{}
	if trimmed[0] == '{' {
		var envelope struct {
			Data []map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal(trimmed, &envelope); err != nil {
			return nil, fmt.Errorf("解析 OKX 响应失败: %w", err)
		}
		recs = envelope.Data
	} else if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &recs); err != nil {
			return nil, fmt.Errorf("解析平仓记录数组失败: %w", err)
		}
	} else {
		return nil, fmt.Errorf("无法识别的响应格式(非 JSON 对象/数组)")
	}
	out := make([]OKXPosition, 0, len(recs))
	skipped := 0
	for _, m := range recs {
		if p, ok := normalizePos(m); ok {
			out = append(out, p)
		} else {
			skipped++
		}
	}
	if skipped > 0 && len(out) == 0 {
		return nil, fmt.Errorf("%d 条记录全部缺少合约标识(instId/sym), 格式不兼容", skipped)
	}
	return out, nil
}

// normalizePos 归一化单条记录(原始 OKX 字段名 与 台账摘要字段名 双兼容)
func normalizePos(m map[string]interface{}) (OKXPosition, bool) {
	p := OKXPosition{}
	p.InstID = firstStr(m, "instId", "sym", "instrument", "symbol")
	if p.InstID == "" {
		return p, false
	}
	p.Type = firstStr(m, "type", "closeType")
	if p.Type == "" {
		p.Type = "2"
	}
	// 时间: 原始=毫秒时间戳(cTime/uTime); 摘要=CST 字符串 "01-02 15:04"(entry_cst/exit_cst)
	if v, ok := msTime(m["cTime"]); ok {
		p.CTime = v
	} else {
		p.CTime = parseCSTNoYear(firstStr(m, "entry_cst", "entryTime"))
	}
	if v, ok := msTime(m["uTime"]); ok {
		p.UTime = v
	} else {
		p.UTime = parseCSTNoYear(firstStr(m, "exit_cst", "exitTime"))
	}
	// 盈亏: realizedPnl(含费净盈亏) 优先; 其次 pnl_net(摘要口径同为净盈亏); 兜底 pnl
	p.RealizedPnl = firstFloat(m, "realizedPnl", "pnl_net", "pnl")
	p.Pnl = firstFloat(m, "pnl", "pnlNet")
	p.Fee = firstFloat(m, "fee")
	p.LiqPenalty = firstFloat(m, "liqPenalty", "liq_penalty")
	p.OpenPx = firstFloat(m, "openAvgPx", "openPx", "open_px", "avgPx")
	// [2026-11-21 P0] 补 closeAvgPx: OKX /account/positions-history 的平仓均价字段就是
	// closeAvgPx, 旧实现只认 closePx/close_px → ClosePx 恒 0 → ①24h 对账永远修不好
	// PENDING 行的 exit_price(11-21 三笔实证) ②配对把能配的全算成"多单"(日报 24 条差异)。
	p.ClosePx = firstFloat(m, "closeAvgPx", "closePx", "close_px")
	p.Direction = firstStr(m, "dir", "direction")
	if p.Direction == "" {
		if ps := firstStr(m, "posSide"); ps == "long" || ps == "short" {
			p.Direction = ps
		}
	}
	p.HoldMin = firstFloat(m, "hold_min", "holdMin")
	return p, true
}

func strOf(v interface{}) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		return strconv.FormatInt(int64(t), 10)
	}
	return ""
}

func firstStr(m map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if s := strOf(m[k]); s != "" {
			return s
		}
	}
	return ""
}

func firstFloat(m map[string]interface{}, keys ...string) float64 {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case float64:
			return t
		case string:
			s := strings.TrimSpace(t)
			if s == "" {
				continue
			}
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				return f
			}
		}
	}
	return 0
}

// msTime 毫秒时间戳(string 或 number) → time
func msTime(v interface{}) (time.Time, bool) {
	var ms int64
	switch t := v.(type) {
	case float64:
		ms = int64(t)
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return time.Time{}, false
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return time.Time{}, false
		}
		ms = n
	default:
		return time.Time{}, false
	}
	if ms <= 0 {
		return time.Time{}, false
	}
	// 兼容秒级时间戳
	if ms < 1e11 {
		ms *= 1000
	}
	return time.UnixMilli(ms), true
}

// parseCSTNoYear 解析 "01-02 15:04" / "01-02 15:04:05" (无年份, UTC+8)。
// 年份取当前年; 若结果超前当前 24h 以上(跨年场景), 回退一年。
func parseCSTNoYear(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	loc := time.FixedZone("CST", 8*3600)
	year := time.Now().In(loc).Year()
	for _, layout := range []string{"01-02 15:04", "01-02 15:04:05", "2006-01-02 15:04", "2006-01-02 15:04:05"} {
		full := s
		if !strings.HasPrefix(s, "20") {
			full = fmt.Sprintf("%04d-%s", year, s)
		}
		lt := "2006-01-02 15:04"
		if strings.Count(full, ":") == 2 {
			lt = "2006-01-02 15:04:05"
		}
		if strings.HasPrefix(layout, "2006") && !strings.HasPrefix(s, "20") {
			continue
		}
		if t, err := time.ParseInLocation(lt, full, loc); err == nil {
			if t.After(time.Now().Add(24 * time.Hour)) {
				t = t.AddDate(-1, 0, 0)
			}
			return t
		}
	}
	return time.Time{}
}

// ============ trades.db 侧(真账回写) ============

// UpdateTradeTruth [P0 2026-09-29 真账同步] 按 OKX positions-history 覆盖失真字段。
// 修 entry_time/exit_time/pnl/fee/exit_price/pnl_pct 六列(三类失真全在其中), 其他列不动。
// [P1-7] 原来漏修 exit_price: PENDING/错价行配对后价格仍留假值(统计口径按 exit_price>0 过滤,假价会漏进 PF)。
// [P2] pnl_pct 与真账同步: 只改 pnl 不改 pct 会让行内自相矛盾(盈亏修正了, 百分比还留旧值)。
// exitPrice <= 0 表示"OKX 未给平仓价", 此时保留行内原价 —— 绝不把已知价抹成 0。
// fee: USDT 金额(OKX fee 口径, 含符号) [P1-6]: fee 列只存金额, 费率在 fee_rate 列。
func (t *TradeDB) UpdateTradeTruth(id int64, entryTime, exitTime time.Time, pnl, fee, exitPrice, pnlPct float64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err := t.db.Exec(`UPDATE trades SET entry_time=?, exit_time=?, pnl=?, fee=?,
		exit_price=CASE WHEN ? > 0 THEN ? ELSE exit_price END, pnl_pct=? WHERE id=?`,
		entryTime, exitTime, pnl, fee, exitPrice, exitPrice, pnlPct, id)
	if err != nil {
		log.Printf("[DB] 真账回写失败 id=%d: %v", id, err)
	}
	return err
}

// ============ trades.db 侧(只读) ============

// LoadTradesForReconcile 只读加载 trades 表投影(绝不写库)。
// since 非零时按 exit_time 过滤(exit_time 缺失时退化用 entry_time)。
// account 可选: 非空时按 WHERE account=? 过滤 —— [P1-6] 配对查询必须账户隔离,
// 否则 live 的 OKX 台账会与 demo/unknown 的 DB 行跨账户错配(两盘漂移混记账本实证)。
// 不传 = 不过滤(旧调用方兼容, 全量报告用; 配对路径一律传 account)。
func (t *TradeDB) LoadTradesForReconcile(since time.Time, account ...string) ([]DBTrade, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	q := `SELECT id, symbol, side, entry_price, exit_price, size, pnl, pnl_pct, fee,
		close_reason, account, entry_time, exit_time FROM trades`
	var qargs []interface{}
	if len(account) > 0 && account[0] != "" {
		q += ` WHERE account = ?`
		qargs = append(qargs, account[0])
	}
	q += ` ORDER BY id`
	rows, err := t.db.Query(q, qargs...)
	if err != nil {
		return nil, fmt.Errorf("查询 trades 表失败: %w", err)
	}
	defer rows.Close()
	var out []DBTrade
	for rows.Next() {
		var d DBTrade
		// 可空列一律 Null* 扫描, 老库脏行(NULL)不得让整次对账炸掉
		var entryRaw, exitRaw interface{}
		var closeReason, acct sql.NullString
		var entryPx, exitPx, size, pnl, pnlPct, fee sql.NullFloat64
		if err := rows.Scan(&d.ID, &d.Symbol, &d.Side, &entryPx, &exitPx, &size,
			&pnl, &pnlPct, &fee, &closeReason, &acct, &entryRaw, &exitRaw); err != nil {
			return nil, fmt.Errorf("扫描 trades 行失败: %w", err)
		}
		d.EntryPrice, d.ExitPrice, d.Size, d.PnL, d.PnlPct, d.Fee = entryPx.Float64, exitPx.Float64, size.Float64, pnl.Float64, pnlPct.Float64, fee.Float64
		d.CloseReason, d.Account = closeReason.String, acct.String
		d.EntryTime = parseDBTime(entryRaw)
		d.ExitTime = parseDBTime(exitRaw)
		anchor := d.ExitTime
		if anchor.IsZero() {
			anchor = d.EntryTime
		}
		if !since.IsZero() && (anchor.IsZero() || anchor.Before(since)) {
			continue
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// parseDBTime 兼容 trades 表里各种时间落盘格式:
//   - Go time.String(): "2026-09-29 07:30:28.5957043 +0800 CST m=+31943.711667701"(带单调时钟后缀)
//   - RFC3339 / "2006-01-02 15:04:05" / 毫秒时间戳
func parseDBTime(v interface{}) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t
	case int64:
		if t > 1e11 {
			return time.UnixMilli(t)
		}
		if t > 0 {
			return time.Unix(t, 0)
		}
		return time.Time{}
	case []byte:
		return parseDBTime(string(t))
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return time.Time{}
		}
		// 剥掉单调时钟后缀 " m=+..."
		if i := strings.Index(s, " m=+"); i >= 0 {
			s = s[:i]
		}
		for _, layout := range []string{
			"2006-01-02 15:04:05.999999999 -0700 MST",
			"2006-01-02 15:04:05.999999999 -0700",
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02 15:04:05.999999999",
			"2006-01-02 15:04:05",
			"2006-01-02 15:04",
		} {
			if ts, err := time.ParseInLocation(layout, s, time.Local); err == nil {
				return ts
			}
		}
		// 纯毫秒/秒时间戳字符串
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return parseDBTime(n)
		}
		return time.Time{}
	}
	return time.Time{}
}

// ============ 报告落盘 ============

// WriteReconcileReport 写 reports/reconcile_YYYYMMDD.txt, 返回文件路径。只写报告, 不碰账。
func WriteReconcileReport(dir string, r *ReconcileReport) (string, error) {
	if dir == "" {
		dir = "reports"
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("创建报告目录失败 %s: %w", dir, err)
	}
	name := fmt.Sprintf("reconcile_%s.txt", time.Now().Format("20060102"))
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return "", fmt.Errorf("打开报告文件失败 %s: %w", path, err)
	}
	defer f.Close()
	if _, err := f.WriteString(r.Format() + "\n"); err != nil {
		return "", fmt.Errorf("写入报告失败 %s: %w", path, err)
	}
	return path, nil
}
