#!/usr/bin/env python3
"""Test agent for the FCN-S WAN test; runs on the WAN host (VPS) as an ordinary user.

It only makes OUTBOUND connections (to the relay in the test cluster, through the
production WireGuard tunnel) and opens no listening socket itself, so no firewall
change is needed. Both sides prove knowledge of a pre-shared key (HMAC-SHA256 over
fresh nonces) before anything else happens. After that the relay can only ask for
a fixed set of operations (no shell, no arbitrary paths):

  put      write ~/fcns-wan/key or ~/fcns-wan/gateway.yaml
  wipe     delete ~/fcns-wan/cache, key, gateway.yaml
  gw-start start ~/fcns-wan/fcns-gateway with that config (its log lines are sent back)
  gw-stop  SIGTERM it, gw-usr1 SIGUSR1 it (stats dump)
  stat     memory, load, disk, wg0 counters, gateway RSS/CPU
  open     connect to "gw" (127.0.0.1:<gateway port>) or "raw" (the configured raw
           target) and splice it with a new data connection back to the relay
  quit     exit (also kills the gateway)

usage: wan-agent.py RELAY_HOST RELAY_PORT KEYFILE GATEWAY_PORT RAW_HOST:RAW_PORT
"""
import hashlib, hmac, json, os, signal, socket, subprocess, sys, threading, time

HOME = os.path.expanduser("~/fcns-wan")
RELAY = (sys.argv[1], int(sys.argv[2]))
PSK = open(sys.argv[3], "rb").read().strip()
GW_PORT = int(sys.argv[4])
RAW = (sys.argv[5].rsplit(":", 1)[0], int(sys.argv[5].rsplit(":", 1)[1]))
NAMES = {"key": "key", "gateway.yaml": "gateway.yaml"}
gw = None
gw_lock = threading.Lock()
send_lock = threading.Lock()


def mac(*parts):
    return hmac.new(PSK, b"|".join(parts), hashlib.sha256).hexdigest().encode()


def line(sock_file):
    s = sock_file.readline(1 << 20)
    if not s:
        raise EOFError
    return s.rstrip(b"\n")


def raw_line(s):
    """read one line without read-ahead: the relay may send data right after its answer"""
    out = b""
    while True:
        c = s.recv(1)
        if not c:
            raise EOFError
        if c == b"\n":
            return out
        out += c
        if len(out) > 4096:
            raise ValueError("handshake line too long")


def handshake(s, role, ident=b""):
    """client side: the relay sends a nonce, we answer and send our own, it answers."""
    n1 = raw_line(s)
    n2 = os.urandom(16).hex().encode()
    s.sendall(b"HELLO " + role + b" " + ident + b" " + n2 + b" " + mac(b"agent", n1, role, ident, n2) + b"\n")
    ok = raw_line(s)
    if ok != b"OK " + mac(b"relay", n1, n2, role, ident):
        raise PermissionError("relay did not prove the key")


def connect():
    s = socket.create_connection(RELAY, timeout=15)
    s.settimeout(None)
    s.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
    return s


def splice(a, b):
    def pump(x, y):
        try:
            while True:
                d = x.recv(65536)
                if not d:
                    break
                y.sendall(d)
        except OSError:
            pass
        finally:
            for z in (x, y):
                try:
                    z.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass
    t = threading.Thread(target=pump, args=(a, b), daemon=True)
    t.start()
    pump(b, a)
    t.join()
    a.close(); b.close()


def do_open(conn_id, target):
    try:
        dest = socket.create_connection(("127.0.0.1", GW_PORT) if target == "gw" else RAW, timeout=10)
        dest.settimeout(None)
        dest.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        back = connect()
        handshake(back, b"data", str(conn_id).encode())
        splice(back, dest)
    except Exception as e:  # the relay sees its side close
        sys.stderr.write(f"open {conn_id}: {e}\n")


def stat():
    out = {"t": int(time.time())}
    for l in open("/proc/meminfo"):
        if l.startswith("MemAvailable"):
            out["memAvailKiB"] = int(l.split()[1])
    out["load1"] = float(open("/proc/loadavg").read().split()[0])
    for l in open("/proc/net/dev"):
        if l.strip().startswith("wg0:"):
            f = l.split(":")[1].split()
            out["wg0RxBytes"], out["wg0TxBytes"] = int(f[0]), int(f[8])
    st = os.statvfs(HOME)
    out["diskFreeGiB"] = round(st.f_bavail * st.f_frsize / 2**30, 2)
    with gw_lock:
        if gw and gw.poll() is None:
            try:
                r = subprocess.run(["ps", "-o", "rss=,cputime=", "-p", str(gw.pid)], capture_output=True, text=True).stdout.split()
                out["gwRssKiB"], out["gwCpu"] = int(r[0]), r[1]
            except Exception:
                pass
    try:
        out["cacheMiB"] = round(sum(os.path.getsize(os.path.join(d, f)) for d, _, fs in os.walk(HOME + "/cache") for f in fs) / 2**20, 1)
    except OSError:
        out["cacheMiB"] = 0
    return out


def handle(req, emit):
    global gw
    op = req.get("op")
    if op == "put":
        name = NAMES[req["name"]]
        path = os.path.join(HOME, name)
        fd = os.open(path + ".tmp", os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        os.write(fd, req["data"].encode()); os.close(fd)
        os.replace(path + ".tmp", path)
        return {}
    if op == "wipe":
        subprocess.run(["rm", "-rf", HOME + "/cache", HOME + "/key", HOME + "/gateway.yaml"], check=True)
        return {}
    if op == "gw-start":
        with gw_lock:
            if gw and gw.poll() is None:
                raise RuntimeError("gateway already running")
            gw = subprocess.Popen([HOME + "/fcns-gateway", "-c", HOME + "/gateway.yaml"], stderr=subprocess.PIPE, stdout=subprocess.DEVNULL, cwd=HOME)
            p = gw
        def logs():
            for l in p.stderr:
                emit({"ev": "gwlog", "line": l.decode(errors="replace").rstrip("\n")})
            emit({"ev": "gwexit", "code": p.wait()})
        threading.Thread(target=logs, daemon=True).start()
        return {"pid": p.pid}
    if op in ("gw-stop", "gw-usr1"):
        with gw_lock:
            p = gw
        if not p or p.poll() is not None:
            raise RuntimeError("gateway not running")
        p.send_signal(signal.SIGTERM if op == "gw-stop" else signal.SIGUSR1)
        return {}
    if op == "stat":
        return {"stat": stat()}
    if op == "open":
        threading.Thread(target=do_open, args=(req["conn"], req["target"]), daemon=True).start()
        return {}
    if op == "quit":
        raise SystemExit
    raise ValueError("unknown op")


def session():
    s = connect()
    handshake(s, b"ctl")
    f = s.makefile("rb")

    def emit(obj):
        with send_lock:
            s.sendall(json.dumps(obj).encode() + b"\n")

    emit({"ev": "hello", "pid": os.getpid(), "home": os.path.expanduser("~")})
    while True:
        req = json.loads(line(f))
        try:
            r = handle(req, emit)
            emit({"id": req.get("id"), "ok": True, **r})
        except SystemExit:
            raise
        except Exception as e:
            emit({"id": req.get("id"), "ok": False, "err": str(e)})


def main():
    os.makedirs(HOME, exist_ok=True)
    deadline = time.time() + 6 * 3600  # a test agent does not outlive its test
    try:
        while time.time() < deadline:
            try:
                session()
            except SystemExit:
                break
            except Exception as e:
                sys.stderr.write(f"session: {e}\n")
                time.sleep(2)
    finally:
        with gw_lock:
            if gw and gw.poll() is None:
                gw.terminate()


if __name__ == "__main__":
    main()
