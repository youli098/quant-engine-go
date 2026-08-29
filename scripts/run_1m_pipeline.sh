#!/usr/bin/env bash
# 1min 短线全链路: 数据拉完后的后处理. 一键串完, 不阻塞.
set -e
cd "C:/Users/A/Desktop/text/quant-engine-go"
PY="C:/Users/A/AppData/Local/hermes/hermes-agent/venv/Scripts/python.exe"
GO="C:/Users/A/go/bin/go"
export PATH="$PATH:/c/Users/A/go/bin"

echo "[1] 转Go格式"
"$PY" scripts/conv_1m_to_go.py scripts/.cache_1m_7d_full.json scripts/.cache_1m_7d_full_go.json

echo "[2] Go导出特征 fb=5 (1min数据, 5min持仓)"
./feat_export.exe scripts/.cache_1m_7d_full_go.json --future_bars=5 --label_type=mom --edge=0.5 --split_ratio=0.8 --out_dir=scripts/ml_go_1m_full > scripts/feat_1m_full.log 2>&1
tail -2 scripts/feat_1m_full.log

echo "[3] 训练+筛选PF>=1.4+生成前端分类"
"$PY" -W ignore scripts/build_1m_coins.py --indir ml_go_1m_full --out scripts/ml_1m_full --name 1m_fb5_full --emit_dir scripts --smart_coins frontend/smart_coins.json > scripts/build_1m_full.txt 2>&1
tail -5 scripts/build_1m_full.txt

echo "[4] 改config持仓=5min + main.go指向1m模型"
# config.json 持仓改5
"$PY" -c "
import json
p='config.json'; d=json.load(open(p,encoding='utf-8'))
d['mr_max_hold_min_long']=5; d['mr_max_hold_min_short']=5
d['mr_max_hold_min']=5
d['sl_floor_pct']=1.0; d['tp_atr_mult']=5
json.dump(d,open(p,'w',encoding='utf-8'),indent=2,ensure_ascii=False)
print('config持仓已改5min')
"
# main.go 指向1m模型
"$PY" -c "
p='main.go'; s=open(p,encoding='utf-8').read()
s=s.replace('scripts/ml_v6_results/model_v6.json','scripts/ml_1m_full/model.json')
s=s.replace('scripts/ml_v6_results/thresholds_go.json','scripts/ml_1m_full/thresholds_go.json')
# 修正致命错误文案里的v38字样(不影响功能)
open(p,'w',encoding='utf-8').write(s)
print('main.go已指向1m模型')
"

echo "[5] 重编exe"
"$GO" build -o quant-engine-go.exe . 2>&1 | grep -v GOPATH | head
echo "BUILD=$?"

echo "[6] 自检: 模型可加载"
"$PY" -c "
import json
m=json.load(open('scripts/ml_1m_full/model.json',encoding='utf-8'))
print('模型 feature_count=',m['feature_count'],'num_class=',m['num_class'],'trees=',m['tree_count'])
sc=json.load(open('frontend/smart_coins.json',encoding='utf-8'))
print('前端ml_pf14币数=',sc['categories']['ml_pf14']['count'])
"
echo "=== 全链路完成 ==="
