#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
WorkBuddy (CodeBuddy CLI) 任务派发封装。
让我(统筹)把具体活派给 WorkBuddy 干。

用法:
  python wb_do.py "让 WorkBuddy 去把 xxx 文件改成 yyy"
  python wb_do.py --model deepseek-v3-2-volc "另一个任务"

依赖: D:\workbuddy\resources\app.asar.unpacked\cli\dist\codebuddy.js
"""
import sys
import subprocess
import argparse

CODEBUDDY = r"D:\workbuddy\resources\app.asar.unpacked\cli\dist\codebuddy.js"
TIMEOUT = 600  # 单任务超时(秒)


def dispatch(prompt: str, model: str = None, timeout: int = TIMEOUT) -> str:
    cmd = [
        "node", CODEBUDDY,
        "-p",                       # 非交互模式, 干完退出
        "--permission-mode", "bypassPermissions",  # 不要它每步问权限
        prompt,
    ]
    if model:
        cmd += ["--model", model]
    try:
        r = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout,
                           encoding="utf-8", errors="replace")
        out = (r.stdout or "") + (r.stderr or "")
        return out.strip() or f"[无输出, 退出码 {r.returncode}]"
    except subprocess.TimeoutExpired:
        return f"[任务超时 {timeout}s, 可能仍在后台跑或卡住]"


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("prompt", help="派给 WorkBuddy 的任务描述")
    ap.add_argument("--model", default=None, help="模型ID, 默认自动")
    ap.add_argument("--timeout", type=int, default=TIMEOUT)
    a = ap.parse_args()
    print(dispatch(a.prompt, a.model, a.timeout))
