# tee between origin and paper: records play-state clientbound packets (sha256 and id) in order. usage: tee.py <listen> <paper> <outdir> [chain]
# chain: for long runs, one running hash per 1000 packets, written as it goes to tee-N.chain (fcns-loadgen -role bot -chain does the same)
import socket, threading, sys, zlib, hashlib, json, os
LP, PP, OUT, CHAIN = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3], len(sys.argv) > 4
NOT = {0x2b, 0x3b, 0x0e, 0x10, 0x54, 0x20}   # as in bot.go
os.makedirs(OUT, exist_ok=True)
def varint(b, i):
    v = s = 0
    while True:
        c = b[i]; i += 1; v |= (c & 0x7f) << s; s += 7
        if not c & 0x80: return v, i
        if s > 35: raise ValueError
def handle(c, n):
    u = socket.create_connection(('127.0.0.1', PP))
    def up():
        try:
            while True:
                d = c.recv(65536)
                if not d: break
                u.sendall(d)
        except Exception: pass
        try: u.shutdown(socket.SHUT_WR)
        except Exception: pass
    threading.Thread(target=up, daemon=True).start()
    links = open('%s/tee-%d.chain' % (OUT, n), 'w', buffering=1) if CHAIN else None; h = bytes(32); k = 0
    buf = b''; comp = False; state = 'login'; rec = []
    try:
        while True:
            d = u.recv(65536)
            if not d: break
            c.sendall(d); buf += d
            while True:
                try: l, i = varint(buf, 0)
                except (IndexError, ValueError): break
                if len(buf) < i + l: break
                body = buf[i:i + l]; buf = buf[i + l:]
                if comp:
                    dl, j = varint(body, 0)
                    pkt = body[j:] if dl == 0 else zlib.decompress(body[j:])
                else: pkt = body
                pid, _ = varint(pkt, 0)
                if state == 'login':
                    if pid == 3: th, _ = varint(pkt, 1); comp = th >= 0
                    elif pid == 2: state = 'config'
                elif state == 'config':
                    if pid == 3: state = 'play'
                elif state == 'play':
                    if CHAIN:
                        if pid not in NOT:
                            h = hashlib.sha256(h + pkt).digest(); k += 1
                            if k % 1000 == 0: links.write(h.hex()[:12] + '\n')
                    elif pid != 0x2b: rec.append(hashlib.sha256(pkt).hexdigest()[:12] + '%#x' % pid)
    except Exception as e: sys.stderr.write('tee err %s\n' % e)
    try: c.close()
    except Exception: pass
    if not CHAIN: json.dump(rec, open('%s/tee-%d.json' % (OUT, n), 'w'))
ls = socket.socket(); ls.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); ls.bind(('0.0.0.0', LP)); ls.listen(16)
n = 0
while True:
    c, _ = ls.accept(); n += 1; threading.Thread(target=handle, args=(c, n), daemon=True).start()
