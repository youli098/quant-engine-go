# -*- coding: utf-8 -*-
"""stats.py 构造数据单测。

运行: python -m pytest scripts/backtest/tests -q   (或 python scripts/backtest/tests/test_stats.py)
"""
import os
import sys

import numpy as np
import pytest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
import stats  # noqa: E402


# ---------------------------------------------------------------- 基础口径

def test_net_pnl_and_pf_match_bt_convention():
    pnls = [2.0, 2.0, -1.0, -1.0] * 25
    assert stats.net_pnl(pnls, cost=0.0) == pytest.approx(50.0)    # 100 毛赢 - 50 毛亏
    assert stats.profit_factor(pnls, cost=0.0) == pytest.approx(2.0)
    # cost 只平移每笔: net 减 n*cost
    assert stats.net_pnl(pnls, cost=0.2132) == pytest.approx(50.0 - 100 * 0.2132)


def test_pf_inf_when_no_losers_and_empty_raises():
    assert stats.profit_factor([1.0, 2.0], cost=0.0) == float('inf')
    with pytest.raises(ValueError):
        stats.net_pnl([])
    with pytest.raises(ValueError):
        stats.bootstrap_ci([])


# ---------------------------------------------------------------- bootstrap

def test_bootstrap_net_constant_is_degenerate():
    out = stats.bootstrap_ci([1.0] * 50, stat='net', cost=0.1,
                             n_boot=2000, seed=42)
    assert out['point'] == pytest.approx(45.0)      # 50*(1.0-0.1)
    assert out['lo'] == pytest.approx(45.0)
    assert out['hi'] == pytest.approx(45.0)
    assert out['n'] == 50 and out['n_boot'] == 2000


def test_bootstrap_pf_point_and_ci_brackets_truth():
    pnls = [2.0, 2.0, -1.0, -1.0] * 25               # 真实 PF = 2.0
    out = stats.bootstrap_ci(pnls, stat='pf', cost=0.0,
                             n_boot=5000, seed=7)
    assert out['point'] == pytest.approx(2.0)
    assert out['lo'] < 2.0 < out['hi']
    assert out['n_degenerate'] == 0


def test_bootstrap_seed_reproducible_and_stat_validated():
    pnls = list(np.random.default_rng(1).normal(0, 1, 200))
    a = stats.bootstrap_ci(pnls, stat='net', n_boot=1000, seed=123)
    b = stats.bootstrap_ci(pnls, stat='net', n_boot=1000, seed=123)
    assert a == b
    c = stats.bootstrap_ci(pnls, stat='net', n_boot=1000, seed=124)
    assert (c['lo'], c['hi']) != (a['lo'], a['hi'])
    with pytest.raises(ValueError):
        stats.bootstrap_ci(pnls, stat='sharpe')


# ---------------------------------------------------------------- Bonferroni

def test_bonferroni_exact_values():
    out = stats.bonferroni([0.01, 0.04, 0.03], alpha=0.05)
    assert out['p_adjusted'] == pytest.approx([0.03, 0.12, 0.09])
    assert out['reject'] == [True, False, False]
    assert out['m'] == 3


def test_bonferroni_caps_at_one_and_validates():
    out = stats.bonferroni([0.9, 0.8], alpha=0.05)
    assert out['p_adjusted'] == pytest.approx([1.0, 1.0])
    with pytest.raises(ValueError):
        stats.bonferroni([0.5, 1.2])
    with pytest.raises(ValueError):
        stats.bonferroni([])


# ---------------------------------------------------------------- BH

def test_bh_exact_values_and_input_order_preserved():
    # 0.005/0.0475/0.0517/0.625/0.9, 避开 alpha 边界防浮点毛刺
    out = stats.benjamini_hochberg([0.001, 0.019, 0.031, 0.5, 0.9], alpha=0.05)
    assert out['p_adjusted'] == pytest.approx([0.005, 0.0475, 5 / 3 * 0.031, 0.625, 0.9])
    assert out['reject'] == [True, True, False, False, False]
    # 乱序输入映射回原顺序
    out2 = stats.benjamini_hochberg([0.5, 0.001, 0.9, 0.019, 0.031], alpha=0.05)
    assert out2['p_adjusted'] == pytest.approx([0.625, 0.005, 0.9, 0.0475, 5 / 3 * 0.031])
    assert out2['reject'] == [False, True, False, True, False]


def test_bh_rejections_superset_of_bonferroni():
    p = [0.001, 0.02, 0.03, 0.5, 0.9, 0.2, 0.04, 0.6]
    bh = stats.benjamini_hochberg(p, alpha=0.05)
    bo = stats.bonferroni(p, alpha=0.05)
    for r_b, r_o in zip(bh['reject'], bo['reject']):
        assert not (r_o and not r_b)   # Bonferroni 拒绝的, BH 必拒绝
    assert sum(bh['reject']) >= sum(bo['reject'])


def test_bh_monotone_adjusted_p():
    p = [0.013, 0.002, 0.35, 0.041, 0.008, 0.9]
    adj = stats.benjamini_hochberg(p)['p_adjusted']
    order = np.argsort(p)
    vals = np.asarray(adj)[order]
    assert np.all(np.diff(vals) >= -1e-12)          # 对 p 排序后单调不减


# ---------------------------------------------------------------- permutation test

def test_permutation_identical_arms_give_p_one():
    a = [0.5, -0.2, 1.0, 0.3, -0.7, 0.1] * 20
    out = stats.permutation_test(a, list(a), n_perm=2000, seed=0)
    assert out['observed'] == pytest.approx(0.0)
    assert out['p_value'] == pytest.approx(1.0)


def test_permutation_detects_clear_shift():
    rng = np.random.default_rng(0)
    a = rng.normal(1.0, 1.0, 300)      # 臂 A 均值 +1
    b = rng.normal(0.0, 1.0, 300)
    out = stats.permutation_test(a, b, n_perm=5000, seed=0)
    assert out['observed'] > 0.3
    assert out['p_value'] < 0.001


def test_permutation_null_p_not_extreme_and_symmetric():
    rng = np.random.default_rng(3)
    a = rng.normal(0.0, 1.0, 150)
    b = rng.normal(0.0, 1.0, 150)
    out = stats.permutation_test(a, b, n_perm=5000, seed=3)
    assert 0.0 < out['p_value'] <= 1.0
    assert out['p_value'] > 0.01                     # 同分布不该给出极小 p
    # 交换两臂, p 值应在蒙特卡洛误差内一致, 观测差变号
    out2 = stats.permutation_test(b, a, n_perm=5000, seed=3)
    assert abs(out2['p_value'] - out['p_value']) < 0.02
    assert out2['observed'] == pytest.approx(-out['observed'])


def test_permutation_validates_input():
    with pytest.raises(ValueError):
        stats.permutation_test([1.0], [1.0, 2.0])    # 臂 A 只有 1 笔
    with pytest.raises(ValueError):
        stats.permutation_test([], [1.0, 2.0])


if __name__ == '__main__':
    sys.exit(pytest.main([__file__, '-q']))
