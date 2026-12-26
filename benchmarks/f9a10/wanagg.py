#!/usr/bin/env python3
"""Markdown table of wan.jsonl: medians [min-max] over the repetitions."""
import collections,json,os,statistics as st,sys
R=[json.loads(l) for l in open(sys.argv[1] if len(sys.argv)>1 else os.path.join(os.path.dirname(os.path.abspath(__file__)),'wan.jsonl'))]
print(f"{len(R)} runs, {sum(r.get('sessions',0) for r in R)} sessions, wrong or missing data in {sum(bool(r.get('bad')) or bool(r.get('error')) for r in R)}, stopped by the guard {sum(r['tripped'] for r in R)}, free memory of the VPS at least {min(r['free_after'] for r in R)} MiB\n")
G=collections.defaultdict(list)
for r in R: G[r['cond'],r['players'],r['variant']].append(r)
def f(x,fn,n=0):
    v=[fn(r) for r in x]; v=[a for a in v if a is not None]
    return '-' if not v else f'{st.median(v):.{n}f}'+(f' [{min(v):.{n}f}-{max(v):.{n}f}]' if len(v)>1 else '')
q=lambda a,b,s=1:lambda r:(r.get(a) or {}).get(b) and r[a][b]/s
print('| condition | players | variant | joined | join p50 ms | Keep Alive p99 ms | chunk p99 ms | away p50 / max s | wire MB | gateway CPU s, MiB | origin CPU s, MiB |\n|'+'---|'*11)
C=['normal','narrow','outage','orkill','gwkill','noudp','udpcut']
for k in sorted(G,key=lambda k:(C.index(k[0]),k[1],k[2]!='raw',k[2]!='ng-tcp')):
    x=G[k]; aw=f"{f(x,q('away','p50',1e3),1)} / {f(x,q('away','max',1e3),1)}" if any(r.get('away') for r in x) else '-'
    print('|',' | '.join([k[0],str(k[1]),k[2],', '.join(str((r['join'] or {}).get('n',0)) for r in x),f(x,q('join','p50')),f(x,q('ka','p99')),f(x,q('chunk','p99')),aw,f(x,lambda r:r.get('wire') and r['wire']/1e6,1),f"{f(x,lambda r:r.get('gw_cpu'),1)}, {f(x,lambda r:r.get('gw_mb'))}",f"{f(x,lambda r:r.get('or_cpu'),1)}, {f(x,lambda r:r.get('or_mb'))}"]),'|')
