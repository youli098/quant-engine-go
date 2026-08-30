@echo off
echo === 训练完成，开始执行后续链 ===

cd /c/Users/A/Desktop/text/quant-engine-go

echo [1/4] 复制 model_v6.txt -> model_v6_wf.txt
copy /Y scripts\ml_v6_results\model_v6.txt scripts\ml_v6_results\model_v6_wf.txt

echo [2/4] 运行 export_v6_for_go.py (生成带真Platt的model_v6.json + 阈值)
C:/Users/A/AppData/Local/hermes/hermes-agent/venv/Scripts/python.exe scripts/export_v6_for_go.py
if errorlevel 1 goto err

echo [3/4] 重新编译 exe
go build -o quant-engine-go.exe .
if errorlevel 1 goto err

echo [4/4] 验证编译产物
dir quant-engine-go.exe
echo === 全部完成 ===
goto end

err
echo !!! 执行失败，错误码: %errorlevel%
exit /b 1

:end
