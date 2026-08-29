#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
v6 OOS 交叉验证 — lgb.Booster原生predict
复用 pipeline_v4_rigorous.py 的 features() + backtest() 逻辑
"""
import json, os, time, warnings
import numpy as np
import lightgbm as lgb

warnings.filterwarnings('ignore')

BASE = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.join(BASE, '.cache_5m_60d.json')
MODEL = os.path.join(BASE, 'ml_v6_results', 'model_v6.txt')
THRESH = os.path.join(BASE, 'ml_v6_results', 'thresholds_go.json')

# Go对齐参数
FEE = 0.04; SL_L = 12; SL_S = 8; TP_M = 5; SL_FLOOR = 3
MAX_HOLD = 120; MAX_POS = 5; LEVER = 10
DD_L = 2.0; DD_S = 3.0; GATE = 40
WP = 25; WD = 25; WW = 15; WO = 20; WT = 15

# ============================================================
# 特征提取 (从 pipeline_v4_rigorous.py 复制，确保一致)
# ============================================================
def ema(a, p):
    n = len(a)
    if n < p: return np.zeros(n)
    r = np.zeros(n); r[p-1] = np.mean(a[:p]); k = 2/(p+1)
    for i in range(p, n): r[i] = a[i]*k + r[i-1]*(1-k)
    return r

def calc_rsi(c, p=14):
    n = len(c); r = np.full(n, 50.)
    if n < p+1: return r
    d = np.diff(c); g, l = np.where(d>0, d, 0), np.where(d<0, -d, 0)
    ag, al = np.mean(g[:p]), np.mean(l[:p])
    for i in range(p, n):
        if i > p:
            ag = (ag*(p-1) + g[i-1])/p
            al = (al*(p-1) + l[i-1])/p
        r[i] = 100 - 100/(1+ag/al) if al > 0 else 100
    return r

def atr_pct(h, l, c, p=14):
    n = len(c)
    if n < p+1: return np.zeros(n)
    tr = np.zeros(n)
    for i in range(1, n):
        tr[i] = max(h[i]-l[i], abs(h[i]-c[i-1]), abs(l[i]-c[i-1]))
    a = np.zeros(n); a[p] = np.mean(tr[1:p+1])
    for i in range(p+1, n): a[i] = (a[i-1]*(p-1)+tr[i])/p
    return np.where(c>0, a/c*100, 0)

def features(bars):
    n = len(bars['ts'])
    if n < 80: return None
    c = np.array(bars['c'], dtype=np.float64); o = np.array(bars['o'], dtype=np.float64)
    h = np.array(bars['h'], dtype=np.float64); l = np.array(bars['l'], dtype=np.float64)
    e12, e20, e26, e50, e80 = ema(c,12), ema(c,20), ema(c,26), ema(c,50), ema(c,80)
    r14, ap = calc_rsi(c,14), atr_pct(h,l,c,14)
    dif, dea = e12-e26, ema(e12-e26,9); hist = 2*(dif-dea)
    bm, bs = np.zeros(n), np.zeros(n)
    for i in range(20,n): bm[i]=np.mean(c[i-20:i]); bs[i]=np.std(c[i-20:i])
    bu, bl = bm+2*bs, bm-2*bs
    f = np.zeros((n,35), dtype=np.float64)
    f[:,0]=np.where(e20>0,(c-e20)/e20*100,0); f[:,1]=np.where(e50>0,(c-e50)/e50*100,0)
    f[:,2]=np.where(e80>0,(c-e80)/e80*100,0); f[:,3]=np.where(e50>0,(e20-e50)/e50*100,0)
    f[:,4]=np.where(e80>0,(e50-e80)/e80*100,0)
    f[:,5]=r14; f[:,6]=ap; f[:,7]=dif; f[:,8]=dea; f[:,9]=hist
    f[:,10]=np.where(bm>0,(bu-bl)/bm*100,0); f[:,11]=np.where((bu-bl)>0,(c-bl)/(bu-bl)*100-50,0)
    for pi,p in enumerate([1,3,6,12,24,48]):
        ret=np.zeros(n)
        if p<n: ret[p:]=(c[p:]-c[:-p])/np.where(c[:-p]>0,c[:-p],1)*100
        f[:,12+pi]=ret
    f[:,18]=np.where(c>0,(h-l)/c*100,0); f[:,19]=np.where((h-l)>0,(c-o)/(h-l)*100,0)
    for pi,p in enumerate([5,10,20]):
        mom=np.zeros(n)
        if p<n: mom[p:]=(c[p:]-c[:-p])/np.where(c[:-p]>0,c[:-p],1)*100
        f[:,20+pi]=mom
    for pi,p in enumerate([10,20,40]):
        vol=np.zeros(n)
        for i in range(p,n):
            if p>1: vol[i]=np.std(np.diff(np.log(c[i-p:i]+1e-10)))*100
        f[:,23+pi]=vol
    hrs=np.array([(t/1000/3600)%24 for t in bars['ts']])
    f[:,26]=np.sin(2*np.pi*hrs/24); f[:,27]=np.cos(2*np.pi*hrs/24)
    f[:,28]=0
    accel=np.zeros(n)
    if n>3: accel[2:]=(c[2:]-c[1:-1])-(c[1:-1]-c[:-2])
    f[:,29]=accel*100
    rc=np.zeros(n)
    if n>5: rc[5:]=r14[5:]-r14[:-5]
    f[:,30]=rc
    vs,vl=np.zeros(n),np.zeros(n)
    for i in range(10,n): vs[i]=np.std(np.diff(np.log(c[i-10:i]+1e-10)))
    for i in range(40,n): vl[i]=np.std(np.diff(np.log(c[i-40:i]+1e-10)))
    f[:,31]=np.where(vl>0,vs/vl,1.0)
    uw=np.where(h>np.maximum(o,c),h-np.maximum(o,c),0)
    f[:,32]=np.where((h-l)>0,uw/(h-l)*100,0)
    lw=np.where(np.minimum(o,c)>l,np.minimum(o,c)-l,0)
    f[:,33]=np.where((h-l)>0,lw/(h-l)*100,0)
    f[:,34]=0
    return np.nan_to_num(f,0)

# ============================================================
# 出场逻辑 (对齐 Go)
# ============================================================
def dd_ratio(side, peak, dd_l, dd_s):
    gate = dd_l if side == 'buy' else dd_s
    return max(0.1, 0.5 - peak*0.05) if peak > gate else 0

def scorer(pos, price, held, wh, wl, ent, dd_l, dd_s, gate):
    e, sd, peak = pos['entry'], pos['side'], pos['peak']
    pnl = (price/e-1)*100 if sd == 'buy' else (1-price/e)*100
    if pnl > pos['peak']:
        pos['peak'] = pnl; peak = pnl
    if held >= MAX_HOLD: return True, '硬超时'
    if peak >= (dd_l if sd == 'buy' else dd_s):
        r = dd_ratio(sd, peak, dd_l, dd_s)
        if r > 0 and peak > 0 and (peak-pnl)/peak > r:
            return True, '盈利回撤'
    if held < 5 or pnl < 1: return False, ''
    pn = min(max(pnl,0),3)/3*WP
    dd = min(max((peak-pnl)/peak,0),1)*WD if peak > 0.5 else 0
    ww = WW if (sd=='buy' and wh>0.6) or (sd=='sell' and wl>0.6) else 0
    oo = WO if (sd=='buy' and ent<-0.3) or (sd=='sell' and ent>0.3) else 0
    tt = min(held/MAX_HOLD,1)*WT if held >= 30 else 0
    score = pn+dd+ww+0+oo+tt
    return (True,'评分器') if score > gate else (False,'')

# ============================================================
# 回测核心
# ============================================================
def backtest_one(sym, bars, probs, feats, lt, st):
    """单币回测，返回 trades list 或 None"""
    n = len(bars['ts'])
    if n < 100: return None
    c = np.array(bars['c'], dtype=np.float64)
    h = np.array(bars['h'], dtype=np.float64)
    l = np.array(bars['l'], dtype=np.float64)
    o = np.array(bars['o'], dtype=np.float64)
    ts = np.array(bars['ts'])
    
    pos = {}; trades = []
    for i in range(n):
        s0_ts = ts[i]
        done = []
        for s, p in list(pos.items()):
            idx = i
            held = (s0_ts - p['ets'])/60000
            price = c[idx]
            pnl = (price/p['entry']-1)*100 if p['side']=='buy' else (1-price/p['entry'])*100
            if pnl > p['peak']: p['peak'] = pnl
            hl = h[idx]-l[idx]
            wh = (h[idx]-max(o[idx],c[idx]))/hl if hl > 0 else 0
            wl = (min(o[idx],c[idx])-l[idx])/hl if hl > 0 else 0
            ent = (c[idx]-o[idx])/hl if hl > 0 else 0
            close, reason = scorer(p, price, held, wh, wl, ent, DD_L, DD_S, GATE)
            if not close:
                if p['side']=='buy':
                    if l[idx]<=p['sl']: close=True; reason='SL'
                    elif h[idx]>=p['tp']: close=True; reason='TP'
                else:
                    if h[idx]>=p['sl']: close=True; reason='SL'
                    elif l[idx]<=p['tp']: close=True; reason='TP'
            if close:
                ep = p['sl'] if 'SL' in reason else (p['tp'] if 'TP' in reason else price)
                fpnl = (ep/p['entry']-1)*100 if p['side']=='buy' else (1-ep/p['entry'])*100
                fpnl -= FEE*2; fpnl *= LEVER
                trades.append({'pnl':fpnl,'reason':reason,'side':p['side']})
                done.append(s)
        for s in done: del pos[s]
        
        if i >= len(probs): continue
        lp, sp, hp = probs[i][0], probs[i][1], probs[i][2]
        if hp > 0.9: continue
        cands = []
        if lp > lt and lp > sp and feats[i,6] > 0:
            cands.append((lp, sym, 'buy', feats[i,6]))
        elif sp > st and sp > lp and feats[i,6] > 0:
            cands.append((sp, sym, 'sell', feats[i,6]))
        
        for conf, s, side, atr_v in cands:
            if len(pos) >= MAX_POS: break
            if s in pos: continue
            price = c[i]
            if side=='buy':
                sl_p=max(SL_FLOOR,SL_L*atr_v); tp_p=max(1.5,TP_M*atr_v)
                sl=price*(1-sl_p/100); tp=price*(1+tp_p/100)
            else:
                sl_p=max(SL_FLOOR,SL_S*atr_v); tp_p=max(1.5,TP_M*atr_v)
                sl=price*(1+sl_p/100); tp=price*(1-tp_p/100)
            pos[s] = {'side':side,'entry':price,'peak':0.,'sl':sl,'tp':tp,'ets':int(ts[i])}
    
    return trades if trades else None

# ============================================================
# Main
# ============================================================
def main():
    print('='*60)
    print('v6 OOS 交叉验证 (lgb.Booster + pipeline_v4 逻辑)')
    print('='*60)
    
    # 加载模型
    booster = lgb.Booster(model_file=MODEL)
    print(f'模型: {MODEL}')
    
    # 加载阈值
    with open(THRESH, encoding='utf-8') as f:
        thresh = json.load(f)
    gl, gs = thresh['global']['long'], thresh['global']['short']
    pc = thresh.get('per_coin', {})
    print(f'阈值: long>{gl}, short>{gs}, per-coin: {len(pc)}币')
    
    # 加载缓存
    with open(CACHE, encoding='utf-8') as f:
        raw = json.load(f)
    candles = raw['candles']
    print(f'缓存: {len(candles)} 币')
    
    # OOS = 后30天 (与前30天train分开)
    g0 = min(v['ts'][0] for v in candles.values() if len(v['ts'])>100)
    train_end = g0 + 30*86400000  # 前30天train
    oos_start = train_end
    oos_end = oos_start + 30*86400000  # 后30天OOS
    
    all_stats = {}
    all_pnls = []
    
    for idx, sym in enumerate(sorted(candles.keys())):
        c = candles[sym]
        n = len(c['ts'])
        if n < 200: continue
        
        ts = np.array(c['ts'])
        # OOS mask
        mask = (ts >= oos_start) & (ts < oos_end)
        if mask.sum() < 50: continue
        
        # 提取OOS段的特征和预测
        oos_c = {k: np.array(v)[mask] for k, c_items in c.items() for k, v in [(k, c[k]) for k in ['ts','o','h','l','c']]}
        oos_c = {'ts': c['ts'][mask] if isinstance(c['ts'], np.ndarray) else [c['ts'][i] for i in range(n) if mask[i]],
                  'o': [c['o'][i] for i in range(n) if mask[i]],
                  'h': [c['h'][i] for i in range(n) if mask[i]],
                  'l': [c['l'][i] for i in range(n) if mask[i]],
                  'c': [c['c'][i] for i in range(n) if mask[i]]}
        
        feats = features(oos_c)
        if feats is None: continue
        
        probs = booster.predict(feats)
        
        # per-coin阈值
        lt = pc.get(sym, {}).get('long', gl)
        st = pc.get(sym, {}).get('short', gs)
        
        trades = backtest_one(sym, oos_c, probs, feats, lt, st)
        if trades:
            pnls = [t['pnl'] for t in trades]
            wins = [p for p in pnls if p > 0]
            losses = [p for p in pnls if p <= 0]
            pf = abs(sum(wins)/sum(losses)) if losses and sum(losses)!=0 else 9.999
            all_stats[sym] = {'pf':pf,'wr':len(wins)/len(pnls)*100,'n':len(trades),'pnls':pnls}
            all_pnls.extend(pnls)
        
        if idx % 100 == 0:
            print(f'  [{idx}/{len(candles)}] {len(all_stats)} coins')
    
    print(f"\n{'='*60}")
    print(f'v6 OOS 验证结果 (后30天, lgb.Booster):')
    print(f'回测币: {len(all_stats)}, 总笔: {len(all_pnls)}')
    
    if all_pnls:
        wins = [p for p in all_pnls if p > 0]
        losses = [p for p in all_pnls if p <= 0]
        pf = abs(sum(wins)/sum(losses)) if losses and sum(losses)!=0 else 9.999
        print(f'PF: {pf:.3f}  WR: {len(wins)/len(all_pnls)*100:.1f}%')
        pfs = [v['pf'] for v in all_stats.values() if v['pf'] < 100]
        if pfs:
            print(f'PF>=1.4: {sum(1 for p in pfs if p>=1.4)}  PF>=2.0: {sum(1 for p in pfs if p>=2.0)}')
            print(f'PF中位数: {np.median(pfs):.3f}')
    
    print()
    print('PF>=1.4 TOP20:')
    for sym in sorted(all_stats, key=lambda x: all_stats[x]['pf'] if all_stats[x]['pf']<999 else 999, reverse=True)[:20]:
        v = all_stats[sym]
        tag = ' (inf)' if v['pf'] > 50 else ''
        print(f'  {sym}: PF={v["pf"]:.2f} WR={v["wr"]:.0f}% #{v["n"]}{tag}')
    print('='*60)

if __name__ == '__main__':
    main()
