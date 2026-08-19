# -*- coding: utf-8 -*-
"""并行全维度扫描: 用子进程跑bt_multitf.py, ThreadPoolExecutor并发, ~10-20秒出结果
不创建hermes-verify前缀文件(用户铁律优先)
"""
import os, sys, subprocess, time
from concurrent.futures import ThreadPoolExecutor

SCRIPTS = os.path.dirname(os.path.abspath(__file__))
BASE_ENV = dict(os.environ)

def run_one(env_extra):
    """跑一档bt_multitf.py, 返回解析后的结果字符串"""
    env = dict(BASE_ENV)
    env.update(env_extra)
    try:
        out = subprocess.run(
            [sys.executable, "scripts/bt_multitf.py"],
            env=env, cwd=os.path.dirname(SCRIPTS),
            capture_output=True, text=True, timeout=120
        )
        # 解析做多/做空/合计行
        lines = out.stdout.splitlines()
        res = []
        for ln in lines:
            if "做多 RSI" in ln or "做空 RSI" in ln or "合计" in ln:
                res.append(ln.strip())
        return env_extra.get("TAG", "?"), "\n".join(res)
    except Exception as e:
        return env_extra.get("TAG", "?"), f"ERR {e}"

def main():
    t0 = time.time()
    # 维度2剩余未跑的: surge+off+RSI70, peak各档
    tasks = []
    # surge+off RSI70
    tasks.append({"TAG":"surge_off_70", "SIG":"5","DIR":"15","EXIT":"5","HOLD":"60","TP_ATR":"8",
                  "LONG_RSI":"15","DEV_MULT":"3","SHORT_MODE":"surge","SHORT_REGIME":"off","SHORT_RSI":"70"})
    # peak模式全扫
    for reg in ["bull","range","off"]:
        for rsi in ["60","65","70"]:
            tasks.append({"TAG":f"peak_{reg}_{rsi}", "SIG":"5","DIR":"15","EXIT":"5","HOLD":"60","TP_ATR":"8",
                          "LONG_RSI":"15","DEV_MULT":"3","SHORT_MODE":"peak","SHORT_REGIME":reg,"SHORT_RSI":rsi})
    # tight模式全扫 (之前测过但并行补全)
    for reg in ["bull","range","off"]:
        for rsi in ["60","65","70"]:
            tasks.append({"TAG":f"tight_{reg}_{rsi}", "SIG":"5","DIR":"15","EXIT":"5","HOLD":"60","TP_ATR":"8",
                          "LONG_RSI":"15","DEV_MULT":"3","SHORT_MODE":"tight","SHORT_REGIME":reg,"SHORT_RSI":rsi})

    print(f"并行扫描 {len(tasks)} 档, 16线程...")
    with ThreadPoolExecutor(max_workers=8) as ex:
        results = list(ex.map(run_one, tasks))

    # 按TAG排序输出
    for tag, res in sorted(results, key=lambda x: x[0]):
        print(f"\n=== {tag} ===")
        print(res)

    print(f"\n总耗时: {time.time()-t0:.1f}s")

if __name__ == "__main__":
    main()
