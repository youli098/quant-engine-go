# -*- coding: utf-8 -*-
"""从 Coinalyze 拉取 OKX perp 的 OI / 多空比 / 爆仓 历史三件套 (1H, 65天).
数据源: api.coinalyze.net/v1 (免费 key, 40次/分钟限频).
OKX 符号映射: BTC-USDT-SWAP -> BTCUSDT_PERP.3 (exchange code 3 = OKX).
日内数据源站每天滚动删除(~1500-2000点), 拉到后落盘本地累积.
输出:
  .cache_oi_ca.json   {instId: [[t,o,h,l,c],...]}  t=秒级, USD计价
  .cache_lsr_ca.json  {instId: [[t,r,l,s],...]}
  .cache_liq_ca.json  {instId: [[t,l,s],...]}
断点续拉: 已有 instId 跳过. 用法: python fetch_coinalyze.py
"""
import json, os, time, urllib.request, urllib.error

BASE = os.path.dirname(os.path.abspath(__file__))
KEY = open(os.path.join(BASE, '.coinalyze_key'), encoding='utf-8').read().strip()
DAYS = 65
OKX_CODE = '3'
SLEEP = 1.6                      # 40/min 限频纪律
FILES = {
    'oi':  os.path.join(BASE, '.cache_oi_ca.json'),
    'lsr': os.path.join(BASE, '.cache_lsr_ca.json'),
    'liq': os.path.join(BASE, '.cache_liq_ca.json'),
}
PATHS = {
    'oi':  ('open-interest-history', 'convert_to_usd=true'),
    'lsr': ('long-short-ratio-history', ''),
    'liq': ('liquidation-history', 'convert_to_usd=true'),
}

def get(url):
    for i in range(5):
        try:
            req = urllib.request.Request(url, headers={'api_key': KEY, 'User-Agent': 'Mozilla/5.0'})
            with urllib.request.urlopen(req, timeout=30) as r:
                return json.loads(r.read().decode())
        except urllib.error.HTTPError as e:
            if e.code == 429:                     # 限频: 按 Retry-After 等待
                wait = int(e.headers.get('Retry-After', 5))
                time.sleep(wait)
                continue
            if e.code >= 500:
                time.sleep(2 * (i + 1)); continue
            raise
        except Exception:
            time.sleep(2 * (i + 1))
    raise RuntimeError(f"retries exhausted: {url[:100]}")

def load(path):
    if os.path.exists(path):
        try:
            return json.load(open(path, encoding='utf-8'))
        except Exception:
            pass
    return {}

def save(path, obj):
    tmp = path + '.tmp'
    with open(tmp, 'w', encoding='utf-8') as f:
        json.dump(obj, f)
    os.replace(tmp, path)

def merge(old, new):
    """按首元素(ts)合并去重: 新数据覆盖旧, ts 升序返回. 供每日增量调用."""
    if not old:
        return new
    m = {x[0]: x for x in old}
    for x in new:
        m[x[0]] = x
    return [m[k] for k in sorted(m)]

def main():
    raw5m = json.load(open(os.path.join(BASE, '.cache_5m_60d.json'), encoding='utf-8'))['candles']
    insts = sorted(raw5m.keys())
    now = int(time.time())
    frm = now - DAYS * 86400
    cache = {k: load(p) for k, p in FILES.items()}
    todo = [s for s in insts if not all(s in cache[k] and cache[k][s] for k in FILES)]
    print(f"universe={len(insts)} 缺失待拉={len(todo)}", flush=True)
    if os.environ.get('INC', '') == '1':
        # 每日增量模式: 重拉已有币的可见窗口并按 ts 合并(Coinalyze 日内数据每日滚动删除,
        # 不每日增量就会丢历史). 缺失币的补全优先级低于保住已有历史, 增量时不重复拉缺失币.
        have = [s for s in insts if all(s in cache[k] and cache[k][s] for k in FILES)]
        todo = todo + have
        print(f"INC=1 增量: 追加刷新已有 {len(have)} 币", flush=True)
    t0, fails = time.time(), []
    for n, inst in enumerate(todo, 1):
        ca_sym = inst.replace('-USDT-SWAP', '') + 'USDT_PERP.' + OKX_CODE
        try:
            for k in ('oi', 'lsr', 'liq'):
                if os.environ.get('INC', '') == '1' and k == 'lsr':
                    continue    # 增量模式跳过多空比: Coinalyze 对 OKX perp 无此数据(实测0条), 省去448次空请求
                if os.environ.get('INC', '') != '1' and inst in cache[k] and cache[k][inst]:
                    continue    # 全量补缺模式: 已有数据的币跳过
                path_, extra = PATHS[k]
                url = f"https://api.coinalyze.net/v1/{path_}?symbols={ca_sym}&interval=1hour&from={frm}&to={now}"
                if extra:
                    url += '&' + extra
                d = get(url)
                hist = d[0].get('history', []) if d else []
                rows = []
                for x in hist:
                    t = int(x['t'])
                    if k == 'oi':
                        rows.append([t, float(x['o']), float(x['h']), float(x['l']), float(x['c'])])
                    elif k == 'lsr':
                        rows.append([t, float(x['r']), float(x.get('l', 0)), float(x.get('s', 0))])
                    else:
                        rows.append([t, float(x.get('l', 0)), float(x.get('s', 0))])
                rows.sort()
                cache[k][inst] = merge(cache[k].get(inst) or [], rows)
                time.sleep(SLEEP)
        except Exception as e:
            fails.append((inst, str(e)[:70]))
        if n % 20 == 0 or n == len(todo):
            for k, p in FILES.items():
                save(p, cache[k])
            el = time.time() - t0
            eta = el / n * (len(todo) - n)
            print(f"[{n}/{len(todo)}] {inst} oi={len(cache['oi'].get(inst, []))} lsr={len(cache['lsr'].get(inst, []))} liq={len(cache['liq'].get(inst, []))} elapsed={el:.0f}s eta={eta:.0f}s fails={len(fails)}", flush=True)
    for k, p in FILES.items():
        save(p, cache[k])
    print(f"DONE fails={len(fails)} 耗时{time.time()-t0:.0f}s", flush=True)
    for inst, err in fails:
        print("FAIL", inst, err, flush=True)

if __name__ == '__main__':
    main()
