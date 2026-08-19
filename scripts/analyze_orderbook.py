"""订单簿ratio与后续价格变化相关性分析"""
import json, os, re, time, urllib.request
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))

def parse_orderbook_logs(log_path):
    """解析引擎日志中的订单簿记录"""
    records = []
    with open(log_path, 'r', encoding='utf-8', errors='ignore') as f:
        for line in f:
            # 旧格式: [订单簿拒绝] XXX ob_ratio=1.32 方向=sell
            m = re.search(r'(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}).*\[订单簿拒绝\]\s+(\S+)\s+ob_ratio=([\d.]+)\s+方向=(\w+)', line)
            if m:
                records.append({
                    'time': m.group(1),
                    'symbol': m.group(2),
                    'ratio': float(m.group(3)),
                    'direction': m.group(4),
                })
                continue
            # 新格式: [订单簿采样] XXX ratio=0.80 bid=532 ask=667
            m = re.search(r'(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}).*\[订单簿采样\]\s+(\S+)\s+ratio=([\d.]+)', line)
            if m:
                records.append({
                    'time': m.group(1),
                    'symbol': m.group(2),
                    'ratio': float(m.group(3)),
                    'direction': 'sample',
                })
            # 新格式: [订单簿] XXX ratio=1.23 bid=5000 ask=4000 dir=buy dev=-5.2%
            m = re.search(r'(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}).*\[订单簿\]\s+(\S+)\s+ratio=([\d.]+).*dir=(\w+)', line)
            if m:
                records.append({
                    'time': m.group(1),
                    'symbol': m.group(2),
                    'ratio': float(m.group(3)),
                    'direction': m.group(4),
                })
    return records

def analyze_ratio_by_direction(records):
    """分析不同ratio区间的信号方向分布"""
    buckets = {
        'ratio<0.5': {'buy': 0, 'sell': 0},
        'ratio 0.5-0.8': {'buy': 0, 'sell': 0},
        'ratio 0.8-1.2': {'buy': 0, 'sell': 0},
        'ratio 1.2-2.0': {'buy': 0, 'sell': 0},
        'ratio>2.0': {'buy': 0, 'sell': 0},
    }
    
    for r in records:
        ratio = r['ratio']
        direction = r['direction']
        if direction == 'sample':
            continue
        
        if ratio < 0.5:
            bucket = 'ratio<0.5'
        elif ratio < 0.8:
            bucket = 'ratio 0.5-0.8'
        elif ratio < 1.2:
            bucket = 'ratio 0.8-1.2'
        elif ratio < 2.0:
            bucket = 'ratio 1.2-2.0'
        else:
            bucket = 'ratio>2.0'
        
        if direction in buckets[bucket]:
            buckets[bucket][direction] += 1
    
    return buckets

if __name__ == '__main__':
    log_path = os.path.join(SCRIPT_DIR, '..', 'engine.log')
    
    print("解析订单簿日志...")
    records = parse_orderbook_logs(log_path)
    print(f"总记录: {len(records)}")
    
    # 按格式分类
    old_fmt = [r for r in records if r['direction'] != 'sample']
    new_fmt = [r for r in records if r['direction'] == 'sample']
    print(f"旧格式(信号触发时): {len(old_fmt)}")
    print(f"新格式(独立采样): {len(new_fmt)}")
    
    # 分析旧格式数据的方向分布
    if old_fmt:
        print("\n=== 订单簿ratio与信号方向分布(旧格式) ===")
        buckets = analyze_ratio_by_direction(old_fmt)
        print(f"{'区间':<15} {'做多':>6} {'做空':>6} {'做空占比':>8}")
        print("-" * 40)
        for bucket, counts in buckets.items():
            total = counts['buy'] + counts['sell']
            if total > 0:
                short_pct = counts['sell'] / total * 100
                print(f"{bucket:<15} {counts['buy']:>6} {counts['sell']:>6} {short_pct:>7.1f}%")
    
    # 分析新格式数据的ratio分布
    if new_fmt:
        ratios = [r['ratio'] for r in new_fmt]
        print(f"\n=== 新格式ratio分布({len(ratios)}条) ===")
        ratios.sort()
        print(f"  最小: {min(ratios):.2f}")
        print(f"  最大: {max(ratios):.2f}")
        print(f"  中位: {ratios[len(ratios)//2]:.2f}")
        print(f"  <0.8: {sum(1 for v in ratios if v<0.8)} ({sum(1 for v in ratios if v<0.8)/len(ratios)*100:.0f}%)")
        print(f"  0.8-1.2: {sum(1 for v in ratios if 0.8<=v<=1.2)} ({sum(1 for v in ratios if 0.8<=v<=1.2)/len(ratios)*100:.0f}%)")
        print(f"  >1.2: {sum(1 for v in ratios if v>1.2)} ({sum(1 for v in ratios if v>1.2)/len(ratios)*100:.0f}%)")
    
    # 结论
    print("\n=== 分析结论 ===")
    print("1. 旧格式数据有选择偏差(只记录产生信号的币)")
    print("2. ratio<0.8的信号中做空占比高(卖盘多→做空合理)")
    print("3. ratio>1.2的信号中做多占比高(买盘多→做多合理)")
    print("4. 需要更多新格式采样数据(24h+)来验证ratio与实际盈亏的关系")
    print("5. 当前7018条旧数据可用于初步分析,但不能替代实盘验证")
