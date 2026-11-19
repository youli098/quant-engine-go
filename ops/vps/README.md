# VPS 侧文件与发布流程（ops/vps）

## 一句话规则

**代码只有一份源：这个仓库。VPS 上跑的都是这里 `publish.sh` 推过去的产物。**
除了 `config.json`（含密钥）和运行时状态文件（`*.live.json`），VPS 上不该有任何"只存在于机器上的代码"。

## 目录对应关系

| 本仓库 | VPS 位置 | 说明 |
|---|---|---|
| `*.go` + `go build` 产物 | `/opt/quant/engine_linux_amd64` | 交叉编译：`GOOS=linux GOARCH=amd64 go build -ldflags "-s -w"` |
| `frontend/v2/*`、`frontend/index.html` | `/opt/quant/frontend/...` | 纯静态，改完直接 scp，**无需重启引擎** |
| `ops/vps/tools/*.py` | `/opt/quant/tools/*.py` | logsite / trades_site / board_proxy |
| `ops/vps/systemd/*.service` | `/etc/systemd/system/*.service` | 单元文件里 token 用 `__TOKEN__` 占位 |
| `ops/vps/deploy_init.sh` | — | 新机初始化（时区/ufw/目录/基础单元）|
| `config.json` | `/opt/quant/config.json` | **不入库**（含 API Key / passphrase）|

## 环境差异（本机 ≠ VPS，这是设计不是 bug）

| 键 | 本机（开发） | VPS（生产）|
|---|---|---|
| `observe_only` | `true` | `false`（2026-11-19 切实盘）|
| `proxy` | `http://127.0.0.1:7890` | `""`（东京直连 OKX）|
| `liq_snap_dir` | `D:/text/liq_snapshots` | `/opt/quant/liq_snapshots` |
| 其余 60+ 键 | 必须逐字一致 | 同左 |

**改任何键都要两边同步**，只有上表三行允许不同。核对命令：

```bash
python ops/vps/sync_check.sh        # 打印 VPS 与本仓库的漂移
```

## 端口与对外暴露

| 端口 | 服务 | 对外 |
|---|---|---|
| 18767 | `board-proxy`（战情板，token 门） | 开 |
| 18770 | `quant-mcp`（超级小爱只读 MCP） | 开 |
| 80/443 | Caddy（MCP 的 sslip.io 证书） | 开 |
| 8081 | 引擎 HTTP，**零鉴权** | **绝不对外** |
| 18765/18766 | 旧日志站/成交站 | 已下线（unit 保留，可 `enable --now` 拉回）|

## 发布流程（改完代码必走）

```bash
# 1) 本机改代码 + 自测
go test -p 1 ./trade/ ./engine/
go build -ldflags "-s -w" -o /tmp/engine_linux_amd64 .    # 本机验证能编
GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o ops/vps/out/engine_linux_amd64 .

# 2) 提交（先提交再发布，方便回退）
git add <具体文件> && git commit -m "..."

# 3) 发布
bash ops/vps/publish.sh all        # 或 binary / frontend / tools / units 单项

# 4) VPS 上重启 + 起交易循环（启动权在用户，别自动起）
ssh root@<vps> 'systemctl restart quant-engine'
curl -X POST -d '{}' http://127.0.0.1:8081/api/autotrade/start
```

## 铁律

1. **每次改动都先 commit 再发布** —— 出事能 `git log` 找到对应版本，`git revert <sha>` 一把退回。
2. **发布前先 `git status` 确认暂存区没有别人的半成品**（本仓库常年有 `frontend/v2/styles.css`、`reports/*.txt` 这类他人未提交改动，`git add -A` 会把它们卷进去）。
3. **不要直接改 VPS 上的 .py / .service**。真在机器上救急改了，必须当天 `sync_check.sh --pull` 拉回仓库再提交，否则两边分叉。
4. **密钥永远只在 VPS**：`config.json`、systemd 里的 `--token`、`mcp.env`、`id_vultr` 都不入库。