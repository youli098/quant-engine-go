#!/usr/bin/env python3
# 不简化版 5 仓位回测：严格复现引擎 scanCycle 选择逻辑
# 关键修正 vs bt_5pos_v2.py:
#   1) 不再"先到先得"，而是每个时间桶内按引擎打分排序取 TOP
#   2) 支持两种排序: engine(当前 |dev|/atr) vs ml_conf(模型概率)
#   3) 持仓检测逐根 K 线(不是粗粒度), SL/TP/超时与引擎一致
#   4) 同时跑 无限制 / 5仓位(engine序) / 5仓位(ml_conf序) 三档对比
import numpy as np, json, lightgbm as lgb, time, sys, os
from collections import defaultdict

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from ml_train_v3_fast import compute_features

with open('.cache_5m_60d.json', encoding='utf-8') as f:
    raw = json.load(f)
candles = raw['candles']

all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start = min(all_ts)
train_end = g_start + 50 * 86400000
val_end = train_end + 10 * 86400000

cd = {}
for sym in sorted(candles.keys()):
    bars = candles[sym]; ts = np.array(bars['ts']); n = len(ts)
    if n < 200: continue
    mask_t = ts < train_end
    if mask_t.sum() < 100: continue
    train_bars = {k: np.array(v)[mask_t].tolist() for k,v in bars.items()}
    feats_t = compute_features(train_bars)
    if feats_t is None: continue
    mask_o = (ts >= train_end) & (ts < val_end)
    if mask_o.sum() < 50: continue
    oos_bars = {k: np.array(v)[mask_o].tolist() for k,v in bars.items()}
    feats_o = compute_features(oos_bars)
    if feats_o is None: continue
    cd[sym] = {
        'oos': {'feats': feats_o, 'c': np.array(oos_bars['c']), 'h': np.array(oos_bars['h']),
                'l': np.array(oos_bars['l']), 'ts': np.array(oos_bars['ts']), 'n': feats_o.shape[0]}
    }

print(f'precompute: {len(cd)} 币')

booster = lgb.Booster(model_file='ml_v6_results/model_v6.txt')
LT, ST, HOLD = 0.45, 0.48, 0.9   # 与 weekly_pipeline 写出的阈值一致
DEV_L=2.0; DEV_S=3.0; SL_S=8.0; SL_L=12.0; TP=5.0; MAX_HOLD=120; FEE=0.08; DEV_FLOOR_L=0.35; DEV_FLOOR_S=0.25

# ---- 生成全部信号 (带引擎打分 & ml置信度) ----
# 引擎打分 = |dev|/atr (multi_strategy.go:872)
# ml置信度 = longProb/shortProb
all_signals = []
for sym in cd:
    seg = cd[sym]['oos']
    F = seg['feats'][:seg['n']]
    feat = F[:, :35] if F.shape[1] > 35 else F
    try:
        all_probs = booster.predict(feat)
    except:
        continue
    atrs = feat[:, 6]; devs = feat[:, 0]
    c = np.array(seg['c']); h = np.array(seg['h']); l = np.array(seg['l']); ts = np.array(seg['ts'])
    for i in range(50, len(c)):
        atr = atrs[i]
        if atr <= 0: continue
        dev = abs(devs[i])
        th_l = max(DEV_L * atr, DEV_FLOOR_L); th_s = max(DEV_S * atr, DEV_FLOOR_S)
        if dev < th_l and dev < th_s: continue
        prob = all_probs[i]; lp, sp, hp = prob[0], prob[1], prob[2]
        if hp > HOLD: continue
        side = None; conf = 0
        if lp > LT and lp > sp and lp > hp and dev >= th_l: side=0; conf=lp
        elif sp > ST and sp > lp and sp > hp and dev >= th_s: side=1; conf=sp
        if side is None: continue
        price = c[i]
        if side == 0:
            sl_pct = max(SL_L * atr, 3.0); tp_pct = max(TP * atr, 3.0)
            sl = price*(1-sl_pct/100); tp = price*(1+tp_pct/100)
        else:
            sl_pct = max(SL_S * atr, 3.0); tp_pct = max(TP * atr, 3.0)
            sl = price*(1+sl_pct/100); tp = price*(1-tp_pct/100)
        eng_score = dev / atr if atr > 0 else dev
        all_signals.append({'sym':sym,'side':side,'entry':price,'sl':sl,'tp':tp,
                            'bar_idx':i,'ts':ts[i],'eng_score':eng_score,'ml_conf':conf})

# 按时间桶分组: 同一根 5m bar 内的信号一起排序选 TOP
buckets = defaultdict(list)
for s in all_signals:
    buckets[s['ts']].append(s)
sorted_ts = sorted(buckets.keys())
print(f'总信号: {len(all_signals)}, 时间桶: {len(sorted_ts)}')

def run_backtest(max_pos, rank_key, label):
    positions = {}  # sym -> pos dict
    trades = []
    daily = defaultdict(float)
    for t in sorted_ts:
        cands = buckets[t]
        # 1) 先检测已有持仓是否在当前桶平仓 (用该币当前 bar 的 h/l/c)
        to_close = []
        for psym, pos in list(positions.items()):
            pseg = cd[psym]['oos']
            bi = pos['bar_idx']
            # 当前桶对应的 bar_idx: 找 ts 最近的
            cur_idx = int(np.searchsorted(pseg['ts'], t))
            if cur_idx >= pseg['n']: cur_idx = pseg['n']-1
            for check_i in range(bi+1, cur_idx+1):
                heldMin = (pseg['ts'][check_i]-pseg['ts'][bi])/60000
                hi = pseg['h'][check_i]; lo = pseg['l'][check_i]; cl = pseg['c'][check_i]
                close=False; reason=""
                if heldMin >= MAX_HOLD: close=True; reason="超时"
                elif heldMin >= 30:
                    if pos['side']==0:
                        if hi <= pos['sl']: close=True; reason="SL"
                        elif lo >= pos['tp']: close=True; reason="TP"
                    else:
                        if hi >= pos['sl']: close=True; reason="SL"
                        elif lo <= pos['tp']: close=True; reason="TP"
                if close:
                    if pos['side']==0: fpnl=(cl/pos['entry']-1)*100-FEE
                    else: fpnl=(1-cl/pos['entry'])*100-FEE
                    trades.append({'pnl':fpnl,'side':pos['side'],'reason':reason,'day':pseg['ts'][check_i]//86400000})
                    daily[pseg['ts'][check_i]//86400000]+=fpnl
                    to_close.append(psym); break
        for psym in to_close:
            if psym in positions: del positions[psym]
        # 2) 当前桶候选排序取 TOP (rank_key 降序)
        cands_alive = [c for c in cands if c['sym'] not in positions]
        if not cands_alive: continue
        cands_alive.sort(key=lambda x: x[rank_key], reverse=True)
        for c in cands_alive:
            if len(positions) >= max_pos: break
            positions[c['sym']] = {**c, 'bar_idx': c['bar_idx']}
    # 收尾: 强制平掉剩余
    for psym, pos in list(positions.items()):
        pseg = cd[psym]['oos']
        bi = pos['bar_idx']; last = pseg['n']-1
        cl = pseg['c'][last]
        if pos['side']==0: fpnl=(cl/pos['entry']-1)*100-FEE
        else: fpnl=(1-cl/pos['entry'])*100-FEE
        trades.append({'pnl':fpnl,'side':pos['side'],'reason':"收尾",'day':pseg['ts'][last]//86400000})
        daily[pseg['ts'][last]//86400000]+=fpnl

    pnls=np.array([t['pnl'] for t in trades])
    if len(pnls)==0:
        print(f'{label}: 无交易'); return
    buy=pnls[[t['side']==0 for t in trades]]; sell=pnls[[t['side']==1 for t in trades]]
    wins=pnls[pnls>0]; losses=pnls[pnls<=0]
    pf=wins.sum()/abs(losses.sum()) if len(losses)>0 else 99
    dv=list(daily.values()); wd=sum(1 for v in dv if v>0)
    bp=(buy[buy>0].sum()/abs(buy[buy<=0].sum())) if len(buy[buy<=0])>0 else 99
    sp=(sell[sell>0].sum()/abs(sell[sell<=0].sum())) if len(sell[sell<=0])>0 else 99
    print(f'\n=== {label} ===')
    print(f'总交易: {len(pnls)}, 日均: {len(pnls)//10}')
    print(f'PF: {pf:.2f} | 胜率: {100*len(wins)/len(pnls):.1f}% | 均PnL: {pnls.mean():.3f}%')
    print(f'做多: PF={bp:.2f} 胜率={100*(buy>0).mean():.1f}% 笔数={len(buy)}')
    print(f'做空: PF={sp:.2f} 胜率={100*(sell>0).mean():.1f}% 笔数={len(sell)}')
    print(f'盈利天数: {wd}/{len(dv)}')

t0=time.time()
run_backtest(999999, 'eng_score', '无限制 (eng序)')
run_backtest(5, 'eng_score', '5仓位-引擎序(|dev|/atr)')
run_backtest(5, 'ml_conf', '5仓位-ML置信度序')
print(f'\n耗时: {time.time()-t0:.1f}s')
