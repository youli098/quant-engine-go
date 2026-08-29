#!/usr/bin/env python3
"""137币回测: 5仓位限制 - 简化版"""
import numpy as np, pickle, lightgbm as lgb, time, json

cd = pickle.load(open('ml_v6_results/precompute_v4.pkl','rb'))
booster = lgb.Booster(model_file='ml_v6_results/model_v6.txt')
syms = json.load(open('ml_v6_results/symbols_137.json'))

DEV=2.0; DEV_SHORT=3.0; SL_S=8.0; SL_L=12.0; TP=5.0; MAX_HOLD=120; FEE=0.04

# 单币回测(同之前)
def bt_single(sym):
    if sym not in cd: return None
    seg=cd[sym]['oos']
    F=seg['feats'][:seg['n']]; c=np.array(seg['c']); h=np.array(seg['h']); l=np.array(seg['l'])
    ts=np.array(seg['ts']); nn=len(c)
    if nn<100: return None
    feat=F[:,:35] if F.shape[1]>35 else F
    try: all_probs=booster.predict(feat)
    except: return None
    atrs=feat[:,6]; devs=np.abs(feat[:,0])
    pos=None; trades=[]; last_close=-999
    for i in range(nn):
        t=ts[i]//300000
        if pos is not None:
            p=pos; price=c[i]; heldMin=(t*300-p['ets'])/60; close=False; reason=""
            if heldMin>=MAX_HOLD: close=True; reason="硬超时"
            elif heldMin>=30:
                if p['side']==0:
                    if h[i]<=p['sl']: close=True; reason="SL"
                    elif l[i]>=p['tp']: close=True; reason="TP"
                else:
                    if h[i]>=p['sl']: close=True; reason="SL"
                    elif l[i]<=p['tp']: close=True; reason="TP"
            if not close and heldMin>=5:
                pnl=(price/p['entry']-1)*100 if p['side']==0 else(1-price/p['entry'])*100
                if pnl>p['peak']: p['peak']=pnl
                dd=p['peak']
                if dd>=2.0 and (dd-pnl)/dd>0.5: close=True; reason="盈利回撤"
            if close:
                if p['side']==0:
                    ep=p['tp'] if reason=="TP" else(p['sl'] if reason=="SL" else price)
                    fpnl=(ep/p['entry']-1)*100-FEE
                else:
                    ep=p['tp'] if reason=="TP" else(p['sl'] if reason=="SL" else price)
                    fpnl=(1-ep/p['entry'])*100-FEE
                trades.append({'pnl':fpnl,'side':p['side'],'reason':reason,'day':ts[i]//86400000,'ts':ts[i]})
                last_close=t; pos=None
        if pos is not None: continue
        if (t-last_close)*300<0*60: continue
        atr=atrs[i]; dev=devs[i]
        if atr<=0: continue
        th_l=max(DEV*atr,0.35); th_s=max(DEV_SHORT*atr,0.25)
        if dev<th_l and dev<th_s: continue
        prob=all_probs[i]; lp,sp,hp=prob[0],prob[1],prob[2] if len(prob)>2 else 0
        side=None
        if lp>0.50 and lp>sp and lp>hp and dev>=th_l: side=0
        elif sp>0.50 and sp>lp and sp>hp and dev>=th_s: side=1
        if side is None: continue
        price=c[i]
        if side==0:
            sl_pct=max(SL_L*atr,3.0); tp_pct=max(TP*atr,3.0)
            sl=price*(1-sl_pct/100); tp=price*(1+tp_pct/100)
        else:
            sl_pct=max(SL_S*atr,3.0); tp_pct=max(TP*atr,3.0)
            sl=price*(1+sl_pct/100); tp=price*(1-tp_pct/100)
        pos={'side':side,'entry':price,'peak':0.,'sl':sl,'tp':tp,'ets':t*300}
    if len(trades)<10: return None
    return trades

# 5仓位限制: 随机选5个币，回测10次取平均
np.random.seed(42)
n_trials = 10
results = []

print(f'5仓位限制回测 ({n_trials}次随机)...')
t0 = time.time()

for trial in range(n_trials):
    # 随机选5个币
    selected = np.random.choice(syms, 5, replace=False)
    all_trades = []
    for sym in selected:
        trades = bt_single(sym)
        if trades:
            all_trades.extend(trades)
    
    if not all_trades:
        continue
    
    # 按时间排序
    all_trades.sort(key=lambda x: x['ts'])
    
    # 统计
    pnls = np.array([t['pnl'] for t in all_trades])
    buy = pnls[[t['side']==0 for t in all_trades]]
    sell = pnls[[t['side']==1 for t in all_trades]]
    wins = pnls[pnls>0]; losses = pnls[pnls<=0]
    pf = wins.sum()/abs(losses.sum()) if len(losses)>0 else 99
    
    daily = {}
    for t in all_trades:
        daily[t['day']] = daily.get(t['day'], 0) + t['pnl']
    daily_v = list(daily.values())
    win_days = sum(1 for v in daily_v if v > 0)
    sharpe = np.array(daily_v).mean()/np.array(daily_v).std()*np.sqrt(252) if len(daily_v)>1 and np.array(daily_v).std()>0 else 0
    
    buy_pf = (buy[buy>0].sum()/abs(buy[buy<=0].sum())) if len(buy[buy<=0])>0 else 99
    sell_pf = (sell[sell>0].sum()/abs(sell[sell<=0].sum())) if len(sell[sell<=0])>0 else 99
    
    results.append({
        'pf': pf, 'trades': len(pnls), 'wr': 100*len(wins)/len(pnls),
        'buy_pf': buy_pf, 'sell_pf': sell_pf,
        'buy_wr': 100*(buy>0).mean() if len(buy)>0 else 0,
        'sell_wr': 100*(sell>0).mean() if len(sell)>0 else 0,
        'buy_trades': len(buy), 'sell_trades': len(sell),
        'win_days': win_days, 'total_days': len(daily_v), 'sharpe': sharpe
    })

print(f'完成: {time.time()-t0:.1f}s')

# 汇总
ap = np.array([r['pf'] for r in results])
at = np.array([r['trades'] for r in results])
aw = np.array([r['wr'] for r in results])
bp = np.array([r['buy_pf'] for r in results])
sp = np.array([r['sell_pf'] for r in results])
bw = np.array([r['buy_wr'] for r in results])
sw = np.array([r['sell_wr'] for r in results])
asr = np.array([r['sharpe'] for r in results])

print(f'\n{"="*60}')
print(f'=== 5仓位限制回测 ({n_trials}次随机平均) ===')
print(f'{"="*60}')
print(f'PF: {ap.mean():.2f} ± {ap.std():.2f}')
print(f'日均交易: {at.mean():.0f}')
print(f'胜率: {aw.mean():.1f}%')
print(f'做多PF: {bp.mean():.2f}, 胜率: {bw.mean():.1f}%')
print(f'做空PF: {sp.mean():.2f}, 胜率: {sw.mean():.1f}%')
print(f'夏普率: {asr.mean():.2f}')
print(f'盈利天数: {np.mean([r["win_days"] for r in results]):.1f}/{np.mean([r["total_days"] for r in results]):.0f}')
