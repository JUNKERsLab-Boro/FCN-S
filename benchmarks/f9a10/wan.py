#!/usr/bin/env python3
"""Synthetic players over the real WAN: fcns-loadgen players and the test gateway on the VPS (loopback only, capped, watched) ->
WireGuard -> origin and fcns-loadgen world in the lab pod. Nothing listens on a public address, nothing of production changes.

wan.py -o OUT.jsonl [--variants raw,ng-tcp,mux-ctl] [--conds ...] [--players 8,16,32] [--reps N]
env: HOME_IP (home end of WireGuard) VPS (ssh target) KEY K (kubectl wrapper) POD; T1/U1/T2: NodePorts of origin TCP, origin UDP, world.
In the pod: /w/st/{ng,src}/ static builds (they are what the VPS gets too), shaping needs NET_ADMIN."""
import argparse,json,os,random,re,subprocess,sys,threading,time
E=os.environ; HOME=E['HOME_IP']; T1,U1,T2=E.get('T1','31815'),E.get('U1','31811'),E.get('T2','31816'); D='~/f9a10-tmp'
SSH=['ssh','-i',E['KEY'],'-o','IdentitiesOnly=yes','-o','BatchMode=yes','-o','ServerAliveInterval=15',E['VPS']]
SHAPE='tc qdisc replace dev eth0 root tbf rate {}mbit burst 32kb latency 100ms'
# seconds, home uplink Mbit/s, faults [(at, what)]
CONDS={'normal':(30,20,[]),'narrow':(30,4,[]),'outage':(40,20,[(12,'down'),(17,'up')]),'orkill':(45,20,[(12,'orkill')]),'gwkill':(45,20,[(12,'gwkill')]),
 'noudp':(30,20,[(-1,'noudp')]),'udpcut':(50,20,[(12,'noudp')])}
V={'raw':None,'ng-tcp':('ng',''),'mux-ctl':('src',f'  transport: quic\n  quic_addr: "{HOME}:{U1}"\n')}
def cap(m,c): return f'systemd-run --user --scope --quiet -p MemoryMax={m}M -p MemorySwapMax=0 -p CPUQuota={c}% --'
def vps(c,**k): return subprocess.run(SSH+[c],capture_output=True,text=True,**k)
def pod(c,**k): return subprocess.run([E['K'],'exec','-i',E['POD'],'--','bash','-c',c],capture_output=True,text=True,**k)
KILL='pkill -9 -x "fcns-origin|fcns-loadgen"; '
def clean(): vps(f'cd {D} 2>/dev/null && for f in *.pid; do [ -f $f ] && kill $(cat $f) 2>/dev/null; done; rm -f {D}/*.pid; true'); pod(KILL+'tc qdisc del dev eth0 root; iptables -F INPUT; true')
def guard():
    r=vps("systemctl is-active fcns-gateway nginx; awk '/MemAvailable/{print int($2/1024)}' /proc/meminfo").stdout.split()
    if r[:2]!=['active','active'] or int(r[2])<170: sys.exit(f'ABORT: VPS guard {r}')
    return int(r[2])
def setup():
    pod('mkdir -p /lab; umask 077; [ -f /lab/key ] || head -c 32 /dev/urandom | base64 > /lab/key'); vps(f'mkdir -p {D} && chmod 700 {D}')
    p1=subprocess.Popen([E['K'],'exec','-i',E['POD'],'--','tar','-C','/w/st','-czf','-','ng/fcns-gateway','src/fcns-gateway','src/fcns-loadgen'],stdout=subprocess.PIPE); subprocess.run(SSH+[f'tar -C {D} -xzf -'],stdin=p1.stdout)
    s=pod('cd /w/st && sha256sum ng/fcns-gateway src/fcns-gateway src/fcns-loadgen').stdout; r=vps(f'cd {D} && sha256sum -c --quiet',input=s)
    if r.returncode: sys.exit('ABORT: transfer '+r.stderr)
    vps(f'umask 077; cat > {D}/key',input=pod('cat /lab/key').stdout)
def gwstart(b,life): return f'nohup {cap(170,60)} timeout {life} ./{b}/fcns-gateway -c gw.yaml >> gateway.log 2>&1 < /dev/null & echo $! > gw.pid; '
def orstart(b): return f'setsid nohup /w/st/{b}/fcns-origin -c /lab/o.yaml >> /lab/origin.log 2>&1 < /dev/null & '
def run(v,c,n,rep):
    secs,rate,steps=CONDS[c]; life=secs+45; clean(); free=guard(); b,extra=V[v] or (None,'')
    q='  quic_listen: "0.0.0.0:17810"\n' if b=='src' else ''
    pod(f'''rm -rf /lab/known /lab/*.log; cat > /lab/o.yaml <<X
origin:
  listen: "0.0.0.0:17810"
  target_addr: "127.0.0.1:25612"
  auth_key_file: "/lab/key"
  known_file: "/lab/known"
{q}X
setsid nohup /w/st/src/fcns-loadgen -role world -listen 0.0.0.0:25612 > /lab/world.log 2>&1 < /dev/null &
{orstart(b) if b else ''}
{SHAPE.format(rate)}; sleep 1''')
    if (-1,'noudp') in steps: pod('iptables -A INPUT -p udp --dport 17810 -j DROP')
    vps(f'''cd {D} && rm -rf cache *.log tripped; umask 077; cat > gw.yaml <<X
gateway:
  listen: "127.0.0.1:25688"
  origin_addr: "{HOME}:{T1}"
  auth_key_file: "$PWD/key"
{extra}cache:
  dir: "$PWD/cache"
  max_bytes: 128MiB
  min_free_bytes: 500MiB
X
{gwstart(b,life) if b else ''}
nohup sh -c 'for i in $(seq {life//3}); do sleep 3; if ! systemctl is-active --quiet fcns-gateway nginx || [ $(awk "/MemAvailable/{{print int(\\$2/1024)}}" /proc/meminfo) -lt 110 ]; then kill $(cat *.pid) 2>/dev/null; echo > tripped; break; fi; done' > /dev/null 2>&1 < /dev/null & echo $! > watch.pid; sleep 1''')
    def faults():
        t=time.time()
        for at,x in steps:
            if at<0: continue
            time.sleep(max(0,t+at-time.time()))
            if x=='down': pod('tc qdisc replace dev eth0 root netem loss 100%')
            elif x=='up': pod(SHAPE.format(rate))
            elif x=='noudp': pod('iptables -A INPUT -p udp --dport 17810 -j DROP')
            elif x=='orkill' and b: pod('pkill -9 -x fcns-origin; sleep 1; '+orstart(b)+'sleep .1')
            elif x=='gwkill' and b: vps(f'cd {D}; pkill -9 -f "^./{b}/fcns-gateway -c gw.yaml"; sleep 1; '+gwstart(b,life)+'sleep .1')
    th=threading.Thread(target=faults); th.start()
    p=vps(f'cd {D}; {cap(64,40)} timeout {secs+20} ./src/fcns-loadgen -role players -connect {"127.0.0.1:25688" if b else f"{HOME}:{T2}"} -players {n} -secs {secs} -stagger 50ms -retry'); th.join()
    r=dict(variant=v,cond=c,players=n,rep=rep,rate=rate,free_before=free); lines=[x for x in p.stdout.splitlines() if x.startswith('{')]
    r.update(json.loads(lines[-1]) if lines else dict(error=(p.stderr or p.stdout)[-300:]))
    w=vps(f'''cd {D}; ls tripped 2>/dev/null; awk '/MemAvailable/{{print "free",int($2/1024)}}' /proc/meminfo; p=$(pgrep -f "^./{b}/fcns-gateway -c gw.yaml"|tail -1); [ -n "$p" ] && {{ echo gw $(awk '/VmHWM/{{print $2}}' /proc/$p/status) $(awk '{{print $14+$15}}' /proc/$p/stat); kill -USR1 $p; sleep .4; grep "stats dump" gateway.log | tail -1; }}''').stdout
    h=pod('p=$(pgrep -x fcns-origin|tail -1); [ -n "$p" ] && echo or $(awk "/VmHWM/{print \\$2}" /proc/$p/status) $(awk "{print \\$14+\\$15}" /proc/$p/stat); tc -s -j qdisc show dev eth0').stdout
    r['tripped']='tripped' in w; m=re.search(r'free (\d+)',w); r['free_after']=m and int(m[1])
    for k,t in(('gw',w),('or',h)):
        if m:=re.search(rf'^{k} (\d+) (\d+)',t,re.M): r[k+'_mb'],r[k+'_cpu']=round(int(m[1])/1024,1),int(m[2])/100
    if m:=re.search(r'tunnel="((?:[^"\\]|\\.)*)"',w):
        g=json.loads(json.loads('"'+m[1]+'"')); r['g']={k:g[k] for k in('RefHits','RefMisses','Datas','Deltas','DeltaFails','Corrupt','PrioWrites','QuicSessions','TcpFallbacks','QuicOutages') if k in g}
    try: r['wire']=json.loads(h[h.index('['):])[0]['bytes'] if c in('normal','narrow','noudp','udpcut') else None
    except Exception: pass
    return r
p=argparse.ArgumentParser(); p.add_argument('-o',required=True); p.add_argument('--variants',default='raw,ng-tcp,mux-ctl'); p.add_argument('--conds',default=','.join(CONDS)); p.add_argument('--players',default='8,16,32'); p.add_argument('--reps',type=int,default=1); a=p.parse_args()
done={(r['cond'],r['variant'],r['players'],r['rep']) for r in map(json.loads,open(a.o))} if os.path.exists(a.o) else set()
setup()
try:
    for rep in range(a.reps):
        cells=[(c,int(n)) for c in a.conds.split(',') for n in a.players.split(',')]; random.shuffle(cells)
        for c,n in cells:
            vs=a.variants.split(','); random.shuffle(vs)
            for v in vs:
                if (c,v,n,rep) in done or (v=='raw' and c not in('normal','narrow','outage')) or (v=='ng-tcp' and 'udp' in c): continue
                r=run(v,c,n,rep); open(a.o,'a').write(json.dumps(r)+'\n'); print(c,v,n,rep,{x:r.get(x) for x in('lost','bad','error','tripped','free_after','gw_mb')},flush=True)
                if r['tripped']: sys.exit('ABORT: tripped')
finally: clean()
print('WAN-END')
