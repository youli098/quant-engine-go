# -*- coding: utf-8 -*-
# 作用: 今天73个费率空信号的"纸面活体回放" —— 假设贴顶闸对 funding 单豁免,
#       按现役几何(SL12/TP36地板2%/4%, 360min超时, SL穿仓1.5x, 往返21.32bp)算真实盈亏。
# 数据源: engine.log 提信号时刻 + OKX公开5m K线(轻量, 37币×1请求, 走7890代理)。
# 输出: 每单结果 + 总账 + 对照"贴顶闸今天拦了几个"。
import re, json, time, collections
from urllib.request import Request, build_opener, ProxyHandler

LOG = 'C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/engine.log'
opener = build_opener(ProxyHandler({'https': 'http://127.0.0.1:7890'}))
HDR = {'User-Agent': 'Mozilla/5.0'}

# 1) 提今日费率信号(每币取首次, 后续为同bar重复)
sig = {}
for raw in open(LOG, 'rb'):
    line = raw.decode('utf-8', 'replace')
    if not line.startswith('2026/10/19'):
        continue
    if '[费率信号]' in line:
        sym = line.split('[费率信号] ')[1].split('-')[0]
        if sym not in sig:
            ts = line[11:19]
            rate = re.search(r'费率=([0-9.]+)%', line)
            sig[sym] = (ts, float(rate.group(1)) if rate else 0.0)
print('今日费率空信号(去重):', len(sig), '币')

def fetch_5m(inst):
    url = f'https://www.okx.com/api/v5/market/candles?instId={inst}&bar=5m&limit=300'
    r = Request(url, headers=HDR)
    for _ in range(3):
        try:
            d = json.loads(opener.open(r, timeout=15).read())
            if d.get('data'):
                return d['data']  # [ts,o,h,l,c,...] 新->旧
        except Exception:
            time.sleep(1)
    return []

def hhmmss_to_ms(hms, date='20261019'):
    from datetime import datetime, timezone, timedelta
    dt = datetime.strptime(date + hms, '%Y%m%d%H:%M:%S').replace(tzinfo=timezone(timedelta(hours=8)))
    return int(dt.timestamp() * 1000)

FEE = 0.002132        # 往返成本 21.32bp(标准口径; 真实账户是返佣另说)
SLIP = 1.5            # SL 穿仓倍数
results = []
for sym, (ts, rate) in sorted(sig.items(), key=lambda kv: kv[1][0]):
    inst = sym + '-USDT-SWAP'
    bars = fetch_5m(inst)
    if not bars:
        print(f'  {sym}: K线拉取失败, 跳过')
        continue
    bars = list(reversed(bars))  # 旧->新
    entry_ms = hhmmss_to_ms(ts)
    # 找信号后第一根已收盘5m bar 开仓(保守: 用下一根开盘价)
    entry_px, atr, idx = None, None, None
    trs = []
    for i in range(1, len(bars)):
        o, h, l, c = float(bars[i][1]), float(bars[i][2]), float(bars[i][3]), float(bars[i][4])
        pc = float(bars[i-1][4])
        trs.append(max(h - l, abs(h - pc), abs(l - pc)))
        if len(trs) >= 14:
            atr = sum(trs[-14:]) / 14
        if entry_px is None and int(bars[i][0]) >= entry_ms + 300000:
            entry_px, idx = float(bars[i][1]), i  # 下一根开盘入场
            base_px = float(bars[i-1][4])         # 信号时参考价
    if entry_px is None or idx is None or not atr:
        continue
    # 出场: SL12×ATR(地板2%) / TP36×ATR(地板4%) / 360min 超时 —— 全部转成距入场%后逐bar判
    sl_pct = max(12 * atr / entry_px * 100, 2.0); sl_pct = min(sl_pct, 8.0) if sl_pct > 8 else sl_pct
    tp_pct = max(36 * atr / entry_px * 100, 4.0)
    exit_px, why = None, 'timeout'
    deadline = int(bars[idx][0]) + 360 * 60 * 1000
    for i in range(idx, len(bars)):
        h, l = float(bars[i][2]), float(bars[i][3])
        tsb = int(bars[i][0])
        # 空单: TP在下(跌), SL在上(涨); 同bar先到哪个保守取SL
        if h >= entry_px * (1 + sl_pct / 100):
            exit_px = entry_px * (1 + sl_pct / 100) * SLIP - entry_px * (SLIP - 1)  # 穿仓加权: 实亏=1.5x名义
            exit_px = entry_px * (1 + sl_pct / 100)
            why = f'SL({sl_pct:.1f}%穿仓1.5x记账)'
            slip_mult = SLIP
            break
        if l <= entry_px * (1 - tp_pct / 100):
            exit_px = entry_px * (1 - tp_pct / 100)
            why = f'TP({tp_pct:.1f}%)'
            slip_mult = 1.0
            break
        if tsb >= deadline:
            exit_px = float(bars[i][4])
            why = 'timeout360m'
            slip_mult = 1.0
            break
    if exit_px is None:
        exit_px = float(bars[-1][4]); why = 'open(未平)'
        slip_mult = 1.0
    gross = (entry_px - exit_px) / entry_px * 100  # 空单盈利%
    if 'SL' in why:
        gross *= SLIP
    net = gross - FEE * 100
    results.append((sym, ts, rate, gross, net, why))

print(f'\n{"币":9s}{"信号":9s}{"费率%":7s}{"毛%":7s}{"净%":7s}  出场')
tot = 0
for sym, ts, rate, gross, net, why in results:
    tot += net
    print(f'{sym:9s}{ts:9s}{rate:<7.2f}{gross:+7.2f}{net:+7.2f}  {why}')
print(f'\n总账: {len(results)}单 净合计 {tot:+.2f}%  每笔均值 {tot/len(results) if results else 0:+.3f}%')
wins = sum(1 for r in results if r[4] > 0)
print(f'胜率 {wins}/{len(results)}')
