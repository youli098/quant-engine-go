@echo off
cd /d "%~dp0"
title Engine Launcher
echo [1/2] Starting proxy watchdog (hidden, dies with engine)...
start "" /min D:\python3.13.7\pythonw.exe "C:\Users\A\Desktop\text\proxy-watchdog\proxy_watchdog.py"
echo [2/2] Starting engine...
if exist engine_new.exe (
    start "" engine_new.exe
) else (
    start "" engine.exe
)
echo Done. Close this window.
