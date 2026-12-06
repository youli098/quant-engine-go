#!/usr/bin/env python
# -*- coding: utf-8 -*-
"""部署自检 — quant-engine-go-v2-refactor (P1-7 / P2-12)。

校验项:
  A. 币池一致性: 真源 = pack.CoinList() (model_pack_mtf7b.json "models" 币表,
     419 币; main.go:246 `cfg.Symbols = pack.CoinList()` 在 LR 模式无条件覆盖
     config.symbols) vs 前端展示 (frontend/smart_coins.json) vs 阈值文件
     per_coin 覆盖率 (thresholds_go.json; 缺失时退回 pack 自带 per-coin 模型表)。
     config.symbols 是遗留字段, 不一致只给 INFO; sym_pool_150 引擎运行时不读,
     降 INFO; 阈值 per_coin 覆盖率 < 80% 才 FAIL。
  B. 模型文件: configs/config.flex.json 引用的 model 文件存在; sha256 与
     models/model_hash.txt **只读**复核 (漂移即 FAIL, 未登记给 WARN; 自检不回写
     hash 文件 —— 回写会把"复核"变成"自证", 漂移被自动追认); root 与 models/
     下同名 pack 的 execution 参数一致。
  C. 阈值文件字段完整: 每个 model pack 具备 long / short / hold 三类字段
     (thresholds.long_p 或 best_thresholds; thresholds.short_p_long; execution.max_hold_min)。
  D. 参数注册表一致性: docs/parameters.md 的关键常量与代码/配置逐条比对
     (json 取值 + grep 源码断言); 另含部署钉值断言: configs/config.flex.json
     gates 整段、config.json risk.SL_ABS_CAP=6 / risk.MAX_RISK_PCT=0.12 /
     max_positions=4 / mr_fee=0.0005, 以及 mr_fee 与 cost_bp=21.32 的口径一致性。

用法: python scripts/deploy_check.py     (REPO_ROOT 可用环境变量覆盖)
输出: PASS/WARN/FAIL 明细表; 有任何 FAIL 时退出码 1。
"""
import hashlib
import json
import os
import re
import sys

REPO = os.environ.get('REPO_ROOT', os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
HASH_FILE = os.path.join(REPO, 'models', 'model_hash.txt')

rows = []


def add(status, cid, detail):
    rows.append((status, cid, detail))


def rel(p):
    return os.path.relpath(p, REPO).replace('\\', '/')


def load_json(path):
    with open(path, encoding='utf-8') as f:
        return json.load(f)


def grep_ok(path, pattern):
    try:
        with open(path, encoding='utf-8') as f:
            return re.search(pattern, f.read()) is not None
    except OSError:
        return False


# ================================================================ A. 币池一致性
#
# [2026-09-29 用户澄清] 币池真源不是 config.symbols! LR 模式下 main.go:192
#   `cfg.Symbols = pack.CoinList()` 无条件覆盖 config.json 的 symbols 字段
#   (signal/lr_pack.go:118 CoinList() = model_pack_mtf7b.json "models" 币表)。
#   实盘是全量扫描+全量训练(pack 全量币), config.symbols 是遗留字段。
#   一致性校验改为: pack 币表 vs 前端展示 vs 阈值文件 per_coin 覆盖率,
#   阈值 per_coin 覆盖率 < 80% 才 FAIL; config.symbols 不一致只给 INFO;
#   sym_pool_150 引擎运行时无 .go 引用 -> 降 INFO。

PACK_FILE = 'model_pack_mtf7b.json'
THRESH_FILE = os.environ.get('THRESHOLDS_GO',
                             os.path.join(REPO, 'scripts', 'ml_v6_results', 'thresholds_go.json'))
PER_COIN_MIN = 0.80  # per_coin 覆盖率判 FAIL 线


def pack_coin_table():
    """真源: pack.CoinList() = model_pack_mtf7b.json "models" 键 (signal/lr_pack.go:118)。"""
    d = load_json(os.path.join(REPO, PACK_FILE))
    return d, sorted(d.get('models', {}).keys())


def check_pools():
    pack, pack_syms = pack_coin_table()
    pack_models = pack.get('models', {})
    pack_set = set(pack_syms)
    cfg = load_json(os.path.join(REPO, 'config.json'))
    cfg_syms = list(cfg.get('symbols', []))
    sc = load_json(os.path.join(REPO, 'frontend', 'smart_coins.json'))
    fe_by_cat = {cat: [c['symbol'] for c in d.get('coins', [])]
                 for cat, d in sc.get('categories', {}).items()}
    fe_syms = sorted({s for v in fe_by_cat.values() for s in v})
    fe_set = set(fe_syms)
    cs = list(load_json(os.path.join(REPO, 'cs_universe.json'))['universe'])
    v6 = list(load_json(os.path.join(REPO, 'symbols_v6.json')))

    print('== A. 币池数量 (真源: pack.CoinList() = %s models) ==' % PACK_FILE)
    print('%-42s %5d 币  <-- 真源 (main.go:246 cfg.Symbols = pack.CoinList())'
          % ('model_pack_mtf7b.json models', len(pack_set)))
    print('%-42s %5d 币  (遗留字段, LR 模式被 pack.CoinList() 覆盖)' % ('config.json symbols', len(cfg_syms)))
    for name, s in (('frontend/smart_coins.json (union)', fe_set),
                    ('cs_universe.json universe', set(cs)),
                    ('symbols_v6.json', set(v6))):
        print('%-42s %5d 币  与真源交集 %d (%.0f%%)'
              % (name, len(s), len(pack_set & s), 100.0 * len(pack_set & s) / max(len(pack_set), 1)))

    # A1 前端分类声明数量与实际一致
    for cat, d in sc.get('categories', {}).items():
        declared, actual = d.get('count'), len(fe_by_cat[cat])
        add('PASS' if declared == actual else 'FAIL', 'A1 frontend_count',
            '%s declared=%s actual=%d' % (cat, declared, actual))

    # A2 阈值文件 per_coin 覆盖率 (真源币表); < 80% FAIL
    #    thresholds_go.json 缺失时退回 pack 自带 per-coin 模型表(w/b 完整),
    #    此时全局阈值兜底 (signal/ml_engine.go:294 getThreshold)。
    if os.path.isfile(THRESH_FILE):
        th = load_json(THRESH_FILE)
        pcov_src = 'thresholds_go.json per_coin'
        covered = pack_set & set(th.get('per_coin', {}))
    else:
        pcov_src = 'pack 自带 per-coin 模型表 (thresholds_go.json 缺失, 全局阈值兜底)'
        covered = {s for s, m in pack_models.items()
                   if isinstance(m, dict) and m.get('w') is not None and m.get('b') is not None}
        covered &= pack_set
    cov = len(covered) / max(len(pack_set), 1)
    add('FAIL' if cov < PER_COIN_MIN else 'PASS', 'A2 per_coin_coverage',
        '%s: %d/%d 币覆盖 (%.1f%%, 判 FAIL 线 <%.0f%%)'
        % (pcov_src, len(covered), len(pack_set), 100 * cov, 100 * PER_COIN_MIN))

    # A3 池文件自身完整性 (cs_universe 运行时会读 engine/cs_universe.go;
    #    sym_pool_150 运行时无 .go 引用, 只报 INFO)
    dup_cs = len(cs) - len(set(cs))
    add('PASS' if dup_cs == 0 else 'FAIL', 'A3 cs_universe_integrity',
        'universe n=%d 重复=%d' % (len(cs), dup_cs))
    pool150 = list(load_json(os.path.join(REPO, 'sym_pool_150.json'))['pf14'])
    add('INFO', 'A3 pool150_info',
        'sym_pool_150 pf14 n=%d (引擎运行时无 .go 引用, 不参与一致性判定)' % len(pool150))

    # A4 抽样比对: 从真源币表等距抽 5 个, 逐源核对存在性
    sample = sorted(pack_set)[::max(len(pack_set) // 5, 1)][:5]
    det = []
    for s in sample:
        det.append('%s[fe:%s thr:%s cs:%s v6:%s]' % (
            s.split('-')[0], 'Y' if s in fe_set else 'n',
            'Y' if s in covered else 'n',
            'Y' if s in set(cs) else 'n',
            'Y' if s in set(v6) else 'n'))
    add('PASS', 'A4 sample_crosscheck', ' '.join(det))

    # A5 真源 vs 前端展示覆盖率 (前端是展示子集, <80% 报 WARN 供人工判断, 不 FAIL)
    miss_fe = sorted(pack_set - fe_set)
    fcov = 100.0 * (len(pack_set) - len(miss_fe)) / max(len(pack_set), 1)
    add('PASS' if fcov >= 80.0 else 'WARN', 'A5 pack_vs_frontend',
        'pack %d 币中 %d 个不在前端展示 (覆盖率 %.0f%%), 缺失样例 %s'
        % (len(pack_set), len(miss_fe), fcov, [m.split('-')[0] for m in miss_fe[:5]]))

    # A6 config.symbols = 遗留字段 (main.go:192 LR 模式被 pack.CoinList() 覆盖) — 只给 INFO
    miss_cfg = sorted(set(cfg_syms) - pack_set)
    add('INFO', 'A6 config_symbols_legacy',
        'config.symbols %d 币为遗留字段(LR 模式被覆盖, main.go:246), 其中 %d 个不在真源 %s — 不参与判定'
        % (len(cfg_syms), len(miss_cfg), [m.split('-')[0] for m in miss_cfg[:5]]))


# ================================================================ B. 模型文件 + hash

def check_stock_classify():
    """[10-09] 美股币分类覆盖自检: 币池变更而 stockTokenSet 未复核 = WARN喊人
       (10-09 全天禁美股后, 漏一个股票代币=它当加密币全天放行)
       [F2 2026-10-10] 路径锚定脚本自身目录(旧用相对路径=依赖 CWD, 换目录即静默 WARN 跳过 exit 0);
       读取/解析/跳过一律 FAIL —— 守卫静默死亡比误报更危险。"""
    import re as _re
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))  # 脚本自身目录锚定, 不吃 CWD
    try:
        pk = load_json(os.path.join(root, 'models', 'model_pack_mtf7b.json'))
        pool = list(pk.get('models', {}).keys())
        src = open(os.path.join(root, 'internal', 'risk', 'gate_basic.go'), encoding='utf-8').read()
    except Exception as exc:
        add('FAIL', 'S1 stock_classify', '守卫读取失败(锚定 %s, 不依赖CWD): %s' % (root, exc))
        return
    m = _re.search(r'var stockTokenSet = map\[string\]bool\{(.*?)\r?\n\}', src, _re.S)
    listed = set(_re.findall(r'"([A-Z0-9]+)"', m.group(1))) if m else set()
    if not pool or not listed:
        add('FAIL', 'S1 stock_classify',
            '守卫解析失败/跳过即FAIL: pool=%d stockTokenSet=%d (锚定 %s)' % (len(pool), len(listed), root))
        return
    bare = {s.split('-')[0] for s in pool}
    n_stock = len(bare & listed)
    ok = (len(pool) == 419 and n_stock == 153)  # 151→153 [10-17] x家族补漏 FLY/RAM 入set
    if 'CASHCAT' in {x.split('-')[0] for x in pool}:
        ok = False
        extra = ' CASHCAT混入币池!'
    add('PASS' if ok else 'WARN', 'S1 stock_classify',
        'pool=%d 分类=美股%d/加密%d (钉419/153) %s' % (
            len(pool), n_stock, len(bare - listed),
            '' if ok else '← 币池或清单已变更, 动美股币闸前必须复核stockTokenSet'))


def sha256(path):
    h = hashlib.sha256()
    with open(path, 'rb') as f:
        for blk in iter(lambda: f.read(1 << 20), b''):
            h.update(blk)
    return h.hexdigest()


def check_models():
    flex = load_json(os.path.join(REPO, 'configs', 'config.flex.json'))
    refs = sorted({s['model'] for s in flex.get('strategies', {}).values() if s.get('model')})
    model_files = []
    for r in refs:
        p = os.path.join(REPO, r)
        exists = os.path.isfile(p)
        add('PASS' if exists else 'FAIL', 'B1 model_exists', 'configs/config.flex.json 引用 %s 存在=%s' % (r, exists))
        if exists:
            model_files.append(p)
    for extra in ('models/model_pack_mtf7b.json', 'models/model_pack_lgb_long.json'):
        p = os.path.join(REPO, extra)
        if os.path.isfile(p):
            model_files.append(p)

    # B2 hash 只读复核 [2026-10-01 只读化] 不再回写 models/model_hash.txt:
    #    回写会让"复核"变"自证"(漂移被自动追认)。未登记文件只报 WARN, 人工登记。
    recorded = {}
    if os.path.isfile(HASH_FILE):
        with open(HASH_FILE, encoding='utf-8') as f:
            for line in f:
                line = line.strip()
                if line and not line.startswith('#'):
                    h, _, name = line.partition('  ')
                    recorded[name] = h
    new_records, changed, matched = [], [], 0
    for p in model_files:
        name = rel(p)
        h = sha256(p)
        if name not in recorded:
            new_records.append((name, h))
        elif recorded[name] != h:
            changed.append('%s 记录=%s 实际=%s' % (name, recorded[name][:12], h[:12]))
        else:
            matched += 1
    if changed:
        add('FAIL', 'B2 model_hash', 'hash 漂移: ' + '; '.join(changed))
    elif new_records:
        add('WARN', 'B2 model_hash',
            'hash 一致 %d 个; %d 个未登记(只读不回写, 需人工登记): %s'
            % (matched, len(new_records), [n for n, _ in new_records]))
    else:
        add('PASS', 'B2 model_hash', 'hash 一致 %d 个 (只读复核, 未回写 %s)' % (matched, rel(HASH_FILE)))

    # B3 同名 pack 的 root / models/ 副本一致性
    for name in ('model_pack_mtf7b.json', 'model_pack_lgb_long.json'):
        a, b = os.path.join(REPO, name), os.path.join(REPO, 'models', name)
        if not (os.path.isfile(a) and os.path.isfile(b)):
            continue
        ea = load_json(a).get('execution', {})
        eb = load_json(b).get('execution', {})
        diffs = {k: (ea.get(k), eb.get(k)) for k in set(ea) | set(eb)
                 if ea.get(k) != eb.get(k) and k != 'champion_note'}
        add('PASS' if not diffs else 'FAIL', 'B3 pack_copy_consistency',
            'root vs models/ %s execution: %s' % (name, '一致' if not diffs else diffs))


# ================================================================ C. 阈值字段完整

def check_threshold_fields():
    packs = ['model_pack_mtf7b.json', 'models/model_pack_mtf7b.json',
             'model_pack_lgb_long.json', 'models/model_pack_lgb_long.json',
             'model_pack_lgb_long_rel12.json']
    for name in packs:
        p = os.path.join(REPO, name)
        if not os.path.isfile(p):
            add('FAIL', 'C1 threshold_fields', '%s 不存在' % name)
            continue
        d = load_json(p)
        thr, exe = d.get('thresholds', {}), d.get('execution', {})
        problems = []
        # long: thresholds.long_p 或 lgb 的 best_thresholds
        if not (('long_p' in thr and thr['long_p'] is not None)
                or d.get('best_thresholds') is not None):
            problems.append('缺 long 入场阈值(thresholds.long_p / best_thresholds)')
        # short: lr 空头包必须有 short_p_long; lgb 多头包标 N/A
        if 'thresholds' in d and 'short_p_long' not in thr:
            problems.append('缺 thresholds.short_p_long')
        elif thr.get('short_p_long') is not None and not (0 < thr['short_p_long'] <= 1):
            problems.append('short_p_long 越界: %s' % thr.get('short_p_long'))
        # hold
        if not (exe.get('max_hold_min') or exe.get('hold_min')):
            problems.append('缺 execution.max_hold_min')
        for k in ('sl_atr', 'sl_cap_pct', 'tp_atr'):
            if not exe.get(k):
                problems.append('缺 execution.%s' % k)
        add('PASS' if not problems else 'FAIL', 'C1 threshold_fields',
            '%s: %s' % (name, 'long/short/hold 字段完整' if not problems else '; '.join(problems)))


# ================================================================ D. 参数注册表

REGISTRY = [
    # (参数, 期望值, 位置, 类型, 目标, 模式/取值路径)
    ('SL 公式 sl=SLAtr*atrPct', 'signal/lr_router.go:155', 'grep', 'signal/lr_router.go', r'sl := lre\.pack\.Execution\.SLAtr \* atrPct'),
    ('SL 上限截断 cap', 'signal/lr_router.go:156-157', 'grep', 'signal/lr_router.go', r'SLCapPct; cap > 0 && sl > cap'),
    ('TP 公式 tp=TPAtr*atrPct', 'signal/lr_router.go:159', 'grep', 'signal/lr_router.go', r'tp := lre\.pack\.Execution\.TPAtr \* atrPct'),
    ('强平距公式 liqDist', 'trade/executor.go:284', 'grep', 'trade/executor.go', r'liqDist := \(1\.0/float64\(leverage\) - mmr\) \* 100'),
    ('强平收窄 safetyRatio', 'trade/executor.go:320 (0.95)', 'grep', 'trade/executor.go', r'safetyRatio = 0\.95'),
    ('强平收窄 minSL', 'trade/executor.go:322 min(0.2,0.9*liqDist)', 'grep', 'trade/executor.go', r'minSL := math\.Min\(0\.2, liqDist\*0\.9\)'),
    ('币池真源 cfg.Symbols=pack.CoinList()', 'main.go:246', 'grep', 'main.go', r'cfg\.Symbols = pack\.CoinList\(\)'),
    ('CoinList=models 币表', 'signal/lr_pack.go:118', 'grep', 'signal/lr_pack.go', r'func \(p \*LRPack\) CoinList\(\) \[\]string'),
    ('入场阈值 short_p_long', '0.3', 'json', 'model_pack_mtf7b.json', 'thresholds.short_p_long=0.3'),
    ('SL 倍数 sl_atr', '12', 'json', 'model_pack_mtf7b.json', 'execution.sl_atr=12'),
    ('SL 上限 sl_cap_pct', '8', 'json', 'model_pack_mtf7b.json', 'execution.sl_cap_pct=8'),
    ('TP 倍数 tp_atr(pack镜像)', '36', 'json', 'model_pack_mtf7b.json', 'execution.tp_atr=36'),
    ('HOLD max_hold_min', '360', 'json', 'model_pack_mtf7b.json', 'execution.max_hold_min=360'),
    ('杠杆 lev', '10', 'json', 'model_pack_mtf7b.json', 'execution.lev=10'),
    ('成本 cost_bp', '21.32', 'json', 'model_pack_mtf7b.json', 'execution.cost_bp=21.32'),
    ('flex 账户成本 cost_bp', '21.32', 'json', 'configs/config.flex.json', 'account.cost_bp=21.32'),
    ('flex 杠杆 leverage', '10', 'json', 'configs/config.flex.json', 'account.leverage=10'),
    ('flex funding_short enabled', 'False', 'json', 'configs/config.flex.json', 'strategies.funding_short.enabled=false'),
    ('flex funding_short thr(含边界>=)', '0.001', 'json', 'configs/config.flex.json', 'strategies.funding_short.thr=0.001'),
    ('flex funding_short hold_min', '360', 'json', 'configs/config.flex.json', 'strategies.funding_short.exec.hold_min=360'),
    # [10-29 extreme_dip_long] BTC 极端崩盘接刀做多 (低频事件腿)
    ('flex extreme_dip_long 段存在', 'strategies.extreme_dip_long', 'grep', 'configs/config.flex.json', r'"extreme_dip_long": \{'),
    ('flex extreme_dip_long enabled', 'true', 'grep', 'configs/config.flex.json', r'"extreme_dip_long": \{\s*\r?\n\s*"enabled": true'),
    ('flex extreme_dip_long thr=-8.0', '-8.0', 'grep', 'configs/config.flex.json', r'"thr": -8\.0'),
    ('flex extreme_dip_long SL cap 25%', '25', 'grep', 'configs/config.flex.json', r'"sl_cap_pct": 25'),
    ('flex extreme_dip_long hold 780min', '780', 'grep', 'configs/config.flex.json', r'"hold_min": 780'),
    ('flex extreme_dip_long cooldown 240min', '240', 'grep', 'configs/config.flex.json', r'"cooldown_min": 240'),
    ('flex extreme_dip_long 池含前20大', 'ETH/BTC/ZEC/SOL/XRP', 'grep', 'configs/config.flex.json', r'"pool": \['),
    ('extreme_dip_long 策略包 New 签名', 'thrPct float64', 'grep', 'internal/strategies/extreme_dip_long/strategy.go', r'func New\(thrPct float64'),
    ('extreme_dip_long 桥注册(带 pool+cooldown)', 'extreme_dip_long.New(s.Thr', 'grep', 'engine/v2_bridge.go', r'extreme_dip_long\.New\(s\.Thr, s\.Pool, int64\(s\.Exec\.CooldownMin\)'),
    ('extreme_dip_long btc24h 注入调用', 'e.refreshBtc24h()', 'grep', 'engine/engine_core.go', r'e\.refreshBtc24h\(\)'),
    ('extreme_dip_long 多头优先出单', 'b.edl.Evaluate(ctx)', 'grep', 'engine/v2_bridge.go', r'b\.edl\.Evaluate\(ctx\)'),
    ('extreme_dip_long 豁免LR共识(保留21-22禁多)', 'exemptConsensus', 'grep', 'engine/v2_bridge.go', r'if exemptConsensus \{'),
    ('extreme_dip_long btc24 计算 lag=288', 't-288', 'grep', 'engine/btc_trend.go', r'cs\[len\(cs\)-1-288\]\.Close'),
    # [10-27 集成切换] 0.34 是单模型(packA)时代的最优; 启用 v4 集成后分数分布变了,
    # 0.36 在「单量」和「每笔」两个维度同时优于 0.34(2.16笔/天 +1.299% vs 2.00笔/天 +1.267%),
    # 日期望 2.81 vs 2.53。旧 pin 的依据(单模型 0.34 每笔+1.42% vs 0.36 +1.10%)已不适用于新模型。
    ('flex lr_short 入场 thr(10-27 集成口径 0.36: 2.16笔/天+1.299% vs 0.34 2.00笔/天+1.267%; 12-02 曾试 0.32 后回滚待1m验证)', '0.36', 'json', 'configs/config.flex.json', 'strategies.lr_short.thr=0.36'),
    ('flex lr_short thr_strong(10-23 随基准+0.05)', '0.35', 'json', 'configs/config.flex.json', 'strategies.lr_short.thr_strong=0.35'),
    ('flex lr_short thr_up(10-26 与 thr 同步 0.34: 不许放宽于基准)', '0.34', 'json', 'configs/config.flex.json', 'strategies.lr_short.thr_up=0.34'),
    ('risk ATR_MIN(E37-C3冻结币禁开)', '0.3', 'json', 'config.json', 'risk.ATR_MIN=0.3'),
    ('risk ATR_MIN_STOCK(美股代币独立ATR地板, 11-12 落地 0.20)', '0.2', 'json', 'config.json', 'risk.ATR_MIN_STOCK=0.2'),
    ('ATR地板分币类接线(IsStockToken 分支, 11-12)', 'engine/engine_scan.go', 'grep', 'engine/engine_scan.go', r'risk\.IsStockToken\(c\.symbol\)'),
    ('组合相关性闸 0.70->0.85(11-12 3年回放: 0.70 近乎空转/0.85 只拦真重复暴露)', 'engine/portfolio_risk.go:34', 'grep', 'engine/portfolio_risk.go', r'MaxCorrelation:\s+0\.85,'),
    ('risk SL_ABS_CAP(部署钉值)', '6', 'json', 'config.json', 'risk.SL_ABS_CAP=6'),
    ('risk MAX_RISK_PCT(10-28用户拍板仓位0.667->0.80 -> 0.144: 单笔最坏亏(穿仓1.5x)=14.4%权益) == 0.144', '0.144', 'json', 'config.json', 'risk.MAX_RISK_PCT=0.144'),  # 用户要求回到\"几十U保证金\"档, 分仓翻倍
    ('max_positions(部署钉值)', '4', 'json', 'config.json', 'max_positions=4'),
    ('max_positions_crypto(加密超额床位,美股仍受max_positions)', '99', 'json', 'config.json', 'max_positions_crypto=99'),
    # [2026-11-09 流动性闸] 开仓前查 400 档, 吃满名义的往返滑点; 放行时挂"吃满价"。
    # [2026-11-11 缩单闸] 语义变更: 超线不再拒开 → 缩到线内最大量开小单; 缩完 < liq_min_notional 才拒。
    # 30bp 依据(3年信号流重放 4904 笔, 逐币滑点随单子大小): 缩单(线30) 每笔+0.338% PF1.46 总+4918%
    #   vs 固定50拒开 +0.271% PF1.32 总+2214%(3年拒 4600 机会); 线 25~32 为平台(每笔差 <0.05pp)。
    #   相对下限 30%/50%/70% 全输(总 −43%~-54%), 床位减半(MAXPOS=2)压测排序不变 → 不设相对下限。
    ('liq_gate_on(11-09 流动性闸开关)', 'true', 'json', 'config.json', 'liq_gate_on=true'),
    ('liq_max_slip_bp(11-11 缩单线: 超线缩单不拒开)', '30', 'json', 'config.json', 'liq_max_slip_bp=30'),
    ('liq_min_notional(11-11 缩单绝对下限$, 不足=拒开)', '10', 'json', 'config.json', 'liq_min_notional=10'),
    # [2026-11-11 缩单相对下限] 0~30% 七档细扫(3年/逐币随量滑点/4床竞争):
    #   5% = 唯一全期总收益不掉(4918→4910, -0.17%)的档, 每笔 +6.5%、资金利用率 57→63%、
    #   近30天每笔 +0.171→+0.310%(+81%)/PF 1.26→1.55/段收益 +44.7→+71.1%/回撤 -22.3→-18.3%。
    #   30% 起连 2025 老本行也砍(1195→1161笔) → 旧"相对下限全输"结论被档位跨度过大污染。
    #   实盘触发案例: ROK 400档只能吃 $52/计划 $1347=3.9%, 以 $13 保证金占床 4h+ 挡掉全部后续候选。
    ('liq_min_fill_pct(11-11 缩单相对下限 5%: 缩到计划x5%以下=拒开)', '0.05', 'json', 'config.json', 'liq_min_fill_pct=0.05'),
    # [2026-11-17 分腿缩单下限] 美股代币专用下限 50%（加密仍 5%）: 三张独立盘口快照(11-10/11-17/逐档取差)
    #   × 3年4床重放, 美股 5%→50% 总收益 −1.9%~+0.2%(噪音内), 每笔 +2.4~+7%, 近30天单笔 +24~+51%, MDD 不变;
    #   且美股代币 400 档结构性薄盘(CGNX $100=15.6bp/$300=41.8bp), 5% 下限会开出 $72 名义/$18 保证金占床 6h。
    ('liq_min_fill_pct_stock(11-17 美股代币专用缩单下限 50%)', '0.5', 'json', 'config.json', 'liq_min_fill_pct_stock=0.5'),
    # [2026-11-11 P1 事故修复] 影子仓 p 分层档位必须跨重启保留。
    #   事故: ON 22:21:05 以 -0.50% "TRAIL平仓" —— 强单 arm 2.5% 丢失后退化成全局 1.25%,
    #   best=71.37/entry=72.29 已有 1.29% 浮盈 → 1.29>=1.25 武装 → 同 tick 价格已回 72.65
    #   高于 lvl 71.4414 → 立即触发。亏损的 TRAIL 是档位丢失造出来的假信号, 不是规则允许。
    ('影子仓档位落盘(shadowPosJSON.TrailArmPct; 漏=重启后强单退化, 造出亏损TRAIL)', 'trailArmPct', 'grep', 'trade/shadow.go', r'TrailArmPct float64 `json:"trailArmPct,omitempty"`'),
    ('影子仓档位恢复(保存侧)', 'trade/shadow.go', 'grep', 'trade/shadow.go', r'TrailArmPct: p\.TrailArmPct'),
    ('影子仓档位恢复(装回侧)', 'trade/shadow.go', 'grep', 'trade/shadow.go', r'TrailArmPct: sp\.TrailArmPct'),
    ('缩单相对下限裁决点(ShrinkAllowed 唯一出处)', 'trade/liqgate.go', 'grep', 'engine/engine_scan.go', r'trade\.ShrinkAllowed\(lr\.ShrinkUSD, notional, minN, minFill\)'),
    # [2026-11-10 Broker 返佣] OKX 经纪商返佣只认订单里的 tag=Broker Code; 不注入则后台统计恒为 0。
    #   只影响归因, 不影响成交; 三处注入点=下单/算法单(TP·SL OCO)/全平(okx/client.go tagBody)。
    ('broker_tag(11-10 经纪商返佣归因: 订单 tag=Broker Code)', '4ecf4cd80607BCDE', 'json', 'config.json', 'broker_tag=4ecf4cd80607BCDE'),
    ('mr_fee(记账费率, 口径见parameters.md §5.3; [11-07 修正] 0.0004→0.0005: OKX 真实 taker 0.05%/边 + 全部V6回测 10bp 往返 + 影子账 10-28 出生即 0.0005(用户所见+44%口径), 旧钉 4bp/边=8bp往返是旧估; 2*mr_fee=10bp 仍 ≤ cost_bp 21.32 自洽)', '0.0005', 'json', 'config.json', 'mr_fee=0.0005'),
    ('SL地板2.0%(E46-D3)', 'engine/v2_bridge.go slFloorPct=2.0', 'grep', 'engine/v2_bridge.go', r'slFloorPct, tpFloorPct = 2\.0, 4\.0'),
    ('TP地板4.0%(E46-D3)', 'engine/v2_bridge.go tpFloorPct 用法', 'grep', 'engine/v2_bridge.go', r'if tp > 0 && tp < tpFloorPct'),
    ('杠杆4-15动态档起点', 'engine/engine_size.go', 'grep', 'engine/engine_size.go', r'4\.0 \+ 11\.0\*conviction'),
    ('杠杆硬顶15(高确定性档)', 'engine/engine_size.go', 'grep', 'engine/engine_size.go', r'maxLeverHard = 15\.0'),
    ('杠杆conviction分档在岗', 'engine/engine_size.go', 'grep', 'engine/engine_size.go', r'lever := 4\.0 \+ 11\.0\*conviction'),
    # [2026-12-06 用户拍板] 杠杆固定档: 线上统一 4x 与回测「实盘同构」SIZE_LEVER=4 对齐;
    #   =0 回滚旧动态公式(逐位不变); 止损放不下的单仍由 trade.openLeverageCap 执行层封顶。
    ('杠杆固定档 LEVER_FIX 默认4(线上↔回测SIZE_LEVER=4 对齐, =0回滚动态)', 'engine/engine_size.go', 'grep', 'engine/engine_size.go', r'envFloat\("LEVER_FIX", 4\)'),
    ('启动打印杠杆档 LEVER_FIX(运行时验收真值点)', 'main.go', 'grep', 'main.go', r'杠杆档 LEVER_FIX='),
    ('止损保证金保障在岗(铁律:止损不收窄)', 'trade/executor.go', 'grep', 'trade/executor.go', r'EnsureStopMargin\(e\.client'),
    ('旧钳链废止(止损不再被强平距收窄)', 'trade/executor.go', 'grep', 'trade/executor.go', r'防线①废止说明'),
    ('S3 双涨裁判在岗', 'internal/strategies/lr_short/strategy.go', 'grep', 'internal/strategies/lr_short/strategy.go', r'upBoth := ctx\.Btc30dOK && ctx\.Btc30dChg > 0 && ctx\.Coin30dOK'),
    ('S3 每币趋势簿在岗', 'engine/coin_trend.go', 'grep', 'engine/coin_trend.go', r'func \(b \*coinTrendBook\) get\('),
    ('S3 趋势簿接线(主循环)', 'engine/engine_core.go', 'grep', 'engine/engine_core.go', r'e\.refreshCoinTrends\(\)'),
    ('S3 供给器接线(桥)', 'engine/v2_bridge.go', 'grep', 'engine/v2_bridge.go', r'func \(b \*V2Bridge\) SetCoinTrendProvider\('),
    ('flex lgb_long_r12 thr(A方案带下限)', '0.85', 'json', 'configs/config.flex.json', 'strategies.lgb_long_r12.thr=0.85'),
    ('flex lgb_long_r12 thr_hi(A方案带上限)', '0.9', 'json', 'configs/config.flex.json', 'strategies.lgb_long_r12.thr_hi=0.9'),
    ('flex lgb_long_r12 disabled(1012腿死刑 2026-10-22)', 'false', 'json', 'configs/config.flex.json', 'strategies.lgb_long_r12.enabled=false'),
    ('flex lr_long enabled(10-24 关闭: 包A做多-39.2bp/笔)', 'false', 'json', 'configs/config.flex.json', 'strategies.lr_long.enabled=false'),
    ('flex lr_long thr(10-23 C案收紧)', '0.72', 'json', 'configs/config.flex.json', 'strategies.lr_long.thr=0.72'),
    ('flex lr_long thr_hi(10-23 C案:0.72-0.80)', '0.80', 'json', 'configs/config.flex.json', 'strategies.lr_long.thr_hi=0.80'),
    ('risk MAX_NOTIONAL_X_EQUITY(10-28 二次拍板 -> 0.70: 方案A 平衡档。每仓名义一刀切 0.70x 权益(覆盖风险闸的 0.80 档), 4床=2.8x 权益/保证金 70%; 回测【prev 保守口径】日+1.828% 全期MDD -37.4% 2026 MDD -37.4%, 对照 0.84 档 -43.8%/0.60 档 -32.6%; 降仓位不损每笔质量, 只压回撤) ', '0.7', 'json', 'config.json', 'risk.MAX_NOTIONAL_X_EQUITY=0.7'),
    ('risk TRAIL_ARM_PCT([11-28晚 7->10] 1m 完整顺序回测(4床/动态仓位/刹车/流动性缩单): arm7 每笔+0.77%/MDD-36.0%/期末$74k vs arm10 +0.92%/-32.0%/$100k; 四年全胜/前后两半全胜/成本x1.5与跳空0-10pp同向/5次排序区间不重叠; 另有 1m 配对 t=4.51。⚠11月挤空月无1m样本, 风险=床位吃紧时少接10-13%', '10', 'json', 'config.json', 'risk.TRAIL_ARM_PCT=10'),
    ('risk TRAIL_ARM_PCT_STRONG([11-28晚 与默认档一起 7->10] 两档合一, TRAIL_P_SPLIT 暂时失效; trailArmOf 取 max(本仓档,全局档) -> 在途仓重启后自动跟随)', '10', 'json', 'config.json', 'risk.TRAIL_ARM_PCT_STRONG=10'),
    ('risk TRAIL_REL_DYN_R0([11-28 动态盈利回撤] 回撤比例起点 0.40: rel = clamp(0.40 - 0.03*峰值, 0.10, 0.70), 小利润给空间/大利润死抱; 12 格平台 +0.907~+0.932 非单点)', '0.4', 'json', 'config.json', 'risk.TRAIL_REL_DYN_R0=0.4'),
    ('risk TRAIL_REL_DYN_K([11-28] 峰值每涨 1%, 回撤比例减 0.03)', '0.03', 'json', 'config.json', 'risk.TRAIL_REL_DYN_K=0.03'),
    ('risk TRAIL_REL_DYN_LO([11-28] 回撤比例地板 0.10 —— 防"峰值大 -> rel 0 -> 到峰值即平"的保本秒平)', '0.1', 'json', 'config.json', 'risk.TRAIL_REL_DYN_LO=0.1'),
    ('risk TRAIL_REL_DYN_HI([11-28] 回撤比例天花板 0.70 —— 防 r0 本身过大)', '0.7', 'json', 'config.json', 'risk.TRAIL_REL_DYN_HI=0.7'),
    # [2026-12-04 保证金口径 TRAIL] 独立三键: 武装线/回撤都按「浮盈÷保证金」算, 与 OKX 面板 uplRatio 同源。
    # 开关为 0 时旧价格口径逐位不变; 杠杆优先用「名义/真实保证金」反算(不受 Position.Leverage 记录错误影响)。
    ('risk TRAIL_MARGIN_MODE([2026-12-04] 1=保证金口径 0=旧价格口径)', '1', 'json', 'config.json', 'risk.TRAIL_MARGIN_MODE=1'),
    ('risk TRAIL_ARM_MARGIN_PCT(保证金收益率达 40% 武装 = 4x 下价格 10%; 3年1m skip=5 干净口径: arm10 每笔+1.532%/期末183252/最低295.3/PF1.58 vs arm4 +0.734%/46781/354.8/PF1.39; 实盘窗口 11-19~12-01 arm10 -18.4% vs arm4 -29.3%; 2026-12-04 由 16 改回 40)', '40', 'json', 'config.json', 'risk.TRAIL_ARM_MARGIN_PCT=40'),
    ('risk TRAIL_GAP_MARGIN_PP(峰值保证金收益率回落 2.0pp 平仓 = 4x 下价格 0.5%; 价格 gap 0.4~0.6 为平台差0.01pp)', '2.0', 'json', 'config.json', 'risk.TRAIL_GAP_MARGIN_PP=2.0'),
    # [2026-12-04 冷却重扫 · D 配置] 连亏 2->3 笔 + 同币平仓冷却 30->0 分钟。
    #   口径: 1m / 新仓位公式(实盘同构) / arm4+gap0.5 / HOLD1080 / 按币连亏(实盘无全局 streak) / 5 seeds。
    #   效果: 期末 78,801(现役 68,732, +14.6%) / min_eq 449.0(+10.3%) / MDD -33.85%(好 1.05pp) /
    #         月化 14.37%(+0.42pp) / 亏损月 8->6 / 最差月 -28.0%->-25.5%; 每笔 +0.031pp 在检测下限 0.096pp 内 = 非显著。
    #   ⚠ risk 段的 loss_n / loss_bars 是【死键】(internal/config 注释明写"闸不读"), 真正生效的是这三个 env 名。
    ('risk LOSS_STREAK_N([12-04] 同币连亏 N 笔 -> 该币停 LOSS_STREAK_CD_H 小时; 2->3)', '3', 'json', 'config.json', 'risk.LOSS_STREAK_N=3'),
    ('risk LOSS_STREAK_CD_H([12-04] 连亏拉黑时长, 保持 24 小时)', '24', 'json', 'config.json', 'risk.LOSS_STREAK_CD_H=24'),
    ('risk WIN_REENTRY_CD_MIN([12-04] 盈利平仓后同币冷却分钟; 30->0)', '0', 'json', 'config.json', 'risk.WIN_REENTRY_CD_MIN=0'),
    ('risk LOSS_REENTRY_CD_MIN([12-04] 亏损平仓后同币冷却分钟; 30->0; 连亏 3 笔的 24h 拉黑仍保留)', '0', 'json', 'config.json', 'risk.LOSS_REENTRY_CD_MIN=0'),
    ('保证金口径纯函数核(武装=价格峰值×杠杆>=arm, 回撤=保证金pp)', 'engine/trail.go:trailDecideMargin', 'grep', 'engine/trail.go', r'func trailDecideMargin\('),
    ('保证金口径有效杠杆(名义/真实保证金反算, 退化 Leverage, 兜底1)', 'engine/trail.go:effectiveLeverage', 'grep', 'engine/trail.go', r'func effectiveLeverage\('),
    ('保证金口径开关读取(trailStep 接入点)', 'engine/trail.go:trailMarginCfg', 'grep', 'engine/trail.go', r'func trailMarginCfg\('),
    ('同步回写真实保证金/杠杆(否则 O 记3x实际4x, 门槛错33%)', 'trade/executor.go:existing.Margin', 'grep', 'trade/executor.go', r'existing\.Margin = p\.Margin'),
    ('动态回撤纯函数核(四键任一缺失/非法即退回固定 rel, 旧行为逐位不变)', 'engine/trail.go', 'grep', 'engine/trail.go', r'func relDynPeakWith'),
    ('动态回撤接入点(未配置时原样返回 relGap)', 'engine/trail.go', 'grep', 'engine/trail.go', r'rel := relDynPeak\(peak, relGap\)'),
    ('TRAIL 面板上膛与判定同口径([2026-11-28] arm 7->10 后在途仓携带 7% 时代 TrailArmed=true, 峰值 7.8%<10% 面板却绿色显"上膛"; 展示值改走 trailArmedShownAt 与 trailDecideRel 保护2 同口径, 原始标志另存 trailArmedRaw)', 'engine/trail.go:trailArmedShownAt', 'grep', 'engine/trail.go', r'func trailArmedShownAt\('),
    ('TRAIL 档位上调后旧武装标志失效(峰值<新档则清零, 使跨线时重新打"启动"日志)', 'engine/trail.go:shouldResetArmed', 'grep', 'engine/trail.go', r'func shouldResetArmed\('),
    ('TRAIL 清零同时落盘(否则重启先读回 true, 面板短暂误显上膛)', 'trade/pos_stops.go:ClearTrailArmed', 'grep', 'trade/pos_stops.go', r'func \(e \*Executor\) ClearTrailArmed\('),
    ('API 输出展示值而非原始武装标志', 'engine/engine_api.go', 'grep', 'engine/engine_api.go', r'"trailArmed": trailArmedShown\(p\)'),
    # [2026-11-30 超时口径修复] ROBO 11-28 实证: 落盘 hold=600 被串仓校验误杀退 720 常量,
    # 同仓影子/实盘超时分叉 7.2pp。三钉: 锚点字段/锚点反推/校验基准换锚点。
    ('[11-30 修] pos_stops 带开仓锚点 EntryTs(重写不刷新)', 'trade/pos_stops.go', 'grep', 'trade/pos_stops.go', r'EntryTs int64 `json:"entry_ts,omitempty"`'),
    ('[11-30 修] fills 未就绪用锚点反推开仓时刻(恢复路径)', 'trade/executor.go', 'grep', 'trade/executor.go', r'LoadEntryAnchor\(p\.Symbol\)'),
    ('[11-30 修] 串仓校验基准=anchor() 而非最后写盘时刻', 'trade/pos_stops.go', 'grep', 'trade/pos_stops.go', r'func \(r stopsRec\) anchor\(\) int64'),
    ('[11-30 A3] 超时平仓 reason 带来源分支(策略声明值/回退链)', 'trade/executor.go', 'grep', 'trade/executor.go', r'超时平仓:兜底上限%dmin\(%s\)'),
    ('档位迁移纯函数([11-28] 取本仓档与全局档较大者; 旧配置逐位不变, 全局档上调后在途仓自动跟上)', 'engine/trail.go', 'grep', 'engine/trail.go', r'func trailArmOf'),
    ('trailStep 取档走 trailArmOf(漏=重启恢复仓永远用开仓时旧档, 在途仓用不上新机制)', 'engine/trail.go', 'grep', 'engine/trail.go', r'tArm = trailArmOf\(pos\.TrailArmPct, tArm\)'),
    ('trailArmPctOf 与 trailStep 同源(防面板显示与实盘判断漂移)', 'engine/trail.go', 'grep', 'engine/trail.go', r'return trailArmOf\(posArm, arm\)'),
    ('trailModeTag 动态启用时显示 relDyn(漏=面板/日志仍写 rel30 与实盘漂移, 误导排障)', 'engine/trail.go', 'grep', 'engine/trail.go', r'return fmt\.Sprintf\("relDyn'),
    ('启动日志动态回撤分支(漏=启动日志写死30%与实盘漂移, 验收真值点失真)', 'main.go', 'grep', 'main.go', r'TRAIL 出场=盈利回撤【动态】'),
    ('risk TRAIL_P_SPLIT(11-07 p分层阈值: p<=0.32 算强单(含等号, 对齐回测 ep<=0.32); 强单占43%, 该子集每笔+0.739%->+1.088%; [11-28] 两档同为 7 故暂时失效)', '0.32', 'json', 'config.json', 'risk.TRAIL_P_SPLIT=0.32'),
    ('trailStep 本仓档接线(11-07 p分层; [11-28] 改为取较大者见 trailArmOf; [12-04] 加 !mOn 守卫: 保证金口径下本仓档位是价格口径旧值, 必须忽略)', 'engine/trail.go', 'grep', 'engine/trail.go', r'if !mOn && pos\.TrailArmPct > 0'),
    ('p分层逻辑唯一出处(开仓时定档)', 'trade/trailarm.go', 'grep', 'trade/trailarm.go', r'func TrailArmForScore'),
    ('影子开仓同口径写入档位(漏了=影子无法验证p分层, 同LossExtend坑)', 'trade/shadow.go', 'grep', 'trade/shadow.go', r'TrailArmPct: trailArmPct'),
    ('risk TRAIL_GAP_PCT(10-28 方案A -> 0.1: 回落0.1%即平; 扫参 0.05~0.40 单调, 0.05 仅多5.5%收益但实盘tick级会变成秒平 -> 安全区 0.10~0.15)', '0.1', 'json', 'config.json', 'risk.TRAIL_GAP_PCT=0.1'),
    ('TRAIL Go实现(实盘tick级 lvl 用更新后best=正确; 回测必须用prev口径, 见 docs/parameters.md §8.4)', 'engine/trail.go', 'grep', 'engine/trail.go', r'lvl = newBest'),
    ('[11-28 P1 武装口径统一] trailDecide 武装必须走 trailPeakPct(分母=开仓价), 与面板"最高"/trailDecideRel保护2/1m重放同源; 旧比值口径 (entry/best-1) 差一个分母, 会造出 [9.09%,10%) 的永久翻转带(实测 AT 峰值9.22% 刷 2300+ 条"追踪止损启动 lvl=0"且永不被 TRAIL 平掉)', 'engine/trail.go:武装单一出处', 'grep', 'engine/trail.go', r'newArmed = trailPeakPct\(side, entry, prevBest\) >= armPct'),
    ('[11-28 P1] justArmed 以真身状态跃迁为准(并发调用各拿副本, 用副本算会一条武装打 3-4 条重复日志)', 'engine/trail.go:justArmed去重', 'grep', 'engine/trail.go', r'if !p\.TrailArmed \{\s*justArmed = true'),
    ('[11-19 价源分离] TRAIL 判定吃 trailPx(WS last) 不吃 px(markPx) —— 实盘/影子/回测三方同口径(证据: UVXY 同秒 mark 0.81% vs last 1.25%, 差 0.49%)', 'engine/engine_monitor.go', 'grep', 'engine/engine_monitor.go', r'e\.trailStep\(pos, trailPx\)'),
    ('[11-19 价源分离] 止损穿越判定与浮盈展示仍吃 px(markPx), 对齐 OCO slTriggerPxType=mark', 'engine/engine_monitor.go', 'grep', 'engine/engine_monitor.go', r'pos\.Side == "buy" && px <= pos\.StopLoss'),
    ('[11-19 价源分离] 定时轮接线: 止损传 md.Price(markPx), TRAIL/止盈传 WS last', 'engine/engine_price.go', 'grep', 'engine/engine_price.go', r'e\.checkPositionPriceEx\(&posCopy, md\.Price, trailPx, trailPx\)'),
    ('[11-20/11-29 P3-2] 落盘入口(best 与 armed 无关地写; 旧『仅 armed 后写』实测让 pos_stops 永远缺 trail_best)', 'trade/pos_stops.go', 'grep', 'trade/pos_stops.go', r'func \(e \*Executor\) SaveTrailState'),
    ('[11-20 实盘TRAIL持久化] 读回入口(串仓口径同 LoadPosStopsAt)', 'trade/pos_stops.go', 'grep', 'trade/pos_stops.go', r'func \(e \*Executor\) LoadTrailState'),
    ('[11-20 实盘TRAIL持久化] 恢复仓接线(漏了=重启后 TrailArmed 归零, 该锁的利润锁不住)', 'trade/executor.go', 'grep', 'trade/executor.go', r'TrailBest:\s+trailBest'),
    ('[11-28 P1] LoadTrailState 未武装也带回 best(峰值浮盈是客观事实; 旧实现只要 armed=false 就把 best 丢掉, 实测 AT 重启后 trailBest 0.05179 变 0.05205、峰值 9.22% 缩成 8.76%)', 'trade/pos_stops.go:未武装保留best', 'grep', 'trade/pos_stops.go', r'return r\.TrailBest, r\.TrailArmed, r\.TrailArmPct, true'),
    ('[11-20 实盘TRAIL持久化] SavePosStops 覆盖时继承已武装状态(防 OCO 补挂冲掉)', 'trade/pos_stops.go', 'grep', 'trade/pos_stops.go', r'rec\.TrailBest, rec\.TrailArmed, rec\.TrailArmPct = old\.'),
    ('[11-20/11-29 P3-2] trailStep 落盘接线(armed 透传, 不再恒 true; 节流 0.01%; [12-04] 保证金模式下 saveArm=0 走全局档)', 'engine/trail.go', 'grep', 'engine/trail.go', r'e\.executor\.SaveTrailState\(pos\.Symbol, best, armed, saveArm\)'),
    ('[11-29 P2] 回测预过滤阈值已具名(与 risk.BtcUpPausePct 由 sim_align_test 三向核对)', 'internal/sim/sim.go', 'grep', 'internal/sim/sim.go', r'var btcUpPausePctHard = 2\.0'),
    ('[11-29 P3-2] 峰值两份记录交叉校验(偏离>1pp 告警, 补 pos_stops 丢档看不出来的缺口)', 'engine/trail.go', 'grep', 'engine/trail.go', r'TRAIL峰值交叉校验'),
    ('[11-29 P3-3] TrackExtremes 首值起算(修全程浮亏的单「最高 0.00%」误导)', 'trade/executor.go', 'grep', 'trade/executor.go', r'ExtremesInit'),
    ('[11-20 最高浮盈持久化] 落盘入口(单调, 只更新已有记录)', 'trade/pos_stops.go', 'grep', 'trade/pos_stops.go', r'func \(e \*Executor\) SaveHighestPnl'),
    ('[11-20 最高浮盈持久化] 读回入口', 'trade/pos_stops.go', 'grep', 'trade/pos_stops.go', r'func \(e \*Executor\) LoadHighestPnl'),
    ('[11-20 最高浮盈持久化] 恢复仓接线', 'trade/executor.go', 'grep', 'trade/executor.go', r'highestPnl, highOK := e\.LoadHighestPnl'),
    ('[11-20 最高浮盈持久化] 监控行与 HighestPnl 用 last 口径(priceStr(trailPx))', 'engine/engine_price.go', 'grep', 'engine/engine_price.go', r'priceStr\(posCopy\.EntryPrice\), priceStr\(trailPx\)'),
    ('[11-20 最高浮盈持久化] 创新高节流 0.1pp 才写盘', 'engine/engine_monitor.go', 'grep', 'engine/engine_monitor.go', r'highNew-pos\.HighestPnl >= 0\.1'),
    ('[11-20 偏离闸基准价] 基准取 RefPx(已收盘Close) 不取实时价 —— 旧实现 devPct≈0 零拦截', 'trade/maxdev.go', 'grep', 'trade/maxdev.go', r'func maxDevRefPx'),
    ('[11-20 偏离闸基准价] 不利方向偏离纯函数(有利方向返回负数不误伤)', 'trade/maxdev.go', 'grep', 'trade/maxdev.go', r'func devFromRefPx'),
    ('[11-20 偏离闸基准价] OpenPosition 接线 + MAX_DEV_REF=live 回退开关', 'trade/executor.go', 'grep', 'trade/executor.go', r'maxDevRefPx\(sig\.RefPx, currentPrice, os\.Getenv\("MAX_DEV_REF"\)\)'),
    ('[11-20 峰值持久化] peak 落盘入口(观察/实盘分文件)', 'engine/peak_state.go', 'grep', 'engine/peak_state.go', r'func peakStatePath'),
    ('[11-20 峰值持久化] 启动恢复', 'engine/engine_core.go', 'grep', 'engine/engine_core.go', r'e\.restorePeak\(\)'),
    ('[11-25 峰值衰减] 同步路径写盘入口(节流)', 'engine/engine_api.go', 'grep', 'engine/engine_api.go', r'maybePersistPeak\(peakNew, now\)'),
    ('[11-25 峰值衰减] 落盘调用 savePeakState(peak,now) 取代旧 currentEq,resetAt', 'engine/peak_state.go', 'grep', 'engine/peak_state.go', r'savePeakState\(peak, now\)'),
    ('[11-25 峰值衰减] 衰减纯函数 decayPeak', 'engine/peak_state.go', 'grep', 'engine/peak_state.go', r'func decayPeak'),
    ('[11-25 峰值衰减] 衰减公式与更新入口', 'engine/peak_state.go', 'grep', 'engine/peak_state.go', r'func updatePeak\(peakOld float64'),
    ('[11-25 峰值衰减] 7天硬清空已移除', 'engine/engine_api.go', 'grep', 'engine/engine_api.go', r'NOT:now-resetAt > 7\*86400'),
    # [2026-11-25 观测] 信号 bar 成交额倍数标签: 纯观测(不参与决策), 用来验证「爆量信号是否更肥」
    ('[11-25 观测] 信号成交量倍数纯函数 sigVolBurst', 'engine/engine_util.go', 'grep', 'engine/engine_util.go', r'func \(e \*Engine\) sigVolBurst'),
    ('[11-25 观测] [信号]/[下单成功] 行带 vol 标签', 'engine/engine_scan.go', 'grep', 'engine/engine_scan.go', r'e\.volTag\(c\.sig\.Symbol\)'),
    # [2026-11-25 修] 影子视图显示实盘刹车的 bug: 权益/峰值/applies 三者解耦
    ('[11-25 修] 刹车状态纯函数(权益/峰值/applies 解耦)', 'engine/peak_state.go', 'grep', 'engine/peak_state.go', r'func brakeStatusOf'),
    ('[11-25 修] 影子自己的刹车状态(applies=影子开仓是否真乘刹车)', 'engine/peak_state.go', 'grep', 'engine/peak_state.go', r'func \(e \*Engine\) ShadowBrakeStatus'),
    ('[11-25 修] API shadow 块带 brake(前端影子视图数据源)', 'engine/engine_api.go', 'grep', 'engine/engine_api.go', r'"brake": e\.ShadowBrakeStatus\('),
    # [2026-11-25 修] 影子超时只挂在 REST 路径 → 实盘看门狗锁卡住就永不触发(HYUNDAI 778min 挂着)
    ('[11-25 修] 影子超时第二驱动点(不依赖 CheckNakedPositions 锁)', 'trade/shadow.go', 'grep', 'trade/shadow.go', r'func \(e \*Executor\) ShadowForceCloseTimeout'),
    ('[11-25 修] WS 循环驱动影子超时(SL/TP 之后兜底)', 'engine/engine_price.go', 'grep', 'engine/engine_price.go', r'e\.executor\.ShadowForceCloseTimeout\(\&spCopy, smd\.Price\)'),
    ('risk DD_BRAKE_PCT(11-25 MTM口径: 8% 全期MDD-39.4% vs 12%/7天-46.0%; 期末差异t=1.7不显著)', '8', 'json', 'config.json', 'risk.DD_BRAKE_PCT=8'),
    ('risk DD_BRAKE_DECAY_PER_DAY(11-25 峰值每日衰减: 2%/天 取代7天硬清空, 最长半仓17天)', '0.02', 'json', 'config.json', 'risk.DD_BRAKE_DECAY_PER_DAY=0.02'),
    ('risk DD_BRAKE_SCALE(10-26 回撤刹车缩放=0.5)', '0.5', 'json', 'config.json', 'risk.DD_BRAKE_SCALE=0.5'),
    ('risk DD_BRAKE_RAMP(11-29 渐进释放: 恢复线之上5%过渡带, MTM回撤-54.72%->-51.87%, 期末-0.27%)', '0.05', 'json', 'config.json', 'risk.DD_BRAKE_RAMP=0.05'),
    ('A1 首轮防抖4s复核在岗(11-29: 记账延迟33s->约5s, GRVT 03:23实证; 不得退回等30s周期)', 'trade/executor.go', 'grep', 'trade/executor.go', r'scheduleFollowupSync'),
    ('A1 复核轮必须释放槽位(不释放=后续防抖永不派发)', 'trade/executor.go', 'grep', 'trade/executor.go', r'releaseFollowupSlot'),
    ('A2 coinDayLoss/recentCloses 跨重启持久化(11-29: 原纯内存重启清零)', 'trade/executor.go', 'grep', 'trade/executor.go', r'CoinDayLossDay'),
    ('④名义硬顶在岗(engine_size.go 唯一收口 perTradeRiskGate)', 'engine/engine_size.go', 'grep', 'engine/engine_size.go', r'MAX_NOTIONAL_X_EQUITY'),
    ('⑩杠杆封顶后重夹单仓预算(10-28 P1: 旧实现保证金×1.75突破maxPerPos→4床退化2床)', 'engine/engine_scan.go', 'grep', 'engine/engine_scan.go', r'capLeverageKeepNotionalBudget'),
    ('⑪影子权益同源(10-28 P1: calcPositionSizeFixed 观察模式必须用影子权益, 否则张数被真账户砍26%)', 'engine/engine_size.go', 'grep', 'engine/engine_size.go', r'ShadowEquityOr'),
    ('flex lr_long sl_atr(扫参定案=16)', '16', 'json', 'configs/config.flex.json', 'strategies.lr_long.exec.sl_atr=16'),
    ('flex lr_long sl_cap_pct', '8', 'json', 'configs/config.flex.json', 'strategies.lr_long.exec.sl_cap_pct=8'),
    ('flex lr_long tp_atr(扫参定案=24 反弹落袋)', '24', 'json', 'configs/config.flex.json', 'strategies.lr_long.exec.tp_atr=24'),
    ('flex lr_long hold_min(扫参定案=180)', '180', 'json', 'configs/config.flex.json', 'strategies.lr_long.exec.hold_min=180'),
    ('lr_long 180min超时落地(策略声明值进持仓)', 'trade/executor.go', 'grep', 'trade/executor.go', r'pos\.HoldFixed = true'),
    ('超时解析HoldFixed优先(不吃env360碾压)', 'trade/executor.go', 'grep', 'trade/executor.go', r'if pos\.HoldFixed && pos\.HoldMaxMin > 0'),
    ('lr_long声明值接线(桥→信号)', 'engine/v2_bridge.go', 'grep', 'engine/v2_bridge.go', r'HoldMin:\s+ex\.MaxHoldMin'),
    ('恢复仓超时同口径(多180/空360, 10-21用户拍板)', 'trade/executor.go', 'grep', 'trade/executor.go', r'recoveredHoldMinLong'),
    ('空单TP钳到1%价(TP>100%不吐0, 防trigger死路)', 'trade/executor.go', 'grep', 'trade/executor.go', r'tp < price\*0\.01'),
    ('OCO无TP极远占位双腿(trigger+reduceOnly被OKX拒51205废止)', 'trade/executor.go', 'grep', 'trade/executor.go', r'placeholderTP\(direction'),
    ('补保护trigger死路清零(P0-1反向断言)', 'NOT:PlaceTriggerOrder(', 'grep', 'trade/protect_coverage.go', r'NOT:PlaceTriggerOrder\('),
    ('PlaceTriggerOrder调用点清零(executor反向断言)', 'NOT:PlaceTriggerOrder(', 'grep', 'trade/executor.go', r'NOT:PlaceTriggerOrder\('),
    ('PlaceTriggerOrder硬阻断留档(51205死路)', 'okx/client.go', 'grep', 'okx/client.go', '51205死路禁止调用'),
    ('几何唯一源calcStopsRef(首挂/重试/补保护同源)', 'trade/executor.go', 'grep', 'trade/executor.go', r'calcStopsRef\(fillPrice, refClosed'),
    ('checkOrderResp全行扫描不提前return(P0-3)', 'okx/client.go', 'grep', 'okx/client.go', '先扫完所有行收集结果'),
    ('flex 拉盘禁空阈值(11-07 改回 45: p分层+闸45 组合五关验证 —— 闸45 是 p分层的必要搭档, 单用 p分层 2025段MDD -49.9 顶红线, 加闸45 压回 -34.1; 26段MDD -33->-30 反超现役, 近30天每笔/MDD 双优; 旧11-02 上调80的口径不含 p分层)', '45.0', 'json', 'configs/config.flex.json', 'gates.short_pump_mom24_pct=45.0'),
    ('拉盘禁空闸接线(唯一裁判层risk.Pipeline)', 'internal/risk/gate.go', 'grep', 'internal/risk/gate.go', r'shortPumpMom24Gate\{pct: cfg\.ShortPumpMom24Pct'),
    ('flex 空单时段禁开已解禁(10-23 放开6点档)', '', 'json', 'configs/config.flex.json', 'gates.short_block_hours='),
    ('空单时段闸接线(唯一裁判层risk.Pipeline)', 'internal/risk/gate.go', 'grep', 'internal/risk/gate.go', r'shortHourBlockGate\{spec: cfg\.ShortBlockHours'),
    ('lr_long bandOK 边界(下含上不含)在岗', 'internal/strategies/lr_long/strategy.go', 'grep', 'internal/strategies/lr_long/strategy.go', r'func bandOK\('),
    ('lr_long 复用lr同bar打分(零重复推理)在岗', 'internal/strategies/lr_long/strategy.go', 'grep', 'internal/strategies/lr_long/strategy.go', r'LastP\(ctx\.Symbol, ctx\.NowMs\)'),
    ('X25豁免BTC30d仅限lr_long在岗', 'engine/v2_bridge.go', 'grep', 'engine/v2_bridge.go', r'g1LongBlock\(nowMs, cP, cOK, sigL\.Strategy == "lr_long", isEDL\)'),
    ('X28豁免美股多仅限lr_long在岗', 'internal/risk/gate_basic.go', 'grep', 'internal/risk/gate_basic.go', r'sig\.Strategy == "lr_long"'),
    # [做多追高四闸 2026-10-22] IOST 单币瀑布事故(-8.12%/-36.32U)画像 → 只拦多, 空单零影响
    ('flex 做多追高四闸总开关(long_mom_on)', 'true', 'json', 'configs/config.flex.json', 'gates.long_mom_on=true'),
    ('flex 振幅闸开关(amp_min_on)', 'false', 'json', 'configs/config.flex.json', 'gates.amp_min_on=false'),
    ('flex 振幅闸阈值(amp_min_pct)', '0.9', 'json', 'configs/config.flex.json', 'gates.amp_min_pct=0.9'),
    ('flex 5日涨幅禁多(long_m5d_max_pct)', '100.0', 'json', 'configs/config.flex.json', 'gates.long_m5d_max_pct=100.0'),
    ('flex ATR14禁多(long_atr_max_pct)', '4.0', 'json', 'configs/config.flex.json', 'gates.long_atr_max_pct=4.0'),
    ('flex 24h禁多带下沿(long_m1d_band_lo)', '5.0', 'json', 'configs/config.flex.json', 'gates.long_m1d_band_lo=5.0'),
    ('flex 24h禁多带上沿(long_m1d_band_hi)', '15.0', 'json', 'configs/config.flex.json', 'gates.long_m1d_band_hi=15.0'),
    ('flex 6h涨幅禁多(long_m6h_max_pct)', '3.0', 'json', 'configs/config.flex.json', 'gates.long_m6h_max_pct=3.0'),
    ('做多追高闸接线(唯一裁判层risk.Pipeline)', 'internal/risk/gate.go', 'grep', 'internal/risk/gate.go', r'longMomGate\{on: cfg\.LongMomOn'),
    ('做多追高闸行为测试在岗(Pipeline集成)', 'internal/risk/gate_longmom_test.go', 'grep', 'internal/risk/gate_longmom_test.go', r'TestLongMomGate_PipelineIntegration'),
    # [10-22 P0] 同步未知期 fail-closed: 重启 GetPositions 超时 → 本地仓位表空 → 配额闸失效 → MAGIC 第3个多单
    ('同步未知期拒开新仓(fail-closed防超配额)', 'trade/executor.go', 'grep', 'trade/executor.go', r'同步未知期\(启动对账未完成'),
    ('同步未知期解除汇报(时长+拒开笔数)', 'trade/executor.go', 'grep', 'trade/executor.go', r'\[同步未知期解除\] 持续'),
    ('同步未知期行为测试在岗', 'trade/possync_unknown_test.go', 'grep', 'trade/possync_unknown_test.go', r'TestPosSyncUnknown_RejectOpen'),
    ('pack tp_atr=36(10-07宽出场三工具验证)', '36', 'grep', 'models/model_pack_mtf7b.json', r'"tp_atr": 36\.0'),
    ('IOC入场(逆向选择根治·幂等断路executeEntryOrder唯一路径)', 'ok', 'grep', 'trade/executor.go', r'func \(e \*Executor\) executeEntryOrder'),
    ('IOC tif=ioc下发', 'ok', 'grep', 'okx/client.go', r'body\["timeInForce"\] = tif'),
    ('maker分支默认关', 'ok', 'grep', 'trade/executor.go', r'envFloat\("MAKER_OPEN", 0\)'),
    ('IOC滑点窗存在', 'ok', 'grep', 'trade/executor.go', r'ENTRY_IOC_CAP_PCT'),
    ('[12-06 美股代币全关] 全天禁(23/5 隔夜盘上线前关闭)', 'ok', 'grep', 'configs/config.flex.json', r'"us_open_stock_block": "00:00-24:00"'),
    ('美股币夏令窗全天禁(12-06 起)', 'ok', 'grep', 'configs/config.flex.json', r'"us_open_stock_block_summer": "00:00-24:00"'),
    ('美股币冬令窗全天禁(12-06 起)', 'ok', 'grep', 'configs/config.flex.json', r'"us_open_stock_block_winter": "00:00-24:00"'),
    ('美股币周末全禁', 'ok', 'grep', 'configs/config.flex.json', r'"us_open_stock_block_weekend": "00:00-24:00"'),
    ('灾难闸带拒60-70%(10-19重判: 毒带两臂皆负, 80%+带被误拦)', 'ok', 'grep', 'configs/config.flex.json', r'"stock_panic_breadth_pct": 0.7,\s*"stock_panic_breadth_low_pct": 0.6'),
    ('[11-07 加密夜开] 宵禁全键解除(只解加密侧; 美股币由 us_open_stock_block 全天 关死(12-06 起), 夜拉闸3%保留)', 'ok', 'grep', 'configs/config.flex.json', r'"us_open_block_summer": ""'),
    ('[11-07] 宵禁冬令窗已清空', 'ok', 'grep', 'configs/config.flex.json', r'"us_open_block_winter": ""'),
    ('[11-07] 宵禁周末窗已清空', 'ok', 'grep', 'configs/config.flex.json', r'"us_open_block_weekend": ""'),
    ('pack 金标准保护(BTC条目原样)', 'models/model_pack_mtf7b.json', 'grep', 'models/model_pack_mtf7b.json', r'"b": 0\.26294995'),
    ('币池真源=pack.CoinList接线', 'main.go', 'grep', 'main.go', r'cfg\.Symbols = pack\.CoinList\(\)'),
    ('chase_short门已开(6h>20%禁空)', 'true', 'grep', 'configs/config.flex.json', r'"chase_short_on": true'),
    ('chase_short阈值=25(10-24 重扫最优)', '25', 'grep', 'configs/config.flex.json', r'"chase_short_pct": 25'),
    ('Flex.Gates真键钉死(_on族,防双结构体错配)', 'internal/config/config.go', 'grep', 'internal/config/config.go', r'ChaseShortOn\s+bool\s+`json:"chase_short_on"`'),
    ('做多死锁修复(ceil时跳过p99门)', 'internal/strategies/lgb_long_r12/strategy.go', 'grep', 'internal/strategies/lgb_long_r12/strategy.go', r'if s\.ceil <= 0 \{'),
    ('杠杆mmr自适应封顶在岗', 'trade/executor.go', 'grep', 'trade/executor.go', r'\[杠杆封顶\].*mmr'),
    ('双门槛 effThr 在岗', 'internal/strategies/lr_short/strategy.go', 'grep', 'internal/strategies/lr_short/strategy.go', r'func effThr\('),
    ('U2 空头涨段闸在岗', 'internal/strategies/lr_short/strategy.go', 'grep', 'internal/strategies/lr_short/strategy.go', r'Btc30dOK && ctx\.Btc30dChg > 0'),
    ('U2 pickThr 三态在岗', 'internal/strategies/lr_short/strategy.go', 'grep', 'internal/strategies/lr_short/strategy.go', r'func pickThr\('),
    ('G1 多头三闸在岗', 'engine/v2_bridge.go', 'grep', 'engine/v2_bridge.go', r'func \(b \*V2Bridge\) g1LongBlock\('),
    ('G1 共识闸在岗(E34=0.6)', 'engine/v2_bridge.go', 'grep', 'engine/v2_bridge.go', r'g1ConsensusMin = 0\.6'),
    ('G1 时段闸在岗(21-23禁多)', 'engine/v2_bridge.go', 'grep', 'engine/v2_bridge.go', r'h == 21 \|\| h == 22'),
    ('G1 BTC30d 因果趋势簿在岗', 'engine/btc_trend.go', 'grep', 'engine/btc_trend.go', r'func trendFromDaily\('),
    ('G1 趋势簿接线(主循环)', 'engine/engine_core.go', 'grep', 'engine/engine_core.go', r'e\.refreshBtcTrend\(\)'),
    ('regime 簿 feedRegime 在岗', 'engine/v2_bridge.go', 'grep', 'engine/v2_bridge.go', r'func \(b \*V2Bridge\) feedRegime\('),
    ('regime 喂入 ctx', 'engine/v2_bridge.go', 'grep', 'engine/v2_bridge.go', r'PoolRet24h:\s+b\.poolRegime\(\)'),
    ('flex lr_short sl_atr(10-22放宽:被扫率14%->3%,盈亏比0.81->1.06)', '16', 'json', 'configs/config.flex.json', 'strategies.lr_short.exec.sl_atr=16'),
    ('flex lr_short sl_cap_pct(12-02 老包1m: 14 是峰值 113428, 20 只 105440 → 14)', '14', 'json', 'configs/config.flex.json', 'strategies.lr_short.exec.sl_cap_pct=14'),
    ('PENDING补价hook接线(11-21: 10min扫PENDING_RECONCILE, fills落库延迟兜底)', 'engine.StartPendingBackfillHook', 'grep', 'main.go', r'engine\.StartPendingBackfillHook\(tradeDB'),
    ('平仓当场positions-history补价(openAvgPx锚定,不依赖exit_time)', 'e.reconcileByPosHistory', 'grep', 'trade/executor.go', r'e\.reconcileByPosHistory\(pos\)'),
    ('多单重开冷却4h(代码钉:空单不受影响)', 'trade/executor.go', 'grep', 'trade/executor.go', r'LONG_REENTRY_CD_H\", 4'),
    ('盈利平仓重开冷却30分钟(10-28 对齐回测GAP=6根5m; 旧值3分钟->实盘61%重开间隔<30分钟每笔仅+0.22U)', 'trade/executor.go', 'grep', 'trade/executor.go', r'WIN_REENTRY_CD_MIN\", 30'),
    ('空单亏损重开冷却30分钟(10-28; 旧值15分钟)', 'trade/executor.go', 'grep', 'trade/executor.go', r'LOSS_REENTRY_CD_MIN\", 30'),
    ('平仓冷却统一入口 reentryCooldownMin(防止再被硬编码绕过)', 'trade/executor.go', 'grep', 'trade/executor.go', r'func reentryCooldownMin'),
    ('flex long_crash_on(山寨阴跌闸)', 'true', 'json', 'configs/config.flex.json', 'gates.long_crash_on=true'),
    ('flex long_crash_pct(本币6h跌阈值)', '5.0', 'json', 'configs/config.flex.json', 'gates.long_crash_pct=5.0'),
    ('flex long_btc_calm_pct(BTC6h横盘上限)', '1.0', 'json', 'configs/config.flex.json', 'gates.long_btc_calm_pct=1.0'),
    ('long_crash 只拦多单(空单零影响)', 'internal/risk/gate_basic.go', 'grep', 'internal/risk/gate_basic.go', r'if !g\.on \|\| sig\.Side != contract\.SideBuy'),
    ('long_crash BTC横盘判定(严格小于)', 'internal/risk/gate_basic.go', 'grep', 'internal/risk/gate_basic.go', r'math\.Abs\(ctx\.Btc6hPct\) >= g\.btcCalmPct'),
    ('long_crash 已注册进 Pipeline', 'internal/risk/gate.go', 'grep', 'internal/risk/gate.go', r'longCrashGate\{on: cfg\.LongCrashOn'),
    # ===== [10-22 招二形态闸 longRegimeGate] 形态识别 + 单币日累计禁开(只 lr_long) =====
    ('flex long_regime_on(招二形态闸)', 'True', 'json', 'configs/config.flex.json', 'gates.long_regime_on=true'),
    ('flex long_er_thr(形态阈值)', '0.35', 'json', 'configs/config.flex.json', 'gates.long_er_thr=0.35'),
    ('flex long_day_loss_pct(日亏上限)', '4.0', 'json', 'configs/config.flex.json', 'gates.long_day_loss_pct=4.0'),
    ('long_regime 只拦多单', 'internal/risk/gate_basic.go', 'grep', 'internal/risk/gate_basic.go', r'if !g\.on \|\| sig\.Side != contract\.SideBuy'),
    ('long_regime 只作用于lr_long腿', 'internal/risk/gate_basic.go', 'grep', 'internal/risk/gate_basic.go', r'sig\.Strategy != "lr_long"'),
    ('long_regime ER未知fail-open', 'internal/risk/gate_basic.go', 'grep', 'internal/risk/gate_basic.go', r'if !ctx\.BtcER3OK'),
    ('long_regime 趋势市不启用', 'internal/risk/gate_basic.go', 'grep', 'internal/risk/gate_basic.go', r'if ctx\.BtcER3 > g\.erThr'),
    ('long_regime 已注册进Pipeline', 'internal/risk/gate.go', 'grep', 'internal/risk/gate.go', r'longRegimeGate\{on: cfg\.LongRegimeOn'),
    ('btcERFromDaily 纯函数在岗', 'engine/btc_trend.go', 'grep', 'engine/btc_trend.go', r'func btcERFromDaily'),
    ('btcER3 灌入v2桥', 'engine/btc_trend.go', 'grep', 'engine/btc_trend.go', r'SetBtcER3'),
    ('SymDayLossU 已接线到PortfolioState', 'engine/v2_bridge.go', 'grep', 'engine/v2_bridge.go', r'st\.SymDayLossU = e\.executor\.CoinDayLossU'),
    ('CoinDayLossU 源头在岗', 'trade/executor.go', 'grep', 'trade/executor.go', r'func \(e \*Executor\) CoinDayLossU'),
    ('BTC6h 簿刷新已接主循环', 'engine/engine_core.go', 'grep', 'engine/engine_core.go', r'e\.refreshBtc6h\(\)'),
    ('BTC6h 灌入 v2 桥(SetBtc6h)', 'engine/btc_trend.go', 'grep', 'engine/btc_trend.go', r'e\.v2Bridge\.SetBtc6h\('),
    ('BTC6h 填进 MarketCtx', 'engine/v2_bridge.go', 'grep', 'engine/v2_bridge.go', r'Btc6hPct:        btc6Pct'),
    ('空单镜像已证伪(注释钉, 防后人照抄)', 'internal/risk/gate_basic.go', 'grep', 'internal/risk/gate_basic.go', r'空单侧镜像\*\*已证伪'),
    ('flex lr_short tp_atr(10-24 扫参 72)', '72', 'json', 'configs/config.flex.json', 'strategies.lr_short.exec.tp_atr=72'),
    ('flex lr_short hold_min(12-02 1m双窗口: 720→1080, 3年103515→110874 / 11月250→302 / 600→720→1080单调)', '1080', 'json', 'configs/config.flex.json', 'strategies.lr_short.exec.hold_min=1080'),
    ('恢复仓 hold 常量与策略同口径(18h)', 'trade/executor.go', 'grep', 'trade/executor.go', r'recoveredHoldMinShort = 1080'),
    ('恢复仓 hold 落盘(SaveHoldMin 开仓即写)', 'trade/pos_stops.go', 'grep', 'trade/pos_stops.go', r'func \(e \*Executor\) SaveHoldMin'),
    ('恢复仓 hold 读回(LoadHoldMin, 30min 串仓防线)', 'trade/pos_stops.go', 'grep', 'trade/pos_stops.go', r'func \(e \*Executor\) LoadHoldMin'),
    ('恢复仓 hold 优先读落盘值(缺失才回落常量)', 'trade/executor.go', 'grep', 'trade/executor.go', r'e\.LoadHoldMin\(p\.Symbol, entryTime\)'),
    ('OCO 落盘时写入 hold(persistProtectState 统一出口, 2026-11-20 P1-2; 11-30 起带 EntryTs 锚点)', 'trade/pos_stops.go', 'grep', 'trade/pos_stops.go', r'e\.saveHoldMinEntry\(symbol, e\.holdMaxMinFor\(myPos\), entryTs\)'),
    ('flex 贴顶禁空阈值(short_top_prox_pct, 值+存在性)', '0.01', 'json', 'configs/config.flex.json', 'gates.short_top_prox_pct=0.01'),
    ('flex 日亏熔断阈值(daily_loss_halt_pct, 值+存在性)', '30', 'json', 'configs/config.flex.json', 'gates.daily_loss_halt_pct=30'),
    ('flex 动态空闸开关(short_dyn_on)', 'false', 'json', 'configs/config.flex.json', 'gates.short_dyn_on=false'),
    ('flex 动态空闸收紧上限(short_dyn_cap)', '2', 'json', 'configs/config.flex.json', 'gates.short_dyn_cap=2'),
    ('flex 动态空闸滚动窗(short_dyn_window)', '10', 'json', 'configs/config.flex.json', 'gates.short_dyn_window=10'),
    ('动态空闸接线(唯一裁判层risk.Pipeline)', 'internal/risk/gate.go', 'grep', 'internal/risk/gate.go', r'shortDynCapGate\{on: cfg\.ShortDynOn'),
    ('动态空闸喂点(executor滚动战绩入环)', 'trade/executor.go', 'grep', 'trade/executor.go', r'noteRecentPnlLocked\(pnl\)'),
    ('合并式保护接线(一副全仓,10-15)', 'trade/protect_coverage.go', 'grep', 'trade/protect_coverage.go', r'ProtectMergePlan\('),
    ('flex 多单禁美股闸(long_stock_block, 值+存在性)', 'true', 'json', 'configs/config.flex.json', 'gates.long_stock_block=true'),
    ('多单禁美股闸接线(唯一裁判层risk.Pipeline)', 'internal/risk/gate.go', 'grep', 'internal/risk/gate.go', r'longStockBlockGate\{on: cfg\.LongStockBlock\}'),
    ('多单禁美股闸复用stockTokenSet(禁复制清单)', 'internal/risk/gate_basic.go', 'grep', 'internal/risk/gate_basic.go', r'stockTokenSet\[sym\]'),
    ('flex lgb_long_r12 thr(做多score_floor)', '0.85', 'json', 'configs/config.flex.json', 'strategies.lgb_long_r12.thr=0.85'),
    ('flex lgb_long_r12 thr_hi(做多带上限)', '0.9', 'json', 'configs/config.flex.json', 'strategies.lgb_long_r12.thr_hi=0.9'),
    ('flex lgb_long_r12 sl_atr(回测最优)', '12', 'json', 'configs/config.flex.json', 'strategies.lgb_long_r12.exec.sl_atr=12'),
    ('flex lgb_long_r12 tp_atr(回测最优)', '36', 'json', 'configs/config.flex.json', 'strategies.lgb_long_r12.exec.tp_atr=36'),
    ('flex lgb_long_r12 hold_min(回测最优)', '240', 'json', 'configs/config.flex.json', 'strategies.lgb_long_r12.exec.hold_min=240'),
    # [幂等键基建 2026-10-21] clOrdID 注入 + 按 ID 查实三态(与 trade 层签名契约钉死)
    ('开盘单可注入clOrdID(幂等断路基建)', 'okx/client.go', 'grep', 'okx/client.go', r'func \(c \*Client\) PlaceOrderIOCWithID'),
    ('GetOrderByClOrdID查实三态', 'okx/client.go', 'grep', 'okx/client.go', r'func \(c \*Client\) GetOrderByClOrdID'),
    ('IsDupClOrdID幂等去重分类在岗(51016)', 'okx/client.go', 'grep', 'okx/client.go', r'func IsDupClOrdID\(err error\) bool'),
    # [P2-5b 闸边界 2026-10-21] inHours a==b fail-closed(与 parseHHMMRange 对齐, '0-0' 不放行)
    ('inHours a==b fail-closed(0-0不放行)', 'internal/risk/gate_basic.go', 'grep', 'internal/risk/gate_basic.go', r'if a == b \{\s*return false, false'),
    # [陈旧项入档 2026-10-21] docs/parameters.md §3.1 两条陈旧项说明(只入档, 不改 pack)
    ('docs陈旧项: champion_note tp16/TP12过时以字段12/36为准', 'docs/parameters.md §3.1', 'grep', 'docs/parameters.md', r'champion_note 内文 tp16/TP12 是过时口径'),
    ('docs陈旧项: lgb_long flex↔pack镜像断裂(启用前必须对齐)', 'docs/parameters.md §3.1', 'grep', 'docs/parameters.md', r'镜像断裂'),
]


def json_path_get(d, dotted):
    cur = d
    for part in dotted.split('.'):
        cur = cur[part]
    return cur


def check_registry():
    cache = {}
    for param, expected, kind, target, spec in REGISTRY:
        p = os.path.join(REPO, target)
        if kind == 'grep':
            if spec.startswith('NOT:'):
                ok = not grep_ok(p, spec[4:])
            else:
                ok = grep_ok(p, spec)
            add('PASS' if ok else 'FAIL', 'D registry',
                '%s == %s (%s:%s)' % (param, expected, target, 'grep ' + spec))
        else:
            path, _, want = spec.partition('=')
            if target not in cache:
                cache[target] = load_json(p)
            try:
                got = json_path_get(cache[target], path)
                want_v = (want.lower() == 'true') if isinstance(got, bool) else type(got)(want)  # [10-10修] bool钉子: 原实现拿字符串直接比bool恒假
                ok = (got == want_v)
                shown = repr(got)
            except Exception as e:  # noqa: BLE001
                ok, shown = False, 'ERR %s' % e
            add('PASS' if ok else 'FAIL', 'D registry',
                '%s == %s (实际 %s) [%s]' % (param, expected, shown, target))



# ================================================================ D+. 部署钉值/口径断言

# configs/config.flex.json gates 整段期望值 (逐键断言; 缺键/改值/多余键一律 FAIL)。
FLEX_GATES_EXPECTED = {
    'side_lock': True,
    'conflict_drop': True,
    'session': False,
    'btc_up_pause_short_on': False,
    'btc_up_pause_pct': 2.0,
    'loss_cooldown_on': True,
    'loss_n': 2,
    'loss_bars': 288,
    'vol_gate_k': 0,
    'chase_short_on': True,   # [2026-10-04] 6h>20%禁空(Flex.Gates真键=_on族!), 回测1362→4980x
    'chase_short_pct': 25.0,
    'btc_day_long_on': False,  # [10-06 关闸] 3年对齐口径: 跌日反弹=最大利润源, 门砍掉4/5 (旧判'仅涨日赚钱'=错ATR+牛段窄窗)
    'max_long_pos': 2,
    'us_open_block': '',  # [12-03 撤闸] 1m/老包3621/5seeds/HOLD1080/s1开/全对齐生产: 禁21-23 → 期末158536 最低422.9 MDD-27.0%; 撤闸 → 期末199814 最低446.2 MDD-27.0% (+26%/最低权益+5.5%/MDD持平); 拆开: 单禁21点-15%, 单禁22点-5%; 同轮复核 cap14 vs cap20: 撤闸下 cap14 199814 vs cap20 161198, 维持14; 12-01 上闸依据(5m逐小时21/22负收益+3年-0.5%噪声)在 HOLD 720→1080 后失效 —— 21-22点开的单现在跨夜吃到隔夜段
    'us_open_block_summer': '',  # [11-07 加密夜开] 23-06 宵禁解除(只解加密侧): 夜单+0.65%/笔三年同向/剔尾反转/双配置同号, 12月10胜1平1负; 美股币仍由 us_open_stock_block 关死; 夜拉闸3%保留
    'us_open_block_winter': '',  # [11-07] 同步
    'us_open_block_weekend': '',
    'us_open_stock_block': '00:00-24:00',  # [2026-12-06 美股代币全关] 23/5 隔夜盘(北京 12-07 10:00)上线前关闭: 股票腿实盘无超额(43笔-53.15U/-0.28% vs 加密-0.32%), 新时段模型未见过, 且抢保证金(余额仅够~4仓)
    'us_open_stock_block_summer': '00:00-24:00',   # [12-06 全关] 原 20:00-07:00(07:00-20:00可开); 回滚见 config.flex.json.bak_before_stockoff_1206
    'us_open_stock_block_winter': '00:00-24:00',   # [12-06 全关] 原 20:00-07:00
    'us_open_stock_block_weekend': '00:00-24:00',  # [10-11 判决] 周末美股停开(薄盘口尾部风险>机器薄利)
    'stock_panic_breadth_pct': 0.7,                # [灾难闸 10-19 带拒] 毒带上沿: 只禁(0.6,0.7]带, 两头放行
    'stock_panic_breadth_low_pct': 0.6,           # [灾难闸 10-19 带拒] 毒带下沿(重判表60-70%两臂皆负)
    'night_mom24_hours': '23:00-06:00',
    'night_mom24_pct': 3.0,  # [2026-10-06 美盘开盘闸] 真账7/7天出血, 机器让出仅5%pnl
    'short_top_prox_pct': 0.01,   # [贴顶禁空 2026-10-12] 距24h高点<1%禁空(只拦空; dist>=阈值放行, 含等于)
    'short_pump_mom24_pct': 45.0,  # [11-07 改回45] p分层+闸45 组合: 闸45 修复 p分层 25段MDD(-49.9→-34.1), 26段反超(-33→-30); 11-02 上调80 的单变量口径(阈值单调收益)与 p分层组合不可对读
    'short_block_hours': '',  # [10-23 解禁] C门槛(0.27)回测: 放开6点档 全期+19%/MDD改善27%; 旧0.30口径"-112U"结论作废
    'daily_loss_halt_pct': 30,  # [日亏熔断 2026-10-15 上线] 当日已实现亏损<=-30%×权益 → 多空禁开新仓至次日0点(CST)
    'long_stock_block': True,     # [多单禁美股 2026-10-12] 美股代币禁开多(3年283笔每笔-0.86%合计-242%); 空单零影响
    'short_dyn_on': False,  # [动态空闸 2026-10-15] 已关闭(用户 2026-10-19): 均值刹车对单笔巨亏(TIA-15.67U)过度敏感
    'short_dyn_cap': 2,
    'short_dyn_window': 10,
    # [做多追高四闸 2026-10-22] IOST 事故: 基线 +0.6bp/笔 → 四闸 +10.5bp/笔(早+9.5/晚+13.4), 删单14.5%候选/10%实际
    'long_mom_on': True,
    'amp_min_on': False,
    'amp_min_pct': 0.9,
    'long_m5d_max_pct': 100.0,
    'long_atr_max_pct': 4.0,
    'long_m1d_band_lo': 5.0,
    'long_m1d_band_hi': 15.0,
    'long_m6h_max_pct': 3.0,
    # [山寨阴跌闸 2026-10-22] 本币6h跌>5% 且 |BTC6h|<1% 禁多: 基线+197.2% -> 留5182笔+332.1%,
    #   拦726笔均笔-18.6bp; 两时代同向(早+5.3/晚+10.7). 对照组: 只按本币跌拦=砍赚钱单(+21.3~+74.4bp);
    #   空单镜像已证伪(全部档-15%~-33%, 拦单均笔+231.7bp是空单的饭) -> 只拦多
    'long_crash_on': True,
    'long_crash_pct': 5.0,
    'long_btc_calm_pct': 1.0,
    # [招二形态闸 2026-10-22] 震荡市(BTC日线ER(3日)<=0.35) + 本币当日累计亏损>=4%权益 -> 禁开多(只lr_long)
    #   依据: 同一"单币日累计禁开"规则在趋势市 -22%、震荡市 +209% (两时代反向), 故必须先识别形态。
    #   回测(多单3675笔, 真实成本-10bp): 固定off +785.0%/+21.36bp -> ER3<=0.35+日限4% +892.2%/+25.10bp
    #   早段 +23.24->+26.32 / 晚段 +10.59->+18.15 两时代同向; 阈值邻域 2%~6% 全 +862~+904(平线非尖刺)
    #   空单侧反证: 固定off +2223.8 最好, 任何切换版 -12% 以上 -> 只作用于 lr_long
    'long_regime_on': True,
    'long_er_thr': 0.35,
    'long_day_loss_pct': 4.0,
}


def check_flex_gates():
    """config.flex gates 整段一致性: 每个期望键必须存在且相等, 不允许多余键。"""
    flex = load_json(os.path.join(REPO, 'configs', 'config.flex.json'))
    gates = flex.get('gates', {})
    bad = []
    for k in sorted(FLEX_GATES_EXPECTED):
        want = FLEX_GATES_EXPECTED[k]
        got = gates.get(k, '<缺失>')
        if got != want:
            bad.append('%s 期望=%r 实际=%r' % (k, want, got))
    extra = sorted(set(gates) - set(FLEX_GATES_EXPECTED))
    if extra:
        bad.append('多余键: %s' % extra)
    add('PASS' if not bad else 'FAIL', 'D flex_gates',
        'gates 整段一致 (%d 键)' % len(FLEX_GATES_EXPECTED) if not bad else '; '.join(bad))


def check_cost_consistency():
    """mr_fee 与 cost_bp=21.32 口径一致: 打包回测成本(21.32bp/笔)必须覆盖双边手续费。

    mr_fee=0.0005 是实盘记账费率(5bp/边=OKX taker 0.05%, 双边 10bp), cost_bp 是费率+点差+滑点的
    打包近似 —— 两者口径不同但必须自洽: 2*mr_fee*1e4 <= cost_bp == 21.32。
    """
    cfg = load_json(os.path.join(REPO, 'config.json'))
    pack = load_json(os.path.join(REPO, PACK_FILE))
    fee = cfg.get('mr_fee')
    cost_bp = pack.get('execution', {}).get('cost_bp')
    if fee is None or cost_bp is None:
        add('FAIL', 'D cost_consistency', 'mr_fee=%r 或 cost_bp=%r 缺失' % (fee, cost_bp))
        return
    roundtrip_bp = float(fee) * 2 * 10000
    ok = abs(float(cost_bp) - 21.32) < 1e-9 and roundtrip_bp <= float(cost_bp)
    add('PASS' if ok else 'FAIL', 'D cost_consistency',
        'mr_fee=%.4f(双边 %.2fbp) ≤ cost_bp=%.2fbp(须=21.32 打包口径)'
        % (fee, roundtrip_bp, cost_bp))


# ================================================================ main

def main():
    print('REPO =', REPO)
    check_pools()
    check_stock_classify()
    check_models()
    check_threshold_fields()
    check_registry()
    check_flex_gates()
    check_cost_consistency()

    order = {'FAIL': 0, 'WARN': 1, 'PASS': 2, 'INFO': 3}
    print('\n== 自检结果 ==')
    print('%-4s %-26s %s' % ('状态', '检查项', '明细'))
    for status, cid, detail in sorted(rows, key=lambda r: (order[r[0]], r[1])):
        print('%-4s %-26s %s' % (status, cid, detail))

    n = {s: sum(1 for r in rows if r[0] == s) for s in ('PASS', 'WARN', 'FAIL', 'INFO')}
    verdict = 'FAIL' if n['FAIL'] else ('PASS WITH WARNINGS' if n['WARN'] else 'PASS')
    print('\nOVERALL: %s  (PASS=%d WARN=%d FAIL=%d INFO=%d)'
          % (verdict, n['PASS'], n['WARN'], n['FAIL'], n['INFO']))
    return 1 if n['FAIL'] else 0


if __name__ == '__main__':
    sys.exit(main())
