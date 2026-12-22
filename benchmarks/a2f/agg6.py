#!/usr/bin/env python3
"""F9A6 summary: medians per condition/variant, failures, and F9A5-formula scores on the F9A5 condition set."""
import json, statistics as st
from collections import defaultdict
src = open('score.py').read().replace('check()\nmain()\n', ''); exec(src)
F9A5 = 'rtt30 rtt30-1mbit rtt400 rtt30-outage3s rtt30-outage10s rtt30-loss13 rtt200-loss13 rtt30-loss20 rtt30-256k'.split()
D = defaultdict(lambda: defaultdict(list))
for f in ('main', 'slow', 'multi', 'sweep', 'extra'):
    for l in open(f'f9a6-{f}.jsonl'):
        r = json.loads(l); D[r['cond']][r['variant']].append(r)
bad = [(c, v, r['rep']) for c in D for v in D[c] for r in D[c][v] if not r['done']]
print('runs', sum(len(x) for c in D.values() for x in c.values()), 'unfinished or hash mismatch', len(bad), bad[:10])
for k in ('secs', 'ping_p95', 'chat_p95', 'stall_ms', 'wire_bytes', 'cpu_s', 'hwm_kb', 'jain'):
    print(f'\n## {k}: median (min-max)')
    vs = list(D['rtt30'])
    print('| condition | ' + ' | '.join(v.replace('-none', '') for v in vs) + ' |\n|' + '---|' * (len(vs) + 1))
    for c in D:
        if k == 'jain' and not c.startswith('multi'): continue
        cells = []
        for v in vs:
            x = [r[k] for r in D[c].get(v, []) if r.get(k) is not None]
            if not x: cells.append(''); continue
            d, m = (1e6, 2) if k == 'wire_bytes' else (1024, 1) if k == 'hwm_kb' else (1, 3 if k == 'jain' else 2 if k in ('secs', 'cpu_s') else 0)
            cells.append(f'{st.median(x)/d:.{m}f} ({min(x)/d:.{m}f}-{max(x)/d:.{m}f})')
        if any(cells): print(f'| {c} | ' + ' | '.join(cells) + ' |')
rng = random.Random(1)
def table(bn):
    by = lambda v: {c: D[c][v] for c in F9A5 if v in D[c]}
    boot = lambda d: {c: rng.choices(x, k=len(x)) for c, x in d.items()}
    base = by(bn)
    print(f'\n## Score, {bn} = 100 (F9A5 formula and conditions)\n| variant | speed | latency | wan | recovery | cpu+mem | total [95% CI] | unclipped |\n|---|---|---|---|---|---|---|---|')
    for v in sorted(D['rtt30'], key=lambda v: -score(base, by(v))['total']):
        s = score(base, by(v)); t = sorted(score(boot(base), boot(by(v)))['total'] for _ in range(1000))
        print(f"| {v} | " + ' | '.join(f'{s[k]:.1f}' for k in W) + f" | {s['total']:.1f} [{t[25]:.1f}-{t[974]:.1f}] | {score(base, by(v), lambda b, x: b / x)['total']:.1f} |")
table('tcp-none'); table('quic-none'); table('quic-none-bbr')
