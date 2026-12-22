#!/usr/bin/env python3
"""Why score(A, base=B) is not 10000 / score(B, base=A). Uses the F9A5 runs."""
import json, sys
from collections import defaultdict
sys.argv = ['score.py', 'tcp-none', 'hybrid-main.jsonl', 'hybrid-slow.jsonl']
src = open('score.py').read().replace('check()\nmain()\n', ''); exec(src)
d = defaultdict(lambda: defaultdict(list))
for f in sys.argv[2:]:
    for l in open(f):
        r = json.loads(l); d[r['variant']][r['cond']].append(r)
t, q = d['tcp-none'], d['quic-none']
for name, cap in (('clipped to [1/3,3]', ratio), ('unclipped', lambda b, v: b / v)):
    a, b = score(t, q, cap), score(q, t, cap)
    print(f"\n{name}: quic|tcp=100 -> {a['total']:.1f}; tcp|quic=100 -> {b['total']:.1f}; 10000/{a['total']:.1f} = {1e4 / a['total']:.1f}")
    for k, w in W.items(): print(f'  {k:9} ratio quic {a[k] / w:.3f}  ratio tcp {b[k] / w:.3f}  product {a[k] / w * b[k] / w:.3f}')
