#!/usr/bin/env bash
# 监控拉取进程, 拉完自动跑后链路. 后台跑, 不阻塞用户.
cd "C:/Users/A/Desktop/text/quant-engine-go"
LOG="scripts/fetch_1m_full.log"
CACHE="scripts/.cache_1m_7d_full.json"
echo "监控启动: 等待 $CACHE 拉完..."

# 等拉取进程结束 (fetch 进程退出且 EXIT 写入)
for i in $(seq 1 240); do  # 最多等 240*30s = 2小时
  if grep -q "EXIT=" "$LOG" 2>/dev/null; then
    echo "检测到拉取完成 ($(date))"
    break
  fi
  sleep 30
done

if ! grep -q "EXIT=0" "$LOG" 2>/dev/null; then
  echo "拉取未正常完成, 停止. 最后日志:"
  tail -3 "$LOG"
  exit 1
fi

# 统计拉取币数
"C:/Users/A/AppData/Local/hermes/hermes-agent/venv/Scripts/python.exe" -c "
import json; d=json.load(open('$CACHE',encoding='utf-8')); c=d.get('candles',d)
print('拉取币数:',len(c))
mins=[len(v) for v in c.values()]
print('每币最少/中位/最多根:', min(mins), sorted(mins)[len(mins)//2], max(mins))
"

echo "=== 启动后链路 ==="
bash scripts/run_1m_pipeline.sh
echo "=== 后链路完成, 通知用户 ==="
