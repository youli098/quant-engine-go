#!/usr/bin/env bash
# 把本仓库的东西推到 VPS。默认只推不重启，重启由人决定。
#   bash ops/vps/publish.sh frontend   # 静态文件，立即生效
#   bash ops/vps/publish.sh tools      # python 小服务，需 restart 对应 unit（脚本会提示）
#   bash ops/vps/publish.sh binary     # 交叉编译 + 上传，需 restart quant-engine
#   bash ops/vps/publish.sh units      # systemd 单元（token 用占位符替换后写）
#   bash ops/vps/publish.sh all
set -eu
HOST="${VPS_HOST:-root@45.76.111.191}"
KEY="${VPS_KEY:-D:/text/vps-deploy/id_vultr}"
TOKEN="${VPS_TOKEN:?需要 VPS_TOKEN 环境变量（systemd 单元里的 --token）}"
SSH="ssh -i $KEY -o StrictHostKeyChecking=no $HOST"
SCP="scp -i $KEY -o StrictHostKeyChecking=no"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
WHAT="${1:-all}"
OUT="$ROOT/ops/vps/out"
mkdir -p "$OUT"

do_frontend() {
  echo "== 前端 =="
  $SCP "$ROOT/frontend/v2/app.js" "$HOST:/opt/quant/frontend/v2/app.js"
  $SCP "$ROOT/frontend/v2/index.html" "$HOST:/opt/quant/frontend/v2/index.html"
  $SCP "$ROOT/frontend/index.html" "$HOST:/opt/quant/frontend/index.html"
  $SSH 'chmod 644 /opt/quant/frontend/v2/app.js /opt/quant/frontend/index.html /opt/quant/frontend/v2/index.html'
  echo "  已推送（静态，无需重启）"
}

do_tools() {
  echo "== tools =="
  for f in logsite.py trades_site.py board_proxy.py; do
    $SCP "$ROOT/ops/vps/tools/$f" "$HOST:/opt/quant/tools/$f"
  done
  echo "  已推送。若在跑，需要：systemctl restart board-proxy|logsite|trades-site"
}

do_binary() {
  echo "== 交叉编译 =="
  ( cd "$ROOT" && V=$(git rev-parse --short HEAD) && \
    echo "构建版本标记: $V (工作区若有未提交改动, 会在 -m 里显示 +dirty)" && \
    GOOS=linux GOARCH=amd64 go build -ldflags "-s -w -X quant-engine/engine.BuildVersion=$V" \
      -o "$OUT/engine_linux_amd64" . )
  ls -la "$OUT/engine_linux_amd64"
  $SSH 'cp -a /opt/quant/engine_linux_amd64 /opt/quant/engine_linux_amd64.bak_$(date +%Y%m%d_%H%M)'
  $SCP "$OUT/engine_linux_amd64" "$HOST:/opt/quant/engine_linux_amd64"
  $SSH 'chmod +x /opt/quant/engine_linux_amd64; md5sum /opt/quant/engine_linux_amd64'
  echo "  已上传。重启：systemctl restart quant-engine 然后 POST /api/autotrade/start"
}

do_units() {
  echo "== systemd 单元（占位符替换）=="
  for f in "$ROOT"/ops/vps/systemd/*.service; do
    b=$(basename "$f")
    sed "s/__TOKEN__/$TOKEN/g" "$f" > "$OUT/$b"
    $SCP "$OUT/$b" "$HOST:/etc/systemd/system/$b"
    echo "  $b"
  done
  $SSH 'systemctl daemon-reload'
  echo "  已写入并 daemon-reload（按需 enable/restart）"
}

case "$WHAT" in
  frontend) do_frontend ;;
  tools) do_tools ;;
  binary) do_binary ;;
  units) do_units ;;
  all) do_frontend; do_tools; do_binary ;;
  *) echo "用法: bash ops/vps/publish.sh [frontend|tools|binary|units|all]"; exit 1 ;;
esac