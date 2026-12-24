#!/usr/bin/env python3
"""N players, each with a bulk and a keep-alive TCP connection, through the sidecar layouts.
Root in a disposable pod only (netem on lo). Usage: muxbench.py LAYOUT NET LOAD PLAYERS SECONDS
LAYOUT tcp-2 | quic-2 | mux-player | mux-shared | mux-split, optionally +FLAG... (sidecar flags, e.g. +--cc+bbr)
NET    a key of NET below; LOAD equal | heavy | stall | cut | kill"""
import asyncio, json, os, random, struct, subprocess, sys, time
from netbench import oversize

BIN = os.environ.get('BIN', '/work/fcn/target/release/a2f-fcn')
ORIGIN, SRV, CLI = 9000, 9100, 9200
CHUNK = 8192
NET = {'clean': 'delay 15ms limit 10000', '5mbit': 'delay 15ms rate 5mbit limit 100',
       'loss1': 'delay 15ms rate 20mbit loss 1% limit 200', 'burst': 'delay 15ms rate 20mbit loss gemodel 2% 25% 70% 0.1% limit 200',
       'outage': 'delay 15ms rate 10mbit limit 100'}
BLOCK = random.Random(1).randbytes(CHUNK * 64)

def payload(player, seq): return BLOCK[(player * 7 + seq) % 63 * CHUNK + player % 97:][:CHUNK]
def sh(c): return subprocess.run(c, shell=True, check=True, capture_output=True, text=True).stdout

open_bulk = 0
async def origin_bulk(r, w):
    global open_bulk
    open_bulk += 1
    try:
        player, rate = struct.unpack('>II', await r.readexactly(8))
        gone = asyncio.create_task(r.read())  # the client sends nothing more
        seq, start = 0, time.monotonic()
        while not gone.done() and not w.is_closing():
            w.write(struct.pack('>I', seq) + payload(player, seq)); await w.drain(); seq += 1
            if rate:
                await asyncio.sleep(max(0, start + seq * CHUNK / rate - time.monotonic()))
    except (ConnectionError, asyncio.IncompleteReadError):
        pass
    finally:
        open_bulk -= 1; w.close()

async def origin_prio(r, w):
    try:
        while True:
            w.write(await r.readexactly(12)); await w.drain()
    except (ConnectionError, asyncio.IncompleteReadError):
        pass
    finally:
        w.close()

async def player(i, rate, stall, tagged, port_b, port_p, end, p):
    br, bw = await asyncio.open_connection('127.0.0.1', port_b)
    pr, pw = await asyncio.open_connection('127.0.0.1', port_p)
    if tagged:
        for w in (bw, pw): w.write(struct.pack('>Q', i + 1))
    bw.write(struct.pack('>II', i, rate))
    p['pw'] = pw

    async def bulk():
        if stall:
            await asyncio.sleep(1e6)
        seq = 0
        while True:
            frame = await br.readexactly(4 + CHUNK)
            if frame != struct.pack('>I', seq) + payload(i, seq):
                p['bad'] += 1; return
            seq += 1; p['bytes'] += CHUNK

    async def pings():
        n = 0
        while True:
            pw.write(struct.pack('>Id', n, time.monotonic())); n += 1; p['sent'] = n
            await asyncio.sleep(0.25)

    async def pongs():
        want = 0
        while True:
            n, at = struct.unpack('>Id', await pr.readexactly(12))
            now = time.monotonic()
            if n != want: p['bad'] += 1
            want = n + 1
            p['rtts'].append((now, now - at))

    tasks = [asyncio.create_task(t()) for t in (bulk, pings, pongs)]
    await asyncio.sleep(max(0, end - time.monotonic()))
    for name, t in zip(('bulk', 'ping', 'pong'), tasks):
        if t.done() and t.exception(): p['ended'].append(name)
        t.cancel()
    await asyncio.gather(*tasks, return_exceptions=True)
    bw.close(); pw.close()

def start(layout, flags):
    """returns processes and the two ports the players dial"""
    if layout == 'tcp-2':
        return [], ORIGIN, ORIGIN + 1
    procs = []
    def side(*a):
        procs.append(subprocess.Popen([BIN, *a, '--transport', 'quic', '--crypto', 'none', *flags], stderr=open(f'/tmp/side{len(procs)}.log', 'w')))
    if layout == 'quic-2':
        pairs = [(SRV + k, ORIGIN + k, CLI + k, []) for k in (0, 1)]
    elif layout == 'mux-split':  # all players share one connection for bulk, another for priority
        pairs = [(SRV + k, ORIGIN + k, CLI + 10 * k, ['mux']) for k in (0, 1)]
    else:
        pairs = [(SRV, ORIGIN, CLI, ['mux'])]
    for k, (s, o, c, mux) in enumerate(pairs):
        cert = f'/tmp/cert{k}.der'
        side('server', '--listen', f'127.0.0.1:{s}', '--connect', f'127.0.0.1:{o}', '--cert', cert,
             *(['--mux', '--prio-connect', f'127.0.0.1:{ORIGIN + 1}'] if mux else []))
        time.sleep(0.3)
        side('client', '--listen', f'127.0.0.1:{c}', '--connect', f'127.0.0.1:{s}', '--cert', cert,
             *(['--mux', '--prio-listen', f'127.0.0.1:{c + 1}'] if mux else []),
             *(['--group'] if layout == 'mux-player' else []))
    time.sleep(0.3)
    return procs, CLI, CLI + (10 if layout == 'mux-split' else 1)

def netem(args, tcp):
    sh('tc qdisc del dev lo root 2>/dev/null || true')
    sh('tc qdisc add dev lo root handle 1: prio bands 4 priomap 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0')
    sh(f'tc qdisc add dev lo parent 1:4 handle 40: netem {args}')
    matches = [f'ip {d} {p} 0xffff' for p in (ORIGIN, ORIGIN + 1) for d in ('sport', 'dport')] if tcp else ['ip protocol 17 0xff']
    for m in matches:
        sh(f'tc filter add dev lo parent 1: protocol ip u32 match {m} flowid 1:4')

def usage(pid):
    try:
        f = open(f'/proc/{pid}/stat').read().rsplit(')', 1)[1].split()
        hwm = next(l for l in open(f'/proc/{pid}/status') if l.startswith('VmHWM')).split()[1]
        return (int(f[11]) + int(f[12])) / os.sysconf('SC_CLK_TCK'), int(hwm)
    except (OSError, StopIteration):
        return 0, 0

def pct(v, q): return round(v[min(len(v) - 1, int(len(v) * q))] * 1000, 1) if v else None

async def main(spec, net, load, n, secs):
    os.environ['A2F_NO_GSO'] = '1'
    layout, *flags = spec.split('+')
    sh('iptables -C OUTPUT -o lo -m length --length 1501:65535 2>/dev/null || iptables -I OUTPUT -o lo -m length --length 1501:65535')
    sh('ip link set lo mtu 1500; ethtool -K lo tso off gso off gro off tx-udp-segmentation off')
    sh('ip link set lo gso_max_size 1500 gso_max_segs 1')
    servers = [await asyncio.start_server(origin_bulk, '127.0.0.1', ORIGIN, backlog=1024),
               await asyncio.start_server(origin_prio, '127.0.0.1', ORIGIN + 1, backlog=1024)]
    procs, port_b, port_p = start(layout, flags)
    res = dict(layout=spec, net=net, load=load, players=n, secs=secs, rate=int(os.environ.get('RATE', 0)), stalled=int(os.environ.get('STALL', 1)) if load == 'stall' else 0)
    try:
        netem(NET[net], not procs)
        oversize()
        ps = [dict(bytes=0, bad=0, sent=0, rtts=[], ended=[]) for _ in range(n)]
        t0 = time.monotonic(); end = t0 + secs
        tasks = [asyncio.create_task(player(i, 100_000 if load == 'heavy' and i else int(os.environ.get('RATE', 0)),
                                            load == 'stall' and i < int(os.environ.get('STALL', 1)), layout == 'mux-player', port_b, port_p, end, p))
                 for i, p in enumerate(ps)]
        restored = None
        await asyncio.sleep(secs / 3)
        if net == 'outage':
            netem('loss 100%', not procs); await asyncio.sleep(float(os.environ.get('OUTAGE', 3))); netem(NET[net], not procs); restored = time.monotonic()
        if load == 'cut':
            ps[0]['pw'].close()
        if load in ('kill', 'term'):  # the client sidecar dies / is shut down
            victims = [p for i, p in enumerate(procs) if i % 2] if procs else []
            for p in victims: p.kill() if load == 'kill' else p.terminate()
            gone_at = time.monotonic()
            await asyncio.sleep(5); res['origin_bulk_open_after_5s'] = open_bulk
            while open_bulk and time.monotonic() - gone_at < 120: await asyncio.sleep(0.5)
            res['reclaim_s'] = None if open_bulk else round(time.monotonic() - gone_at, 1)
        await asyncio.gather(*tasks, return_exceptions=True)
        q = next(q for q in json.loads(sh('tc -s -j qdisc show dev lo')) if q['kind'] == 'netem')
        res['wire_bytes'], res['drops'], res['oversize'] = q['bytes'], q['drops'], oversize()
        every = sorted(r for p in ps for _, r in p['rtts'])
        res.update(ka_p50=pct(every, .5), ka_p95=pct(every, .95), ka_p99=pct(every, .99), ka_max=pct(every, 1),
                   ka_missing=sum(p['sent'] - len(p['rtts']) for p in ps), bad=sum(p['bad'] for p in ps),
                   players_ended_early=sum(bool(p['ended']) for p in ps), starved=sum(p['bytes'] == 0 for p in ps),
                   total_mb=round(sum(p['bytes'] for p in ps) / 1e6, 2))
        rates = [p['bytes'] for p in ps][int(os.environ.get('STALL', 1)) if load == 'stall' else int(load in ('heavy', 'cut')):]
        if rates and any(rates):
            res['jain'] = round(sum(rates) ** 2 / (len(rates) * sum(x * x for x in rates)), 4)
        if n <= 32:
            res['per_player'] = [dict(mb=round(p['bytes'] / 1e6, 2), ka_p50=pct(v, .5), ka_p99=pct(v, .99), ka_max=pct(v, 1)) for p in ps for v in [sorted(r for _, r in p['rtts'])]]
        if restored:
            back = [next((t - restored for t, _ in p['rtts'] if t > restored), None) for p in ps]
            res['recover_max_s'] = None if None in back else round(max(back), 2)
        use = [usage(p.pid) for p in procs]
        res['cpu_s'], res['hwm_kb'] = round(sum(u[0] for u in use), 2), [u[1] for u in use]
    finally:
        for p in procs: p.kill()
        for p in procs: p.wait()
        sh('tc qdisc del dev lo root 2>/dev/null || true')
        for s in servers: s.close()
    print(json.dumps(res), flush=True)

if __name__ == '__main__':
    a = sys.argv[1:]
    asyncio.run(main(a[0], a[1], a[2], int(a[3]), float(a[4])))
