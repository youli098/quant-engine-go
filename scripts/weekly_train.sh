#!/bin/bash
# 每周自动化训练管道 - 每周日03:00执行
# 流程: 拉数据→训练→回测→筛选→更新前端→安全重启

set -e  # 任何步骤失败则退出

BASE="$(cd "$(dirname "$0")" && pwd)"
LOG_DIR="$BASE/logs"
mkdir -p "$LOG_DIR"

# 日志文件名(带时间戳)
LOG_FILE="$LOG_DIR/weekly_train_$(date +%Y%m%d_%H%M%S).log"

echo "========================================" | tee -a "$LOG_FILE"
echo "周训练开始: $(date '+%Y-%m-%d %H:%M:%S')" | tee -a "$LOG_FILE"
echo "========================================" | tee -a "$LOG_FILE"

# 执行主脚本
cd "$BASE"
python weekly_pipeline.py >> "$LOG_FILE" 2>&1

if [ $? -eq 0 ]; then
    echo "✅ 周训练完成: $(date '+%Y-%m-%d %H:%M:%S')" | tee -a "$LOG_FILE"
else
    echo "❌ 周训练失败: $(date '+%Y-%m-%d %H:%M:%S')" | tee -a "$LOG_FILE"
    exit 1
fi

# 清理旧日志(只保留最近4周)
find "$LOG_DIR" -name "weekly_train_*.log" -mtime +28 -delete 2>/dev/null

echo "日志: $LOG_FILE"
