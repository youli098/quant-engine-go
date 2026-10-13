@echo off
cd /d "%~dp0"
title Engine Launcher
echo [1/2] Starting proxy watchdog (hidden, dies with engine)...
start "" /min D:\python3.13.7\pythonw.exe "%~dp0proxy-watchdog\proxy_watchdog.py"
echo [2/2] Starting engine...
rem [2026-10-13] 崩溃捕获已编进 exe 本体(stderr→engine_crash.log), 裸启即可保全现场
if exist engine_new.exe (
    start "" engine_new.exe
) else (
    start "" engine.exe
)
echo Done. Close this window.
