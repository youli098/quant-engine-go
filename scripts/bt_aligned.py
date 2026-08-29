#!/usr/bin/env python3
"""回测: 对齐系统实际参数 + 输出PF1.4币列表"""
import numpy as np, pickle, lightgbm as lgb, time, json
from concurrent.futures import ThreadPoolExecutor

cd = pickle.load(open('ml_v6_results/precompute_v4.pkl', 'rb'))
booster = lgb.Booster(model_file='ml_v6_results/model_v6.txt')

# 系统实际参数
DEV_ATR_MULT = 2.0; DEV_ATR_MULT_SHORT = 3.0
SL_ATR_MULT = 8.0; SL_ATR_MULT_LONG = 12.0; TP_ATR_MULT = 5.0
ATR_FLOOR_LONG = 0.35; ATR_FLOOR_SHORT = 0.25
MAX_HOLD = 120; FEE_PCT = 0.04; CONF_THRESHOLD = 0.60

def bt(sym):
    seg = cd[sym]['oos']
    F = seg['feats'][:seg['n']]; c = np.array(seg['c']); h = np.array(seg['h']); l = np.array(seg['l'])
    ts = np.array(seg['ts']); nn = len(c)
    if nn < 100: return None
    feat = F[:, :35] if F.shape[1] > 35 else F
    try:
        all_probs = booster.predict(feat)
    except:
        return None
    atrs = feat[:, 6]; devs = np.abs(feat[:, 0])
    pos = None; trades = []; last_close = -999
    for i in range(nn):
        t = ts[i]//300000
        if pos is not None:
            p=pos; price=c[i]; heldMin=(t*300-p['ets'])/60; close=False
            if heldMin>=MAX_HOLD: close=True
            elif heldMin>=30:
                if p['side']==0:
                    if h[i]<=p['sl'] or l[i]>=p['tp']: close=True
                else:
                    if h[i]>=p['sl'] or l[i]<=p['tp']: close=True
            if not close and heldMin>=5:
                pnl=(price/p['entry']-1)*100 if p['side']==0 else (1-price/p['entry'])*100
                if pnl>p['peak']: p['peak']=pnl
                dd=p['peak']
                if dd>=2.0 and (dd-pnl)/dd>0.5: close=True
            if close:
                if p['side']==0:
                    ep=p['tp'] if l[i]>=p['tp'] else(p['sl'] if h[i]<=p['sl'] else price)
                    fpnl=(ep/p['entry']-1)*100 - FEE_PCT
                else:
                    ep=p['tp'] if l[i]<=p['tp'] else(p['sl'] if h[i]>=p['sl'] else price)
                    fpnl=(1-ep/p['entry'])*100 - FEE_PCT
                trades.append(fpnl); last_close=t; pos=None
        if pos is not None: continue
        if (t-last_close)*300<0*60: continue
        atr = atrs[i]; dev = devs[i]
        if atr<=0: continue
        dev_th_long = max(DEV_ATR_MULT * atr, ATR_FLOOR_LONG)
        dev_th_short = max(DEV_ATR_MULT_SHORT * atr, ATR_FLOOR_SHORT)
        if dev < dev_th_long and dev < dev_th_short: continue
        prob = all_probs[i] if len(all_probs.shape)==1 else all_probs[i]
        sp = prob if isinstance(prob, (int, float)) else prob[1]
        lp = 1 - sp
        side=None; conf=0
        if lp > CONF_THRESHOLD and dev >= dev_th_long: side=0; conf=lp
        elif sp > CONF_THRESHOLD and dev >= dev_th_short: side=1; conf=sp
        if side is None: continue
        price=c[i]
        if side==0:
            sl_pct = max(SL_ATR_MULT_LONG * atr, 3.0); tp_pct = max(TP_ATR_MULT * atr, 3.0)
            sl=price*(1-sl_pct/100); tp=price*(1+tp_pct/100)
        else:
            sl_pct = max(SL_ATR_MULT * atr, 3.0); tp_pct = max(TP_ATR_MULT * atr, 3.0)
            sl=price*(1+sl_pct/100); tp=price*(1-tp_pct/100)
        pos={'side':side,'entry':price,'peak':0.,'sl':sl,'tp':tp,'ets':t*300}
    if len(trades)<10: return None
    wins=[p for p in trades if p>0]; losses=[p for p in trades if p<=0]
    pf=sum(wins)/abs(sum(losses)) if losses else 99
    return sym, pf, len(trades), len(wins)

syms = list(cd.keys())
np.random.seed(42); np.random.shuffle(syms)

t0 = time.time()
with ThreadPoolExecutor(30) as ex:
    results = list(ex.map(bt, syms))
print(f'完成: {time.time()-t0:.0f}s')

valid = [r for r in results if r is not None]
pf14 = [(r[0], r[1], r[2], r[3]) for r in valid if r[1] >= 1.4]
pf14.sort(key=lambda x: -x[1])

print(f'')
print(f'=== PF>=1.4 币列表 ({len(pf14)} 币) ===')
for i, (sym, pf, trades, wins) in enumerate(pf14):
    wr = 100*wins/trades if trades > 0 else 0
    print(f'{i+1:3d}. {sym:25s} PF={pf:.2f} 交易={trades:3d} 胜率={wr:.1f}%')

# 保存到文件
coins_list = [{'symbol': s, 'pf': round(p, 3), 'trades': t, 'wr': round(100*w/max(t,1), 1)} for s, p, t, w in pf14]
json.dump(coins_list, open('ml_v6_results/pf14_aligned.json', 'w', encoding='utf-8'), ensure_ascii=False, indent=2)
print(f'')
print(f'已保存到 ml_v6_results/pf14_aligned.json')
