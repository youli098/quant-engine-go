# -*- coding: utf-8 -*-
"""统计严谨化工具 — quant-engine-go-v2-refactor 研究基建 (P1-8)。

三个能力:
  1. bootstrap 置信区间: 净盈亏 / PF, 默认 10000 次重采样, 百分位法。
  2. 多重比较校正: Bonferroni + Benjamini-Hochberg, 输入多臂 p 值列表 (调参窗多臂扫描必用)。
  3. 对照臂显著性检验: 两臂 pnl 序列的 permutation test (双侧, 均值差)。

约定 (与 scripts/backtest/bt_filters2.py 口径一致):
  - pnls 为逐笔毛盈亏 (% 名义, 未计费), cost 为每笔成本 (%), 默认 0.2132 = 21.32bp。
  - 净盈亏 = sum(p) - n*cost; PF = Σ(p-cost | p>cost) / -Σ(p-cost | p<cost)。

用法: import stats / 见 tests/test_stats.py。
"""
import numpy as np

DEFAULT_COST = 0.2132  # 21.32bp, model_pack_mtf7b.json execution.cost_bp


# ---------------------------------------------------------------- 基础口径

def _as_1d(pnls):
    a = np.asarray(pnls, dtype=np.float64).ravel()
    if a.size == 0:
        raise ValueError('pnls 不能为空')
    return a


def net_pnl(pnls, cost=DEFAULT_COST):
    """净盈亏 (% 名义, 费后)。"""
    a = _as_1d(pnls)
    return float(a.sum() - a.size * cost)


def profit_factor(pnls, cost=DEFAULT_COST):
    """费后 PF; 无亏损笔时返回 inf。"""
    a = _as_1d(pnls) - cost
    gp = a[a > 0].sum()
    gn = -a[a < 0].sum()
    return float('inf') if gn == 0 else float(gp / gn)


# ---------------------------------------------------------------- 1. bootstrap

def bootstrap_ci(pnls, stat='net', cost=DEFAULT_COST, n_boot=10000,
                 alpha=0.05, seed=None, chunk=500):
    """Bootstrap 百分位置信区间。

    stat: 'net' (净盈亏) 或 'pf' (费后 PF)。
    返回 dict: {stat, point, lo, hi, alpha, n, n_boot, n_degenerate}
      n_degenerate = PF 口径下 gn=0 (inf) 的重采样次数, 该次不计入分位数。
    """
    if stat not in ('net', 'pf'):
        raise ValueError("stat 必须是 'net' 或 'pf'")
    a = _as_1d(pnls)
    n = a.size
    rng = np.random.default_rng(seed)

    def _stat(x):
        if stat == 'net':
            return x.sum(axis=-1) - x.shape[-1] * cost
        y = x - cost
        gp = np.where(y > 0, y, 0.0).sum(axis=-1)
        gn = -np.where(y < 0, y, 0.0).sum(axis=-1)
        with np.errstate(divide='ignore', invalid='ignore'):
            return np.where(gn > 0, gp / np.where(gn > 0, gn, 1.0), np.inf)

    point = _stat(a[None, :])
    point = float(np.asarray(point).reshape(-1)[0])

    draws = np.empty(n_boot, dtype=np.float64)
    done = 0
    while done < n_boot:
        m = min(chunk, n_boot - done)
        idx = rng.integers(0, n, size=(m, n))
        draws[done:done + m] = _stat(a[idx])
        done += m
    n_degenerate = int(np.sum(~np.isfinite(draws)))
    finite = draws[np.isfinite(draws)]
    if finite.size == 0:
        raise ValueError('所有重采样 PF 均为 inf, 无法给出置信区间')
    lo, hi = np.percentile(finite, [100.0 * alpha / 2.0, 100.0 * (1.0 - alpha / 2.0)])
    return dict(stat=stat, point=point, lo=float(lo), hi=float(hi),
                alpha=alpha, n=n, n_boot=n_boot, n_degenerate=n_degenerate)


# ---------------------------------------------------------------- 2. 多重比较校正

def _check_pvals(pvals):
    p = np.asarray(pvals, dtype=np.float64).ravel()
    if p.size == 0:
        raise ValueError('pvals 不能为空')
    if np.any(~np.isfinite(p)) or np.any(p < 0) or np.any(p > 1):
        raise ValueError('p 值必须在 [0,1] 且有限')
    return p


def bonferroni(pvals, alpha=0.05):
    """Bonferroni 校正: p_adj = min(1, m*p)。返回 {'p_adjusted','reject','alpha','m'}。"""
    p = _check_pvals(pvals)
    m = p.size
    p_adj = np.minimum(1.0, m * p)
    return dict(p_adjusted=p_adj.tolist(), reject=(p_adj <= alpha).tolist(),
                alpha=alpha, m=m)


def benjamini_hochberg(pvals, alpha=0.05):
    """Benjamini-Hochberg step-up (FDR 控制)。

    p_adjusted 为单调化后的 BH 校正值 (step-up 右侧累计最小), 按输入顺序返回。
    """
    p = _check_pvals(pvals)
    m = p.size
    order = np.argsort(p, kind='stable')
    ps = p[order]
    rank = np.arange(1, m + 1, dtype=np.float64)
    adj_sorted = np.minimum.accumulate((m / rank * ps)[::-1])[::-1]
    adj_sorted = np.minimum(1.0, adj_sorted)
    p_adj = np.empty(m, dtype=np.float64)
    p_adj[order] = adj_sorted
    return dict(p_adjusted=p_adj.tolist(), reject=(p_adj <= alpha).tolist(),
                alpha=alpha, m=m)


# ---------------------------------------------------------------- 3. permutation test

def permutation_test(pnl_a, pnl_b, n_perm=10000, seed=None, chunk=500):
    """两臂 pnl 序列 permutation test (双侧, 检验均值差 = 0)。

    H0: 两臂盈亏同分布 (标签可交换)。
    p = (1 + #{|T_perm| >= |T_obs|}) / (1 + n_perm)  — 加一校正, p 恒 > 0。
    返回 {'p_value','observed','n_a','n_b','n_perm'}。
    """
    a = _as_1d(pnl_a)
    b = _as_1d(pnl_b)
    na, nb = a.size, b.size
    if na < 2 or nb < 2:
        raise ValueError('每臂至少 2 笔')
    pooled = np.concatenate([a, b])
    n = na + nb
    observed = float(a.mean() - b.mean())
    rng = np.random.default_rng(seed)
    n_ge = 0
    done = 0
    while done < n_perm:
        m = min(chunk, n_perm - done)
        # 每行是一次随机置换: 取前 na 个为 A 臂, 其余为 B 臂
        keys = rng.random((m, n))
        idx = np.argsort(keys, axis=1, kind='stable')
        sa = pooled[idx[:, :na]].sum(axis=1)
        sb = pooled[idx[:, na:]].sum(axis=1)
        t_perm = sa / na - sb / nb
        n_ge += int(np.sum(np.abs(t_perm) >= abs(observed)))
        done += m
    p_value = (1.0 + n_ge) / (1.0 + n_perm)
    return dict(p_value=float(p_value), observed=observed,
                n_a=na, n_b=nb, n_perm=n_perm)
