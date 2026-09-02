#!/usr/bin/env python3
"""单跑评估器对比: 固定90min vs ATR动态窗口, 用当前模型不重训"""
import json, os, sys, numpy as np, lightgbm as lgb
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from feat_align import extract_ml_features_aligned

CACHE = os.path.join(os.path.dirname(__file__), '.cache_5m_60d.json')
SYMS = os.path.join(os.path.dirname(__file__), 'ml_v6_results', 'symbols_v6.json')
MODEL = os.path.join(os.path.dirname(__file__), 'ml_v6_results', 'model_v6.txt')
D = 86400000; FEE=0.08; TP_MULT=8.0; SL_FLOOR=1.5; SL_CAP=12.0; THR=0.55

def sim(cl, h, l, ap, probs, idx_list, use_dyn):
    trades = []
    for k, i in enumerate(idx_list):
        if i >= len(cl)-1: continue
        lp, sp, hp = probs[k]
        atr_v = ap[i] if i < len(ap) else 1.0
        tl = ts = THR + (0.05 if atr_v > 1.5 else 0)
        if hp > 0.90: continue
        lo = (lp>=tl) and (lp>=sp) and (lp>=hp)
        sh = (sp>=ts) and (sp>=lp) and (sp>=hp)
        if not lo and not sh: continue
        d = 'buy' if lo else 'sell'
        conf = max(lp, sp)
        sm = 12.0 if conf>0.7 else 10.0 if conf>0.55 else 8.0 if conf>0.4 else 6.0
        sl_pct = min(max(atr_v*sm, SL_FLOOR), SL_CAP)
        tp_pct = min(max(atr_v*TP_MULT, 2.0), SL_CAP)
        if use_dyn:
            max_hold = 6 if atr_v>3.0 else 10 if atr_v>2.0 else 18 if atr_v>1.0 else 30
        else:
            max_hold = 18
        entry = cl[i]
        slp = entry*(1-sl_pct/100) if d=='buy' else entry*(1+sl_pct/100)
        tpp = entry*(1+tp_pct/100) if d=='buy' else entry*(1-tp_pct/100)
        j_end = min(i+max_hold+1, len(cl))
        hit_sl = np.argmax(h[i+1:j_end] >= slp) if d=='sell' and j_end>i+1 else (np.argmax(l[i+1:j_end] <= slp) if d=='buy' and j_end>i+1 else 0)
        hit_tp = np.argmax(l[i+1:j_end] <= tpp) if d=='sell' and j_end>i+1 else (np.argmax(h[i+1:j_end] >= tpp) if d=='buy' and j_end>i+1 else 0)
        if hit_sl==0 and hit_tp==0:
            exit_price = cl[min(i+max_hold, len(cl)-1)]
        elif hit_sl>0 and (hit_tp==0 or hit_sl<hit_tp):
            exit_price = slp
        else:
            exit_price = tpp
        pnl = (exit_price/entry-1)*100-FEE if d=='buy' else (1-exit_price/entry)*100-FEE
        trades.append((d, pnl, atr_v))
    return trades

def main():
    print('加载...', flush=True)
    C = json.load(open(CACHE))['candles']
    pf14 = json.load(open(SYMS))['pf14']
    booster = lgb.Booster(model_file=MODEL)
    all_ts = [C[s]['ts'][0] for s in C if len(C[s].get('ts',[]))>100]
    gs = min(all_ts); oos_s, oos_e = gs+50*D, gs+60*D
    syms = [s for s in pf14 if s in C and len(C[s].get('ts',[]))>=500]
    print(f'币数 {len(syms)}', flush=True)

    for label, use_dyn in [('固定90min(旧)', False), ('ATR动态(新)', True)]:
        all_trades = []
        for s in syms:
            c = C[s]; ts = np.array(c['ts'], int)
            m = (ts>=oos_s)&(ts<oos_e)
            idx = np.where(m)[0]
            if len(idx)<60: continue
            si = max(0, idx[0]-80); ei = idx[-1]+1
            seg = {k:np.asarray(v)[si:ei].tolist() for k,v in c.items() if np.asarray(v).ndim>0}
            cl = np.array(seg['c'],float); h=np.array(seg['h'],float); l=np.array(seg['l'],float)
            f = extract_ml_features_aligned(np.array(seg['ts'],int),seg['o'],seg['h'],seg['l'],seg['c'],seg['v'])
            if f is None: continue
            n=len(cl); ap=np.zeros(n)
            if n>15:
                tr=np.zeros(n); tr[1:]=np.maximum.reduce([h[1:]-l[1:],np.abs(h[1:]-cl[:-1]),np.abs(l[1:]-cl[:-1])])
                a=tr[1:15].mean()
                for i in range(15,n):
                    a=(a*13+tr[i])/14; ap[i]=a/cl[i]*100 if cl[i]>0 else 0
            probs = booster.predict(f[:n,:35])
            oos_idx = [i-si for i in idx if i-si < len(probs) and i-si >= 80]
            all_trades.extend(sim(cl, h, l, ap, probs, oos_idx, use_dyn))
        pnls = [t[1] for t in all_trades]
        w = [p for p in pnls if p>0]; lo = [p for p in pnls if p<0]
        pf = abs(sum(w)/sum(lo)) if lo and sum(lo)!=0 else 9.9
        wr = len(w)/len(pnls)*100 if pnls else 0
        aw = abs(np.mean(w)) if w else 0; al = abs(np.mean(lo)) if lo else 0
        rr = aw/al if al>0 else 0
        # 按 ATR 分桶
        from collections import defaultdict
        by_atr = defaultdict(list)
        for d, p, a in all_trades:
            bucket = '高ATR>3' if a>3.0 else '中ATR>1.5' if a>1.5 else '低ATR<1.5'
            by_atr[bucket].append(p)
        print(f'\n=== {label} ===')
        print(f'  总: {len(pnls)}笔 PF={pf:.3f} WR={wr:.1f}% 均盈{aw:.2f}% 均亏-{al:.2f}% 盈亏比{rr:.2f}')
        for b in ['高ATR>3','中ATR>1.5','低ATR<1.5']:
            v = by_atr[b]
            if not v: continue
            wv=[p for p in v if p>0]; lv=[p for p in v if p<0]
            pfv = abs(sum(wv)/sum(lv)) if lv and sum(lv)!=0 else 9.9
            print(f'  {b}: {len(v)}笔 PF={pfv:.3f} WR={len(wv)/len(v)*100:.1f}%')

if __name__=='__main__':
    main()
