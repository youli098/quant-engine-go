# -*- coding: utf-8 -*-
"""
拉取5m K线历史（覆盖约60天）—— 代理 + 10线程 + 超时保护 + 增量拉取
OKX history-candles 每页100根，按after翻页
目标：173页 × 100 = 17300根5m ≈ 60天

[2026-08-26 重写]
- 增量拉取: 加载已有缓存, 只追加新K线 (不重复拉)
- 动态页数: 自动翻到60天数据
- 断点续传: 每15秒写盘, 中断后可恢复
- 代理超时: 15秒 (原10秒太短)
"""
import json, os, sys, time, threading, requests, glob

HERE = os.path.dirname(os.path.abspath(__file__))
PROXY = "http://127.0.0.1:7890"

# [2026-09-03] 支持多周期: 命令行第1参数指定 bar (默认5m)
#   python fetch_5m_big.py 5m  -> .cache_5m_60d.json  (周训默认)
#   python fetch_5m_big.py 1H  -> .cache_1h_60d.json
#   python fetch_5m_big.py 4H  -> .cache_4h_60d.json
BAR = sys.argv[1] if len(sys.argv) > 1 else '5m'
BARS_PER_DAY = {'5m': 288, '1H': 24, '4H': 6}
OUT = os.path.join(HERE, f'.cache_{BAR}_60d.json')
PARTS_DIR = os.path.join(HERE, f'.cache_parts_{BAR}')

# 始终从OKX拉全量USDT-SWAP合约(400+币), 不用fixed_symbols.json
SYMS = []
SYMS_FILE = os.path.join(HERE, 'fixed_symbols.json')
if os.path.exists(SYMS_FILE):
    with open(SYMS_FILE) as f:
        ALL_SYMS = json.load(f)
    SYMS = [s for s in ALL_SYMS if s.endswith('SWAP')]
# 如果不足400币, 从OKX全量拉取补全
if len(SYMS) < 400:
    print(f"[币种] 本地列表仅{len(SYMS)}币 < 400, 从OKX拉全量USDT-SWAP...")
    try:
        import urllib.request
        req = urllib.request.Request(
            "https://www.okx.com/api/v5/public/instruments?instType=SWAP",
            headers={"User-Agent": "Mozilla/5.0"}
        )
        with urllib.request.urlopen(req, timeout=30) as resp:
            data = json.loads(resp.read())
        okx_syms = set()
        for inst in data.get("data", []):
            if inst.get("instId", "").endswith("-USDT-SWAP"):
                okx_syms.add(inst["instId"])
        # 合并去重
        SYMS = sorted(set(SYMS) | okx_syms)
        print(f"[币种] 合并后全量USDT-SWAP: {len(SYMS)}个")
    except Exception as e:
        print(f"[币种] OKX拉取失败: {e}, 继续使用本地{len(SYMS)}币")

PER_PAGE = 100
TARGET_DAYS = 60
PAGES = (TARGET_DAYS * BARS_PER_DAY[BAR] + PER_PAGE - 1) // PER_PAGE  # 全量页数按bar: 5m=173/1H=15/4H=4
THREADS = 10
RATE_SLEEP = 0.15

lock = threading.Lock()
session = requests.Session()
session.proxies = {'http': PROXY, 'https': PROXY}
session.headers.update({'User-Agent': 'quant-backtest/1.0', 'Accept': 'application/json'})

coin_cache = {}          # 仅在内存中聚合, 用于最终合并
cache_lock = threading.Lock()
last_flush = [time.time()]

def part_path(sym):
    safe = sym.replace('/', '_').replace('\\', '_')
    return os.path.join(PARTS_DIR, safe + '.json')

def load_existing():
    """从每币独立文件加载已有缓存, 返回 (candles_dict, 是否已有数据)"""
    if not os.path.isdir(PARTS_DIR):
        return {}, False
    candles = {}
    for fp in glob.glob(os.path.join(PARTS_DIR, '*.json')):
        try:
            with open(fp, encoding='utf-8') as f:
                d = json.load(f)
            if 'ts' in d and d['ts']:
                candles[d.get('symbol', os.path.basename(fp)[:-5])] = d
        except:
            continue
    if candles:
        return candles, True
    return {}, False


def fetch_page(sym, after_ts, bar=BAR):
    url = f"https://www.okx.com/api/v5/market/history-candles?instId={sym}&bar={bar}&limit={PER_PAGE}"
    if after_ts:
        url += f"&after={after_ts}"
    try:
        r = session.get(url, timeout=15)
        if r.status_code == 429:
            return '429'
        if r.status_code != 200:
            return None
        j = r.json()
        if j.get('code') != '0':
            return None
        data = j.get('data', [])
        # 保留 vol (第6项 row[5]); OKX history-candles 返回 [ts,o,h,l,c,vol,...]
        rows = []
        for row in data:
            vol = float(row[5]) if len(row) > 5 else 0.0
            rows.append([int(row[0]), float(row[1]), float(row[2]), float(row[3]), float(row[4]), vol])
        return rows
    except Exception:
        return None


def worker(sym):
    # 增量: 如果缓存已有该币, 从缓存最新ts追拉到当前
    existing = coin_cache.get(sym, {})
    existing_ts = existing.get('ts', [])
    if existing_ts:
        mode = '增量'
        t_max = existing_ts[-1]      # 缓存最新ts, 固定锚点(只补比它新的)
        after_ts = ''                # [修复] 第一页不带after=拉最新100根(降序=now附近)
                                     # 旧逻辑 after=str(t_max) 让OKX返回更旧方向->new_rows恒空->首頁break
        max_pages = 60               # 兜底: 7天滞后≈21页(5m)/≤1页(1H/4H), 60足够
    else:
        after_ts = ''
        mode = '全量'
        max_pages = PAGES

    all_rows = []
    fetched_pages = 0
    fail_count = 0
    max_fail = 20
    backoff = 1.0
    while fetched_pages < max_pages and fail_count < max_fail:
        rows = fetch_page(sym, after_ts)
        if rows == '429':
            time.sleep(backoff)
            backoff = min(backoff * 2, 10)
            fail_count += 1
            continue
        if not rows:
            # OKX返回空: 可能是历史已到尽头(非错误), 直接结束本币拉取
            break
        backoff = 1.0
        fail_count = 0
        # 增量模式: 只保留比 t_max(缓存最新) 新的时间戳
        if mode == '增量' and existing_ts:
            new_rows = [r for r in rows if r[0] > t_max]
            if not new_rows:
                break  # 本页已全是<=t_max的旧数据, 说明追平到缓存末端
            all_rows.extend(new_rows)
        else:
            all_rows.extend(rows)
        after_ts = str(rows[-1][0])  # 翻页: after=更旧方向(往历史补)
        fetched_pages += 1
        time.sleep(RATE_SLEEP)
        if len(all_rows) >= max_pages * PER_PAGE:
            break

    if not all_rows and not existing_ts:
        return  # 新币且拉不到, 跳过

    # 合并新旧数据, 去重, 按时间排序
    if existing_ts:
        all_rows.extend([[t, o, h, l, c, v] for t, o, h, l, c, v in zip(
            existing_ts, existing.get('o', []), existing.get('h', []),
            existing.get('l', []), existing.get('c', []), existing.get('v', []))])

    seen = set()
    uniq = []
    for r in sorted(all_rows, key=lambda x: x[0]):
        if r[0] not in seen:
            seen.add(r[0])
            uniq.append(r)

    if uniq:
        rec = {
            'symbol': sym,
            'ts': [r[0] for r in uniq],
            'o': [r[1] for r in uniq],
            'h': [r[2] for r in uniq],
            'l': [r[3] for r in uniq],
            'c': [r[4] for r in uniq],
            'v': [r[5] for r in uniq],
        }
        # 每币独立文件: 原子写(tmp+replace), 无共享锁竞争, 可断点续拉
        try:
            os.makedirs(PARTS_DIR, exist_ok=True)
            tmp = part_path(sym) + '.tmp'
            with open(tmp, 'w', encoding='utf-8') as f:
                json.dump(rec, f)
            os.replace(tmp, part_path(sym))
        except Exception as e:
            pass  # 单币写失败不影响其他币
        with cache_lock:
            coin_cache[sym] = rec

    with lock:
        n_new = len(all_rows) if not existing_ts else len(uniq) - len(existing_ts)
        msg = f"[{mode}] {sym} {len(uniq)}根 (+{max(0, n_new)}新)"
        print(msg)
        # 实时进度落盘, 前端/用户可查
        try:
            with open(os.path.join(HERE, 'fetch_progress.txt'), 'a', encoding='utf-8') as pf:
                pf.write(msg + '\n')
        except:
            pass


def main():
    global coin_cache
    existing_candles, has_cache = load_existing()
    coin_cache = existing_candles

    if has_cache:
        # 统计已有数据
        total_klines = sum(len(v.get('ts', [])) for v in coin_cache.values())
        print(f"加载缓存: {len(coin_cache)}币, {total_klines}根K线")
        # 检查最新时间
        latest_ts = 0
        for v in coin_cache.values():
            if v.get('ts'):
                latest_ts = max(latest_ts, v['ts'][-1])
        if latest_ts:
            from datetime import datetime
            age_hours = (time.time() * 1000 - latest_ts) / 3600000
            print(f"最新K线: {datetime.fromtimestamp(latest_ts/1000).strftime('%Y-%m-%d %H:%M')} ({age_hours:.1f}小时前)")

    print(f"\n开始拉取 {BAR}: {len(SYMS)}币 × {PAGES}页 = {PAGES*PER_PAGE}根 (~{TARGET_DAYS}天)")
    t0 = time.time()
    sem = threading.Semaphore(THREADS)
    threads = []

    def run(s):
        sem.acquire()
        try:
            worker(s)
        finally:
            sem.release()

    for sym in SYMS:
        t = threading.Thread(target=run, args=(sym,))
        t.start()
        threads.append(t)
        if len(threads) % THREADS == 0:
            time.sleep(0.3)

    for t in threads:
        t.join()

    # 最终合并为单文件(供训练脚本读取)
    os.makedirs(PARTS_DIR, exist_ok=True)
    merged = {'candles': coin_cache}
    with open(OUT, 'w', encoding='utf-8') as f:
        json.dump(merged, f)
    elapsed = time.time() - t0
    total = sum(len(v['c']) for v in coin_cache.values())
    print(f"\n完成! {len(coin_cache)}币 {total}根 用时{elapsed/60:.1f}分")


if __name__ == '__main__':
    main()
