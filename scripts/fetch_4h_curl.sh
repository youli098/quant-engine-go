#!/bin/bash
# 用 curl 走 7890 代理拉 4H K线(绕过 requests 令牌桶挂死), 8线程并行.
# 输出 scripts/.cache_4h_v.json (结构对齐 fetch_ohlcv.py: {candles:{sym:{ts,o,h,l,c,v}}})
cd "/c/Users/YOULI/Desktop/max(1)/quant-engine-go/scripts"
OUT=".cache_4h_v.json"
PROXY="http://127.0.0.1:7890"
SYMS=$(python -c "import json;d=json.load(open('fixed_symbols.json'));print(' '.join([s for s in d if s.endswith('SWAP')][:157]))" 2>/dev/null)
PAGES=4
MAXJ=8
jobs=0
# 临时目录存每币原始
mkdir -p _4h_raw
rm -f _4h_raw/*
for sym in $SYMS; do
  ( out=$(curl -s -x $PROXY --max-time 20 "https://www.okx.com/api/v5/market/history-candles?instId=${sym}&bar=4H&limit=400" 2>/dev/null)
    echo "$out" > "_4h_raw/${sym}.json"
  ) &
  jobs=$((jobs+1))
  if [ $jobs -ge $MAXJ ]; then wait; jobs=0; fi
done
wait
echo "RAW DONE, 合并中..."
# 合并成统一格式
python - <<'PY'
import json, os, glob
raw_dir="_4h_raw"
out={"candles":{}}
for f in glob.glob(os.path.join(raw_dir,"*.json")):
    sym=os.path.basename(f)[:-5]
    try:
        d=json.load(open(f))
    except: 
        continue
    if d.get("code")!="0": 
        continue
    rows=d["data"]
    # OKX返回倒序(新->旧), 转正序
    rows=list(reversed(rows))
    ts=[int(r[0]) for r in rows]
    o=[float(r[1]) for r in rows]
    h=[float(r[2]) for r in rows]
    l=[float(r[3]) for r in rows]
    c=[float(r[4]) for r in rows]
    v=[float(r[7]) for r in rows]
    out["candles"][sym]={"ts":ts,"o":o,"h":h,"l":l,"c":c,"v":v}
json.dump(out, open(".cache_4h_v.json","w"))
print("合并完成, 币数:", len(out["candles"]))
PY
rm -rf _4h_raw
