// Rate-limited, byte-counting TCP proxy: the "slow link" of the B8X4
// benchmark. It sits on the path that the home uplink would carry: between
// the bot and Paper for RAW, between fcn-gateway and fcn-origin for FCN.
// Only this process's own sockets are throttled; no system network setting
// is touched.
//
// usage: node shaper.mjs <listenPort> <targetPort> <bytesPerSecond|0>
//   0 = unlimited (counting only). The limit applies to each direction
//   separately. Each direction queues at most max(16 KiB, 50 ms of rate)
//   before pausing its source (a router buffer), so excess data waits in the
//   sender's TCP buffers, as it would on a real link.
// stdin: "stats" -> prints {"down":..,"up":..,"conns":..,"maxQueueMs":..} on stdout
//   down = target->client bytes (server to player), up = client->target.
import net from 'node:net';
import readline from 'node:readline';
import fs from 'node:fs';

// SHAPER_DUMP=<file>: record the first 256 KiB of each direction of the first
// connection, as records [dir 1 B: 0 up / 1 down][len 4 B BE][bytes] (tests only).
const dumpFile = process.env.SHAPER_DUMP;
const dumpCap = 256 << 10;
const dumped = { up: 0, down: 0 };
let dumpConn = null;
function record(conn, key, d) {
  if (!dumpFile || conn !== dumpConn || dumped[key] >= dumpCap) return;
  const part = d.subarray(0, dumpCap - dumped[key]);
  dumped[key] += part.length;
  const h = Buffer.alloc(5);
  h[0] = key === 'down' ? 1 : 0;
  h.writeUInt32BE(part.length, 1);
  fs.appendFileSync(dumpFile, Buffer.concat([h, part]));
}

const [listenPort, targetPort, rateArg] = process.argv.slice(2).map(Number);
const rate = rateArg || 0;
const qmax = Number(process.env.SHAPER_QMAX) || (rate ? Math.max(16 << 10, Math.floor(rate * 0.05)) : 1 << 20);
const counters = { down: 0, up: 0, conns: 0, maxQueueMs: 0, queuedDown: 0, queuedUp: 0 };

// One direction: src -> dst through a token bucket.
function pipe(src, dst, key, conn) {
  const queue = [];
  let queued = 0;
  let tokens = rate ? Math.min(qmax, rate * 0.01) : 0;
  let last = performance.now();
  let timer = null;
  let ended = false;
  const burst = rate ? Math.max(4096, rate * 0.01) : 0;

  function drain() {
    timer = null;
    const now = performance.now();
    tokens = Math.min(burst, tokens + ((now - last) / 1000) * rate);
    last = now;
    if (dst.destroyed || dst.writableEnded) { queue.length = 0; queued = 0; }
    while (queue.length && tokens >= 1) {
      const head = queue[0];
      const n = Math.min(head.length, Math.floor(tokens));
      const part = n === head.length ? queue.shift() : head.subarray(0, n);
      if (n !== head.length) queue[0] = head.subarray(n);
      queued -= n;
      tokens -= n;
      counters[key] += n;
      dst.write(part);
    }
    if (queued < qmax / 2 && src.isPaused()) src.resume();
    if (queue.length) {
      const wait = Math.max(1, ((1 - tokens) / rate) * 1000);
      timer = setTimeout(drain, Math.min(wait, 20));
    } else if (ended) {
      dst.end();
    }
    if (rate) counters.maxQueueMs = Math.max(counters.maxQueueMs, (queued / rate) * 1000);
    counters[key === 'down' ? 'queuedDown' : 'queuedUp'] = queued;
  }

  src.on('data', (d) => {
    record(conn, key, d);
    if (!rate) {
      counters[key] += d.length;
      if (!dst.write(d)) src.pause();
      return;
    }
    queue.push(d);
    queued += d.length;
    counters[key === 'down' ? 'queuedDown' : 'queuedUp'] = queued;
    if (queued >= qmax) src.pause();
    if (!timer) drain();
  });
  if (!rate) dst.on('drain', () => src.resume());
  src.on('end', () => {
    ended = true;
    if (!rate || !queue.length) dst.end();
  });
}

const server = net.createServer((client) => {
  counters.conns++;
  client.setNoDelay(true);
  const upstream = net.connect(targetPort, '127.0.0.1');
  upstream.setNoDelay(true);
  dumpConn ??= client;
  pipe(client, upstream, 'up', client);
  pipe(upstream, client, 'down', client);
  const kill = () => { client.destroy(); upstream.destroy(); };
  client.on('error', kill);
  upstream.on('error', kill);
  client.on('close', () => upstream.destroy()); // the player is gone
  // upstream close: its 'end' already ends the client after the queue drains
});
server.listen(listenPort, '127.0.0.1', () => {
  console.log(JSON.stringify({ ready: true, listenPort, targetPort, rate, qmax }));
});

readline.createInterface({ input: process.stdin }).on('line', (l) => {
  if (l.trim() === 'stats') console.log(JSON.stringify(counters));
});
process.stdin.on('end', () => process.exit(0));
