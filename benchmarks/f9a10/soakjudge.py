#!/usr/bin/env python3
"""Judge a soak.sh run: soakjudge.py DIR PLAYERS SECS. Fails if a bot left or came back, a sample had somebody offline, a process died or grew,
or the running hash of what Paper sent differs from what the player got at any 1000th packet."""
import glob,json,re,sys
def judge(bots,vps,home,sent,got,g,players,secs,warm=1800):
    e=[]; r={}
    if len(bots)!=players or any(b['ended'] or b['life'] or b['secs']<secs-2.5*players for b in bots): e.append('players left: '+str([(b['name'],b['life'],round(b['secs']),b['ended']) for b in bots]))
    t0=vps[0][0]; vps,home=[[x for x in y if x[0]-t0<=secs] for y in(vps,home)]  # soak.sh ends the gateway itself at secs+60
    if any(len(x)<6 for x in vps) or any(len(x)<4 for x in home): e.append('a process died'); return e,r
    off=[x[0]-t0 for x in vps if x[5]<players and 30<x[0]-t0<secs-30]
    if off: e.append(f'{len(off)} samples with somebody offline, first at {off[0]} s')
    if len(vps)<.95*secs/15: e.append(f'only {len(vps)} samples')
    for n,s,k in(('gateway',vps,(2,3,4)),('origin',home,(1,2,3))):
        x=[y for y in s if y[0]-t0>=warm]; q=len(x)//4
        for name,c,slack in(('rssKiB',k[0],8192),('fd',k[1],3)):
            a,b=(sum(y[c] for y in z)/q for z in(x[:q],x[-q:])); r[f'{n}.{name}']=(round(a),round(b),max(y[c] for y in s))
            if b>a*1.1+slack: e.append(f'{n} {name} grew {a:.0f} -> {b:.0f}')
        r[n+'.cpu%']=round((x[-1][k[2]]-x[0][k[2]])/(x[-1][0]-x[0][0]),2)
    r['vps free MiB min']=min(x[1] for x in vps)
    first={}
    for s in sent:
        if s: first[s[0]]=s
    r['packets']=0
    for n,s in got.items():
        w=first.get(s[0]) if s else None
        if not w or w[:len(s)]!=s or len(w)-len(s)>2: e.append(f'{n}: {len(s)} links, server {w and len(w)}: differ')
        r['packets']+=1000*len(s)
    if len(got)!=players: e.append(f'{len(got)} chains')
    for k in('Corrupt','DeltaFails','QuicOutages','TcpFallbacks'):
        if g.get(k): e.append(f'gateway {k} {g[k]}')
    r['gateway']={k:g.get(k) for k in('QuicSessions','QuicDials','RefHits','RefMisses','Datas','Deltas','PrioWrites','CacheDiskBytes','Goroutines')}
    lat=sorted(x for b in bots for x in b['chat']); r['chat s p50 p99 max']=[round(lat[int(q*(len(lat)-1))],3) for q in(.5,.99,1)] if lat else None
    r['chat lost']=sum(b['chatLost'] for b in bots); r['ka gap max s']=round(max(b-a for x in bots for a,b in zip(x['kaTimes'],x['kaTimes'][1:])),1)
    r['chunks']=sum(b['chunks'] for b in bots); r['blocks']=sum(b['blocks'] for b in bots); r['GB to players']=round(sum(b['bytes'] for b in bots)/1e9,2)
    return e,r
def selftest():
    B=lambda **k:dict(dict(name='a',life=0,secs=14400,ended='',chat=[.1],chatLost=0,kaTimes=[0,15],chunks=1,blocks=1,bytes=1),**k)
    V=[[t,300,50000,20,t,1] for t in range(0,14400,15)]; H=[[t,50000,20,t] for t in range(0,14400,30)]; C=['a','b','c']
    ok=lambda b=None,v=V,h=H,s=[C],g={'a':C},st={}:not judge(b or [B()],v,h,s,g,st,1,14400)[0]
    assert ok() and ok(s=[C+['d']]) and not ok(b=[B(ended='x')]) and not ok(b=[B(),B(life=1)]) and not ok(s=[['a','x','c']]) and not ok(g={'a':[]})
    assert ok(v=V+[[14461]]) and not ok(v=V[:-1]+[[14390]])
    assert not ok(v=V[:99]+[[99*15,300,50000,20,9,0]]+V[100:]) and not ok(v=V[:99]+[[1]]) and not ok(h=[[t,50000+4*t,20,t] for t in range(0,14400,30)]) and not ok(st={'Corrupt':1})
if __name__=='__main__':
    selftest(); d,n,s=sys.argv[1],int(sys.argv[2]),float(sys.argv[3]); L=lambda f:[[int(y) if y.isdigit() else y for y in x.split()] for x in open(f)]
    died=lambda x:[y if y[-1]!='died' else y[:1] for y in x]
    m=re.search(r'tunnel="((?:[^"\\]|\\.)*)"',[x for x in open(d+'/gateway.log') if 'stats dump' in x][-1]); g=json.loads(json.loads('"'+m[1]+'"'))
    ch=lambda p:{f:open(f).read().split() for f in glob.glob(p)}
    e,r=judge([json.loads(x) for x in open(d+'/bots.out') if x.startswith('{"name"')],died(L(d+'/proc.log')),died(L(d+'/home/proc.log')),list(ch(d+'/home/tee/*.chain').values()),ch(d+'/seq/*.chain'),g,n,s)
    print(json.dumps(dict(ok=not e,problems=e,**r),indent=1)); sys.exit(bool(e))
