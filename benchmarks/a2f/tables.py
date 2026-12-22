#!/usr/bin/env python3
"""Raw-data tables: median (min-max) per condition and variant. Usage: tables.py main.jsonl slow.jsonl fair.jsonl"""
import json, statistics as st, sys
from collections import defaultdict
D = defaultdict(list); F = defaultdict(list)
for f in sys.argv[1:]:
    for l in open(f):
        r = json.loads(l); (F if 'against' in r else D)[(r['cond'], r['variant']) + ((r['against'],) if 'against' in r else ())].append(r)
def m(rs, k, s=1, d=1):
    v = [r[k] / s for r in rs]; return f'{st.median(v):.{d}f} ({min(v):.{d}f}-{max(v):.{d}f})'
print('## Raw data: median (min-max)\n')
print('| condition | variant | n | completion s | ping p95 ms | longest stall ms | wire MB | CPU s | peak RSS MB |\n|---|---|---|---|---|---|---|---|---|')
for (c, v), rs in sorted(D.items()):
    print(f"| {c} | {v} | {len(rs)} | {m(rs,'secs',1,2)} | {m(rs,'ping_p95',1,0)} | {m(rs,'stall_ms',1,0)} | {m(rs,'wire_bytes',1e6,2)} | {m(rs,'cpu_s',1,2)} | {m(rs,'hwm_kb',1024,1)} |")
print('\n## Fairness: two flows on one link\n\n| condition | variant | against | n | own s | other s | own ping max ms |\n|---|---|---|---|---|---|---|')
for (c, v, o), rs in sorted(F.items()):
    print(f"| {c} | {v} | {o} | {len(rs)} | {m(rs,'secs')} | {m(rs,'other_secs')} | {m(rs,'ping_max',1,0)} |")
