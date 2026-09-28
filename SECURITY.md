# 安全

## API Key 轮换（待执行 —— 最高优先级）

历史事故：API Key/Secret 曾提交进 Initial commit（`0579990`，2026-09 之前），视为已泄露。

**处置步骤（需账户所有人在 OKX 官网操作，代码侧无法代办）：**

1. OKX 官网 → API 管理 → **删除**旧 API Key
2. 创建新 Key，权限只勾「交易」+「读取」（**不勾提现**）
3. 绑定 IP 白名单（填本机出口 IP）
4. 更新 `config.json`（该文件已被 .gitignore，不入库）
5. 重启引擎
6. 历史清洗：`git filter-repo` 或将仓库转为私有后重建公开镜像（做公开仓库前必须做）

## 仓库红线

- `config.json` / `*.key` / `*.env` 一律不入库（`.gitignore` 已覆盖 config 之外的，提交前 `git status` 自查）
- 日志（`engine.log`）可能含账户信息，已 gitignore，不得手动加入

## HTTP 控制面

- 同源校验：跨源浏览器请求（Origin 非本机 8081）一律 403（`main.go originGuard`）
- 已知残留风险：本机其它进程仍可调用（无 token）。后续方案：启动时生成 token 写入文件，前端与脚本携带
