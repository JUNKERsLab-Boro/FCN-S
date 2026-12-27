import json,os,statistics as st,collections
for f in('ab','storm','compat'):
    G=collections.defaultdict(list)
    try: R=[json.loads(l) for l in open(os.path.join(os.path.dirname(os.path.abspath(__file__)),f'lab-{f}.jsonl'))]
    except FileNotFoundError: continue
    for r in R: G[r['cond'],r['players'],r['variant']].append(r)
    print('==',f,len(R),'bad',sum(bool(r.get('bad')) or bool(r.get('error')) for r in R))
    for k in sorted(G):
        x=G[k]; g=lambda fn:(lambda v:f'{st.median(v):.0f}[{min(v):.0f}-{max(v):.0f}]' if v else '-')([fn(r) for r in x if fn(r) is not None])
        d=lambda a,b:lambda r:(r.get(a) or {}).get(b)
        print(*k,'n',len(x),'join',g(d('join','p50')),'ka99',g(d('ka','p99')),'chunk99',g(d('chunk','p99')),'away50',g(d('away','p50')),'awaymax',g(d('away','max')),'cpu',g(lambda r:10*((r.get('gw_cpu') or 0)+(r.get('or_cpu') or 0))),'mb',g(lambda r:r.get('gw_mb')),g(lambda r:r.get('or_mb')),'wireMB',g(lambda r:r['wire']/1e6),'lost',[r['lost'] for r in x],'tcp',[(r.get('gateway') or {}).get('TcpFallbacks') for r in x],'joined',[r['join']['n'] for r in x])
