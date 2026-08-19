#!/bin/bash
# 并行扫 做多HOLD × 做空HOLD (24组合), 每组合用已编译的 ./bt_scan.exe
cd "/c/Users/YOULI/Desktop/max(1)/quant-engine-go"
mkdir -p scripts/_scan_hold
LONGS=(60 96 120 180)
SHORTS=(24 36 48 60 90 120)
MAXJOBS=8
jobs=0
for hl in "${LONGS[@]}"; do
  for hs in "${SHORTS[@]}"; do
    out="scripts/_scan_hold/hl${hl}_hs${hs}.txt"
    ( ./bt_scan.exe -holdLong $hl -holdShort $hs > "$out" 2>&1 ) &
    jobs=$((jobs+1))
    if [ $jobs -ge $MAXJOBS ]; then wait; jobs=0; fi
  done
done
wait
echo "ALL DONE"
