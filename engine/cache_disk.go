// engine/cache_disk.go — 5m/1H/4H K线磁盘缓存，重启免全量重拉。[加速]
package engine

import (
	"encoding/gob"
	"os"
	"path/filepath"
	"quant-engine/okx"
	"time"
)

type cacheDump struct {
	SavedAt int64
	Bar     string
	Data    map[string][]okx.Candle
}

// cacheFile bar → 文件名
func cacheFile(bar string) string {
	switch bar {
	case "5m":
		return "cache_5m.gob"
	case "1H":
		return "cache_1h.gob"
	case "4H":
		return "cache_4h.gob"
	default:
		return "cache_" + bar + ".gob"
	}
}

func (e *Engine) cachePath(bar string) string {
	// 钉死在 exe 所在目录, 不依赖 cwd/工作目录 (U盘/移动盘也不会被写)
	exe, err := os.Executable()
	if err != nil { // [非关键] degrade
		wd, _ := os.Getwd()
		return filepath.Join(wd, cacheFile(bar))
	}
	return filepath.Join(filepath.Dir(exe), cacheFile(bar))
}

// cachePathLegacy 旧版写在 cwd(可能是 exe 父目录); 兼容读取
func (e *Engine) cachePathLegacy(bar string) string {
	wd, _ := os.Getwd()
	return filepath.Join(wd, cacheFile(bar))
}

// openCacheFile 优先 exe 目录, 回退 cwd
func openCacheFile(bar string) *os.File {
	exe, err := os.Executable()
	if err == nil {
		if f, err := os.Open(filepath.Join(filepath.Dir(exe), cacheFile(bar))); err == nil {
			return f
		}
	}
	if f, err := os.Open(filepath.Join(".", cacheFile(bar))); err == nil {
		return f
	}
	// 父目录 (旧版 os.Getwd() 可能是 text/)
	if f, err := os.Open(filepath.Join("..", cacheFile(bar))); err == nil {
		return f
	}
	return nil
}

// loadCacheFromDisk 恢复指定周期缓存; 超过 maxAge 丢弃
func (e *Engine) loadCacheFromDisk(bar string, maxAge time.Duration) int {
	f := openCacheFile(bar)
	if f == nil {
		return 0
	}
	defer f.Close()
	var dump cacheDump
	if err := gob.NewDecoder(f).Decode(&dump); err != nil { // [非关键] degrade
		logError("cache-disk", "[磁盘缓存] %s 解码失败(忽略): %v", bar, err)
		return 0
	}
	if time.Since(time.Unix(dump.SavedAt, 0)) > maxAge {
		logWarn("cache-disk", "[磁盘缓存] %s 过期(%v前), 跳过", bar, time.Since(time.Unix(dump.SavedAt, 0)))
		return 0
	}
	n := 0
	switch bar {
	case "5m":
		e._cache5mMu.Lock()
		for s, cs := range dump.Data {
			if len(cs) >= 300 {
				e.cache5m[s] = cs
				n++
			}
		}
		e._cache5mMu.Unlock()
	case "1H":
		e._cache1HMu.Lock()
		for s, cs := range dump.Data {
			if len(cs) >= 50 {
				e.cache1H[s] = cs
				n++
			}
		}
		e._cache1HMu.Unlock()
	case "4H":
		e._warmupCacheMu.Lock()
		for s, cs := range dump.Data {
			if len(cs) >= 30 {
				e.warmupCache[s] = cs
				n++
			}
		}
		e._warmupCacheMu.Unlock()
	}
	if n > 0 {
		logWarn("cache-disk", "[磁盘缓存] %s 恢复 %d 币种 (保存于 %v)", bar, n, time.Unix(dump.SavedAt, 0).Format("15:04:05"))
	}
	return n
}

// saveCacheToDisk 落盘指定周期
func (e *Engine) saveCacheToDisk(bar string) {
	dump := cacheDump{SavedAt: time.Now().Unix(), Bar: bar, Data: make(map[string][]okx.Candle)}
	switch bar {
	case "5m":
		e._cache5mMu.RLock()
		for s, cs := range e.cache5m {
			dump.Data[s] = cs
		}
		e._cache5mMu.RUnlock()
	case "1H":
		e._cache1HMu.RLock()
		for s, cs := range e.cache1H {
			dump.Data[s] = cs
		}
		e._cache1HMu.RUnlock()
	case "4H":
		e._warmupCacheMu.RLock()
		for s, cs := range e.warmupCache {
			dump.Data[s] = cs
		}
		e._warmupCacheMu.RUnlock()
	default:
		return
	}
	if len(dump.Data) == 0 {
		return
	}
	path := e.cachePath(bar)
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil { // [非关键] degrade
		// [P2-13] 原静默 return: 落盘失败=重启要冷启动全量拉取, 必须留痕
		logWarn("cache-disk", "[磁盘缓存] %s 落盘创建失败(%s): %v", bar, tmp, err)
		return
	}
	if err := gob.NewEncoder(f).Encode(dump); err != nil { // [非关键] degrade
		// [P2-13] 原静默 return: 编码失败=缓存丢失, 必须留痕
		logWarn("cache-disk", "[磁盘缓存] %s 落盘编码失败(%s): %v", bar, tmp, err)
		f.Close()
		os.Remove(tmp)
		return
	}
	f.Close()
	os.Rename(tmp, path)
}

// load5mCacheFromDisk 兼容旧调用
func (e *Engine) load5mCacheFromDisk() {
	n := e.loadCacheFromDisk("5m", 12*time.Hour)
	if n > 0 {
		e.addLog("[5m磁盘缓存] 恢复 " + itoa(n) + " 币种，跳过冷启动全量拉取")
	}
}

// loadAllCachesFromDisk 启动时恢复 5m/1H/4H
func (e *Engine) loadAllCachesFromDisk() {
	n5 := e.loadCacheFromDisk("5m", 12*time.Hour)
	n1 := e.loadCacheFromDisk("1H", 24*time.Hour)
	n4 := e.loadCacheFromDisk("4H", 24*time.Hour)
	e.addLog("[磁盘缓存] 恢复 5m=" + itoa(n5) + " 1H=" + itoa(n1) + " 4H=" + itoa(n4))
}

// save5mCacheToDisk 兼容旧调用
func (e *Engine) save5mCacheToDisk() {
	e.saveCacheToDisk("5m")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
