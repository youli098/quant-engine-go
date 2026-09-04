# -*- coding: utf-8 -*-
"""实盘执行质量取证: db成交价 vs OKX 5m K线 逐笔对账, 量化滑点/点差.
方法: 对每笔成交, 取入场时刻和出场时刻的5m bar收盘价, 计算:
  入场滑点% = (entry_price / bar_close - 1)*100 * (buy:+1, sell:-1 方向修正后为正=吃亏)
    修正: buy入场滑点 = (entry/close-1)*100 (买贵=正=差); sell入场 = (close/entry-1)*100
  出场滑点% = buy出场: (exit/close-1)*100 (卖低=负=差); sell出场: (close/exit-1)*100
  盈亏差  = 实际pnl_pct - 理论pnl_pct(用bar收盘价重算)
按 close_reason 分桶汇总. 市价平仓(评分器/超时/SL)预期负滑点集中.
"""
import json, time, calendar, sqlite3
import urllib.request
from datetime import datetime

BASE = '/c/Users/A/Desktop/text/quant-engine-go' if False else r'C:\Users\A\Desktop\text\quant-engine-go'
DB = BASE + r'\trades.db'

def get(url, retries=3):
    for i in range(retries):
        try:
            req = urllib.request.Request(url, headers={'User-Agent': 'Mozilla/5.0'})
            with urllib.request.urlopen(req, timeout=20) as r:
                d = json.loads(r.read().decode())
            if d.get('code') == '0':
                return d['data']
            time.sleep(1 + i)
        except Exception:
            time.sleep(1 + i)
    return None

def to_ms(s):
    s = s[:19]
    dt = datetime.strptime(s, '%Y-%m-%d %H:%M:%S')
    return int(calendar.timegm(dt.timetuple()) * 1000 - 8 * 3600 * 1000)

def bar_close(sym, t_ms, cache={}):
    """返回包含 t_ms 的5m bar收盘价."""
    key = (sym, t_ms // 300000)
    if key in cache:
        return cache[key]
    after = (t_ms // 300000 + 1) * 300000   # 取比该bar更新的边界, 翻回来正好覆盖
    rows = get(f"https://www.okx.com/api/v5/market/candles?instId={sym}&bar=5m&after={after}&limit=3")
    px = None
    if rows:
        for x in rows:
            ts = int(x[0])
            if ts <= t_ms < ts + 300000:
                px = float(x[4])
                break
    cache[key] = px
    time.sleep(0.12)
    return px

def main():
    c = sqlite3.connect(DB)
    cur = c.cursor()
    cur.execute("""SELECT symbol,side,pnl,pnl_pct,close_reason,entry_time,exit_time,entry_price,exit_price
                   FROM trades WHERE exit_time>='2026-09-03 00:00:00'
                   AND close_reason NOT LIKE '%无效%' AND close_reason NOT LIKE '%RECONCILE%'
                   AND pnl_pct IS NOT NULL ORDER BY exit_time""")
    rows = cur.fetchall()
    print(f"待对账成交: {len(rows)} 笔")
    from collections import defaultdict
    buckets = defaultdict(lambda: [0, 0.0, 0.0, 0.0, 0.0])  # n, entry_slip_sum, exit_slip_sum, pnl_gap_sum, abs_entry_slip
    missing = 0
    for sym, side, pnl, pnl_pct, reason, et, xt, ep, xp in rows:
        if not ep or not xp or ep <= 0 or xp <= 0:
            missing += 1
            continue
        e_ms, x_ms = to_ms(et), to_ms(xt)
        e_close = bar_close(sym, e_ms)
        x_close = bar_close(sym, x_ms)
        if e_close is None or x_close is None or e_close <= 0 or x_close <= 0:
            missing += 1
            continue
        if side == 'buy':
            entry_slip = (ep / e_close - 1) * 100
            exit_slip = (xp / x_close - 1) * 100
            theo = (x_close / e_close - 1) * 100 - 0.16
        else:
            entry_slip = (e_close / ep - 1) * 100
            exit_slip = (x_close / xp - 1) * 100
            theo = (1 - x_close / e_close) * 100 - 0.16
        gap = pnl_pct - theo
        k = reason.split('(')[0].split(':')[0][:16].strip()
        b = buckets[k]
        b[0] += 1; b[1] += entry_slip; b[2] += exit_slip; b[3] += gap; b[4] += abs(entry_slip)
    print(f"\n{'平仓原因':<18}{'笔数':>5}{'入场滑点%':>10}{'出场滑点%':>10}{'pnl差%':>9}{'|入场滑点|':>10}")
    tot_n = tot_gap = tot_exit = 0
    for k, b in sorted(buckets.items(), key=lambda x: -x[1][0]):
        n = b[0]
        if n < 2:
            continue
        tot_n += n; tot_gap += b[3]; tot_exit += b[2]
        print(f"{k:<18}{n:>5}{b[1]/n:>+10.3f}{b[2]/n:>+10.3f}{b[3]/n:>+9.3f}{b[4]/n:>10.3f}")
    print(f"\n合计: {tot_n} 笔, 平均 pnl差={tot_gap/tot_n:+.3f}%, 平均出场滑点={tot_exit/tot_n:+.3f}%")
    print(f"缺失K线(拉不到)笔数: {missing}")

if __name__ == '__main__':
    main()
