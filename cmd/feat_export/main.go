package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"quant-engine/okx"
	"quant-engine/signal"
)

const (
	TrainDays = 50
	ValDays   = 10
)

var FutureBars int = 4
var Edge float64 = 0.5
var FeePct float64 = 0.08
var LabelType string = "mom"
var OutDir string = "ml_go_feat"
var SplitRatio float64 = 0 // 0=按天数切分; >0=按位置前split_ratio训后(1-split)验+回测
var CachePath string = ".cache_5m_60d.json"

// sample 训练样本 (package level, 供所有函数访问)
type sample struct {
	Feat []float64
	Label int // 0=long 1=short
}

// candCache 缓存结构
type candCache struct {
	Candles map[string]struct {
		Ts []int64   `json:"ts"`
		O  []float64 `json:"o"`
		H  []float64 `json:"h"`
		L  []float64 `json:"l"`
		C  []float64 `json:"c"`
	} `json:"candles"`
}

func main() {
	for _, a := range os.Args[1:] {
		if !strings.HasPrefix(a, "--") {
			CachePath = a // 裸参数 = 缓存路径
			continue
		}
		// 支持 --key=value 形式
		if eq := strings.Index(a, "="); eq > 0 {
			key, val := a[2:eq], a[eq+1:]
			switch key {
			case "future_bars":
				fmt.Sscanf(val, "%d", &FutureBars)
			case "edge":
				fmt.Sscanf(val, "%f", &Edge)
			case "label_type":
				LabelType = val
			case "out_dir":
				OutDir = val
			case "split_ratio":
				fmt.Sscanf(val, "%f", &SplitRatio)
			}
		} else {
			// 兼容纯 flag (无值)
			switch a {
			case "--future_bars":
			case "--edge":
			case "--label_type":
			case "--out_dir":
			}
		}
	}
	os.MkdirAll(OutDir, 0755)

	raw, err := os.ReadFile(CachePath)
	if err != nil {
		fmt.Println("读缓存失败:", err)
		os.Exit(1)
	}
	var cc candCache
	if err := json.Unmarshal(raw, &cc); err != nil {
		fmt.Println("解析失败:", err)
		os.Exit(1)
	}
	fmt.Printf("加载 %d 币\n", len(cc.Candles))

	var trainEnd, valEnd int64
	if SplitRatio > 0 {
		// 按位置比例切分 (每个币独立): 前 split_ratio 训, 后段 OOS
		trainEnd = -1 // 标记用位置模式
		fmt.Printf("SplitRatio 模式: 前 %.0f%% 训练, 后 %.0f%% OOS\n", SplitRatio*100, (1-SplitRatio)*100)
	} else {
		var gStart int64 = 1 << 62
		for _, c := range cc.Candles {
			if len(c.Ts) > 100 && c.Ts[0] < gStart {
				gStart = c.Ts[0]
			}
		}
		trainEnd = gStart + int64(TrainDays)*86400*1000
		valEnd = trainEnd + int64(ValDays)*86400*1000
		fmt.Printf("TrainEnd: %s  ValEnd: %s\n", time.UnixMilli(trainEnd).UTC(), time.UnixMilli(valEnd).UTC())
	}

	var trainS, valS []sample
	var btSyms []string
	var btClose, btHigh, btLow []float64
	var btTs []int64
	var btOOSFlag []int
	var btFeats [][]float64

	for sym, c := range cc.Candles {
		n := len(c.Ts)
		if n < 200 {
			continue
		}
		candles := make([]okx.Candle, n)
		for i := 0; i < n; i++ {
			candles[i] = okx.Candle{Ts: c.Ts[i], Open: c.O[i], High: c.H[i], Low: c.L[i], Close: c.C[i]}
		}
		feats := make([][]float64, n)
		for i := 80; i < n; i++ {
			fv := signal.ExtractMLFeatures(candles[i-79:i+1], 0, 0)
			if fv != nil {
				feats[i] = fv.ToSlice()
			}
		}
		for i := 80; i < n-FutureBars; i++ {
			if i < 50 {
				continue
			}
			ts := c.Ts[i]
			var inTrain, inVal bool
			if trainEnd == -1 {
				// 位置模式: 按索引比例
				splitIdx := int(float64(n) * SplitRatio)
				inTrain = i < splitIdx
				inVal = i >= splitIdx && i < n-FutureBars // 后段全为OOS(回测)
			} else {
				inTrain = ts < trainEnd
				inVal = ts >= trainEnd && ts < valEnd
			}
			if !inTrain && !inVal {
				continue
			}
			if feats[i] == nil {
				continue
			}
			label := -1
			if LabelType == "mom" {
				maxUp, maxDn := 0.0, 0.0
				for k := 1; k <= FutureBars; k++ {
					if i+k >= n {
						break
					}
					up := (c.C[i+k] - c.C[i]) / c.C[i] * 100
					dn := (c.C[i] - c.C[i+k]) / c.C[i] * 100
					if up > maxUp {
						maxUp = up
					}
					if dn > maxDn {
						maxDn = dn
					}
				}
				fl, fs := maxUp-FeePct, maxDn-FeePct
				if fl > Edge && fl > fs {
					label = 0
				} else if fs > Edge && fs > fl {
					label = 1
				}
			} else {
				fut := (c.C[i+FutureBars] - c.C[i]) / c.C[i] * 100
				fl := fut - FeePct
				fs := -fut - FeePct
				if fl > Edge && fl > fs {
					label = 0
				} else if fs > Edge && fs > fl {
					label = 1
				}
			}
			if label < 0 {
				continue
			}
			s := sample{Feat: feats[i], Label: label}
			if inTrain {
				trainS = append(trainS, s)
			} else {
				valS = append(valS, s)
			}
		}
		// 导出 OOS 回测特征+价格 (位置模式: splitIdx后; 天数模式: trainEnd~valEnd)
		splitIdx := int(float64(n) * SplitRatio)
		oosStart := splitIdx
		if trainEnd != -1 {
			oosStart = 0 // 天数模式用 ts 比较
		}
		for i := 80; i < n; i++ {
			if feats[i] == nil {
				continue
			}
			if trainEnd == -1 {
				if i < oosStart {
					continue // 只保留OOS段(位置模式)
				}
			} else {
				if c.Ts[i] < trainEnd || c.Ts[i] >= valEnd {
					continue
				}
			}
			btSyms = append(btSyms, sym)
			btClose = append(btClose, c.C[i])
			btHigh = append(btHigh, c.H[i])
			btLow = append(btLow, c.L[i])
			btTs = append(btTs, c.Ts[i])
			btFeats = append(btFeats, feats[i])
			btOOSFlag = append(btOOSFlag, 1)
		}
		_ = sym
	}

	fmt.Printf("Train: %d  Val: %d  BtTotal: %d\n", len(trainS), len(valS), len(btClose))
	trainS = balance(trainS)
	valS = balance(valS)

	writeFeat(filepath.Join(OutDir, "feat_train.txt"), samples2feat(trainS))
	writeLabels(filepath.Join(OutDir, "label_train.txt"), samples2label(trainS))
	writeFeat(filepath.Join(OutDir, "feat_val.txt"), samples2feat(valS))
	writeLabels(filepath.Join(OutDir, "label_val.txt"), samples2label(valS))
	writeFeat(filepath.Join(OutDir, "feat_bt.txt"), btFeats)
	writeBT(filepath.Join(OutDir, "bt_data.json"), btSyms, btClose, btHigh, btLow, btTs, btOOSFlag)

	fmt.Printf("导出完成 -> %s\n", OutDir)
}

func balance(s []sample) []sample {
	var long, short []sample
	for _, x := range s {
		if x.Label == 0 {
			long = append(long, x)
		} else {
			short = append(short, x)
		}
	}
	if len(long) == 0 || len(short) == 0 {
		return s
	}
	n := len(long)
	if len(short) > n {
		short = short[:n]
	} else {
		long = long[:len(short)]
	}
	return append(long, short...)
}
func samples2feat(s []sample) [][]float64 {
	out := make([][]float64, len(s))
	for i, x := range s {
		out[i] = x.Feat
	}
	return out
}
func samples2label(s []sample) []int {
	out := make([]int, len(s))
	for i, x := range s {
		out[i] = x.Label
	}
	return out
}
func writeFeat(path string, data [][]float64) {
	f, err := os.Create(path)
	if err != nil {
		fmt.Println("写失败:", err)
		os.Exit(1)
	}
	defer f.Close()
	w := bufio.NewWriterSize(f, 1<<24)
	var sb strings.Builder
	for _, row := range data {
		sb.Reset()
		for j, v := range row {
			if j > 0 {
				sb.WriteByte(' ')
			}
			sb.WriteString(strconv.FormatFloat(v, 'g', -1, 64))
		}
		sb.WriteByte('\n')
		w.WriteString(sb.String())
	}
	w.Flush()
}
func writeLabels(path string, data []int) {
	f, err := os.Create(path)
	if err != nil {
		fmt.Println("写失败:", err)
		os.Exit(1)
	}
	defer f.Close()
	w := bufio.NewWriterSize(f, 1<<20)
	for i, v := range data {
		if i > 0 {
			w.WriteByte(' ')
		}
		w.WriteString(strconv.Itoa(v))
	}
	w.WriteByte('\n')
	w.Flush()
}
func writeBT(path string, syms []string, close, high, low []float64, ts []int64, oos []int) {
	out := map[string]interface{}{
		"syms":  syms,
		"close": close,
		"high":  high,
		"low":   low,
		"ts":    ts,
		"oos":   oos,
	}
	b, _ := json.Marshal(out)
	os.WriteFile(path, b, 0644)
}

var _ = math.Max
