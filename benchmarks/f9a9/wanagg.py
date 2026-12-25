#!/usr/bin/env python3
"""One wanmc.sh run -> one JSON line; checks every session's packets against what Paper sent, then deletes the bulky sequences.
wanagg.py OUT ID"""
import json,sys,os,tarfile,collections,re,glob
D,ID=sys.argv[1:3]; b=f'{D}/{ID}'
def pc(v,q): v=sorted(v); return round(v[min(len(v)-1,int(len(v)*q))],3) if v else None
SKIP=('0x2b','0x3b') # Keep Alive (may overtake) and the pacer's Ping
tees=[json.load(tarfile.open(b+'.tee.tar').extractfile(m)) for m in tarfile.open(b+'.tee.tar') if m.name.endswith('.json')]
lives=[json.loads(x) for x in open(b+'.bots')]
def integrity(seq):
    """(in order, missing, not from Paper) up to the last packet that arrived."""
    c=[h+i for h,i in seq if i not in SKIP]
    t=max(tees,key=lambda t:len(set(t)&set(c)),default=[]) # login packets differ per session, so this is its own
    where=collections.defaultdict(collections.deque)
    for i,h in enumerate(t): where[h].append(i)
    at=-1; ok=True; extra=0; got=set()
    for h in c:
        if not where[h]: extra+=1; odd['+'+h[12:]]+=1; continue
        i=where[h].popleft(); ok&=i>at; at=max(at,i); got.add(i)
    lost=[h[12:] for i,h in enumerate(t[:at+1]) if i not in got and h[12:] not in SKIP]
    odd.update('-'+i for i in lost)
    return ok,len(lost),extra
r=dict(id=ID); r['variant'],r['cond'],rep=re.match(r'(.+)-(\w+)-r(\d+)$',ID).groups(); r['rep']=int(rep)
bad=0; miss=[]; extra=[]; odd=collections.Counter() # packet ids that differ: "-" missing, "+" not from Paper
for x in lives:
    f=f"{D}/{x['name']}-{x['life']}.seq"
    seq=json.load(open(f)) or []; os.remove(f)
    if x['spawn'] is None: continue
    ok,m,e=integrity(seq); bad+=not ok; miss.append(m); extra.append(e)
def lifeset(xs):
    s=[x for x in xs if x['spawn'] is not None]; gaps=[max((b-a for a,b in zip(x['kaTimes'],x['kaTimes'][1:])),default=0) for x in s]
    chat=[c for x in s for c in x['chat'] or []]
    return dict(n=len(xs),spawned=len(s),spawn=pc([x['spawn'] for x in s],.5),t100=pc([x['t100'] for x in s if x['t100']],.5),t250=pc([x['t250'] for x in s if x['t250']],.5),
        chunks=sum(x['chunks'] for x in s),blocks=sum(x['blocks'] for x in s),chat50=pc(chat,.5),chat95=pc(chat,.95),chat99=pc(chat,.99),chatmax=pc(chat,1),chatlost=sum(x['chatLost'] for x in s),
        kagap=round(max(gaps,default=0),2),mb=round(sum(x['bytes'] for x in s)/1e6,1),ended=[x['ended'][:80] for x in xs if x['ended']])
r['first']=lifeset([x for x in lives if x['life']==0]); r['later']=lifeset([x for x in lives if x['life']>0])
r.update(orderBad=bad,missing=sum(miss),extraPerLife=max(extra,default=0),odd=dict(odd),sessions=len(miss))
h=open(b+'.home').read(); q=json.loads(h[:h.index('\n')]) if h.startswith('[') else [{}]
r['wireMB']=round(q[0].get('bytes',0)/1e6,2); m=re.search(r'^or (\d+)',h,re.M); r['orMB']=int(m[1])//1024 if m else None
v=open(b+'.vps').read()
for n in('gw','gate'):
    m=re.search(rf'^{n} (\d+) (\d+)',v,re.M); r[n]=[int(m[1])//1024,int(m[2])/100] if m else None # MB, CPU s
r['guard']='guard.tripped' in v
def dump(t):
    m=re.search(r'tunnel="((?:[^"\\]|\\.)*)"',t); return json.loads(json.loads('"'+m[1]+'"')) if m else {}
g=dump(v); r['g']={k:g.get(k) for k in('RefHits','SharedRefs','RefMisses','Datas','Deltas','DeltaFails','Corrupt','Errors','PrioWrites','QuicSessions','TcpFallbacks','QuicOutages') if k in g}
for f in(b+'.tee.tar',b+'.home',b+'.vps'): os.remove(f)
print(json.dumps(r))
