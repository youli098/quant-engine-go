#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""用合成K线验证 feat38_fast 与 train_v38.compute_features 数值一致 (不加载大缓存)"""
import numpy as np, sys, importlib.util
spec = importlib.util.spec_from_file_location("train_v38", "train_v38.py")
tv38 = importlib.util.module_from_spec(spec); spec.loader.exec_module(tv38)
import feat38_fast as FF

np.random.seed(42)
n = 300
ts = list(range(1000, 1000+n*300000, 300000))
c = 100 + np.cumsum(np.random.randn(n)*0.5)
o = c + np.random.randn(n)*0.2
h = np.maximum(c,o) + np.abs(np.random.randn(n)*0.3)
l = np.minimum(c,o) - np.abs(np.random.randn(n)*0.3)
bars = {'ts':ts,'o':o.tolist(),'h':h.tolist(),'l':l.tolist(),'c':c.tolist()}
fund = [(ts[i], np.random.randn()*0.0001) for i in range(n)]

f1 = tv38.compute_features(bars, fund)   # 原版
f2 = FF.feat38(bars, fund)               # 快速版
print(f"原版shape={f1.shape}, 快速版shape={f2.shape}")
maxdiff = np.max(np.abs(f1-f2))
print(f"全局最大绝对差: {maxdiff:.8f}")
nz = np.mean(np.any(f2!=0, axis=1))
print(f"快速版非零行占比: {nz*100:.1f}%")
# 抽查几个关键列范围
for col,name in [(0,'price_vs_ema20'),(5,'rsi'),(6,'atr_pct'),(7,'macd'),(26,'sin_hour'),(35,'fund_rate'),(37,'obi')]:
    print(f"  列{col} {name}: 原版[{f1[:,col].min():.3f},{f1[:,col].max():.3f}] 快版[{f2[:,col].min():.3f},{f2[:,col].max():.3f}]")
if maxdiff < 1e-9:
    print("✅ 两版特征数值一致 -> bt_v38 结果可信")
else:
    print("❌ 不一致! 快速版有bug, bt_v38 的29币/37币数字不可信")
