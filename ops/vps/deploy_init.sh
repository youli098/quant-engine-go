#!/usr/bin/env bash
# ============================================================
# quant-engine VPS 一键初始化（Ubuntu 24.04，root 执行）
#   用法:  bash deploy.sh
# 做的事: 系统更新 / 时区 / 常用工具 / 目录 / 防火墙 / systemd 单元
# 幂等: 重复执行不会出错
# ============================================================
set -eu

echo "=== 1/6 系统更新 ==="
export DEBIAN_FRONTEND=noninteractive
apt-get update -y
apt-get upgrade -y

echo "=== 2/6 时区 -> Asia/Shanghai (日志和美股时段闸都按北京时间) ==="
timedatectl set-timezone Asia/Shanghai
date

echo "=== 3/6 常用工具 ==="
apt-get install -y curl ca-certificates unzip htop tmux ufw

echo "=== 4/6 目录 ==="
mkdir -p /opt/quant/liq_snapshots /opt/quant/logs /opt/quant/models
ls -ld /opt/quant

echo "=== 5/6 防火墙（只放行 SSH 端口，其余全关）==="
SSH_PORT="$(sshd -T 2>/dev/null | grep -m1 '^port ' | awk '{print $2}' || true)"
SSH_PORT="${SSH_PORT:-22}"
echo "检测到 SSH 端口: ${SSH_PORT}"
ufw allow "${SSH_PORT}/tcp"
ufw default deny incoming
ufw default allow outgoing
ufw --force enable
ufw status verbose

echo "=== 6/6 systemd 单元 ==="
cat > /etc/systemd/system/quant-engine.service <<'UNIT'
[Unit]
Description=Quant Engine (OKX)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=/opt/quant
ExecStart=/opt/quant/engine_linux_amd64
Restart=always
RestartSec=5
StandardOutput=null
# stderr 只接 panic / 启动早期致命错误（Go 默认日志在 SetOutput 之前写 stderr），
# 单独落一个文件，既不污染 engine.log 也不丢崩溃栈。
StandardError=append:/opt/quant/engine.stderr.log
LimitNOFILE=65535
Environment=TZ=Asia/Shanghai
# 代理看门狗是给家里 FlClash 用的，VPS 上无意义 -> 指向不存在的路径让它自己跳过
Environment=QUANT_WATCHDOG_PY=/opt/quant/_no_watchdog
Environment=QUANT_PYTHONW=/opt/quant/_no_python

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable quant-engine

echo
echo "=== 初始化完成 ==="
echo "下一步:"
echo "  1) 上传文件: engine_linux_amd64 / config.json / 模型包 / frontend/"
echo "  2) chmod +x /opt/quant/engine_linux_amd64"
echo "  3) systemctl start quant-engine && journalctl -u quant-engine -f"