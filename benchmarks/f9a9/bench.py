#!/usr/bin/env python3
"""FCN-S transport benchmark on a shaped link between two network namespaces.

  bench.py -o OUT.jsonl [--variants a,b] [--conds a,b] [--players 1,8] [--reps N] [--secs S]
  bench.py --check            verify that every condition does what it says, then exit

Home namespace: world + fcns-origin. VPS namespace: fcns-gateway + players. A veth pair
(or --link lo: everything in one namespace on loopback) joins them. Needs no real root: it
re-executes itself in a user namespace. BIN/{src,ng,rc1} hold the builds. Every run records the
offloads, packets larger than the MTU (must be 0), wire bytes, CPU, peak RSS and CPU throttling.
"""
import argparse,atexit,json,os,random,re,shutil,signal,socket,struct,subprocess,sys,threading,time
BIN=os.environ.get('BIN','/w/bin'); WORK=os.environ.get('WORK','/tmp/f9a9')
H,V='10.9.0.2','10.9.0.1'
# rate Mbit/s, round trip ms, loss % per direction, steps [(seconds, changed settings)]
CONDS={
 'normal':dict(rate=100,rtt=20,loss=0),
 'slow':dict(rate=4,rtt=40,loss=0),
 'latency':dict(rate=50,rtt=200,loss=0),
 'loss1':dict(rate=100,rtt=30,loss=1),
 'loss5':dict(rate=100,rtt=30,loss=5),
 'outage':dict(rate=50,rtt=30,loss=0,steps=[(12,dict(loss=100)),(17,dict())]),
 'soak':dict(rate=50,rtt=30,loss=.3,steps=[(t+d,x) for t in range(600,86400,600) for d,x in((0,dict(loss=100)),(3,dict()))]), # 3 s without link every 10 min
 'fat':dict(rate=1000,rtt=4,loss=0),
 'fatloss':dict(rate=1000,rtt=30,loss=1),
 # faults: kill -9 at 10 s, started again 1 s later; players rejoin on their own (-retry), 'lost' counts the disconnects
 'gwkill':dict(rate=50,rtt=30,loss=0,steps=[(10,dict(act='gw'))]),'orkill':dict(rate=50,rtt=30,loss=0,steps=[(10,dict(act='or'))]),
 'corrupt':dict(rate=50,rtt=30,loss=0,steps=[(10,dict(act='corrupt'))]), # gwkill plus damaged bytes in every 64 KiB of the cache files
 # UDP dropped silently in both directions while TCP works: from before the start, from 10 s on, only until 10 s (use --lives 2)
 'noudp':dict(rate=50,rtt=30,loss=0,noudp=True),'udpcut':dict(rate=50,rtt=30,loss=0,steps=[(10,dict(act='noudp'))]),
 'udpback':dict(rate=50,rtt=30,loss=0,noudp=True,steps=[(10,dict(act='udp'))]),
 'bwdrop':dict(rate=50,rtt=30,loss=0,steps=[(10,dict(rate=3)),(20,dict())]),
}
VARIANTS={
 'raw':None,'rc1':('rc1',{},{}),'ng-tcp':('ng',{},{}),'tcp':('src',{},{}),
 'quic':('src',dict(transport='quic',quic_connections=0,control_stream='false'),{}),
 'quic-ctl':('src',dict(transport='quic',quic_connections=0,control_stream='true'),{}),
 'mux':('src',dict(transport='quic',quic_connections=1,control_stream='false'),{}),
 'mux-ctl':('src',dict(transport='quic',quic_connections=1,control_stream='true'),{}),
 'pool4-ctl':('src',dict(transport='quic',quic_connections=4,control_stream='true'),{}),
 # update order: one end new, the other from RC1 or NextGen
 'mix-gw-rc1':('rc1/src',{},{}),'mix-or-rc1':('src/rc1',dict(max_version=2),{}),'mix-gw-ng':('ng/src',{},{}),'mix-or-ng':('src/ng',{},{}),
 'int':('int',dict(transport='quic'),dict(lineage_dir='/tmp/f9a9/lineage')),'int-tcp':('int',{},dict(lineage_dir='/tmp/f9a9/lineage')),   # with F9E9's persistent bases
 'default':('src',dict(transport='quic'),{}),   # what transport: quic alone gives
 'fallback':('src/ng',dict(transport='quic',quic_connections=0,control_stream='false'),{}),   # the origin knows no QUIC
 'old-quic-ctl':('old',dict(transport='quic',quic_connections=0,control_stream='true'),{}),'old-mux-ctl':('old',dict(transport='quic',quic_connections=1,control_stream='true'),{}),
 'old-quic':('old',dict(transport='quic',quic_connections=0,control_stream='false'),{}),   # an earlier build of ours, for before/after
 'quic-reno':('src',dict(transport='quic',quic_connections=0,control_stream='false',congestion='reno'),dict(congestion='reno')),
 'mux-reno':('src',dict(transport='quic',quic_connections=1,control_stream='false',congestion='reno'),dict(congestion='reno')),
}
def sh(c,ok=False,ns=None):
    p=subprocess.run(['nsenter','-t',str(ns),'-n','sh','-c',c] if ns else ['sh','-c',c],capture_output=True,text=True)
    if p.returncode and not ok: raise SystemExit(f'{c}: {p.stderr}')
    return p.stdout
class Net:
    def __init__(s,link):
        s.link=link
        sh('ip link set lo up; ip link set lo gso_max_size 1500 gso_max_segs 1 2>/dev/null',ok=True)
        if link=='lo':
            s.home=None; s.dev=[(None,'lo')]; sh(f'ip addr add {H}/32 dev lo; ip addr add {V}/32 dev lo; ip link set lo mtu 1500')
        else:
            s.holder=subprocess.Popen(['unshare','-n','sleep','infinity'],stdin=subprocess.DEVNULL,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL); atexit.register(s.holder.kill); time.sleep(.3); s.home=s.holder.pid
            sh(f'ip link add v0 type veth peer name h0; ip link set h0 netns {s.home}; ip addr add {V}/24 dev v0; ip link set v0 up')
            sh(f'ip link set lo up; ip addr add {H}/24 dev h0; ip link set h0 up',ns=s.home)
            s.dev=[(None,'v0'),(s.home,'h0')]
        for ns,d in s.dev:
            sh(f'ip link set {d} gso_max_size 1500 gso_max_segs 1',ns=ns)
            sh(f'for o in tso gso gro tx-udp-segmentation ufo lro sg; do ethtool -K {d} $o off; done; tc qdisc add dev {d} root handle 1: netem',ok=True,ns=ns)
            sh(f'iptables -A OUTPUT -o {d} -m length --length 1501:65535',ns=ns)
    def offloads(s):
        r={}
        for ns,d in s.dev:
            t=sh(f'ethtool -k {d}',ns=ns)
            r[d]=[k for k in('tcp-segmentation-offload','generic-segmentation-offload','generic-receive-offload','tx-udp-segmentation') if re.search(rf'^\s*{k}: on',t,re.M)]
            m=re.search(r'gso_max_size (\d+) gso_max_segs (\d+)',sh(f'ip -d link show {d}',ns=ns)); r[d].append(m and m[0])
        return r
    def shape(s,rate,rtt,loss=0,**_):
        # queue: the delay line plus 100 ms at the line rate
        lim=int(rate*1e6/8/1500*(rtt/2000+.1))+20
        for ns,d in s.dev:
            delay=rtt/2 # on lo both directions share the one device, each packet passes once
            sh(f'tc qdisc change dev {d} root handle 1: netem rate {rate}mbit delay {delay}ms limit {lim}'+(f' loss {loss}%' if loss else ''),ns=ns)
    def udp(s,on):
        for ns,_ in s.dev: sh('iptables -F INPUT'+('' if on else '; iptables -A INPUT -p udp -j DROP'),ns=ns)
    def count(s):
        w=o=dr=0; per=[]
        for ns,d in s.dev:
            q=json.loads(sh(f'tc -s -j qdisc show dev {d}',ns=ns))[0]; w+=q['bytes']; dr+=q['drops']; per.append(q['bytes'])
            o+=int(re.findall(r'^\s*(\d+)\s+\d+.*length',sh('iptables -L OUTPUT -v -x -n',ns=ns),re.M)[0])
        return dict(wire=w,oversize=o,drops=dr,down=per[-1])
    def popen(s,home,cmd,**k):
        return subprocess.Popen((['nsenter','-t',str(s.home),'-n'] if home and s.home else [])+cmd,**k)
UDP='''
import socket,struct,sys,time
s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM); m,a,rate,sec=sys.argv[1],sys.argv[2],float(sys.argv[3]),float(sys.argv[4])
if m=='rx':
    s.setsockopt(socket.SOL_SOCKET,socket.SO_RCVBUF,1<<22); s.bind((a,9999)); s.settimeout(3); n=0; f=l=0; hi=0; own=[]
    try:
        while 1:
            b=s.recv(2000); t=time.time(); f=f or t; l=t; n+=1; q,at=struct.unpack('!Id',b[:12]); hi=max(hi,q+1); own.append(t-at)
    except TimeoutError: pass
    own.sort(); print(n,hi,l-f,own[len(own)//20]*1000 if own else 0)
else:
    t0=time.time(); i=0
    while (t:=time.time()-t0)<sec:
        while i*1228*8<rate*1e6*t: s.sendto(struct.pack('!Id',i,time.time())+b'x'*1188,(a,9999)); i+=1
        time.sleep(.001)
'''
def check(net,conds):
    """Drive UDP through every condition; compare delay, loss and rate with what was asked for."""
    ok=True
    for name in conds:
        c=CONDS[name]
        for st in [{}]+[x[1] for x in c.get('steps',[]) if x[1] and x[1].get('loss')!=100]:
            k={**c,**st}; net.shape(**k); c0=net.count()
            def blast(rate,secs):
                rx=net.popen(False,['python3','-c',UDP,'rx',V,'0','0'],stdout=subprocess.PIPE,text=True); time.sleep(.2)
                net.popen(True,['python3','-c',UDP,'tx',V,str(rate),str(secs)]).wait(); return [float(x) for x in rx.communicate()[0].split()]
            blast(.1,.5) # ARP: what waits for the first answer would count as lost
            n,hi,d,ow=blast(k['rate']*.3,4); loss=100*(1-n/hi)
            n2,_,d2,_=blast(k['rate']*1.5,3); rate=n2*1228*8/d2/1e6
            over=net.count()['oversize']-c0['oversize']
            good=abs(ow-k['rtt']/2)<3+.1*k['rtt'] and abs(loss-k['loss'])<.3+.5*k['loss'] and abs(rate/k['rate']-1)<.1 and over==0
            ok&=good
            print(json.dumps(dict(cond=name,want=dict(rate=k['rate'],oneway=k['rtt']/2,loss=k['loss']),got=dict(rate=round(rate,1),oneway=round(ow,1),loss=round(loss,2)),oversize=over,ok=good)),flush=True)
    print(json.dumps(dict(offloads=net.offloads(),ok=ok))); return ok
def yaml(k,v,ind=2): return ''.join(f'{" "*ind}{a}: {b}\n' for a,b in [(k,v)])
def proc(pid):
    try:
        f=open(f'/proc/{pid}/stat').read().rsplit(')',1)[1].split(); st=open(f'/proc/{pid}/status').read()
        return (int(f[11])+int(f[12]))/100,int(re.search(r'VmHWM:\s+(\d+)',st)[1])/1024,len(os.listdir(f'/proc/{pid}/fd'))
    except Exception: return None
def throttled():
    try: return int(re.search(r'throttled_usec (\d+)',open('/sys/fs/cgroup/cpu.stat').read())[1])/1e6
    except Exception: return None
def wait_port(net,home,addr,port):
    code=f"import socket,sys;s=socket.socket();s.settimeout(1);sys.exit(s.connect_ex(('{addr}',{port})))"
    for _ in range(100):
        if net.popen(home,['python3','-c',code]).wait()==0: return
        time.sleep(.05)
    raise SystemExit(f'nothing listens on {addr}:{port}')
def dump(log):
    f=open(log,'rb'); f.seek(max(0,os.path.getsize(log)-200000)); t=[x for x in f.read().decode(errors='replace').split('\n') if 'stats dump' in x]
    if not t: return {}
    r={}
    for k in('tunnel','runtime'):
        m=re.search(k+r'="((?:[^"\\]|\\.)*)"',t[-1]); r.update(json.loads(json.loads('"'+m[1]+'"')) if m else {})
    return r
def run(net,variant,cond,n,rep,a):
    shutil.rmtree(WORK,ignore_errors=True); os.makedirs(WORK); os.chmod(WORK,0o700)
    k=f'{WORK}/key'; open(k,'w').write(os.urandom(24).hex()); os.chmod(k,0o600)
    c=CONDS[cond]; net.shape(rate=1000,rtt=0); ps=[]; res=dict(cond=cond,variant=variant,players=n,rep=rep,link=net.link)
    env={**os.environ,**({} if a.gso else {'QUIC_GO_DISABLE_GSO':'true'})}
    def start(home,name,cmd): p=net.popen(home,cmd,stdout=open(f'{WORK}/{name}.log','w'),stderr=subprocess.STDOUT,env=env); ps.append(p); return p
    try:
        start(True,'world',[f'{BIN}/src/fcns-loadgen','-listen',f'{H}:25610']+(['-role','server','-areas',str(n),'-chunks',str(a.bulk)] if a.bulk else ['-role','world','-hogs',str(a.hogs)]+a.world.split())); wait_port(net,True,H,25610)
        target=f'{H}:25610'; gw=og=None
        if VARIANTS[variant]:
            b,gk,ok=VARIANTS[variant]; b,_,bo=b.partition('/'); bo=bo or b
            open(f'{WORK}/o.yaml','w').write(f'origin:\n  listen: "{H}:17710"\n  target_addr: "{H}:25610"\n  auth_key_file: "{k}"\n  known_file: "{WORK}/known"\n'+(f'  quic_listen: "{H}:17710"\n' if gk.get('transport') and bo!='ng' or bo=='src' else '')+''.join(f'  {x}: {y}\n' for x,y in ok.items()))
            open(f'{WORK}/g.yaml','w').write(f'gateway:\n  listen: "{V}:25587"\n  origin_addr: "{H}:17710"\n  auth_key_file: "{k}"\n'+''.join(f'  {x}: {y}\n' for x,y in gk.items())+f'cache:\n  dir: "{WORK}/cache"\n  max_bytes: {a.cache}\n  min_free_bytes: 500MiB\n  ram_cache_bytes: 8MiB\n')
            og=start(True,'origin',[f'{BIN}/{bo}/fcns-origin','-c',f'{WORK}/o.yaml']); wait_port(net,True,H,17710)
            gw=start(False,'gateway',[f'{BIN}/{b}/fcns-gateway','-c',f'{WORK}/g.yaml']); wait_port(net,False,V,25587); target=f'{V}:25587'
        net.shape(**c); net.udp(not c.get('noudp')); time.sleep(.2); c0=net.count(); t0=throttled(); cpu0=[proc(p.pid) if p else None for p in(gw,og)]
        pl=net.popen(False,[f'{BIN}/src/fcns-loadgen','-role','players','-connect',target,'-players',str(n),'-secs',str(a.secs),'-lives',str(a.lives),'-stagger','50ms','-hogs',str(a.hogs)]+(['-series',f'{a.o}.series'] if a.series else [])+(['-retry'] if any('act' in x[1] for x in c.get('steps',[])) else []),stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True,env=env)
        if a.bulk:
            pl.kill(); pl.wait(); t=time.time()
            pl=net.popen(False,[f'{BIN}/src/fcns-loadgen','-role','client','-connect',target,'-areas',str(n),'-sessions',str(n),'-parallel',str(n),'-chunks',str(a.bulk)],stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True,env=env)
            out,err=pl.communicate(timeout=120); d=json.loads(out.splitlines()[0]); c1=net.count()
            res.update(mb_s=round(d['Bytes']/d['Seconds']/1e6,1),bad=d['Mismatches'],lost=d['Errors'],p50s=d['P50ms']/1e3,maxs=d['MaxMs']/1e3,throttled_s=round(throttled()-t0,2),cpu=[round(proc(p.pid)[0],2) if p else None for p in(gw,og)],mb=[round(proc(p.pid)[1]) if p else None for p in(gw,og)],oversize=c1['oversize']-c0['oversize'],drops=c1['drops']-c0['drops']); return res
        s0=time.time()
        stop=threading.Event()
        def sample():
            while not stop.wait(30):
                r=dict(t=round(time.time()-s0))
                for name,p in(('gateway',gw),('origin',og)):
                    if p and (x:=proc(p.pid)):
                        r[name]=dict(cpu=x[0],hwm=round(x[1],1),rss=round(int(re.search(r'VmRSS:\s+(\d+)',open(f'/proc/{p.pid}/status').read())[1])/1024,1),fd=x[2]); p.send_signal(signal.SIGUSR1); time.sleep(.3)
                        d=dump(f'{WORK}/{name}.log'); r[name].update({y:d[y] for y in('Goroutines','HeapAlloc','CacheDiskBytes','CacheObjects','Known','Corrupt','Errors','QuicOutages','TcpFallbacks','Wants','DeltaFails') if y in d})
                    elif p: r[name]='died'
                open(f'{a.o}.proc','a').write(json.dumps(r)+'\n')
        if a.series: threading.Thread(target=sample,daemon=True).start()
        for at,st in c.get('steps',[]):
            if at>a.secs-1: break
            time.sleep(max(0,s0+at-time.time()))
            if 'act' not in st: net.shape(**{**c,**st}); continue
            if st['act'] in('udp','noudp'): net.udp(st['act']=='udp'); continue
            if not gw: continue
            p=og if st['act']=='or' else gw; p.kill(); p.wait(); time.sleep(1)
            if st['act']=='corrupt':
                for d,_,fs in os.walk(f'{WORK}/cache'):
                    for x in fs:
                        if (z:=os.path.getsize(f'{d}/{x}'))>65536:
                            with open(f'{d}/{x}','r+b') as f:
                                for o in range(40000,z-16,65536): f.seek(o); old=f.read(16); f.seek(o); f.write(bytes(y^255 for y in old)); res['damaged']=res.get('damaged',0)+1
            if st['act']=='or': og=start(True,'origin',[f'{BIN}/{bo}/fcns-origin','-c',f'{WORK}/o.yaml']); cpu0[1]=(0,)
            else: gw=start(False,'gateway',[f'{BIN}/{b}/fcns-gateway','-c',f'{WORK}/g.yaml']); cpu0[0]=(0,)
        time.sleep(max(0,s0+a.secs-.4-time.time()))
        for name,p in(('gw',gw),('or',og)):
            if p:
                r=proc(p.pid); i=0 if name=='gw' else 1
                if r is None: res[name+'_died']=True; continue
                res[name+'_cpu'],res[name+'_mb'],res[name+'_fd']=round(r[0]-cpu0[i][0],2),round(r[1],1),r[2]; p.send_signal(signal.SIGUSR1)
        stop.set(); out,err=pl.communicate(timeout=60); c1=net.count()
        res.update(json.loads(out.splitlines()[-1]) if out.strip() else dict(error=err[-300:]))
        res.update({x:c1[x]-c0[x] for x in c1}); res['throttled_s']=round(throttled()-t0,2) if t0 is not None else None
        for name in('gateway','origin'):
            if gw:
                d=dump(f'{WORK}/{name}.log'); res[name]={x:d[x] for x in('RefHits','RefMisses','Datas','Deltas','DeltaFails','Wants','PrioWrites','QuicSessions','TcpFallbacks','QuicOutages','Errors','Goroutines','ProcP99us','Corrupt') if x in d}
        return res
    finally:
        for p in reversed(ps): p.kill()   # everything has been read; do not wait for grace periods
        for p in ps:
            try: p.wait(12)
            except subprocess.TimeoutExpired: p.kill()
def main():
    p=argparse.ArgumentParser(); p.add_argument('-o',default='out.jsonl'); p.add_argument('--variants',default='raw,rc1,ng-tcp,quic,quic-ctl,mux'); p.add_argument('--conds',default=','.join(c for c in CONDS if c[:3] not in('fat','soa','gwk','ork','cor','nou','udp')))
    p.add_argument('--players',default='1,2,4,8,16,32'); p.add_argument('--reps',type=int,default=1); p.add_argument('--rep0',type=int,default=0); p.add_argument('--secs',type=float,default=25); p.add_argument('--lives',type=int,default=1)
    p.add_argument('--link',default='veth'); p.add_argument('--check',action='store_true'); p.add_argument('--world',default=''); p.add_argument('--bulk',type=int,default=0,help='chunks per session: pure throughput of cold joins instead of live players'); p.add_argument('--hogs',type=int,default=0); p.add_argument('--cache',default='256MiB'); p.add_argument('--gso',action='store_true'); p.add_argument('--series',action='store_true')
    a=p.parse_args()
    if os.environ.get('F9A9_NS')!='1':
        os.execvpe('unshare',['unshare','-Urnf','--kill-child',sys.executable,os.path.abspath(__file__)]+sys.argv[1:],{**os.environ,'F9A9_NS':'1'})
    net=Net(a.link); conds=a.conds.split(',')
    if a.check: sys.exit(0 if check(net,conds) else 1)
    done=set()
    if os.path.exists(a.o): done={(r['cond'],r['variant'],r['players'],r['rep']) for r in map(json.loads,open(a.o))}
    for rep in range(a.rep0,a.rep0+a.reps):
        cells=[(c,int(n)) for c in conds for n in a.players.split(',')]; random.shuffle(cells)
        for c,n in cells:
            vs=a.variants.split(','); random.shuffle(vs)   # variants of one cell run back to back, in random order
            for v in vs:
                if (c,v,n,rep) in done: continue
                try: r=run(net,v,c,n,rep,a)
                except Exception as e: r=dict(cond=c,variant=v,players=n,rep=rep,error=repr(e)[:300])
                open(a.o,'a').write(json.dumps(r)+'\n'); print(c,v,n,rep,{x:r.get(x) for x in('lost','bad','error','firstErr')},flush=True)
main()
