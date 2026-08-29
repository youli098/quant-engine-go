#!/usr/bin/env python3
"""完整回测: 三分类新模型 + 所有关键统计"""
import numpy as np, pickle, lightgbm as lgb, time, json
from concurrent.futures import ThreadPoolExecutor

cd = pickle.load(open('ml_v6_results/precompute_v4.pkl', 'rb'))
booster = lgb.Booster(model_file='ml_v6_results/model_v6.txt')

DEV=2.0; DEV_SHORT=3.0; ATR_FLOOR_L=0.35; ATR_FLOOR_S=0.25
SL_MULT_S=8.0; SL_MULT_L=12.0; TP_MULT=5.0; MAX_HOLD=120; FEE=0.04

def bt(sym):
    seg=cd[sym]['oos']
    F=seg['feats'][:seg['n']]; c=np.array(seg['c']); h=np.array(seg['h']); l=np.array(seg['l'])
    ts=np.array(seg['ts']); nn=len(c)
    if nn<100: return None
    feat=F[:,:35] if F.shape[1]>35 else F
    try: all_probs=booster.predict(feat)
    except: return None
    atrs=feat[:,6]; devs=np.abs(feat[:,0])
    pos=None; trades=[]; last_close=-999; daily={}
    for i in range(nn):
        t=ts[i]//300000; day=ts[i]//86400000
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
                trades.append({'pnl':fpnl,'side':p['side'],'reason':reason,'day':day})
                daily[day]=daily.get(day,0)+fpnl
                last_close=t; pos=None
        if pos is not None: continue
        if (t-last_close)*300<0*60: continue
        atr=atrs[i]; dev=devs[i]
        if atr<=0: continue
        th_l=max(DEV*atr,ATR_FLOOR_L); th_s=max(DEV_SHORT*atr,ATR_FLOOR_S)
        if dev<th_l and dev<th_s: continue
        prob=all_probs[i]; lp,sp,hp=prob[0],prob[1],prob[2] if len(prob)>2 else 0
        side=None
        if lp>0.50 and lp>sp and lp>hp and dev>=th_l: side=0
        elif sp>0.50 and sp>lp and sp>hp and dev>=th_s: side=1
        if side is None: continue
        price=c[i]
        if side==0:
            sl_pct=max(SL_MULT_L*atr,3.0); tp_pct=max(TP_MULT*atr,3.0)
            sl=price*(1-sl_pct/100); tp=price*(1+tp_pct/100)
        else:
            sl_pct=max(SL_MULT_S*atr,3.0); tp_pct=max(TP_MULT*atr,3.0)
            sl=price*(1+sl_pct/100); tp=price*(1-tp_pct/100)
        pos={'side':side,'entry':price,'peak':0.,'sl':sl,'tp':tp,'ets':t*300}
    if len(trades)<10: return None
    pnls=np.array([t['pnl'] for t in trades])
    buy=pnls[[t['side']==0 for t in trades]]; sell=pnls[[t['side']==1 for t in trades]]
    wins=pnls[pnls>0]; losses=pnls[pnls<=0]
    pf=wins.sum()/abs(losses.sum()) if len(losses)>0 else 99
    cum=np.cumsum(pnls); peak=np.maximum.accumulate(cum)
    max_dd=(peak-cum).max() if len(cum)>0 else 0
    daily_v=list(daily.values())
    win_days=sum(1 for v in daily_v if v>0)
    total_days=len(daily_v)
    sharpe=np.array(daily_v).mean()/np.array(daily_v).std()*np.sqrt(252) if total_days>1 and np.array(daily_v).std()>0 else 0
    buy_pf=(buy[buy>0].sum()/abs(buy[buy<=0].sum())) if len(buy[buy<=0])>0 else 99
    sell_pf=(sell[sell>0].sum()/abs(sell[sell<=0].sum())) if len(sell[sell<=0])>0 else 99
    buy_wr=100*(buy>0).mean() if len(buy)>0 else 0
    sell_wr=100*(sell>0).mean() if len(sell)>0 else 0
    reasons={r:sum(1 for t in trades if t['reason']==r) for r in set(t['reason'] for t in trades)}
    
    # 10x杠杆回撤
    cum_lev=np.cumsum(pnls*10)
    peak_lev=np.maximum.accumulate(cum_lev)
    max_dd_lev=(peak_lev-cum_lev).max() if len(cum_lev)>0 else 0
    
    return {'pf':pf,'trades':len(pnls),'wr':100*len(wins)/len(pnls),
            'avg_pnl':pnls.mean(),'max_dd':max_dd,'max_dd_lev10':max_dd_lev,
            'buy_trades':len(buy),'sell_trades':len(sell),
            'buy_pf':buy_pf,'sell_pf':sell_pf,
            'buy_wr':buy_wr,'sell_wr':sell_wr,
            'win_days':win_days,'total_days':total_days,'sharpe':sharpe,
            'reasons':reasons,'signals':len(trades)}

syms=list(cd.keys()); np.random.seed(42); np.random.shuffle(syms)
print(f'回测{len(syms)}个币...'); t0=time.time()
with ThreadPoolExecutor(30) as ex:
    results=list(ex.map(bt,syms))
print(f'完成:{time.time()-t0:.0f}s')

valid=[(r,s) for r,s in zip(results,syms) if r is not None]
pf14=[(r,s) for r,s in valid if r['pf']>=1.4]; pf14.sort(key=lambda x:-x[0]['pf'])

ap=np.array([r['pf'] for r,_ in valid]); at=np.array([r['trades'] for r,_ in valid])
aw=np.array([r['wr'] for r,_ in valid]); aap=np.array([r['avg_pnl'] for r,_ in valid])
amd=np.array([r['max_dd'] for r,_ in valid]); aml=np.array([r['max_dd_lev10'] for r,_ in valid])
asr=np.array([r['sharpe'] for r,_ in valid])
bp=np.array([r['buy_pf'] for r,_ in valid if r['buy_trades']>0])
sp=np.array([r['sell_pf'] for r,_ in valid if r['sell_trades']>0])
bw=np.array([r['buy_wr'] for r,_ in valid if r['buy_trades']>0])
sw=np.array([r['sell_wr'] for r,_ in valid if r['sell_trades']>0])
ar={}
for r,_ in valid:
    for k,v in r.get('reasons',{}).items(): ar[k]=ar.get(k,0)+v

print(f'\n{"="*70}\n=== 三分类新模型完整回测 ===\n{"="*70}')
print(f'回测币数: {len(valid)}\nPF>=1.4: {len(pf14)}币 ({100*len(pf14)/len(valid):.1f}%)')
print(f'\n--- 整体 ---')
print(f'总交易: {at.sum()}, 日均: {at.sum()//10}')
print(f'PF: 均值={ap.mean():.2f}, 中位数={np.median(ap):.2f}')
print(f'胜率: {aw.mean():.1f}%, 均PnL: {aap.mean():.3f}%')
print(f'最大回撤: {amd.mean():.2f}%')
print(f'10x杠杆最大回撤: {aml.mean():.2f}%')
print(f'夏普率: {asr.mean():.2f}')
print(f'\n--- 做多 ---')
print(f'PF: {bp.mean():.2f}, 胜率: {bw.mean():.1f}%, 笔数: {sum(r["buy_trades"] for r,_ in valid)}')
print(f'\n--- 做空 ---')
print(f'PF: {sp.mean():.2f}, 胜率: {sw.mean():.1f}%, 笔数: {sum(r["sell_trades"] for r,_ in valid)}')
print(f'\n--- 出场原因 ---')
for r,c in sorted(ar.items(),key=lambda x:-x[1]): print(f'{r}: {c} ({100*c/at.sum():.1f}%)')
print(f'\n--- TOP 20 ---')
for i,(r,s) in enumerate(pf14[:20]):
    print(f'{i+1:3d}. {s:25s} PF={r["pf"]:.2f} 交易={r["trades"]:3d} 胜率={r["wr"]:.1f}% 回撤={r["max_dd"]:.1f}% 杠杆回撤={r["max_dd_lev10"]:.1f}% 夏普={r["sharpe"]:.2f}')

# 保存194币
coins_194=[{'symbol':s,**r} for r,s in pf14]
json.dump({'summary':{'coins':len(valid),'pf14':len(pf14),'trades':int(at.sum()),'daily_trades':int(at.sum())//10,
    'pf_mean':round(ap.mean(),2),'wr_mean':round(aw.mean(),1),'max_dd':round(amd.mean(),2),
    'max_dd_lev10':round(aml.mean(),2),'sharpe':round(asr.mean(),2),
    'buy_pf':round(bp.mean(),2),'buy_wr':round(bw.mean(),1),'buy_trades':int(sum(r["buy_trades"] for r,_ in valid)),
    'sell_pf':round(sp.mean(),2),'sell_wr':round(sw.mean(),1),'sell_trades':int(sum(r["sell_trades"] for r,_ in valid)),
    'reasons':ar},'pf14':coins_194},
    open('ml_v6_results/backtest_new3c.json','w',encoding='utf-8'),ensure_ascii=False,indent=2)
print(f'\n已保存 ml_v6_results/backtest_new3c.json')
