#!/usr/bin/env python3
"""Relative scores (baseline = 100). Rules fixed before the measurement run.

speed 30 (2 MiB / completion time), latency 25 (ping p95 behind the bulk; stands for Keep Alive and chat),
wan 20 (wire bytes), recovery 15 (longest receive stall in the outage runs), resources 10 (sqrt of CPU x peak RSS).
Per condition ratio = baseline median / variant median (lower is better for all inputs), clipped to [1/3, 3];
conditions are combined by geometric mean with equal weight. A run that did not finish counts as 150 s, 150000 ms.
95% interval: bootstrap over repetitions (1000 resamples). Fairness is reported, not scored.
Usage: score.py baseline run.jsonl [...]"""
import json, math, random, statistics as st, sys
from collections import defaultdict
W = dict(speed=30, latency=25, wan=20, recovery=15, resources=10)
LIMIT = 150

def value(r, k):
    if not r['done']: return dict(secs=LIMIT, ping_p95=LIMIT * 1000, stall_ms=LIMIT * 1000).get(k, r.get(k))
    return r.get(k)
def med(rs, k): return max(st.median(value(r, k) for r in rs), 1e-9)
def geo(v): return math.exp(sum(map(math.log, v)) / len(v))
def ratio(b, v): return min(3, max(1 / 3, b / v))

def score(base, var, cap=ratio):
    conds = sorted(set(base) & set(var))
    normal = [c for c in conds if 'outage' not in c]
    out = [c for c in conds if 'outage' in c]
    item = lambda cs, k: geo([cap(med(base[c], k), med(var[c], k)) for c in cs])
    total = lambda d, k: max(sum(st.median(r[k] for r in d[c]) for c in conds), 0.01)
    s = dict(speed=item(normal, 'secs'), latency=item(normal, 'ping_p95'), wan=item(conds, 'wire_bytes'),
             recovery=item(out, 'stall_ms'),
             resources=cap(1, math.sqrt(total(var, 'cpu_s') / total(base, 'cpu_s') * total(var, 'hwm_kb') / total(base, 'hwm_kb'))))
    s = {k: W[k] * v for k, v in s.items()}
    s['total'] = sum(s.values())
    return s

def main():
    base_name, files = sys.argv[1], sys.argv[2:]
    data = defaultdict(lambda: defaultdict(list))
    for f in files:
        for l in open(f):
            r = json.loads(l)
            if 'against' not in r: data[r['variant']][r['cond']].append(r)
    base = data[base_name]; rng = random.Random(1)
    boot = lambda d: {c: rng.choices(v, k=len(v)) for c, v in d.items()}
    print(f'Baseline {base_name} = 100\n\n| variant | speed /30 | latency /25 | wan /20 | recovery /15 | cpu+mem /10 | total [95% CI] | unclipped total | unfinished runs |\n|---|---|---|---|---|---|---|---|---|')
    for v in sorted(data, key=lambda v: -score(base, data[v])['total']):
        s = score(base, data[v])
        t = sorted(score(boot(base), boot(data[v]))['total'] for _ in range(1000))
        ci = '100 (reference)' if v == base_name else f"{s['total']:.1f} [{t[25]:.1f}-{t[974]:.1f}]"
        n = sum(not r['done'] for c in data[v].values() for r in c)
        print(f"| {v} | {s['speed']:.1f} | {s['latency']:.1f} | {s['wan']:.1f} | {s['recovery']:.1f} | {s['resources']:.1f} | {ci} | {score(base, data[v], lambda b, x: b / x)['total']:.1f} | {n} |")

def check():
    r = dict(done=True, secs=2, ping_p95=10, wire_bytes=100, stall_ms=5, cpu_s=1, hwm_kb=10)
    d = {'a': [r] * 3, 'a-outage3s': [r] * 3}
    assert abs(score(d, d)['total'] - 100) < 1e-9
check()
main()
