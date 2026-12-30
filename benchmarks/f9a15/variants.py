#!/usr/bin/env python3
"""CPU, traffic and delays of builds without Go's CRC-32 assembly against the release build (docs/audits/2026-12-30-crc32-alternatives.md).

  variants.py OUT_DIR ROUNDS RESULT.jsonl     OUT_DIR/{release,table,tcponly,quicpatched}/fcns-{origin,gateway}, OUT_DIR/fcns-loadgen
  variants.py --sum RESULT.jsonl
Synthetic world - origin - gateway - 4 players on loopback, as scripts/release-check.py. Every round runs each cell once, in a new random order."""
import json,os,random,re,signal,statistics as st,subprocess,sys,tempfile,time
CELLS=[('release',0),('table',0),('tcponly',0),('quicpatched',0),('release',1),('table',1),('quicpatched',1)]
if sys.argv[1]=='--sum':
    R=[json.loads(l) for l in open(sys.argv[2])]
    for q in(0,1):
        base={r['round']:r for r in R if r['v']=='release' and r['quic']==q}
        for v,qq in CELLS:
            if qq!=q: continue
            x=[r for r in R if r['v']==v and r['quic']==q]; o=[('QUIC' if q else 'TCP'),v,f"n={len(x)}",f"bad={sum(bool(r['bad']) or r['corrupt'] or r['lost'] for r in x)}"]
            for k in('cpu_origin','cpu_gateway','chunk50','chunk99','saved'):
                a=[r[k] for r in x]; o.append(f'{k} {st.median(a):.3f} [{min(a):.3f}-{max(a):.3f}]')
            d=[100*((r['cpu_origin']+r['cpu_gateway'])/(base[r['round']]['cpu_origin']+base[r['round']]['cpu_gateway'])-1) for r in x]
            if v!='release': o.append(f'cpu both, same round: {st.median(d):+.1f}% [{min(d):+.1f} to {max(d):+.1f}]')
            print(' | '.join(o))
    sys.exit()
out,rounds,res=sys.argv[1],int(sys.argv[2]),sys.argv[3]; L=out+'/fcns-loadgen'; HZ=os.sysconf('SC_CLK_TCK')
def cpu(p): f=open(f'/proc/{p.pid}/stat').read().rsplit(')',1)[1].split(); return (int(f[11])+int(f[12]))/HZ
def run(v,quic):
    with tempfile.TemporaryDirectory() as w:
        P={}
        open(w+'/key','w').write(os.urandom(24).hex()); os.chmod(w+'/key',0o600)
        open(w+'/o.yaml','w').write(f'origin:\n  listen: "127.0.0.1:17710"\n  target_addr: "127.0.0.1:25610"\n  auth_key_file: "{w}/key"\n  known_file: "{w}/known"\n'+('  quic_listen: "127.0.0.1:17710"\n' if quic else ''))
        open(w+'/g.yaml','w').write(f'gateway:\n  listen: "127.0.0.1:25587"\n  origin_addr: "127.0.0.1:17710"\n  auth_key_file: "{w}/key"\n'+('  transport: quic\n' if quic else '')+f'cache:\n  dir: "{w}/cache"\n  max_bytes: 256MiB\n')
        def start(n,*c): P[n]=subprocess.Popen(c,stdout=open(f'{w}/{n}.log','w'),stderr=subprocess.STDOUT); time.sleep(.7)
        def stats(n):
            P[n].send_signal(signal.SIGUSR1); time.sleep(.4); m=re.search(r'tunnel="((?:[^"\\]|\\.)*)"',[x for x in open(f'{w}/{n}.log') if 'stats dump' in x][-1]); return json.loads(json.loads('"'+m[1]+'"'))
        try:
            start('world',L,'-role','world','-listen','127.0.0.1:25610'); start('origin',f'{out}/{v}/fcns-origin','-c',w+'/o.yaml'); start('gateway',f'{out}/{v}/fcns-gateway','-c',w+'/g.yaml')
            r=json.loads(subprocess.run([L,'-role','players','-connect','127.0.0.1:25587','-players','4','-secs','8','-lives','2'],capture_output=True,text=True,timeout=60).stdout.splitlines()[-1])
            c={'cpu_'+n:cpu(P[n]) for n in('origin','gateway')}; g,o=stats('gateway'),stats('origin')
            if quic and g['QuicSessions']!=8: raise SystemExit('not over QUIC')
            return c|dict(bad=r['bad'],lost=r['lost'],bytes=r['bytes'],chunk50=r['chunk']['p50'],chunk99=r['chunk']['p99'],corrupt=g['Corrupt'],saved=100-100*o['WireOut']/o['AppIn'])
        except Exception:
            for n in P: print(n,open(f'{w}/{n}.log').read()[-600:],file=sys.stderr)
            raise
        finally:
            for x in P.values(): x.kill(); x.wait()
for i in range(rounds):
    for v,q in random.sample(CELLS,len(CELLS)):
        open(res,'a').write(json.dumps({'round':i,'v':v,'quic':q}|run(v,q))+'\n')
