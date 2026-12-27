#!/usr/bin/env python3
"""Judge a soak: soakcheck.py OUT.jsonl CACHE_LIMIT_MIB PLAYERS HOURS. Fails if anybody was ever offline, a process died, or something grew."""
import json,sys
def judge(res,ser,proc,cap,players,hours,warm=1800):
    e=[]
    if res['lost'] or res['bad'] or res.get('error'): e.append(f"lost {res['lost']} bad {res['bad']} {res.get('error')} {res.get('firstErr')}")
    if res['secs']<hours*3600: e.append(f"only {res['secs']} s")
    off=[x['t'] for x in ser if x['online']<players and 10<x['t']<res['secs']-5]
    if off: e.append(f'{len(off)} s with somebody offline, first at {off[0]}')
    if len(ser)<.98*res['secs']: e.append(f'{len(ser)} samples for {res["secs"]} s')
    r={}
    for n in('gateway','origin'):
        x=[(p['t'],p[n]) for p in proc]
        if any(not isinstance(v,dict) for _,v in x): e.append(f'{n} died'); continue
        x=[(t,v) for t,v in x if t>=warm]
        if len(x)<20: e.append(f'{n}: too few samples'); continue
        q=len(x)//4; mean=lambda s,k:sum(v[k] for _,v in s)/len(s)
        for k,slack in(('rss',8),('fd',3),('Goroutines',5)):
            if any(k not in v for _,v in x): e.append(f'{n} {k}: not recorded'); continue
            a,b=mean(x[:q],k),mean(x[-q:],k); r[f'{n}.{k}']=(round(a,1),round(b,1),max(v[k] for _,v in x))
            if b>a*1.1+slack: e.append(f'{n} {k} grew {a:.1f} -> {b:.1f}')
        r[f'{n}.cpu%']=round(100*(x[-1][1]['cpu']-x[0][1]['cpu'])/(x[-1][0]-x[0][0]),2)
        for k in('Corrupt','DeltaFails'):
            if x[-1][1].get(k): e.append(f'{n} {k} {x[-1][1][k]}')
        for k in('QuicOutages','TcpFallbacks','Wants'): 
            if k in x[-1][1]: r[f'{n}.{k}']=x[-1][1][k]
        c=[v['CacheDiskBytes']/2**20 for _,v in x if 'CacheDiskBytes' in v]
        if n=='gateway':
            r['cacheMiB']=round(max(c),1) if c else None
            if not c or max(c)>cap: e.append(f'cache {max(c) if c else None} MiB, limit {cap}')
    return e,r
def selftest():
    P=lambda g:[dict(t=t,gateway=dict(cpu=t/50,rss=30+g*t/3600,fd=12,Goroutines=40,CacheDiskBytes=2**24),origin=dict(cpu=t/50,rss=40,fd=12,Goroutines=40)) for t in range(30,14400,30)]
    S=[dict(t=t,online=8) for t in range(1,14401)]; R=dict(lost=0,bad={},secs=14400)
    assert judge(R,S,P(0),16,8,4)[0]==[]
    assert judge(R,S,P(20),16,8,4)[0] and judge({**R,'lost':1},S,P(0),16,8,4)[0] and judge(R,S,P(0),15,8,4)[0]
    assert judge(R,S[:5000]+[dict(t=5001,online=7)]+S[5001:],P(0),16,8,4)[0]
    assert judge(R,S,P(0)[:200]+[dict(t=6030,gateway='died',origin='died')],16,8,4)[0]
if __name__=='__main__':
    selftest(); o,cap,n,h=sys.argv[1],float(sys.argv[2]),int(sys.argv[3]),float(sys.argv[4]); L=lambda f:[json.loads(x) for x in open(f)]
    e,r=judge(L(o)[-1],L(o+'.series'),L(o+'.proc'),cap,n,h)
    print(json.dumps(dict(ok=not e,problems=e,**r),indent=1)); sys.exit(bool(e))
