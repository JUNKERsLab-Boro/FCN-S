#!/usr/bin/env python3
"""Check release binaries by running them: synthetic world - origin - gateway - players, on loopback.

  release-check.py DIST TOOLS    DIST: fcns-{gateway,origin}-linux-ARCH; TOOLS: fcns-loadgen and nolib/fcns-{gateway,origin}

Every byte the players get is compared. TCP and QUIC; packet-level deltas (they need libdeflate) must be used and never fail;
builds without libdeflate must work too, alone and against a release binary, only with more traffic."""
import json,os,platform,re,signal,subprocess,sys,tempfile,time
dist,tools=sys.argv[1:3]; arch={'x86_64':'amd64','aarch64':'arm64'}[platform.machine()]
D={b:f'{dist}/{b}-linux-{arch}' for b in('fcns-gateway','fcns-origin')}; N={b:f'{tools}/nolib/{b}' for b in D}; L=tools+'/fcns-loadgen'
def run(gw,org,quic):
    with tempfile.TemporaryDirectory() as w:
        open(w+'/key','w').write(os.urandom(24).hex()); os.chmod(w+'/key',0o600)
        open(w+'/o.yaml','w').write(f'origin:\n  listen: "127.0.0.1:17710"\n  target_addr: "127.0.0.1:25610"\n  auth_key_file: "{w}/key"\n  known_file: "{w}/known"\n'+('  quic_listen: "127.0.0.1:17710"\n' if quic else ''))
        open(w+'/g.yaml','w').write(f'gateway:\n  listen: "127.0.0.1:25587"\n  origin_addr: "127.0.0.1:17710"\n  auth_key_file: "{w}/key"\n'+('  transport: quic\n' if quic else '')+f'cache:\n  dir: "{w}/cache"\n  max_bytes: 256MiB\n  min_free_bytes: 100MiB\n')
        P={}
        def start(n,*c): P[n]=subprocess.Popen(c,stdout=open(f'{w}/{n}.log','w'),stderr=subprocess.STDOUT); time.sleep(.7)
        def stats(n):
            P[n].send_signal(signal.SIGUSR1); time.sleep(.5); m=re.search(r'tunnel="((?:[^"\\]|\\.)*)"',[x for x in open(f'{w}/{n}.log') if 'stats dump' in x][-1]); return json.loads(json.loads('"'+m[1]+'"'))
        try:
            start('world',L,'-role','world','-listen','127.0.0.1:25610'); start('origin',org['fcns-origin'],'-c',w+'/o.yaml'); start('gateway',gw['fcns-gateway'],'-c',w+'/g.yaml')
            p=subprocess.run([L,'-role','players','-connect','127.0.0.1:25587','-players','4','-secs','8','-lives','2'],capture_output=True,text=True,timeout=60)
            r=json.loads(p.stdout.splitlines()[-1]); g=stats('gateway'); o=stats('origin'); code=[]
            for n in('gateway','origin'): P[n].terminate(); code.append(P[n].wait(20))
            return dict(joined=r['join']['n'],bad=r['bad'],quic=g.get('QuicSessions',0),refs=g['RefHits'],deltas=g['Deltas'],packetDeltas=g['PacketDeltas'],sent=[o['Deltas'],o['PacketDeltas']],fails=g['DeltaFails'],corrupt=g['Corrupt'],
                deltaIn=o['DeltaFrameBytes'],deltaOut=o['DeltaWireBytes'],saved=round(100-100*o['WireOut']/o['AppIn'],1),exit=code)
        except Exception:
            for n in P: print(f'--- {n}',open(f'{w}/{n}.log').read()[-1500:],file=sys.stderr)
            raise
        finally:
            for x in P.values(): x.kill(); x.wait()
ok=True
for name,gw,org,quic in(('release, TCP',D,D,0),('release, QUIC',D,D,1),('without libdeflate, TCP',N,N,0),('without libdeflate, QUIC',N,N,1),('gateway without, origin release',N,D,0),('gateway release, origin without',D,N,0)):
    r=run(gw,org,quic); good=not r['bad'] and r['joined']==8 and not r['corrupt'] and r['exit']==[0,0] and r['refs']>0 and (r['quic']==8 if quic else r['quic']==0)
    if gw is org: good&=not r['fails'] and r['deltas']>0
    # the gateway counts a packet delta when it is rebuilt, a delta when the player has it: a player leaving in between makes them differ
    good&=r['packetDeltas']>=r['deltas']>0 and r['sent'][0]==r['sent'][1] if gw is D and org is D else r['packetDeltas']==0
    ok&=good; print('ok  ' if good else 'FAIL',name,json.dumps(r),flush=True)
sys.exit(not ok)
