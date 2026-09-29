package signal

// [2026-09-08 TAKER落地] taker拥挤度特征存储: 36维扩展列(索引34=z, 35=delta)
// 数据源: 录制器(scripts/recorder.py)每5分钟写 rubik.db metrics表
//   (inst=裸币名, metric='taker_ratio', value=主动买入占比∈[0,1], 5m粒度)
// 口径与训练端 ml_train_v6.taker_dims 严格对齐:
//   z[i]     = (r[i]-mean(r[i-96..i-1]))/std(r[i-96..i-1])  窗口8h不含自身
//   delta[i] = r[i]-mean(r[i-6..i-1])                        30min均值差
//   特征(t)  = z[t-1]/delta[t-1]  (shift1, 决策时t-1期bar已完整 => 无未来函数)
import (
	"database/sql"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	takerWinSize  = 96  // 8h滚动窗口
	takerKeepSize = 110 // 每币内存保留点数
	takerMinPts   = 98  // z有效最少点数(96窗+当前+冗余)
)

type TakerStore struct {
	mu     sync.Mutex
	dbPath string
	win    map[string][]float64 // inst裸名 -> 占比序列(时序)
	lastTs map[string]int64     // inst -> 增量水位
}

var (
	globalTakerStore *TakerStore
	takerOnce        sync.Once
)

// TakerExtraEnabled TAKER_EXTRA=1 时启用36维
func TakerExtraEnabled() bool {
	return os.Getenv("TAKER_EXTRA") == "1"
}

// GetTakerStore 包级单例(懒加载), 首次调用触发全量加载+后台定时刷新
func GetTakerStore() *TakerStore {
	takerOnce.Do(func() {
		dbPath := os.Getenv("TAKER_DB")
		if dbPath == "" {
			dbPath = `C:/Users/A/Desktop/text/quant-engine-go/scripts/rubik.db`
		}
		globalTakerStore = NewTakerStore(dbPath)
		go func() {
			for range time.Tick(5 * time.Minute) {
				globalTakerStore.Refresh()
			}
		}()
	})
	return globalTakerStore
}

func NewTakerStore(dbPath string) *TakerStore {
	s := &TakerStore{
		dbPath: dbPath,
		win:    make(map[string][]float64),
		lastTs: make(map[string]int64),
	}
	s.Refresh()
	return s
}

// Refresh 增量读取新行(WAL只读连接, 不阻塞录制器写)
func (s *TakerStore) Refresh() {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := sql.Open("sqlite", "file:"+s.dbPath+"?mode=ro")
	if err != nil {
		// [吞错清理] 打开只读DB失败此前静默return, 补上下文(dbPath/操作名), 逻辑不变
		logWarn("taker_store", "[taker] 打开只读DB失败(db=%s Refresh): %v", s.dbPath, err)
		return
	}
	defer db.Close()
	rows, err := db.Query("SELECT inst, ts, value FROM metrics WHERE metric='taker_ratio' AND ts > ? ORDER BY ts", s.maxTs())
	if err != nil {
		// [吞错清理] 查taker_ratio指标失败此前静默return, 补上下文(dbPath/操作名), 逻辑不变
		logWarn("taker_store", "[taker] 查taker_ratio指标失败(db=%s Refresh after ts=%d): %v", s.dbPath, s.maxTs(), err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var inst string
		var t int64
		var v float64
		if err := rows.Scan(&inst, &t, &v); err != nil {
			// [吞错清理] 行解析失败此前静默continue, 补上下文(dbPath/操作名), 逻辑不变
			logWarn("taker_store", "[taker] metrics行解析失败(db=%s Refresh), 跳过该行: %v", s.dbPath, err)
			continue
		}
		if !isFinite(v) {
			continue
		}
		w := s.win[inst]
		s.win[inst] = append(w, v)
		if len(s.win[inst]) > takerKeepSize {
			s.win[inst] = s.win[inst][len(s.win[inst])-takerKeepSize:]
		}
		if t > s.lastTs[inst] {
			s.lastTs[inst] = t
		}
	}
}

func (s *TakerStore) maxTs() int64 {
	mx := int64(0)
	for _, v := range s.lastTs {
		if v > mx {
			mx = v
		}
	}
	return mx
}

// ZDelta 返回(sym裸名映射)的taker特征; 数据不足返回(0,0)=中性
func (s *TakerStore) ZDelta(symbol string) (float64, float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst := symbol
	if i := strings.Index(symbol, "-"); i > 0 {
		inst = symbol[:i] // 'BTC-USDT-SWAP' -> 'BTC'
	}
	w := s.win[inst]
	if len(w) < takerMinPts {
		return 0, 0
	}
	n := len(w)
	cur := w[n-1]
	hist := w[n-1-takerWinSize : n-1] // 96个, 不含自身(与训练端z窗口一致)
	mu, sd := meanStd(hist)
	z := 0.0
	if sd > 1e-9 {
		z = (cur - mu) / sd
	}
	// delta = cur - mean(前6期) — 训练端 delta[t-1]=r[t-1]-mean(r[t-7..t-2])
	if n >= 7 {
		m6 := 0.0
		for _, v := range w[n-7 : n-1] {
			m6 += v
		}
		return z, cur - m6/6.0
	}
	return z, 0
}

func meanStd(x []float64) (float64, float64) {
	if len(x) == 0 {
		return 0, 0
	}
	mu := 0.0
	for _, v := range x {
		mu += v
	}
	mu /= float64(len(x))
	var ss float64
	for _, v := range x {
		ss += (v - mu) * (v - mu)
	}
	return mu, math.Sqrt(ss / float64(len(x)))
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}
