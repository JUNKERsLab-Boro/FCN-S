#!/usr/bin/env python3
"""Median [min-max] per condition and variant from netbench.py JSON lines."""
import json, statistics as st, sys
rows = [json.loads(l) for l in open(sys.argv[1])]
def f(g, k):
    v = [r[k] for r in g if r.get(k) is not None]
    return f'{st.median(v):g} [{min(v):g}-{max(v):g}]' if v else '-'
for cond in dict.fromkeys(r['cond'] for r in rows):
    print(f'\n### {cond}\n\n| variant | done | secs | ping p50 ms | ping max ms | wire KiB | cpu s |\n|---|---|---|---|---|---|---|')
    for v in sorted({r['variant'] for r in rows}):
        g = [r for r in rows if r['cond'] == cond and r['variant'] == v]
        for r in g: r['wire_kib'] = round(r['wire_bytes'] / 1024)
        ok = [r for r in g if r['done']]
        print(f"| {v} | {len(ok)}/{len(g)} | {f(ok,'secs')} | {f(ok,'ping_p50')} | {f(ok,'ping_max')} | {f(ok,'wire_kib')} | {f(ok,'cpu_s')} |")
