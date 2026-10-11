#!/bin/bash
# 三段链条: 补拉K线 → 续网格 → 当前时代模拟对账 (自动接续)
set -e
cd C:/Users/A/Desktop/text/quant-engine-go-v2-refactor/scratch
export OMP_NUM_THREADS=1
export PYTHONPATH=
export VIRTUAL_ENV=
PY=D:/python3.13.7/python.exe
echo "=== [1/3] 补拉K线 ==="
$PY topup_okx_slow.py 4
echo "=== [2/3] 续网格 ==="
$PY C:/Users/A/Desktop/text/long-up-regime-lab/scripts/extend_grid_1004.py
echo "=== [3/3] 当前时代模拟+对账 ==="
$PY sim_livealign.py 2026-10-05T00:00 2026-10-07T23:59
echo "=== 链条完成 ==="
