#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
补拉78币funding rate历史数据
OKX API: /api/v5/public/funding-rate-history?instId=xxx&limit=100
每8小时一个数据点，60天约180个点
"""
import json, os, time, urllib.request, urllib.error

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE_FUNDING = os.path.join(BASE, '.cache_funding_60d.json')
CONFIG = os.path.join(os.path.dirname(BASE), 'config.json')

OKX_BASE = "https://www.okx.com"

def load_config_symbols():
    with open(CONFIG, 'r') as f:
        cfg = json.load(f)
    return cfg.get('symbols', [])

def load_existing_funding():
    if os.path.exists(CACHE_FUNDING):
        with open(CACHE_FUNDING, 'r') as f:
            return json.load(f)
    return {}

def fetch_funding_history(inst_id, limit=200):
    """获取历史funding rate"""
    url = f"{OKX_BASE}/api/v5/public/funding-rate-history?instId={inst_id}&limit={limit}"
    req = urllib.request.Request(url, headers={
        'User-Agent': 'Mozilla/5.0',
        'Accept': 'application/json'
    })
    try:
        with urllib.request.urlopen(req, timeout=15) as resp:
            data = json.loads(resp.read().decode())
            if data.get('code') == '0' and data.get('data'):
                # 格式: [[ts, fundingRate], ...]
                result = []
                for item in data['data']:
                    ts = int(item['fundingTime'])
                    rate = float(item['fundingRate'])
                    result.append([ts, rate])
                return result
    except Exception as e:
        print(f"  Error fetching {inst_id}: {e}")
    return []

def main():
    # 加载现有数据
    existing = load_existing_funding()
    print(f"Existing funding coins: {len(existing)}")
    
    # 需要补拉的币
    symbols = load_config_symbols()
    missing = [s for s in symbols if s not in existing]
    print(f"Need to fetch: {len(missing)} coins")
    
    # 逐个拉取
    success = 0
    failed = []
    for i, sym in enumerate(missing):
        print(f"[{i+1}/{len(missing)}] {sym}...", end=' ')
        data = fetch_funding_history(sym)
        if data:
            existing[sym] = data
            success += 1
            print(f"OK ({len(data)} points)")
        else:
            failed.append(sym)
            print("FAILED")
        
        # 限流: 20次/2秒
        if (i + 1) % 18 == 0:
            print("  Rate limit sleep 2s...")
            time.sleep(2)
        else:
            time.sleep(0.12)
    
    # 保存
    with open(CACHE_FUNDING, 'w') as f:
        json.dump(existing, f)
    
    print(f"\n=== Summary ===")
    print(f"Success: {success}/{len(missing)}")
    print(f"Failed: {len(failed)}")
    if failed:
        print(f"Failed coins: {failed}")
    print(f"Total coins in cache: {len(existing)}")
    
    # 验证
    all_symbols = load_config_symbols()
    still_missing = [s for s in all_symbols if s not in existing]
    print(f"Still missing: {len(still_missing)}")
    if still_missing:
        print(f"  {still_missing}")

if __name__ == '__main__':
    main()
