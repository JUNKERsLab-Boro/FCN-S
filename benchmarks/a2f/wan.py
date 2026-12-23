#!/usr/bin/env python3
"""F9A7 real-WAN run: netbench over two hosts, no netem.
  home:  wan.py origin                      (serves the netbench origin on 127.0.0.1:9000)
  vps:   wan.py client VARIANT PORT REP     (one join through the local client sidecar at PORT)"""
import asyncio, json, sys, time
import netbench

async def main():
    if sys.argv[1] == 'origin':
        async with await asyncio.start_server(netbench.origin, '127.0.0.1', netbench.ORIGIN) as s:
            await s.serve_forever()
    variant, port, rep = sys.argv[2], int(sys.argv[3]), int(sys.argv[4])
    print(json.dumps(dict(cond='wan', variant=variant, rep=rep, at=int(time.time()), **await netbench.client(port, None))), flush=True)
asyncio.run(main())
