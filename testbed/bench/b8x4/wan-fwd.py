# Raw TCP forwarder for the WAN test's "raw" baseline (runs on the VPS, loopback
# listener only): 127.0.0.1:LPORT -> HOST:PORT, counts bytes in both directions
# into ~/fcns-wan/raw.count once a second. Exits when its stdin closes.
import asyncio, json, os, sys, threading
lport, host, port = int(sys.argv[1]), sys.argv[2], int(sys.argv[3])
cnt = {"up": 0, "down": 0}
async def pump(r, w, key):
    try:
        while (b := await r.read(65536)):
            cnt[key] += len(b); w.write(b); await w.drain()
    except Exception: pass
    finally:
        try: w.close()
        except Exception: pass
async def handle(cr, cw):
    try: sr, sw = await asyncio.open_connection(host, port)
    except Exception: cw.close(); return
    await asyncio.gather(pump(cr, sw, "up"), pump(sr, cw, "down"))
async def main():
    srv = await asyncio.start_server(handle, "127.0.0.1", lport)
    f = os.path.expanduser("~/fcns-wan/raw.count")
    async with srv:
        while True:
            open(f + ".tmp", "w").write(json.dumps(cnt)); os.replace(f + ".tmp", f)
            await asyncio.sleep(1)
def watch():
    sys.stdin.read(); os._exit(0)
threading.Thread(target=watch, daemon=True).start()
asyncio.run(main())
