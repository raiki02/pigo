"""Summarize an unmodified verbose Go measurement log. Python 3, stdlib only."""
import math
import re
import sys
from collections import Counter, defaultdict
from pathlib import Path
from statistics import median


def check(ok, message):
    if not ok:
        raise SystemExit(message)


def group(name, *keys):
    rows = [r for r in data[name] if all(r[i] == value for i, value in enumerate(keys, 1))]
    check(sorted(r[0] for r in rows) == list(range(1, 31)), f'incomplete or duplicate rounds: {name} {keys}')
    return list(zip(*rows))


def time_stats(values):
    ordered = sorted(x / 1e6 for x in values)
    return '%.3f/%.3f ms' % (median(ordered), ordered[math.ceil(.95 * len(ordered))-1])


def reduction(before, after):
    return 100 * (1 - after / before)


log = Path(sys.argv[1]).read_text(encoding='utf-8')
check('FAIL' not in log and len(re.findall(r'^ok\s+pigo/', log, re.M)) == 3, 'need a successful three-package run')
data = defaultdict(list)
for line in log.splitlines():
    if ': DATA ' in line:
        name, *fields = line.split(': DATA ', 1)[1].split(',')
        data[name].append(tuple(map(int, fields)))
check({k: len(v) for k, v in data.items()} == dict(source=60, recovery=30, dispatch=120, reports=30, permissions=90, mcp=30, breaker=30), 'unexpected sample counts')
for count in sorted({r[1] for r in data['source']}):
    _, _, raw, budget, micro, raw_sum, budget_sum, micro_sum = group('source', count)
    for label, a, b, c in [('last', raw, budget, micro), ('cumulative', raw_sum, budget_sum, micro_sum)]:
        rates = [reduction(x,y) for x,y in zip(a,c)]
        print(f'{count} reads {label}: bytes={sum(a)}/{sum(b)}/{sum(c)}; pooled reductions={reduction(sum(a),sum(b)):.2f}%/{reduction(sum(a),sum(c)):.2f}%; per-round min/median/max={min(rates):.2f}/{median(rates):.2f}/{max(rates):.2f}%')
_, status, requests, writes = group('recovery')
print('recovery: HTTP', dict(Counter(status)), 'requests', sum(requests), 'write events', sum(writes))
_, baseline, limited, opened = group('breaker')
print(f'breaker: calls={sum(baseline)} -> {sum(limited)}, blocked={sum(opened)}, reduction={reduction(sum(baseline),sum(limited)):.2f}%')
for n in (4, 8):
    for delay in (0, 20):
        _, _, _, serial, parallel = group('dispatch', n, delay)
        factors = [s/p for s, p in zip(serial, parallel)]
        print(f'dispatch {n} x {delay}ms: serial median/p95={time_stats(serial)}, parallel={time_stats(parallel)}, ratio of medians={median(serial)/median(parallel):.2f}x; median paired speedup={median(factors):.2f}x')
_, _, sizes = group('reports')
print('reports: max bytes', max(sizes))
for n in (1, 4, 12):
    _, _, once, session = group('permissions', n)
    print(f'permissions {n} paths: prompts={sum(once)} -> {sum(session)}; reduction={reduction(sum(once),sum(session)):.2f}%')
_, verified, startup = group('mcp')
print('mcp: verified', sum(verified), 'startup median/p95', time_stats(startup))
