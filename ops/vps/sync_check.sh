#!/usr/bin/env bash
# 对比 VPS 与本仓库的漂移：谁跟谁不一样，一眼看到。
#   bash ops/vps/sync_check.sh          只报告
#   bash ops/vps/sync_check.sh --pull   把 VPS 上更新的文件拉回仓库（拉回后请 review + commit）
set -u
HOST="${VPS_HOST:-root@45.76.111.191}"
KEY="${VPS_KEY:-D:/text/vps-deploy/id_vultr}"
SSH="ssh -i $KEY -o StrictHostKeyChecking=no $HOST"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
TMP="$(mktemp -d)"
PULL=0
[ "${1:-}" = "--pull" ] && PULL=1

echo "== 拉取 VPS 现状 =="
mkdir -p "$TMP/tools" "$TMP/systemd" "$TMP/frontend/v2"
$SSH 'cat /opt/quant/tools/logsite.py'      > "$TMP/tools/logsite.py" 2>/dev/null
$SSH 'cat /opt/quant/tools/trades_site.py'  > "$TMP/tools/trades_site.py" 2>/dev/null
$SSH 'cat /opt/quant/tools/board_proxy.py'  > "$TMP/tools/board_proxy.py" 2>/dev/null
$SSH 'cat /opt/quant/frontend/v2/app.js'    > "$TMP/frontend/v2/app.js" 2>/dev/null
$SSH 'cat /opt/quant/frontend/index.html'   > "$TMP/frontend/index.html" 2>/dev/null
$SSH 'cat /opt/quant/frontend/v2/index.html'> "$TMP/frontend/v2/index.html" 2>/dev/null
for u in board-proxy logsite trades-site quant-engine quant-mcp; do
  $SSH "cat /etc/systemd/system/$u.service" > "$TMP/systemd/$u.service" 2>/dev/null
done

# 比对前统一：去掉 CRLF、把真 token 换成占位符（VPS 上是真值，仓库里是 __TOKEN__）
norm() { [ -f "$1" ] && tr -d '\r' < "$1" | sed 's/vps[0-9a-f]\{10\}/__TOKEN__/g'; }

cmp1() { # $1=vps文件 $2=仓库文件
  if [ ! -f "$2" ]; then echo "  仓库缺 → $2"; return; fi
  if [ "$(norm "$1")" = "$(norm "$2")" ]; then echo "  一致  $2"
  else
    echo "  ✗ 不一致 $2"
    if [ "$PULL" = "1" ]; then
      tr -d '\r' < "$1" | sed 's/vps[0-9a-f]\{10\}/__TOKEN__/g' > "$2"
      echo "    已拉回(记得 review + commit)"
    fi
  fi
}

echo "== tools =="
for f in logsite.py trades_site.py board_proxy.py; do cmp1 "$TMP/tools/$f" "$ROOT/ops/vps/tools/$f"; done
echo "== frontend =="
cmp1 "$TMP/frontend/v2/app.js" "$ROOT/frontend/v2/app.js"
cmp1 "$TMP/frontend/index.html" "$ROOT/frontend/index.html"
cmp1 "$TMP/frontend/v2/index.html" "$ROOT/frontend/v2/index.html"
echo "== systemd（VPS 上是真 token，仓库是 __TOKEN__ 占位，比对只看非 token 行）=="
for u in board-proxy logsite trades-site quant-engine quant-mcp; do
  a=$(sed 's/--token [^ ]*/--token __TOKEN__/' "$TMP/systemd/$u.service" 2>/dev/null)
  b=$(sed 's/--token [^ ]*/--token __TOKEN__/' "$ROOT/ops/vps/systemd/$u.service" 2>/dev/null)
  if [ "$a" = "$b" ]; then echo "  一致  $u.service"; else echo "  ✗ 不一致 $u.service"; fi
done

echo "== 引擎二进制 =="
$SSH 'md5sum /opt/quant/engine_linux_amd64' 2>/dev/null
[ -f "$ROOT/ops/vps/out/engine_linux_amd64" ] && md5sum "$ROOT/ops/vps/out/engine_linux_amd64"

echo "== config 差异（只列键，不打印值）=="
$SSH 'python3 -c "
import json;c=json.load(open(\"/opt/quant/config.json\"))
print(\"vps keys:\",len(c),\"| observe_only=\",c.get(\"observe_only\"),\"| proxy=\",repr(c.get(\"proxy\")))
"'
rm -rf "$TMP"