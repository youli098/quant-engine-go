#!/usr/bin/env python3
"""导出回归模型到Go + 出场参数扫描"""
import json, os, numpy as np, lightgbm as lgb, time
from feat_align import extract_ml_features_aligned

HERE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(HERE, '.cache_5m_60d.json')
MODEL = os.path.join(HERE, 'ml_v6_results', 'model_v6_dyn.txt')
OUT_JSON = os.path.join(HERE, 'ml_v6_results', 'model_v6.json')

booster = lgb.Booster(model_file=MODEL)
booster.save_model(OUT_JSON)
print(f'模型导出: {OUT_JSON} ({os.path.getsize(OUT_JSON)//1024}KB)', flush=True)

# 读取现有 symbols_v6.json 的 pf14 币种
with open(os.path.join(HERE, 'ml_v6_results', 'symbols_v6.json'), 'r', encoding='utf-8') as f:
    sym6 = json.load(f)
pf14_list = sym6.get('pf14', [])
print(f'币种: {len(pf14_list)}', flush=True)

# 出场参数扫描
d = json.load(open(CACHE, encoding='utf-8')); candles = d['candles']
all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start = min(all_ts); g_end = max(candles[s]['ts'][-1] for s in candles if len(candles[s].get('ts',[]))>100)

te_s = g_start + int(50 * 86400000)
te_e = g_end
FEE = 0.08

def sim_thr(te_s, te_e, thr, tp_pct, sl_pct, max_hold):
    tb = ts = 0; pnls_b = []; pnls_s = []
    for sym in pf14_list:
        if sym not in candles: continue
        c = candles[sym]
        if len(c.get('ts',[])) < 200: continue
        ts_arr = np.array(c['ts'], int); cl = np.array(c['c'], float)
        h = np.array(c['h'], float); l = np.array(c['l'], float)
        o = np.array(c['o'], float); v = np.array(c.get('v', [0.0]*len(ts_arr)), float)
        mask = (ts_arr >= te_s) & (ts_arr < te_e)
        vi = np.where(mask)[0]
        if len(vi) < 50: continue
        s, e = vi[0], vi[-1]+1
        feat = extract_ml_features_aligned(ts_arr[s:e], o[s:e], h[s:e], l[s:e], cl[s:e], v[s:e])
        if feat is None: continue
        feat = feat[:, :35]
        probs = booster.predict(feat, raw_score=True)
        mx = probs.max(axis=1, keepdims=True); ex = np.exp(probs-mx); pr = ex / ex.sum(axis=1, keepdims=True)
        for i in range(len(pr)):
            lp, sp, hp = pr[i,0], pr[i,1], pr[i,2]
            if hp > 0.9: continue
            longP = bool(lp > thr and lp >= sp)
            shortP = bool(sp > thr and sp > lp)
            if not longP and not shortP: continue
            dir = 'buy' if longP else 'sell'
            entry = cl[s+i]
            if dir == 'buy':
                tp = entry * (1 + tp_pct/100); sl = entry * (1 - sl_pct/100)
            else:
                tp = entry * (1 - tp_pct/100); sl = entry * (1 + sl_pct/100)
            je = min(i + max_hold + 1, e - s)
            ep = cl[s + je - 1]
            for j in range(i+1, je):
                if dir == 'buy':
                    if cl[s+j] >= tp: ep = tp; break
                    if cl[s+j] <= sl: ep = sl; break
                else:
                    if cl[s+j] <= tp: ep = tp; break
                    if cl[s+j] >= sl: ep = sl; break
            pnl = ((ep/entry-1)*100 - FEE) if dir == 'buy' else ((1-ep/entry)*100 - FEE)
            if dir == 'buy': tb += 1; pnls_b.append(pnl)
            else: ts += 1; pnls_s.append(pnl)
    pb = np.array(pnls_b); ps = np.array(pnls_s)
    bpf = abs(pb[pb>0].sum())/(-pb[pb<0].sum()) if len(pb[pb>0])>0 and len(pb[pb<0])>0 and pb[pb<0].sum()!=0 else 0
    spf = abs(ps[ps>0].sum())/(-ps[ps<0].sum()) if len(ps[ps>0])>0 and len(ps[ps<0])>0 and ps[ps<0].sum()!=0 else 0
    pnb = np.concatenate([pb, ps])
    tpf = abs(pnb[pnb>0].sum())/(-pnb[pnb<0].sum()) if len(pnb[pnb>0])>0 and len(pnb[pnb<0])>0 and pnb[pnb<0].sum()!=0 else 0
    wr = np.mean(pnb>0)*100 if len(pnb)>0 else 0
    return tb, ts, bpf, spf, tpf, wr, len(pnb)

# 扫描: thr × TP × SL × hold
print(f'\n{"="*80}')
print(f'出场参数扫描 (新模型: 动态MIN_EDGE + 时间衰减)')
print(f'{"="*80}')
print(f'{"thr":>4}|{"TP":>5}{"SL":>5}{"hold":>5}|{"buy":>5}{"sell":>5}|{"bP":>5}{"sP":>5}{"tP":>5}|{"WR":>5}{"sig":>5}')
print("-"*70)

results = []
for thr in [0.40, 0.45, 0.50]:
    for tp in [0.5, 0.8, 1.0, 1.5]:
        for sl in [1.0, 1.5, 2.0]:
            for mh in [12, 24, 36]:
                tb, ts, bpf, spf, tpf, wr, ns = sim_thr(te_s, te_e, thr, tp, sl, mh)
                results.append((thr, tp, sl, mh, tb, ts, bpf, spf, tpf, wr, ns))
                if tpf > 1.3:
                    print(f'{thr:>3.2f}|{tp:>4.1f}{sl:>4.1f}{mh*5:>4}m|{tb:>4}{ts:>4}|{bpf:>4.2f}{spf:>4.2f}{tpf:>4.2f}|{wr:>4.1f}{ns:>5}')

results.sort(key=lambda x: -x[8])
print(f'\n前10名:')
for r in results[:10]:
    thr, tp, sl, mh, tb, ts, bpf, spf, tpf, wr, ns = r
    print(f'thr={thr:.2f} TP={tp}% SL={sl}% hold={mh*5}m → buy={tb} sell={ts} tPF={tpf:.2f} WR={wr:.1f}% sig={ns}')

# 保存最优
best = results[0]
print(f'\n最优: thr={best[0]:.2f} TP={best[1]}% SL={best[2]}% hold={best[3]*5}m PF={best[8]:.2f}')
