#!/usr/bin/env python
# -*- coding: utf-8 -*-
"""数据完整性校验 — quant-engine-go-v2-refactor (P2-11)。

  ① E:/quant-cache/okx/5m 与 1H 的 JSON K 线缓存:
      - 时间轴缺口检测 (5m: 相邻 bar 间隔 > 10min 报缺口; 1H: > 120min)
      - 每个文件的覆盖范围 (首/末时间、bar 数)
      - 声明 n_bars 与实际行数一致性
      - 断尾检测: 文件末尾落后目录内最新数据 > 24h 即报 (出过缓存断尾5天没人发现的事故)
  ② E:/quant-cache/exp077_pool_npz/*.npz:
      - 只用 np.load lazy 读 timeline 数组查连续性 (禁止整块载入 — 503MB/个会炸内存)
      - gap 阈值 = max(2×中位间隔, 10min)

用法: python scripts/check_data.py
环境变量: OKX_CACHE_DIR (默认 E:/quant-cache/okx)
          EXP077_NPZ_DIR (默认 E:/quant-cache/exp077_pool_npz)
          CHECK_DATA_OUT (报告完整表输出路径, 默认 $TMPDIR/check_data_report.txt)
"""
import os
import re
import sys
import datetime

import numpy as np

OKX_DIR = os.environ.get('OKX_CACHE_DIR', r'E:\quant-cache\okx')
NPZ_DIR = os.environ.get('EXP077_NPZ_DIR', r'E:\quant-cache\exp077_pool_npz')
OUT = os.environ.get('CHECK_DATA_OUT',
                     os.path.join(os.environ.get('TMPDIR', '.'), 'check_data_report.txt'))

TS_RE = re.compile(rb'\[(\d{13}), ')          # 行首 [ts_ms, '...' , ...]
NBARS_RE = re.compile(rb'"n_bars":\s*(\d+)')

MIN5_MS = 5 * 60 * 1000
HOUR_MS = 60 * 60 * 1000


def fmt_ts(ms):
    return datetime.datetime.fromtimestamp(ms / 1000).strftime('%Y-%m-%d %H:%M')


def load_ts(path):
    """从 K 线 JSON 里只抽数组行首时间戳 (避免整文件 json.load)。"""
    with open(path, 'rb') as f:
        raw = f.read()
    ts = np.fromiter((int(m) for m in TS_RE.findall(raw)), dtype=np.int64)
    m = NBARS_RE.search(raw)
    declared = int(m.group(1)) if m else None
    return ts, declared


def scan_kline_dir(dirpath, gap_thr_ms, label):
    files = sorted(f for f in os.listdir(dirpath) if f.endswith('.json'))
    per_file, gap_rows = [], []
    max_last = None
    for fn in files:
        ts, declared = load_ts(os.path.join(dirpath, fn))
        n = ts.size
        if n == 0:
            gap_rows.append((fn, 'EMPTY', '-', '-', '文件无时间戳'))
            per_file.append((fn, 0, '-', '-', 0, '-', declared))
            continue
        unsorted = int(np.sum(np.diff(ts) < 0))
        dups = int(np.sum(np.diff(ts) == 0))
        d = np.diff(ts)
        gidx = np.where(d > gap_thr_ms)[0]
        max_gap = int(d.max()) if n > 1 else 0
        first, last = int(ts[0]), int(ts[-1])
        per_file.append((fn, n, fmt_ts(first), fmt_ts(last), len(gidx),
                         '%.0fmin' % (max_gap / 60000.0), declared))
        for i in gidx:
            gap_rows.append((fn, fmt_ts(int(ts[i])), fmt_ts(int(ts[i + 1])),
                             '%.0fmin' % (d[i] / 60000.0),
                             '缺口 %.0fmin (>阈值 %.0fmin)' % (d[i] / 60000.0, gap_thr_ms / 60000.0)))
        if unsorted or dups:
            gap_rows.append((fn, '-', '-', '-',
                             '时间轴非严格递增: 逆序=%d 重复=%d' % (unsorted, dups)))
        if declared is not None and declared != n:
            gap_rows.append((fn, '-', '-', '-',
                             'n_bars 声明 %d != 实际 %d (写入中断/截断?)' % (declared, n)))
        if max_last is None or last > max_last:
            max_last = last

    # 断尾检测 (相对: 落后目录内最新; 绝对: 落后当前时间)
    stale = []
    if max_last is not None:
        for row in per_file:
            fn, n, first, last_s = row[0], row[1], row[2], row[3]
            if n == 0:
                continue
            ts_last = datetime.datetime.strptime(last_s, '%Y-%m-%d %H:%M').timestamp() * 1000
            lag_h = (max_last - ts_last) / HOUR_MS
            if lag_h > 24:
                stale.append((fn, last_s, '%.1fh (%.1f天)' % (lag_h, lag_h / 24)))
    now_ms = datetime.datetime.now().timestamp() * 1000
    tail_age_d = (now_ms - max_last) / (24 * HOUR_MS) if max_last else 0
    if tail_age_d > 1:
        gap_rows.append(('[目录级]', fmt_ts(max_last), 'now',
                         '%.1f天' % tail_age_d,
                         '目录最新数据落后当前 %.1f 天 — 全目录断尾风险 (历史上出过断尾5天没人发现的事故)'
                         % tail_age_d))

    lines = []
    lines.append('\n== %s (%d 文件, gap 阈值 %dmin) ==' % (label, len(files), gap_thr_ms // 60000))
    lines.append('%-34s %8s  %-17s %-17s %5s %8s' % ('文件', 'bar数', '覆盖起', '覆盖止', '缺口', '最大间隔'))
    for fn, n, first, last_s, ng, mg, _dec in per_file:
        lines.append('%-34s %8d  %17s %17s %5d %8s' % (fn, n, first, last_s, ng, mg))
    lines.append('-- 缺口/异常 %d 条 --' % len(gap_rows))
    for r in gap_rows:
        lines.append('%-34s %s -> %s  %s  %s' % r)
    lines.append('-- 断尾(落后最新 >24h) %d 个 --' % len(stale))
    for fn, last_s, lag in sorted(stale, key=lambda x: x[2], reverse=True):
        lines.append('%-34s 末尾 %s  落后 %s' % (fn, last_s, lag))

    print('\n'.join(
        lines[:2] +
        ['(覆盖表 %d 行见报告文件)' % len(per_file)] +
        [l for l in lines if l.startswith('--') or ('缺口' in l and '->' in l) or '落后' in l or '非严格' in l or 'n_bars' in l or 'EMPTY' in l][:60]))
    return lines, len(gap_rows), len(stale), len(files)


def scan_npz_dir(dirpath):
    files = sorted(f for f in os.listdir(dirpath) if f.endswith('.npz'))
    lines = ['\n== %s (%d npz, 只 lazy 读 timeline) ==' % (dirpath, len(files))]
    lines.append('%-34s %9s  %-17s %-17s %5s %9s' % ('文件', 'timeline', '覆盖起', '覆盖止', '缺口', '最大间隔'))
    gap_rows = []
    for fn in files:
        path = os.path.join(dirpath, fn)
        try:
            with np.load(path) as z:            # NpzFile: 只解压访问到的成员
                if 'timeline' not in z.files:
                    lines.append('%-34s %9s' % (fn, '无 timeline, 跳过'))
                    continue
                tl = z['timeline']              # lazy: 不触碰 H/L/CL/PV 等大数组
        except Exception as e:  # noqa: BLE001
            gap_rows.append((fn, '-', '-', '-', '无法读取: %s' % e))
            continue
        n = tl.size
        if n < 2:
            lines.append('%-34s %9d  (timeline 过短)' % (fn, n))
            continue
        t = tl.astype(np.int64)
        # 连续去重: 逐行时间戳数据 (每行一个 ts) 先压成时间轴
        keep = np.ones(t.size, dtype=bool)
        keep[1:] = t[1:] != t[:-1]
        t = t[keep]
        n = t.size
        if n < 2:
            lines.append('%-34s %9d  (timeline 过短)' % (fn, n))
            continue
        d = np.diff(t)
        med = float(np.median(d[d > 0])) if np.any(d > 0) else MIN5_MS
        gap_thr = max(2 * med, MIN5_MS)
        bad = int(np.sum(d <= 0))
        ngap = 0
        if bad == 0 or bad <= 10000:
            # 分段处理: 非递增处切段, 缺口只在段内判定 (按币堆叠的多段时间轴属正常结构)
            brk = np.where(d <= 0)[0]
            starts = np.concatenate(([0], brk + 1))
            ends = np.concatenate((brk, [n - 1]))
            for s, e in zip(starts, ends):
                if e - s < 1:
                    continue
                dd = np.diff(t[s:e + 1])
                for i in np.where(dd > gap_thr)[0]:
                    ngap += 1
                    gap_rows.append((fn, fmt_ts(int(t[s + i])), fmt_ts(int(t[s + i + 1])),
                                     '%.0fmin' % (dd[i] / 60000.0),
                                     '缺口 %.0fmin (阈值 %.0fmin, 间隔中位 %.0fmin)'
                                     % (dd[i] / 60000.0, gap_thr / 60000.0, med / 60000.0)))
            nseg = len(starts)
        else:
            # 疑似逐行/多段时间轴, 退化为去重后的全局时间轴判缺口
            tu = np.unique(t)
            dd = np.diff(tu)
            for i in np.where(dd > gap_thr)[0]:
                ngap += 1
                gap_rows.append((fn, fmt_ts(int(tu[i])), fmt_ts(int(tu[i + 1])),
                                 '%.0fmin' % (dd[i] / 60000.0),
                                 '去重时间轴缺口 %.0fmin (阈值 %.0fmin)'
                                 % (dd[i] / 60000.0, gap_thr / 60000.0)))
            nseg = -1
        if bad:
            gap_rows.append((fn, '-', '-', '-',
                             '时间轴非严格递增(去重前 %d 处); 分段数 %s — 按币堆叠/逐行时间戳属正常结构, 已按段内或去重轴判缺口'
                             % (bad, nseg if nseg >= 0 else '>10000')))
        lines.append('%-34s %9d  %17s %17s %5d %9.0fmin'
                     % (fn, n, fmt_ts(int(t[0])), fmt_ts(int(t[-1])),
                        ngap, (d[d > 0].max() / 60000.0) if np.any(d > 0) else 0.0))
    lines.append('-- npz timeline 缺口/异常 %d 条 --' % len(gap_rows))
    for r in gap_rows:
        lines.append('%-34s %s -> %s  %s  %s' % r)
    print('\n'.join(lines[1:2] +
                    ['(逐文件覆盖表见报告文件)'] +
                    ['%s' % (' | '.join(str(x) for x in r)) for r in gap_rows] +
                    ['npz timeline 缺口/异常合计 %d 条' % len(gap_rows)]))
    return lines, len(gap_rows)


def main():
    t0 = datetime.datetime.now()
    report = ['check_data 报告  %s' % t0.strftime('%Y-%m-%d %H:%M:%S'),
              'OKX_CACHE_DIR=%s  EXP077_NPZ_DIR=%s' % (OKX_DIR, NPZ_DIR)]
    total_gaps = total_stale = 0
    for sub, thr, label in (('5m', 2 * MIN5_MS, 'K线缓存 5m'), ('1H', 2 * HOUR_MS, 'K线缓存 1H')):
        d = os.path.join(OKX_DIR, sub)
        if not os.path.isdir(d):
            report.append('目录不存在: %s' % d)
            print('目录不存在: %s' % d)
            continue
        lines, ng, ns, nf = scan_kline_dir(d, thr, label)
        report.extend(lines)
        total_gaps += ng
        total_stale += ns
    lines, ng = scan_npz_dir(NPZ_DIR)
    report.extend(lines)
    total_gaps += ng

    summary = ('\nSUMMARY: K线缺口/异常 %d 条, 断尾文件 %d 个, npz timeline 缺口 %d 条'
               % (total_gaps - ng, total_stale, ng))
    print(summary)
    report.append(summary)
    with open(OUT, 'w', encoding='utf-8') as f:
        f.write('\n'.join(report) + '\n')
    print('完整报告: %s' % OUT)
    return 0


if __name__ == '__main__':
    sys.exit(main())
