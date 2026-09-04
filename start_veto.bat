@echo off
rem ============================================
rem 引擎启动器(带veto) - 以后只用这个文件启动引擎
rem 自动设置 VETO_H4_MOM_PCT=1.0 并启动新引擎
rem 启动后记得去前端 localhost:8081 选 live 模式点启动
rem ============================================
cd /d C:\Users\A\Desktop\text\quant-engine-go
set VETO_H4_MOM_PCT=1.0
echo [start_veto] VETO_H4_MOM_PCT=1.0 已设置, 启动 quant-engine-go_v159_veto.exe ...
quant-engine-go_v159_veto.exe
