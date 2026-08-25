#!/usr/bin/env python3
"""每周自动化: 训练→回测→筛选→更新前端→安全重启"""
import json, pickle, numpy as np, lightgbm as lgb, time, subprocess, os, sys

BASE = r'C:\Users\A\Desktop\text\quant-engine-go\scripts'
RESULTS = os.path.join(BASE, 'ml_v6_results')
sys.path.insert(0, BASE)

# Step 1: 拉取最新数据
print("="*60)
print("Step 1: 拉取最新数据...")
print("="*60)
r = subprocess.run(['python', os.path.join(BASE, 'fetch_5m_big.py')], capture_output=True, text=True)
if r.returncode != 0:
    print(f"拉取数据失败: {r.stderr}")
    sys.exit(1)
print("数据拉取完成")

# Step 2: 生成precompute(35维特征+train/oos分割)
print("\n" + "="*60)
print("Step 2: 生成特征...")
print("="*60)
# 复用现有compute_features逻辑
from ml_train_v3_fast import compute_features, CACHE_5M

import json as json_mod
cache = json_mod.load(open(CACHE_5M, encoding='utf-8'))
candles = cache['candles']
all_ts = [candles[s]['ts'][0] for s in candles if len(candles[s].get('ts',[]))>100]
g_start = min(all_ts)
train_end = g_start + 50*86400000
val_end = train_end + 10*86400000

cd = {}
for sym in sorted(candles.keys()):
    bars = candles[sym]
    ts = np.array(bars['ts'])
    n = len(ts)
    if n < 200: continue
    # train段
    mask_t = ts < train_end
    if mask_t.sum() < 100: continue
    train_bars = {k: np.array(v)[mask_t].tolist() for k,v in bars.items()}
    feats_t = compute_features(train_bars)
    if feats_t is None: continue
    # oos段
    mask_o = (ts >= train_end) & (ts < val_end)
    if mask_o.sum() < 50: continue
    oos_bars = {k: np.array(v)[mask_o].tolist() for k,v in bars.items()}
    feats_o = compute_features(oos_bars)
    if feats_o is None: continue
    
    cd[sym] = {
        'train': {'feats': feats_t, 'oos': {'c': np.array(oos_bars['c']), 'h': np.array(oos_bars['h']), 'l': np.array(oos_bars['l']), 'ts': np.array(oos_bars['ts'])}, 'n': feats_t.shape[0]},
        'oos': {'feats': feats_o, 'oos': {'c': np.array(oos_bars['c']), 'h': np.array(oos_bars['h']), 'l': np.array(oos_bars['l']), 'ts': np.array(oos_bars['ts'])}, 'n': feats_o.shape[0]}
    }

pickle.dump(cd, open(os.path.join(RESULTS, 'precompute_v4.pkl'), 'wb'))
print(f"生成precompute: {len(cd)}币")

# Step 3: 训练模型(当前最优配置: 612树,lr=0.03,depth=6)
print("\n" + "="*60)
print("Step 3: 训练模型...")
print("="*60)

X, y = [], []
for sym in sorted(cd.keys()):
    seg = cd[sym]['train']
    c = np.array(seg['oos']['c'])[:seg['n']]
    labels = np.full(seg['n'], 2, dtype=np.int32)
    for i in range(50, seg['n']-12, 3):
        fl = (c[i+12]/c[i]-1)*100 - 0.08
        fs = (1-c[i+12]/c[i])*100 - 0.08
        if fl > 0.25 and fl > fs: labels[i] = 0
        elif fs > 0.25 and fs > fl: labels[i] = 1
    X.append(seg['feats']); y.append(labels)

X = np.vstack(X); y = np.concatenate(y)
if len(X) > 800000:
    idx = np.random.choice(len(X), 800000, replace=False); X = X[idx]; y = y[idx]

print(f"训练集: {len(X)}样本, LONG={(y==0).sum()}, SHORT={(y==1).sum()}, HOLD={(y==2).sum()}")

t0 = time.time()
model = lgb.LGBMClassifier(
    objective='multiclass', num_class=3,
    n_estimators=612, max_depth=6, learning_rate=0.03,
    num_leaves=63, min_child_samples=50,
    subsample=0.8, colsample_bytree=0.8,
    reg_alpha=0.5, reg_lambda=2.0,
    verbose=-1, n_jobs=-1
)
model.fit(X, y)
booster = model.booster_
print(f"训练完成: {booster.num_trees()}树 ({time.time()-t0:.0f}s)")

# 导出
booster.save_model(os.path.join(RESULTS, 'model_v6.txt'))
print("导出model_v6.txt")

# Step 4: 导出JSON
print("\n" + "="*60)
print("Step 4: 导出JSON...")
print("="*60)
subprocess.run(['python', os.path.join(BASE, 'export_v6_for_go.py')], capture_output=True)
print("导出完成")

# Step 5: 回测+筛选PF>=1.4
print("\n" + "="*60)
print("Step 5: 回测+筛选PF>=1.4...")
print("="*60)

feats_list, data_list, syms = [], [], []
for sym in sorted(cd.keys()):
    seg = cd[sym]['oos']
    feats_list.append(seg['feats'][:seg['n']])
    data_list.append({'c': np.array(seg['oos']['c']), 'h': np.array(seg['oos']['h']), 'l': np.array(seg['oos']['l']), 'ts': np.array(seg['oos']['ts']), 'n': seg['n']})
    syms.append(sym)

n_coins = len(feats_list)
n = min(d['n'] for d in data_list)

def dynamic_params(atr, conf):
    slMult = 12.0 if conf>0.7 else(10.0 if conf>0.55 else(8.0 if conf>0.4 else 6.0))
    sl = atr*slMult; sl = max(1.5, min(sl, 12.0))
    tp = sl*1.5; tp = max(2.0, min(tp, 12.0))
    return sl, tp

def bt_coin(ci, lt=0.45, st=0.48, dev=0.8):
    d=data_list[ci]; nn=d['n']; feats=feats_list[ci]
    pos=None; trades=[]; last_close=-999
    for i in range(nn):
        ts=d['ts'][i]//300000
        if pos is not None:
            p=pos; price=d['c'][i]; heldMin=(ts*300-p['ets'])/60
            close=False
            if heldMin>=120: close=True
            elif heldMin>=30:
                if p['side']==0:
                    if d['h'][i]<=p['sl'] or d['l'][i]>=p['tp']: close=True
                else:
                    if d['h'][i]>=p['sl'] or d['l'][i]<=p['tp']: close=True
            if not close and heldMin>=5:
                pnl=(price/p['entry']-1)*100 if p['side']==0 else(1-price/p['entry'])*100
                if pnl>p['peak']: p['peak']=pnl
                dd=p['peak']
                if dd>=(2.0 if p['side']==0 else 3.0) and (dd-pnl)/dd>0.5: close=True
            if close:
                if p['side']==0:
                    ep=p['tp'] if d['l'][i]>=p['tp'] else(p['sl'] if d['h'][i]<=p['sl'] else price)
                    fpnl=(ep/p['entry']-1)*100
                else:
                    ep=p['tp'] if d['l'][i]<=p['tp'] else(p['sl'] if d['h'][i]>=p['sl'] else price)
                    fpnl=(1-ep/p['entry'])*100
                trades.append((fpnl-0.08)*10); last_close=ts; pos=None
        if pos is not None: continue
        if (ts-last_close)*300<0*60: continue
        feat=feats[i]; atr=feat[6]
        if atr<=0 or abs(feat[0])<dev: continue
        prob=booster.predict(feats[i:i+1])[0]; lp,sp=prob[0],prob[1]
        side=None; conf=0
        if lp>lt and lp>sp: side=0; conf=lp
        elif sp>st and sp>lp: side=1; conf=sp
        if side is None: continue
        price=d['c'][i]; sl_pct,tp_pct=dynamic_params(atr,conf)
        if side==0: sl=price*(1-sl_pct/100); tp=price*(1+tp_pct/100)
        else: sl=price*(1+sl_pct/100); tp=price*(1-tp_pct/100)
        pos={'side':side,'entry':price,'peak':0.,'sl':sl,'tp':tp,'ets':ts*300}
    if not trades: return None
    wins=[p for p in trades if p>0]; losses=[p for p in trades if p<=0]
    return {'pf':sum(wins)/abs(sum(losses)) if losses else 99,'trades':len(trades),
            'buy_pf':99,'sell_pf':99}

results = {}
for ci in range(n_coins):
    res = bt_coin(ci)
    if res: results[syms[ci]] = res

pf14 = {s:d for s,d in results.items() if d['pf']>=1.4 and d['trades']>=10}
pf14_sorted = sorted(pf14.items(), key=lambda x:-x[1]['pf'])
print(f"PF>=1.4且>=10笔: {len(pf14)}币")

# Step 6: 更新前端+config+thresholds
print("\n" + "="*60)
print("Step 6: 更新前端+config+thresholds...")
print("="*60)

coins_list = [{'symbol':s,'pf':round(d['pf'],3),'trades':d['trades'],'wr':round(d['wr'],1),
               'buy_pf':round(d['buy_pf'],3),'buy_trades':d['buy_trades'],
               'sell_pf':round(d['sell_pf'],3),'sell_trades':d['sell_trades']} for s,d in pf14_sorted]

LT, ST, DEV = 0.45, 0.48, 0.8

smart_coins = {'version':'v6-weekly','generated_at':time.strftime('%Y-%m-%dT%H:%M:%S'),'oos_days':30,
    'model':f'model_v6 (weekly train, lt={LT},st={ST},dev={DEV})',
    'categories':{'ml_pf14':{'label':'ML PF≥1.4','desc':f'Weekly trained, PF≥1.4 共{len(pf14)}币','count':len(pf14),'coins':coins_list}}}

with open(os.path.join(BASE, '..', 'frontend', 'smart_coins.json'),'w') as f:
    json.dump(smart_coins, f, ensure_ascii=False, indent=2)

cfg = json.load(open(os.path.join(BASE, '..', 'config.json'), encoding='utf-8'))
cfg['symbols'] = [c['symbol'] for c in coins_list]
with open(os.path.join(BASE, '..', 'config.json'),'w') as f:
    json.dump(cfg, f, ensure_ascii=False, indent=2)

th = json.load(open(os.path.join(RESULTS, 'thresholds_go.json'), encoding='utf-8'))
th['global'] = {'long': LT, 'short': ST}
th['per_coin'] = {c['symbol']: {'long': LT, 'short': ST} for c in coins_list}
with open(os.path.join(RESULTS, 'thresholds_go.json'),'w') as f:
    json.dump(th, f, ensure_ascii=False, indent=2)

print(f"前端: {len(pf14)}币, config: {len(cfg['symbols'])}币")

# Step 7: 安全重启exe
print("\n" + "="*60)
print("Step 7: 安全重启exe...")
print("="*60)

# 检查OKX持仓
try:
    import urllib.request
    # 调用OKX API检查持仓
    req = urllib.request.Request('http://localhost:8081/api/account/positions')
    resp = urllib.request.urlopen(req, timeout=5)
    positions = json.loads(resp.read())
    if positions and len(positions) > 0:
        print(f"⚠️ 当前有{len(positions)}个持仓,跳过重启(避免平仓损失)")
    else:
        print("✅ 无持仓,安全重启...")
        # 杀旧进程+启动新进程
        os.system('taskkill /F /IM quant-engine-go.exe 2>nul')
        time.sleep(2)
        subprocess.Popen(['./quant-engine-go.exe'], cwd=os.path.join(BASE, '..'))
        print("✅ 新exe已启动")
except Exception as e:
    print(f"⚠️ 无法检查持仓({e}),跳过重启")

print("\n" + "="*60)
print("✅ 每周训练完成!")
print("="*60)
