# -*- coding: utf-8 -*-
"""拉取 OKX funding rate 历史 (8h 结算) 到本地缓存, 供 funding 特征工程用.
覆盖 5m 缓存里全部 universe 符号. 65 天深度 > 60d 训练窗口.
输出: .cache_funding_65d.json  {instId: [[fundingTime_ms, rate], ...]} (按时间升序)
断点续拉: 缓存里已有的 instId 跳过; 删缓存文件可全量重拉.
用法: python fetch_funding.py
"""
import json, os, time, urllib.request, urllib.error

BASE = os.path.dirname(os.path.abspath(__file__))
FUND_CACHE = os.path.join(BASE, '.cache_funding_65d.json')
DAYS = 65          # 拉取深度(天), > 60d 窗口
SLEEP = 0.12       # 每次请求间隔(秒), 限频保护
RETRIES = 4

def get(url):
    last = None
    for i in range(RETRIES):
        try:
            req = urllib.request.Request(url, headers={'User-Agent': 'Mozilla/5.0', 'Accept': 'application/json'})
            with urllib.request.urlopen(req, timeout=20) as r:
                d = json.loads(r.read().decode())
            if d.get('code') == '0':
                return d['data']
            raise RuntimeError(f"code={d.get('code')} msg={d.get('msg')}")
        except Exception as e:                      # 网络错误/限频 统一退避重试
            last = e
            time.sleep(1.5 * (i + 1))
    raise RuntimeError(f"retries exhausted: {last} :: {url[:90]}")

def fetch_funding(inst_id, days):
    cutoff = int((time.time() - days * 86400) * 1000)
    out, after = [], ''
    while True:
        url = f"https://www.okx.com/api/v5/public/funding-rate-history?instId={inst_id}&limit=100"
        if after:
            url += f"&after={after}"
        rows = get(url)
        if not rows:
            break
        for r in rows:
            out.append([int(r['fundingTime']), float(r['fundingRate'])])
        oldest = int(rows[-1]['fundingTime'])
        if oldest <= cutoff:
            break
        after = oldest
        time.sleep(SLEEP)
    out.sort()
    return [x for x in out if x[0] >= cutoff]

def main():
    raw5m = json.load(open(os.path.join(BASE, '.cache_5m_60d.json'), encoding='utf-8'))['candles']
    insts = sorted(raw5m.keys())
    funding = {}
    if os.path.exists(FUND_CACHE):
        try:
            funding = json.load(open(FUND_CACHE, encoding='utf-8'))
        except Exception:
            funding = {}
    todo = [s for s in insts if s not in funding or not funding[s]]
    print(f"universe={len(insts)}, 已有={len(insts)-len(todo)}, 待拉={len(todo)}", flush=True)
    t0, fails = time.time(), []
    for n, inst in enumerate(todo, 1):
        try:
            funding[inst] = fetch_funding(inst, DAYS)
        except Exception as e:
            fails.append((inst, str(e)[:80]))
            funding[inst] = []
        if n % 20 == 0 or n == len(todo):
            tmp = FUND_CACHE + '.tmp'
            with open(tmp, 'w', encoding='utf-8') as f:
                json.dump(funding, f)
            os.replace(tmp, FUND_CACHE)             # 原子写, 断电不毁
            el = time.time() - t0
            eta = el / n * (len(todo) - n)
            print(f"[{n}/{len(todo)}] {inst} 条数={len(funding[inst])} elapsed={el:.0f}s eta={eta:.0f}s fails={len(fails)}", flush=True)
    tmp = FUND_CACHE + '.tmp'
    with open(tmp, 'w', encoding='utf-8') as f:
        json.dump(funding, f)
    os.replace(tmp, FUND_CACHE)
    print(f"DONE universe={len(insts)} fails={len(fails)} 耗时{time.time()-t0:.0f}s", flush=True)
    for inst, err in fails:
        print("FAIL", inst, err, flush=True)

if __name__ == '__main__':
    main()
