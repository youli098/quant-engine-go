#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
实时压缩 WorkBuddy(stream-json) 的输出。
只显示：她调了哪个工具、读了/写了哪个文件、跑了什么命令（截断），
以及她的文字结论。JSON 噪音、大段文件内容全部丢弃。
用法: node codebuddy.js -p --output-format stream-json "..." 2>&1 | python -u wb_stream_filter.py
"""
import sys, json

step = 0

def short(d, n=140):
    s = " ".join(f"{k}={v}" for k, v in d.items())
    s = s.replace("\n", " ").replace("\r", " ")
    return s[:n] + ("…" if len(s) > n else "")

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    try:
        obj = json.loads(line)
    except Exception:
        continue
    # 只关心 assistant 的 tool_use 和 text
    if obj.get("type") != "assistant":
        continue
    msg = obj.get("message", {})
    for blk in msg.get("content", []):
        t = blk.get("type")
        if t == "tool_use":
            step += 1
            name = blk.get("name", "?")
            inp = blk.get("input", {})
            # 友好展示
            if name == "Read" or name == "Write" or name == "Edit":
                fp = inp.get("file_path", "")
                fp = fp.split("\\")[-1].split("/")[-1]
                extra = ""
                if name == "Edit":
                    extra = " (改 " + fp + ")"
                print(f"▶ [步骤{step}] 📄 {name} → {fp}", flush=True)
            elif name == "Bash" or name == "Shell":
                cmd = inp.get("command", "")
                cmd = cmd.replace("\n", " ")
                print(f"▶ [步骤{step}] 🔧 {name} → {cmd[:140]}{'…' if len(cmd)>140 else ''}", flush=True)
            else:
                print(f"▶ [步骤{step}] 🛠 {name} → {short(inp)}", flush=True)
        elif t == "text":
            txt = blk.get("text", "").strip()
            if txt:
                # 文字结论：原样打印（可能较长，但这是她的思考/结论）
                print("💬 " + txt, flush=True)
