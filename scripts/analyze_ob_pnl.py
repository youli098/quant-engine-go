"""订单簿ratio与5分钟后盈亏相关性分析（多线程版）"""
import json, os, time, urllib.request
from concurrent.futures import ThreadPoolExecutor, as_completed

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
SAMPLE_FILE = os.path.join(SCRIPT_DIR, '..', 'orderbook_samples.jsonl')
PROXY = "http://127.0.0.1:7890"

# 全局 opener（复用连接）
_proxy_handler = urllib.request.ProxyHandler({'http': PROXY, 'https': PROXY})
_opener = urllib.request.build_opener(_proxy_handler)

def load_samples():
    """加载采样记录"""
    samples = []
    if not os.path.exists(SAMPLE_FILE):
        print(f"采样文件不存在: {SAMPLE_FILE}")
        return samples
    with open(SAMPLE_FILE, 'r') as f:
        for line in f:
            line = line.strip()
            if line:
                try:
                    samples.append(json.loads(line))
                except:
                    pass
    return samples

def get_current_price(symbol):
    """获取当前价格（REST API）"""
    try:
        url = f"https://www.okx.com/api/v5/market/ticker?instId={symbol}"
        req = urllib.request.Request(url, headers={'User-Agent': 'Mozilla/5.0'})
        with _opener.open(req, timeout=5) as resp:
            data = json.loads(resp.read())
            if data.get('data'):
                return float(data['data'][0]['last'])
    except:
        pass
    return 0.0

def analyze_ratio_vs_pnl(samples):
    """分析ratio与盈亏相关性（多线程）"""
    now = time.time()
    
    # 只分析已到检查时间的样本（采样后5分钟）
    ready = [s for s in samples if s.get('check_time', 0) <= now and s.get('price', 0) > 0]
    
    if len(ready) < 10:
        print(f"样本不足（{len(ready)}条），需要至少10条已到检查时间的样本")
        print(f"当前总样本: {len(samples)}条")
        print(f"等待检查: {len(samples) - len(ready)}条")
        return
    
    print(f"=== 订单簿ratio与5分钟盈亏分析 ===")
    print(f"可用样本: {len(ready)}条")
    print()
    
    # 去重：同一个symbol只需要查一次当前价格
    unique_symbols = set(s['symbol'] for s in ready)
    print(f"去重后需查询: {len(unique_symbols)}个币种")
    
    # 多线程获取当前价格
    price_cache = {}
    t0 = time.time()
    with ThreadPoolExecutor(max_workers=40) as ex:
        futures = {ex.submit(get_current_price, sym): sym for sym in unique_symbols}
        done = 0
        for future in as_completed(futures):
            sym = futures[future]
            try:
                price = future.result()
                if price > 0:
                    price_cache[sym] = price
            except:
                pass
            done += 1
            if done % 100 == 0:
                print(f"  查询进度: {done}/{len(unique_symbols)}")
    
    print(f"价格查询完成: {len(price_cache)}/{len(unique_symbols)}个成功, 耗时{time.time()-t0:.1f}s")
    
    # 计算盈亏
    results = []
    for s in ready:
        sym = s['symbol']
        entry_price = s['price']
        ratio = s['ratio']
        
        current_price = price_cache.get(sym, 0)
        if current_price <= 0 or entry_price <= 0:
            continue
        
        pnl_pct = (current_price - entry_price) / entry_price * 100
        results.append({
            'symbol': sym,
            'ratio': ratio,
            'entry_price': entry_price,
            'current_price': current_price,
            'pnl_pct': pnl_pct,
            'direction': 'buy' if ratio > 1.0 else 'sell'
        })
    
    if not results:
        print("无法计算盈亏")
        return
    
    print(f"有效样本: {len(results)}条")
    print()
    
    # 按ratio分桶统计
    buckets = {
        'ratio<0.5': [],
        'ratio 0.5-0.8': [],
        'ratio 0.8-1.2': [],
        'ratio 1.2-2.0': [],
        'ratio>2.0': [],
    }
    
    for r in results:
        ratio = r['ratio']
        if ratio < 0.5:
            buckets['ratio<0.5'].append(r)
        elif ratio < 0.8:
            buckets['ratio 0.5-0.8'].append(r)
        elif ratio < 1.2:
            buckets['ratio 0.8-1.2'].append(r)
        elif ratio < 2.0:
            buckets['ratio 1.2-2.0'].append(r)
        else:
            buckets['ratio>2.0'].append(r)
    
    print(f"{'区间':<15} {'样本数':>6} {'平均盈亏':>8} {'胜率':>6} {'做多盈亏':>8} {'做空盈亏':>8}")
    print("-" * 60)
    
    for bucket, items in buckets.items():
        if not items:
            continue
        
        avg_pnl = sum(r['pnl_pct'] for r in items) / len(items)
        win_rate = sum(1 for r in items if r['pnl_pct'] > 0) / len(items) * 100
        
        long_items = [r for r in items if r['direction'] == 'buy']
        short_items = [r for r in items if r['direction'] == 'sell']
        
        long_pnl = sum(r['pnl_pct'] for r in long_items) / len(long_items) if long_items else 0
        short_pnl = sum(r['pnl_pct'] for r in short_items) / len(short_items) if short_items else 0
        
        print(f"{bucket:<15} {len(items):>6} {avg_pnl:>+7.2f}% {win_rate:>5.1f}% {long_pnl:>+7.2f}% {short_pnl:>+7.2f}%")
    
    print()
    
    # 相关性分析
    if len(results) >= 20:
        ratios = [r['ratio'] for r in results]
        pnls = [r['pnl_pct'] for r in results]
        
        mean_r = sum(ratios) / len(ratios)
        mean_p = sum(pnls) / len(pnls)
        
        cov = sum((r - mean_r) * (p - mean_p) for r, p in zip(ratios, pnls)) / len(ratios)
        std_r = (sum((r - mean_r)**2 for r in ratios) / len(ratios)) ** 0.5
        std_p = (sum((p - mean_p)**2 for p in pnls) / len(pnls)) ** 0.5
        
        if std_r > 0 and std_p > 0:
            corr = cov / (std_r * std_p)
            print(f"相关系数: {corr:.4f}")
            if abs(corr) < 0.1:
                print("结论: ratio与盈亏几乎无关（相关系数<0.1）")
            elif corr > 0.1:
                print(f"结论: ratio越大（买盘多）→盈亏越高，有正相关（{corr:.3f}）")
            else:
                print(f"结论: ratio越小（卖盘多）→盈亏越高，有负相关（{corr:.3f}）")
    
    # 最佳ratio阈值分析
    print()
    print("=== 最佳ratio阈值分析 ===")
    for threshold in [0.5, 0.6, 0.7, 0.8, 0.9, 1.0, 1.1, 1.2, 1.3, 1.5, 2.0]:
        above = [r for r in results if r['ratio'] > threshold]
        below = [r for r in results if r['ratio'] <= threshold]
        
        if len(above) >= 5 and len(below) >= 5:
            above_win = sum(1 for r in above if r['pnl_pct'] > 0) / len(above) * 100
            below_win = sum(1 for r in below if r['pnl_pct'] > 0) / len(below) * 100
            above_avg = sum(r['pnl_pct'] for r in above) / len(above)
            below_avg = sum(r['pnl_pct'] for r in below) / len(below)
            
            print(f"ratio>{threshold:.1f}: {len(above)}样本, 胜率{above_win:.1f}%, 均盈{above_avg:+.2f}% | ratio≤{threshold:.1f}: {len(below)}样本, 胜率{below_win:.1f}%, 均盈{below_avg:+.2f}%")

if __name__ == '__main__':
    print("加载采样数据...")
    samples = load_samples()
    print(f"总样本: {len(samples)}")
    
    if not samples:
        print("无采样数据，请先运行引擎采样")
        exit()
    
    times = [s.get('time', '') for s in samples if s.get('time')]
    if times:
        print(f"时间范围: {times[0]} ~ {times[-1]}")
    
    analyze_ratio_vs_pnl(samples)
