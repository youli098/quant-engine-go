#!/usr/bin/env python3
"""feat38_fast 与原版 compute_features 数值一致性验证（用合成数据，秒级）"""
import numpy as np, sys
sys.path.insert(0, '.')
from train_v38 import compute_features
import feat38_fast as FF

np.random.seed(0)
n = 300
ts = list(range(1000, 1000+n*300000, 300000))
c = 100 + np.cumsum(np.random.randn(n)*0.5)
o = c + np.random.randn(n)*0.2
h = np.maximum(c,o) + np.abs(np.random.randn(n)*0.3)
l = np.minimum(c,o) - np.abs(np.random.randn(n)*0.3)
bars = {'ts':ts,'o':o.tolist(),'h':h.tolist(),'l':l.tolist(),'c':c.tolist()}

f1 = compute_features(bars, None)
f2 = FF.feat38(bars, None)
print(f"原版shape={f1.shape}, 快速版shape={f2.shape}")
maxdiff = np.max(np.abs(f1-f2))
print(f"全局最大绝对差: {maxdiff:.9f}")
nz = np.mean(np.any(f2!=0, axis=1))
print(f"快速版非零行占比: {nz*100:.1f}%")
for col,name in [(0,'ema20_dev'),(5,'rsi'),(6,'atr_pct'),(7,'macd'),(26,'sin_hour'),(35,'fund'),(37,'obi')]:
    print(f"  col {col} {name}: orig=[{f1[:,col].min():.3f},{f1[:,col].max():.3f}] fast=[{f2[:,col].min():.3f},{f2[:,col].max():.3f}]")
print("OK" if maxdiff<1e-9 else "FAIL")
