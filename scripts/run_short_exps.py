#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""短线实验串 + 入场/出场参数扫描。
先训 A/C/D 三模型(统一35维特征, D追加4维obi), 再对每个模型扫:
  入场: long/short概率阈值 X in {0.5,0.55,0.6}
  出场: SL in {1.0,1.5,2.0} x TP in {0.5,0.8,1.0,1.5} x 持仓 in {4,6,8根}
每个组合输出 PF>=1.4币数 + 聚合PF + 胜率, 最后挑每个模型最优组合。
"""
import subprocess, os, time

PY = "C:/Users/A/AppData/Local/hermes/hermes-agent/venv/Scripts/python.exe"
HERE = os.path.dirname(os.path.abspath(__file__))

def run(cmd, log=None):
    print(f"\n$ {cmd}\n"+"-"*40)
    t=time.time()
    if log:
        with open(log,'w',encoding='utf-8') as f:
            r=subprocess.run(cmd, shell=True, cwd=HERE, stdout=f, stderr=subprocess.STDOUT)
    else:
        r=subprocess.run(cmd, shell=True, cwd=HERE)
    print(f"[{time.time()-t:.0f}s] exit={r.returncode}")
    return r.returncode

experiments = [
    ("A","--future_bars 4 --label mom --extra none  --edge 0.5 --out ml_exp_A"),
    ("C","--future_bars 3 --label mom --extra none  --edge 0.5 --out ml_exp_C"),
    ("D","--future_bars 4 --label mom --extra obi  --edge 0.5 --out ml_exp_D"),
]

# 扫描网格
ENTRY = [0.5, 0.55, 0.6]
SL_GRID = [1.0, 1.5, 2.0]
TP_GRID = [0.5, 0.8, 1.0, 1.5]
HOLD_GRID = [4, 6, 8]

summary=[]
for name,train_args in experiments:
    print(f"\n{'#'*60}\n# 训练 {name}\n{'#'*60}")
    run(f'{PY} train_short_exp.py {train_args}')
    modeldir=f'ml_exp_{name}'
    print(f"\n{'#'*60}\n# {name} 扫描 入场x出场 ({len(ENTRY)*len(SL_GRID)*len(TP_GRID)*len(HOLD_GRID)}={len(ENTRY)*len(SL_GRID)*len(TP_GRID)*len(HOLD_GRID)}组合)\n{'#'*60}")
    best=None
    for ent in ENTRY:
        for sl in SL_GRID:
            for tp in TP_GRID:
                for hold in HOLD_GRID:
                    log=os.path.join(HERE,f'scan_{name}_e{ent}_sl{sl}_tp{tp}_h{hold}.txt')
                    # 入场阈值通过环境变量/参数传入 bt; 这里 bt 默认0.5, 需支持 --entry
                    cmd=f'{PY} bt_short_exp.py --model {modeldir} --sl {sl} --tp {tp} --hold {hold} --entry {ent} --exp {name}/e{ent}_sl{sl}_tp{tp}_h{hold} > {log} 2>&1'
                    run(cmd, log=log)
                    try:
                        lines=open(log,encoding='utf-8').read().splitlines()
                        npass=aggpf=wr=None
                        for ln in lines:
                            if 'PF>=1.4' in ln: npass=int(ln.split('入选:')[1].split()[0])
                            if '入选币聚合' in ln:
                                parts=ln.split('PF=')[1].split()[0]; aggpf=float(parts)
                                wr=float(ln.split('WR=')[1].replace('%','').split()[0])
                        if npass is not None:
                            rec=(npass,aggpf,wr,ent,sl,tp,hold)
                            summary.append(f"[{name}] 入选{npass} PF={aggpf:.3f} WR={wr:.1f}% | 入场>{ent} SL={sl} TP={tp} hold={hold}")
                            if best is None or npass>best[0] or (npass==best[0] and (aggpf or 0)>(best[1] or 0)):
                                best=rec
                    except Exception as e:
                        summary.append(f"[{name}] e{ent}_sl{sl}_tp{tp}_h{hold} 读取失败: {e}")
    if best:
        summary.append(f">>> {name} 最优: 入选{best[0]} PF={best[1]:.3f} WR={best[2]:.1f}% | 入场>{best[3]} SL={best[4]} TP={best[5]} hold={best[6]}")

print("\n"+"="*60)
print("全部实验汇总:")
print("="*60)
for s in summary: print(s)
print("ALL DONE")
