#!/usr/bin/env python3
"""agg.py RESULTS.jsonl  ->  Markdown tables: median [lowest-highest] over the repetitions.

A cell with any failure (lost player, damaged or missing data, dead process, error) shows how many runs failed."""
import json,sys
from statistics import median
VS=['raw','rc1','ng-tcp','quic','quic-ctl','mux','mux-ctl']
def failed(r): return bool(r.get('error') or r.get('lost') or r.get('bad') or r.get('firstErr') or r.get('gw_died') or r.get('or_died') or r.get('oversize'))
def get(r,m):
    if m=='wire': return r['wire']/1e6
    if m=='down': return r['down']/1e6
    if m=='cpu': return r['gw_cpu']+r['or_cpu'] if 'gw_cpu' in r else None
    if m=='goodput': return r['bytes']/r['secs']/1e6
    if '.' in m: a,b=m.split('.'); return (r.get(a) or {}).get(b)
    return r.get(m)
METRICS=[('join.n','players in the world before the run ended'),('wire','wire bytes both ways, MB'),('goodput','delivered, MB/s'),('join.p50','join p50, ms'),('ka.p50','Keep Alive p50, ms'),('ka.p95','Keep Alive p95, ms'),('ka.p99','Keep Alive p99, ms'),('chat.p99','chat p99, ms'),('chunk.p50','chunk p50, ms'),('chunk.p99','chunk p99, ms'),('cpu','CPU of gateway and origin, s'),('gw_mb','gateway peak RSS, MiB'),('or_mb','origin peak RSS, MiB'),('jain','fairness (Jain)')]
def f(x): return '-' if x is None else f'{x:.0f}' if abs(x)>=100 else f'{x:.1f}' if abs(x)>=10 else f'{x:.2f}'
def main(path):
    c={}
    for r in map(json.loads,open(path)): c.setdefault((r['cond'],r['players'],r['variant']),[]).append(r)
    conds=list(dict.fromkeys(k[0] for k in sorted(c))); vs=[v for v in VS if any(k[2]==v for k in c)]
    bad=[(k,sum(map(failed,x)),len(x)) for k,x in sorted(c.items()) if any(map(failed,x))]
    print(f'{sum(map(len,c.values()))} runs, {sum(b[1] for b in bad)} failed\n')
    for k,b,n in bad: print(f'- {k[0]}, {k[1]} players, {k[2]}: {b} of {n} failed')
    for m,title in METRICS:
        print(f'\n### {title}\n\n| condition | players | '+' | '.join(vs)+' |\n|'+'---|'*(len(vs)+2))
        for cond in conds:
            for n in sorted({k[1] for k in c if k[0]==cond}):
                cells=[]
                for v in vs:
                    rs=[r for r in c.get((cond,n,v),[]) if not failed(r)]; x=[y for r in rs if (y:=get(r,m)) is not None]
                    cells.append((f(median(x))+(f' [{f(min(x))}-{f(max(x))}]' if len(x)>1 else '') if x else '-')+(f' ({len(rs)} ok)' if len(rs)<3 else ''))
                print(f'| {cond} | {n} | '+' | '.join(cells)+' |')
if __name__=='__main__': main(sys.argv[1])
