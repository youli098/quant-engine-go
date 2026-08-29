#!/usr/bin/env python3
"""完整回测: 对齐系统所有参数 + 详细统计"""
import numpy as np, pickle, lightgbm as lgb, time, json
from concurrent.futures import ThreadPoolExecutor

cd = pickle.load(open('ml_v6_results/precompute_v4.pkl', 'rb'))
booster = lgb.Booster(model_file='ml_v6_results/model_v6.txt')

# ========== 系统实际参数 (config.json) ==========
DEV_ATR_MULT = 2.0; DEV_ATR_MULT_SHORT = 3.0
SL_FIXED = 1.5           # 固定止损1.5%
TP_FIXED = 1.5           # 固定止盈1.5%
MAX_HOLD = 30            # 硬超时30分钟
FEE_PCT = 0.04           # maker手续费%
CONF_THRESHOLD = 0.60    # 二分类置信度阈值

# 系统实际: 盈利回撤保护 (从代码提取)
TRIGGER_PNL_LONG = 2.0   # 做多: 盈利达2%激活回撤保护
TRIGGER_PNL_SHORT = 3.0  # 做空: 盈利达3%激活回撤保护
DRAWDOWN_RATIO = 0.5     # 回撤50%触发平仓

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
    daily_pnl = {}  # 按天统计PnL
    
    for i in range(nn):
        t = ts[i]//300000
        day = ts[i]//86400000
        
        if pos is not None:
            p=pos; price=c[i]; heldMin=(t*300-p['ets'])/60; close=False
            close_reason = ""
            
            # 硬超时
            if heldMin >= MAX_HOLD:
                close = True
                close_reason = "硬超时"
            # SL/TP 检查
            elif heldMin >= 30:
                if p['side']==0:
                    if h[i]<=p['sl']:
                        close=True; close_reason="SL"
                    elif l[i]>=p['tp']:
                        close=True; close_reason="TP"
                else:
                    if h[i]>=p['sl']:
                        close=True; close_reason="SL"
                    elif l[i]<=p['tp']:
                        close=True; close_reason="TP"
            
            # 盈利回撤保护
            if not close and heldMin >= 5:
                pnl = (price/p['entry']-1)*100 if p['side']==0 else (1-price/p['entry'])*100
                if pnl > p['peak']:
                    p['peak'] = pnl
                dd = p['peak']
                trigger = TRIGGER_PNL_LONG if p['side']==0 else TRIGGER_PNL_SHORT
                if dd >= trigger and (dd-pnl)/dd > DRAWDOWN_RATIO:
                    close = True
                    close_reason = "盈利回撤"
            
            if close:
                if p['side']==0:
                    if close_reason == "TP":
                        ep = p['tp']
                    elif close_reason == "SL":
                        ep = p['sl']
                    else:
                        ep = price
                    fpnl = (ep/p['entry']-1)*100 - FEE_PCT
                else:
                    if close_reason == "TP":
                        ep = p['tp']
                    elif close_reason == "SL":
                        ep = p['sl']
                    else:
                        ep = price
                    fpnl = (1-ep/p['entry'])*100 - FEE_PCT
                
                trades.append({'pnl': fpnl, 'side': p['side'], 'reason': close_reason, 'day': day})
                daily_pnl[day] = daily_pnl.get(day, 0) + fpnl
                last_close = t; pos = None
        
        if pos is not None: continue
        if (t-last_close)*300 < 0*60: continue
        
        atr = atrs[i]; dev = devs[i]
        if atr <= 0: continue
        
        # 动态入场阈值
        dev_th_long = max(DEV_ATR_MULT * atr, 0.35)
        dev_th_short = max(DEV_ATR_MULT_SHORT * atr, 0.25)
        if dev < dev_th_long and dev < dev_th_short: continue
        
        prob = all_probs[i] if len(all_probs.shape)==1 else all_probs[i]
        sp = prob if isinstance(prob, (int, float)) else prob[1]
        lp = 1 - sp
        
        side = None; conf = 0
        if lp > CONF_THRESHOLD and dev >= dev_th_long:
            side = 0; conf = lp
        elif sp > CONF_THRESHOLD and dev >= dev_th_short:
            side = 1; conf = sp
        if side is None: continue
        
        price = c[i]
        if side == 0:
            sl = price*(1-SL_FIXED/100); tp = price*(1+TP_FIXED/100)
        else:
            sl = price*(1+SL_FIXED/100); tp = price*(1-TP_FIXED/100)
        
        pos = {'side':side, 'entry':price, 'peak':0., 'sl':sl, 'tp':tp, 'ets':t*300}
    
    if len(trades) < 10: return None
    
    # 统计
    pnls = np.array([t['pnl'] for t in trades])
    buy_pnls = np.array([t['pnl'] for t in trades if t['side']==0])
    sell_pnls = np.array([t['pnl'] for t in trades if t['side']==1])
    
    wins = pnls[pnls > 0]
    losses = pnls[pnls <= 0]
    pf = wins.sum()/abs(losses.sum()) if len(losses) > 0 else 99
    
    # 最大回撤
    cum_pnl = np.cumsum(pnls)
    peak = np.maximum.accumulate(cum_pnl)
    drawdown = peak - cum_pnl
    max_dd = drawdown.max() if len(drawdown) > 0 else 0
    
    # 盈利天数
    daily_values = list(daily_pnl.values())
    win_days = sum(1 for v in daily_values if v > 0)
    total_days = len(daily_values)
    
    # 夏普率 (简化)
    daily_arr = np.array(daily_values)
    sharpe = daily_arr.mean() / daily_arr.std() * np.sqrt(252) if daily_arr.std() > 0 else 0
    
    return {
        'pf': pf, 'trades': len(trades), 'wr': 100*len(wins)/len(pnls),
        'avg_pnl': pnls.mean(), 'max_dd': max_dd,
        'buy_trades': len(buy_pnls), 'sell_trades': len(sell_pnls),
        'buy_pf': (buy_pnls[buy_pnls>0].sum()/abs(buy_pnls[buy_pnls<=0].sum())) if len(buy_pnls[buy_pnls<=0])>0 else 99,
        'sell_pf': (sell_pnls[sell_pnls>0].sum()/abs(sell_pnls[sell_pnls<=0].sum())) if len(sell_pnls[sell_pnls<=0])>0 else 99,
        'buy_wr': 100*(buy_pnls>0).mean() if len(buy_pnls)>0 else 0,
        'sell_wr': 100*(sell_pnls>0).mean() if len(sell_pnls)>0 else 0,
        'win_days': win_days, 'total_days': total_days, 'sharpe': sharpe,
        'reasons': {reason: sum(1 for t in trades if t['reason']==reason) for reason in set(t['reason'] for t in trades)}
    }

syms = list(cd.keys())
np.random.seed(42); np.random.shuffle(syms)

print(f'回测 {len(syms)} 个币 (全部)...')
t0 = time.time()
with ThreadPoolExecutor(30) as ex:
    results = list(ex.map(bt, syms))
print(f'完成: {time.time()-t0:.0f}s')

valid = [(r, sym) for r, sym in zip(results, syms) if r is not None]
pf14 = [(r, s) for r, s in valid if r['pf'] >= 1.4]
pf14.sort(key=lambda x: -x[0]['pf'])

# 汇总统计
all_pfs = np.array([r['pf'] for r, _ in valid])
all_trades = np.array([r['trades'] for r, _ in valid])
all_wrs = np.array([r['wr'] for r, _ in valid])
all_avg_pnl = np.array([r['avg_pnl'] for r, _ in valid])
all_max_dd = np.array([r['max_dd'] for r, _ in valid])
all_buy_pf = np.array([r['buy_pf'] for r, _ in valid if r['buy_trades'] > 0])
all_sell_pf = np.array([r['sell_pf'] for r, _ in valid if r['sell_trades'] > 0])
all_buy_wr = np.array([r['buy_wr'] for r, _ in valid if r['buy_trades'] > 0])
all_sell_wr = np.array([r['sell_wr'] for r, _ in valid if r['sell_trades'] > 0])
all_sharpe = np.array([r['sharpe'] for r, _ in valid])

# 出场原因统计
all_reasons = {}
for r, _ in valid:
    for k, v in r.get('reasons', {}).items():
        all_reasons[k] = all_reasons.get(k, 0) + v

print(f'')
print(f'='*70)
print(f'=== 完整回测报告 (对齐系统实际参数) ===')
print(f'='*70)
print(f'')
print(f'回测币数: {len(valid)} (有交易)')
print(f'PF>=1.4: {len(pf14)} 币 ({100*len(pf14)/len(valid):.1f}%)')
print(f'')
print(f'--- 整体统计 ---')
print(f'总交易笔数: {all_trades.sum()}')
print(f'日均交易: {all_trades.sum()//10}')
print(f'PF 均值: {all_pfs.mean():.2f}, 中位数: {np.median(all_pfs):.2f}')
print(f'胜率均值: {all_wrs.mean():.1f}%')
print(f'均PnL: {all_avg_pnl.mean():.3f}%')
print(f'最大回撤均值: {all_max_dd.mean():.2f}%')
print(f'夏普率均值: {all_sharpe.mean():.2f}')
print(f'')
print(f'--- 做多统计 ---')
print(f'做多PF: 均值={all_buy_pf.mean():.2f}, 中位数={np.median(all_buy_pf):.2f}')
print(f'做多胜率: {all_buy_wr.mean():.1f}%')
print(f'做多笔数: {sum(r["buy_trades"] for r,_ in valid)}')
print(f'')
print(f'--- 做空统计 ---')
print(f'做空PF: 均值={all_sell_pf.mean():.2f}, 中位数={np.median(all_sell_pf):.2f}')
print(f'做空胜率: {all_sell_wr.mean():.1f}%')
print(f'做空笔数: {sum(r["sell_trades"] for r,_ in valid)}')
print(f'')
print(f'--- 出场原因 ---')
for reason, count in sorted(all_reasons.items(), key=lambda x: -x[1]):
    print(f'{reason}: {count} ({100*count/all_trades.sum():.1f}%)')
print(f'')
print(f'--- PF>=1.4 TOP 20 ---')
for i, (r, sym) in enumerate(pf14[:20]):
    print(f'{i+1:3d}. {sym:25s} PF={r["pf"]:.2f} 交易={r["trades"]:3d} 胜率={r["wr"]:.1f}% 回撤={r["max_dd"]:.1f}% 夏普={r["sharpe"]:.2f}')

# 保存
report = {
    'summary': {
        'total_coins': len(valid), 'pf14_coins': len(pf14),
        'total_trades': int(all_trades.sum()), 'daily_trades': int(all_trades.sum())//10,
        'pf_mean': round(all_pfs.mean(), 2), 'wr_mean': round(all_wrs.mean(), 1),
        'max_dd_mean': round(all_max_dd.mean(), 2), 'sharpe_mean': round(all_sharpe.mean(), 2),
        'buy_pf_mean': round(all_buy_pf.mean(), 2), 'buy_wr_mean': round(all_buy_wr.mean(), 1),
        'sell_pf_mean': round(all_sell_pf.mean(), 2), 'sell_wr_mean': round(all_sell_wr.mean(), 1),
        'exit_reasons': all_reasons
    },
    'pf14_list': [{'symbol': s, **r} for r, s in pf14]
}
json.dump(report, open('ml_v6_results/backtest_full_report.json', 'w', encoding='utf-8'), ensure_ascii=False, indent=2)
print(f'')
print(f'已保存到 ml_v6_results/backtest_full_report.json')
