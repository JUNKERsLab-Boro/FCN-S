#!/usr/bin/env python3
"""Traffic between origin and gateway with a real Paper, per build and situation. Runs in the pod beside Paper (127.0.0.1:25610, offline mode,
view distance 8, the bots <variant>0 are operators).

  traffic.py DIST TOOLS OUT.jsonl [reps] [still]    DIST, TOOLS as for scripts/release-check.py; restart Paper when it says so by killing java (it must come back by itself)

Default: join, move into new terrain, restart. still: nobody moves, Paper restarts after every second join, so from the second restart on every chunk was saved and loaded before.

Each variant has its own origin, gateway and cache; all see the same world at nearly the same time. saved = 1 - bytes origin to gateway / bytes from Paper."""
import json,os,re,signal,socket,subprocess,sys,tempfile,time
dist,tools,out=sys.argv[1:4]; reps=int(sys.argv[4]) if len(sys.argv)>4 else 1
R=[f'{dist}/fcns-{x}-linux-amd64' for x in('origin','gateway')]; N=[f'{tools}/nolib/fcns-{x}' for x in('origin','gateway')]
V={'rel':(R,0,'release, TCP'),'q':(R,1,'release, QUIC'),'nol':(N,0,'without libdeflate, TCP')}; W=tempfile.mkdtemp(); P={}
open(W+'/key','w').write(os.urandom(24).hex()); os.chmod(W+'/key',0o600)
def start(n,*c): P[n]=subprocess.Popen(c,stdout=open(f'{W}/{n}.log','w'),stderr=subprocess.STDOUT)
def stats(n):
    P[n].send_signal(signal.SIGUSR1); time.sleep(.5); return json.loads(json.loads('"'+re.search(r'tunnel="((?:[^"\\]|\\.)*)"',[x for x in open(f'{W}/{n}.log') if 'stats dump' in x][-1])[1]+'"'))
def fresh(rep):
    for x in P.values(): x.terminate(); x.wait(20)
    P.clear()
    for i,(v,(b,quic,_)) in enumerate(V.items()):
        o,g=17710+i,25587+i; d=f'{W}/{v}{rep}'; os.mkdir(d)
        open(d+'/o.yaml','w').write(f'origin:\n  listen: "127.0.0.1:{o}"\n  target_addr: "127.0.0.1:25610"\n  auth_key_file: "{W}/key"\n  known_file: "{d}/known"\n'+(f'  quic_listen: "127.0.0.1:{o}"\n' if quic else ''))
        open(d+'/g.yaml','w').write(f'gateway:\n  listen: "127.0.0.1:{g}"\n  origin_addr: "127.0.0.1:{o}"\n  auth_key_file: "{W}/key"\n'+('  transport: quic\n' if quic else '')+f'cache:\n  dir: "{d}/cache"\n  max_bytes: 256MiB\n  min_free_bytes: 100MiB\n')
        start('o-'+v,b[0],'-c',d+'/o.yaml'); time.sleep(.5); start('g-'+v,b[1],'-c',d+'/g.yaml')
def paper(up):
    for _ in range(240):
        try: socket.create_connection(('127.0.0.1',25610),1).close(); ok=True
        except OSError: ok=False
        if ok==up: return time.sleep(3 if up else 0)
        time.sleep(.5)
    sys.exit('Paper did not '+('start' if up else 'stop'))
def step(name,rep,reach,secs):
    for i,v in enumerate(V):
        a=stats('o-'+v); q=subprocess.run([tools+'/fcns-loadgen','-role','bot','-connect',f'127.0.0.1:{25587+i}','-players','1','-secs',str(secs),'-reach',str(reach),'-name',v],capture_output=True,text=True,timeout=secs+60)
        time.sleep(1); b=stats('o-'+v); g=stats('g-'+v); d=lambda k:b[k]-a[k]; bot=[json.loads(x) for x in q.stdout.splitlines() if x.startswith('{"name"')]
        r=dict(step=name,rep=rep,variant=v,app=d('AppIn'),wire=d('WireOut'),saved=round(100-100*d('WireOut')/max(1,d('AppIn')),2),refs=d('Refs'),datas=d('Datas'),deltas=d('Deltas'),packetDeltas=d('PacketDeltas'),deltaFrame=d('DeltaFrameBytes'),deltaWire=d('DeltaWireBytes'),
            chunks=sum(x['chunks'] for x in bot),ended=[x['ended'] for x in bot],corrupt=g['Corrupt'],fails=g['DeltaFails'],misses=g['RefMisses'],quic=g.get('QuicSessions',0))
        r['ok']=len(bot)==1 and not any(r['ended']) and not r['corrupt'] and not r['fails'] and r['chunks']>200; open(out,'a').write(json.dumps(r)+'\n'); print(json.dumps(r),flush=True)
def restart(): print('RESTART-PAPER',flush=True); paper(False); paper(True)
paper(True)
still='still' in sys.argv
if still: fresh(0)
for rep in range(reps):
    if still: step('join',rep,0,12); step('rejoin',rep,0,12); restart(); continue
    fresh(rep); step('first join',rep,0,12); step('rejoin',rep,0,12); step('move, new terrain',rep,160,20); step('move, again',rep,160,20); restart(); step('after a restart of Paper',rep,0,12); step('rejoin after that',rep,0,12)
if still: step('join',reps,0,12)
for x in P.values(): x.terminate(); x.wait(20)
print('TRAFFIC-DONE')
