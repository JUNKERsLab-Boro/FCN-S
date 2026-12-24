#!/usr/bin/env python3
"""Aggregate a wanmc.sh result dir: mcagg.py OUT [summary.jsonl]. Medians over all bots of all reps."""
import json,glob,sys,os,re,collections,difflib,statistics as st
D=sys.argv[1]
def pc(v,q):
    v=sorted(v); return v[min(len(v)-1,int(len(v)*q))] if v else None
def integrity(tee,seq):
    a=json.load(open(tee)); cl=[x for x in json.load(open(seq)) if x[1] not in ('ping','keep_alive')]
    b=[x[0] for x in cl]
    common=sum(m.size for m in difflib.SequenceMatcher(None,a,b,autojunk=False).get_matching_blocks())
    ca,cb=collections.Counter(a),collections.Counter(b)
    miss=sum((ca-cb).values()); extra=sum((cb-ca).values())
    left=cb-ca; names=collections.Counter()
    for h,n in cl:
        if left[h]>0: left[h]-=1; names[n]+=1
    return common==len(a)-miss,miss,extra,names
G=collections.defaultdict(list); V=collections.defaultdict(list); rows=[]
extras=collections.Counter(); order=[0,0]
for f in sorted(glob.glob(f'{D}/*.json')):
    m=re.match(r'(.+)-(normal|outage)-r(\d+)-(\d+)\.json$',os.path.basename(f))
    v,c=m[1],m[2]
    l=[x for x in open(f) if x.startswith('{')]
    d=json.loads(l[-1]) if l else None
    if not d: G[v,c].append(None); continue
    b=f[:-5]
    ok,miss,extra,names=integrity(b+'.tee',b+'.seq'); extras.update(names); order[0]+=ok; order[1]+=1
    k=d['kaTimes']; d['gap']=max((y-x for x,y in zip(k,k[1:])),default=None)
    d.update(miss=miss,extra=extra,orderOk=ok)
    G[v,c].append(d)
    rows.append(dict(id=os.path.basename(b),**{x:y for x,y in d.items() if x not in('chat','kaTimes')},chatP50=pc(d['chat'],.5),chatP95=pc(d['chat'],.95)))
for f in glob.glob(f'{D}/*.vps'):
    m=re.match(r'(.+)-(normal|outage)-r\d+\.vps$',os.path.basename(f))
    t=[x.split() for x in open(f) if re.match(r'(gw|side2?|gate) \d',x)]
    V[m[1],m[2]].append((sum(int(x[1]) for x in t if x[0]!='gate')/1024,sum(int(x[2]) for x in t if x[0]!='gate')/100))
def med(x):
    x=[v for v in x if v is not None]; return st.median(x) if x else float('nan')
print('cond variant n spawned spawn t250 chatP50ms chatP95ms chatLost KAgapMax_med/worst chunks deaths resentChunks ended VPSrssMB VPScpuS')
for (v,c),ds in sorted(G.items(),key=lambda x:(x[0][1],x[0][0])):
    g=[d for d in ds if d]; s=[d for d in g if d.get('spawn') is not None]
    print(c,v,len(ds),len(s),f"{med(d['spawn'] for d in s):.2f}",f"{med(d.get('t250') for d in s):.2f}",
      f"{med(pc(d['chat'],.5) for d in s)*1000:.0f}",f"{med(pc(d['chat'],.95) for d in s)*1000:.0f}",sum(d['chatLost'] for d in g),
      f"{med(d['gap'] for d in s):.1f}/{max((d['gap'] or 0 for d in s),default=0):.1f}",f"{med(d['chunks'] for d in s):.0f}",
      sum(d['events'].get('death_combat_event',0) for d in g),sum(sum(d['chunksPerLife'][1:]) for d in g),
      sum(bool(d.get('ended')) for d in g),f"{med(x[0] for x in V[v,c]):.0f}",f"{med(x[1] for x in V[v,c]):.1f}")
print('order_ok',order,'client-only packets',dict(extras.most_common(10)))
print('missing per bot median/max',med(r['miss'] for r in rows),max(r['miss'] for r in rows))
print('guard tripped',sum('guard.tripped' in open(f).read() for f in glob.glob(f'{D}/*.vps')))
if len(sys.argv)>2: open(sys.argv[2],'w').write(''.join(json.dumps(r)+'\n' for r in rows))
