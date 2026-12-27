#!/usr/bin/env python3
"""Walk through docs/QUIC.md's introduction and rollback with real builds, one cache and players who stay (rejoin after each restart).

BIN/{rc1,ng,src} hold the builds. rollout.py [rc1|ng]: the version in use before. Prints one line per step; exit 1 if anybody fails to
come back, a byte is wrong, the cache is not reused or the transport is not the expected one."""
import json,os,re,shutil,signal,subprocess,sys,time
# a stopping process closes its listener at once and lets sessions run on for up to 10 s; hence 11 s more per step below
BIN=os.environ.get('BIN','/w/bin'); N=8; STEP=8; OLD=sys.argv[1] if len(sys.argv)>1 else 'rc1'; W='/tmp/f9a10-rollout-'+OLD
if os.environ.get('NS')!='1': os.execvpe('unshare',['unshare','-Urnf','--kill-child',sys.executable,os.path.abspath(__file__)]+sys.argv[1:],{**os.environ,'NS':'1'})
subprocess.run('ip link set lo up',shell=True,check=True)
shutil.rmtree(W,ignore_errors=True); os.makedirs(W,0o700); open(W+'/key','w').write(os.urandom(24).hex()); os.chmod(W+'/key',0o600)
P={}; LOG={}
def start(name,cmd): LOG[name]=f'{W}/{name}.{time.time():.2f}.log'; P[name]=subprocess.Popen(cmd,stdout=open(LOG[name],'w'),stderr=subprocess.STDOUT)
def origin(b,extra=''):
    open(W+'/o.yaml','w').write(f'origin:\n  listen: "127.0.0.1:17710"\n  target_addr: "127.0.0.1:25610"\n  auth_key_file: "{W}/key"\n  known_file: "{W}/known"\n'+extra); start('origin',[f'{BIN}/{b}/fcns-origin','-c',W+'/o.yaml'])
def gateway(b,extra=''):
    open(W+'/g.yaml','w').write(f'gateway:\n  listen: "127.0.0.1:25587"\n  origin_addr: "127.0.0.1:17710"\n  auth_key_file: "{W}/key"\n{extra}cache:\n  dir: "{W}/cache"\n  max_bytes: 256MiB\n  min_free_bytes: 500MiB\n'); start('gateway',[f'{BIN}/{b}/fcns-gateway','-c',W+'/g.yaml'])
def stats(name):
    P[name].send_signal(signal.SIGUSR1); time.sleep(.4); t=[x for x in open(LOG[name]) if 'stats dump' in x]; m=re.search(r'tunnel="((?:[^"\\]|\\.)*)"',t[-1]); return json.loads(json.loads('"'+m[1]+'"'))
def stop(name): P[name].send_signal(signal.SIGTERM); P[name].wait(20)
QL='  quic_listen: "127.0.0.1:17710"\n'; Q='  transport: quic\n'
# step, what restarts, build, extra config, sessions expected on QUIC / on TCP although configured for QUIC
S=[(f'before: {OLD} on both sides',None,None,None,0),
 ('introduce 1: origin new, configuration unchanged','origin','src','',0),('introduce 2: gateway new, TCP','gateway','src','',0),
 ('introduce 3: origin opens quic_listen','origin','src',QL,0),('introduce 4: gateway transport: quic','gateway','src',Q,1),
 ('origin restarted on QUIC','origin','src',QL,1),('mistake: origin restarted without quic_listen','origin','src','',2),('repaired','origin','src',QL,3),
 ('roll back 1: gateway to TCP','gateway','src','',0),('roll back 2: gateway old build','gateway',OLD,'',0),('roll back 3: origin old build','origin',OLD,'',0)]
start('world',[f'{BIN}/src/fcns-loadgen','-role','world','-listen','127.0.0.1:25610']); origin(OLD); time.sleep(.5); gateway(OLD); time.sleep(1)
pl=subprocess.Popen([f'{BIN}/src/fcns-loadgen','-role','players','-connect','127.0.0.1:25587','-players',str(N),'-secs',str((STEP+11)*len(S)),'-retry','-series',W+'/series'],stdout=subprocess.PIPE,text=True)
ok=True; restarts=0; prev={}
for name,who,b,x,quic in S:
    if who:
        prev=stats('gateway'); t=time.time(); stop(who); (origin if who=='origin' else gateway)(b,x); restarts+=1; down=time.time()-t
    time.sleep(STEP-(1 if who else 0)); g=stats('gateway'); d=lambda k:g.get(k,0)-(prev.get(k,0) if who=='origin' else 0)
    good=d('Conns')>=N and d('RefHits')>0 and g.get('Corrupt',0)==0 and g.get('DeltaFails',0)==0
    if quic==1: good&=d('QuicSessions')>=N and d('TcpFallbacks')==0
    if quic==2: good&=d('TcpFallbacks')>=N
    if quic==0: good&=g.get('QuicSessions',0)==0
    ok&=good; print(json.dumps(dict(step=name,ok=good,conns=d('Conns'),quic=d('QuicSessions'),tcpInstead=d('TcpFallbacks'),refs=d('RefHits'),data=d('Datas'),wants=d('RefMisses'),**(dict(stopped_s=round(down,2)) if who else {}))),flush=True)
r=json.loads(pl.communicate(timeout=60)[0].splitlines()[-1])
good=not r['bad'] and r['join']['n']==N*(restarts+1) and r['lost']==N*restarts
print(json.dumps(dict(ok=ok and good,restarts=restarts,**{k:r[k] for k in('sessions','lost','bad','join','away','chunks','kaGapMs')})))
for p in P.values(): p.kill()
sys.exit(not(ok and good))
