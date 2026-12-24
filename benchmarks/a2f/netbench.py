#!/usr/bin/env python3
"""Join-like transfer through the a2f-fcn sidecar under netem on lo. Run as root in a disposable pod only.
Origin streams SIZE bytes in 8 KiB frames; the client pings every 0.5 s and the pong queues behind the bulk (KeepAlive behind chunks)."""
import asyncio, hashlib, json, os, random, socket, struct, subprocess, sys, time

BIN = os.environ.get('BIN', '/work/fcn/target/release/a2f-fcn')
SIZE, CHUNK, LIMIT = 2 << 20, 8192, 150
ORIGIN, SRV, CLI = 9000, 9100, 9200
NET = {  # one-way netem args; both directions of the sidecar port pass through it
    'rtt30': 'delay 15ms',
    'rtt30-1mbit': 'delay 15ms rate 1mbit limit 100',
    'rtt30-loss13': 'delay 15ms loss 13%',
    'rtt400': 'delay 200ms limit 10000',
    'rtt30-burst': 'delay 15ms loss gemodel 2% 25% 70% 0.1%',
    'bloat-1mbit': 'delay 15ms rate 1mbit limit 2000',
    'rtt30-outage3s': 'delay 15ms rate 5mbit limit 200',
    'rtt30-outage10s': 'delay 15ms rate 5mbit limit 200',
    'rtt30-loss20': 'delay 15ms loss 20%',
    'rtt200-loss13': 'delay 100ms loss 13% limit 10000',
    'rtt30-256k': 'delay 15ms rate 256kbit limit 50',
    **{f'rtt30-outage{n}s': 'delay 15ms rate 5mbit limit 200' for n in (5, 8, 12, 15)},
    'step-bw': 'delay 15ms rate 10mbit limit 100', 'step-rtt': 'delay 15ms rate 5mbit limit 200',  # changed mid-transfer, see STEP
    'multi4-5mbit': 'delay 15ms rate 5mbit limit 100', 'multi8-10mbit-loss1': 'delay 15ms rate 10mbit loss 1% limit 200',
    'fair-2mbit': 'delay 15ms rate 2mbit limit 100',
    'fair-loss1': 'delay 15ms rate 10mbit loss 1% limit 100',
}
STEP = {'step-bw': 'delay 15ms rate 1mbit limit 100', 'step-rtt': 'delay 150ms rate 5mbit limit 200'}
# name: transport, crypto, extra flags. 'bq' = bounded queue (64 KiB at sidecar and origin)
EXTRA = {'bbr': ['--cc', 'bbr'], 'bq': ['--window', '64'], 'reno': ['--cc', 'newreno'], 'adapt': ['--cc', 'adaptive'],
         'rst': ['--cc', 'bbr-reset'], 'kick': ['--kick'], 'ctl': ['--frames'], 'dyn': ['--dyn']}
VARIANTS = os.environ.get('VARIANTS', 'tcp-none,quic-none,quic-orig,quic-a2f,quic-none-bbr,quic-none-bq,quic-none-bbr-bq,quicpar-none,quicpar-none-bbr').split(',')

def sh(c): return subprocess.run(c, shell=True, check=True, capture_output=True, text=True).stdout
def netem(args, *ports):
    sh('tc qdisc del dev lo root 2>/dev/null || true')
    sh('tc qdisc add dev lo root handle 1: prio bands 4 priomap 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0')
    sh(f'tc qdisc add dev lo parent 1:4 handle 40: netem {args}')
    for d, port in ((d, p) for d in ('sport', 'dport') for p in ports):
        sh(f'tc filter add dev lo parent 1: protocol ip u32 match ip {d} {port} 0xffff flowid 1:4')
def wire():  # bytes (L2 frames incl. IP/UDP/TCP headers), drops and packets that went through netem
    for q in json.loads(sh('tc -s -j qdisc show dev lo')):
        if q['kind'] == 'netem': return q['bytes'], q['drops'], q['packets']

def oversize():
    """skbs over the MTU handed to lo since the last call. netem queues and drops such a batch (GSO) as one
    packet, and tc counts its segments, so only a rule in front of the qdisc sees it."""
    n = int(sh('iptables -nvxL OUTPUT | awk "/length 1501:65535/{print \\$1; exit}"'))
    sh('iptables -Z OUTPUT')
    return n

DATA = random.Random(1).randbytes(SIZE)
BOUND = False  # set for 'bq' runs: the origin keeps its own queue short, as the Gateway/Origin would
async def origin(r, w):
    if BOUND: w.get_extra_info('socket').setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 65536)
    pings = []
    async def reader():
        while True: pings.append(await r.readexactly(8))
    t = asyncio.create_task(reader()); off = 0
    try:
        await r_ready(pings); chat_at = time.monotonic()
        while True:
            if w.is_closing(): break
            if time.monotonic() >= chat_at: chat_at += 1; w.write(b'C' + struct.pack('>Id', 8, time.monotonic()))
            if len(pings) > 0 and pings[0] is not None:
                p = pings.pop(0); w.write(b'P' + struct.pack('>I', 8) + p)
            elif off < SIZE:
                c = DATA[off:off + CHUNK]; off += len(c); w.write(b'D' + struct.pack('>I', len(c)) + c)
            else: await asyncio.sleep(0.01); continue
            await w.drain()
    except (ConnectionError, asyncio.IncompleteReadError): pass
    finally: t.cancel(); w.close()
async def r_ready(pings):
    while not pings: await asyncio.sleep(0.001)

async def client(port, outage):
    t0 = time.monotonic(); r, w = await asyncio.open_connection('127.0.0.1', port)
    sent = 0
    async def pinger():
        nonlocal sent
        while got < SIZE: w.write(struct.pack('>d', time.monotonic())); sent += 1; await asyncio.sleep(0.5)
    p = asyncio.create_task(pinger()); h = hashlib.sha256(); got = 0; rtts = []; first = None; gap = 0; last = None; cut = False
    res = {}; done_at = None; chats = []; restore = None
    try:
        async with asyncio.timeout(LIMIT):
            while got < SIZE or len(rtts) < sent:  # late pongs count too
                t, n = struct.unpack('>cI', await r.readexactly(5)); b = await r.readexactly(n); now = time.monotonic()
                first = first or now - t0; gap = max(gap, now - (last or now)); last = now
                if t == b'C': chats.append(now - struct.unpack('>d', b)[0])
                elif t == b'P': rtts.append(now - struct.unpack('>d', b)[0])
                else:
                    h.update(b); got += n
                    if got >= SIZE: done_at = time.monotonic() - t0
                if outage in STEP and not cut and got > SIZE // 3:
                    cut = True; sh(f'tc qdisc change dev lo parent 1:4 handle 40: netem {STEP[outage]}')
                if outage and 'outage' in outage and not cut and got > SIZE // 3:
                    cut = True
                    sh('tc qdisc change dev lo parent 1:4 handle 40: netem loss 100%')
                    restore = asyncio.get_running_loop().call_later(int(outage.split('outage')[1][:-1]), sh, f'tc qdisc change dev lo parent 1:4 handle 40: netem {NET[outage]}')
    except Exception as e: res['error'] = type(e).__name__
    p.cancel(); w.close(); rtts.sort()
    if restore: restore.cancel()  # an early end must not change the next run's netem
    q = lambda f: round(rtts[min(len(rtts) - 1, int(len(rtts) * f))] * 1000, 1) if rtts else None
    res.update(done=got >= SIZE and h.digest() == hashlib.sha256(DATA).digest(), bytes=got, secs=round(done_at or time.monotonic() - t0, 3), pings_sent=sent,
               first_ms=round((first or 0) * 1000, 1), stall_ms=round(gap * 1000), pings=len(rtts), ping_p50=q(.5), ping_p95=q(.95), ping_p99=q(.99), ping_max=q(1),
               chat_p95=round(sorted(chats)[int(len(chats) * .95)] * 1000, 1) if chats else None)
    return res

def start(variant, srv, cli):
    tr, cr, *extra = variant.split('-')
    flags = [f for e in extra for f in EXTRA[e]]
    return [subprocess.Popen([BIN, mode, '--listen', f'127.0.0.1:{listen}', '--connect', f'127.0.0.1:{conn}', '--transport', tr, '--crypto', cr, '--psk-file', '/tmp/psk', '--cert', f'/tmp/cert{srv}.der', *flags], stderr=subprocess.PIPE)
            for mode, listen, conn in (('server', srv, ORIGIN), ('client', cli, srv)) if not time.sleep(0.4)]

async def pair(v, other, cond):
    """Two flows share one link: v against other. Reports each flow's time."""
    procs = []
    try:
        procs += start(v, SRV, CLI); procs += start(other, SRV + 1, CLI + 1); await asyncio.sleep(0.4)
        netem(NET[cond], SRV, SRV + 1)
        a, b = await asyncio.gather(client(CLI, None), client(CLI + 1, None))
        return dict(against=other, secs=a['secs'], done=a['done'], other_secs=b['secs'], other_done=b['done'], ping_max=a['ping_max'], other_ping_max=b['ping_max'])
    finally:
        for p in procs: p.kill()
        for p in procs: p.communicate()
        sh('tc qdisc del dev lo root 2>/dev/null || true')

def proc(pid):
    f = open(f'/proc/{pid}/stat').read().rsplit(')', 1)[1].split()
    rss = next(l for l in open(f'/proc/{pid}/status') if l.startswith('VmHWM')).split()[1]
    return (int(f[11]) + int(f[12])) / os.sysconf('SC_CLK_TCK'), int(rss)

async def run(variant, cond):
    global BOUND
    BOUND = bool({'bq', 'dyn'} & set(variant.split('-')))
    procs, port = [], ORIGIN
    if variant != 'direct':
        procs = start(variant, SRV, CLI); await asyncio.sleep(0.4)
        port = CLI
    try:
        netem(NET[cond], SRV if procs else ORIGIN)
        oversize()
        if cond.startswith('multi'):
            n = int(cond[5:].split('-')[0]); all_ = await asyncio.gather(*(client(port, None) for _ in range(n)))
            rate = [a['bytes'] / a['secs'] for a in all_]
            res = dict(done=all(a['done'] for a in all_), players=n, secs=max(a['secs'] for a in all_), jain=round(sum(rate) ** 2 / (n * sum(x * x for x in rate)), 4),
                       ping_p95=max(a['ping_p95'] or LIMIT * 1000 for a in all_), chat_p95=max(a['chat_p95'] or 0 for a in all_), stall_ms=max(a['stall_ms'] for a in all_))
        else: res = await client(port, cond if 'outage' in cond or cond in STEP else None)
        res['wire_bytes'], res['drops'], res['wire_pkts'] = wire()
        res['oversize'] = oversize()
        if procs:
            res['cpu_s'] = round(sum(proc(p.pid)[0] for p in procs), 2); res['hwm_kb'] = max(proc(p.pid)[1] for p in procs)
    finally:
        for p in procs: p.kill()
        errs = [p.communicate()[1].decode()[:200] for p in procs]
        sh('tc qdisc del dev lo root 2>/dev/null || true')
    if not res['done']: res['stderr'] = errs
    return res

async def main():
    if not os.environ.get('GSO'):  # GSO=1: control runs that reproduce the old, distorted setup
        os.environ['A2F_NO_GSO'] = '1'
    open('/tmp/psk', 'wb').write(os.urandom(32))
    # segmentation offloads would hand netem 64 KiB super-packets and favour TCP
    sh('ip link set lo mtu 1500; ethtool -K lo tso off gso off gro off tx-udp-segmentation off')
    # TCP builds GSO skbs whatever ethtool says (Linux 4.18+): only the size limits stop netem seeing super-packets
    sh('ip link set lo gso_max_size ' + ('65536 gso_max_segs 65535' if os.environ.get('GSO') else '1500 gso_max_segs 1'))
    sh('iptables -C OUTPUT -o lo -m length --length 1501:65535 2>/dev/null || iptables -I OUTPUT -o lo -m length --length 1501:65535')
    feat = sh('ethtool -k lo')
    print('offloads:', '; '.join(l.strip() for l in feat.splitlines() if any(k in l for k in ('segmentation', 'receive-offload'))),
          '| GSO=' + os.environ.get('GSO', '0'), file=sys.stderr, flush=True)
    srv = await asyncio.start_server(origin, '127.0.0.1', ORIGIN)
    conds = sys.argv[1].split(',') if len(sys.argv) > 1 else list(NET)
    for rep in range(int(os.environ.get('REPS', 3))):
        for cond in conds:
            if cond.startswith('fair'):
                for v in random.sample(VARIANTS, len(VARIANTS)):
                    for other in dict.fromkeys(['tcp-none', v]):
                        BOUND_ = 'bq' in v.split('-')
                        globals()['BOUND'] = BOUND_ and other == v
                        print(json.dumps(dict(cond=cond, variant=v, rep=rep, **await pair(v, other, cond))), flush=True)
                continue
            for v in random.sample(VARIANTS, len(VARIANTS)):
                print(json.dumps(dict(cond=cond, variant=v, rep=rep, **await run(v, cond))), flush=True)
    srv.close()
if __name__ == '__main__':
    asyncio.run(main())
