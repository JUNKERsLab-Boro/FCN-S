// Controller side of the WAN test agent (see wan-agent.py).
//  - listens on `agentPort` (all interfaces of the pod; reached through a NodePort
//    from the WAN host over WireGuard) for the agent's control connection and the
//    data connections it opens back;
//  - listens on 127.0.0.1:`playerPort`: every connection from Velocity is handed to
//    the agent ("open" gw|raw), which connects it to the gateway (or the raw target)
//    on the WAN host. Bytes are counted here (home side of the first hop).
// Everything is authenticated with a pre-shared key (HMAC-SHA256, fresh nonces).
import crypto from 'node:crypto';
import { EventEmitter } from 'node:events';
import { PassThrough } from 'node:stream';
import net from 'node:net';
import readline from 'node:readline';

const mac = (key, ...parts) => crypto.createHmac('sha256', key).update(parts.map((p) => Buffer.from(p)).reduce((a, b) => Buffer.concat([a, Buffer.from('|'), b]))).digest('hex');

export class Relay extends EventEmitter {
  constructor({ psk, agentPort, playerPort, log }) {
    super();
    this.psk = psk; this.agentPort = agentPort; this.playerPort = playerPort; this.log = log ?? (() => {});
    this.ctl = null; this.rid = 0; this.pending = new Map(); this.waiting = new Map(); this.conns = 0;
    this.count = { toClient: 0, fromClient: 0 }; this.target = 'gw';
  }

  async start() {
    this.agentSrv = net.createServer((s) => this.accept(s));
    await new Promise((r, j) => { this.agentSrv.once('error', j); this.agentSrv.listen(this.agentPort, '0.0.0.0', r); });
    this.playerSrv = net.createServer((c) => this.player(c));
    await new Promise((r, j) => { this.playerSrv.once('error', j); this.playerSrv.listen(this.playerPort, '127.0.0.1', r); });
  }

  // agent -> relay handshake: relay sends nonce n1; agent answers HELLO role id n2 mac; relay proves back
  accept(s) {
    s.setNoDelay(true);
    const n1 = crypto.randomBytes(16).toString('hex');
    s.write(n1 + '\n');
    const rl = readline.createInterface({ input: s });
    const kill = setTimeout(() => s.destroy(), 10000);
    let state = 'hello';
    rl.on('line', (l) => {
      if (state === 'hello') {
        const m = /^HELLO (ctl|data) (\S*) (\S+) (\S+)$/.exec(l);
        const [, role, id, n2, got] = m ?? [];
        if (!m || !crypto.timingSafeEqual(Buffer.from(got.padEnd(64).slice(0, 64)), Buffer.from(mac(this.psk, 'agent', n1, role, id, n2))) || got.length !== 64) { s.destroy(); return; }
        clearTimeout(kill);
        s.write('OK ' + mac(this.psk, 'relay', n1, n2, role, id) + '\n');
        if (role === 'ctl') {
          state = 'ctl';
          if (this.ctl) this.ctl.destroy();
          this.ctl = s;
          s.once('close', () => { if (this.ctl === s) { this.ctl = null; this.emit('ctl-lost'); for (const [, p] of this.pending) p.reject(new Error('agent connection lost')); this.pending.clear(); } });
          return;
        }
        // data connection: pair with the waiting player connection
        rl.close();
        const w = this.waiting.get(Number(id));
        if (!w) { s.destroy(); return; }
        this.waiting.delete(Number(id));
        clearTimeout(w.timer);
        // readline may have buffered nothing more: the agent sends no data before we do
        w.client.pipe(s); s.pipe(w.client);
        w.client.on('data', (d) => { this.count.fromClient += d.length; });
        s.on('data', (d) => { this.count.toClient += d.length; });
        for (const x of [w.client, s]) x.on('error', () => {}), x.on('close', () => { w.client.destroy(); s.destroy(); });
        w.client.resume();
        return;
      }
      let m;
      try { m = JSON.parse(l); } catch { return; }
      if (m.ev) { this.emit(m.ev, m); return; }
      const p = this.pending.get(m.id);
      if (p) { this.pending.delete(m.id); m.ok ? p.resolve(m) : p.reject(new Error(m.err ?? 'agent error')); }
    });
    s.on('error', () => {});
  }

  player(c) {
    c.setNoDelay(true);
    if (!this.ctl) { c.destroy(); return; }
    const conn = ++this.conns;
    c.pause();
    const timer = setTimeout(() => { if (this.waiting.delete(conn)) c.destroy(); }, 15000);
    this.waiting.set(conn, { client: c, timer });
    c.on('close', () => { if (this.waiting.delete(conn)) clearTimeout(timer); });
    c.on('error', () => {});
    this.call({ op: 'open', conn, target: this.target }).catch(() => c.destroy());
  }

  call(req, timeoutMs = 30000) {
    return new Promise((resolve, reject) => {
      if (!this.ctl) return reject(new Error('no agent connected'));
      const id = ++this.rid;
      const t = setTimeout(() => { this.pending.delete(id); reject(new Error(`agent op ${req.op} timed out`)); }, timeoutMs);
      this.pending.set(id, { resolve: (v) => { clearTimeout(t); resolve(v); }, reject: (e) => { clearTimeout(t); reject(e); } });
      this.ctl.write(JSON.stringify({ id, ...req }) + '\n');
    });
  }

  async waitAgent(ms = 60000) {
    const end = Date.now() + ms;
    while (!this.ctl) { if (Date.now() > end) throw new Error('agent did not connect'); await new Promise((r) => setTimeout(r, 200)); }
  }

  // a stand-in for a child process: the gateway running on the WAN host
  gatewayProc() {
    const ee = new EventEmitter();
    ee.pid = -1; ee.exitCode = null; ee.signalCode = null;
    ee.stderr = new PassThrough();
    const onLog = (m) => ee.stderr.write(m.line + '\n');
    const onExit = (m) => { ee.exitCode = m.code; ee.emit('exit', m.code); this.off('gwlog', onLog); this.off('gwexit', onExit); };
    this.on('gwlog', onLog); this.on('gwexit', onExit);
    ee.kill = (sig) => { this.call({ op: sig === 'SIGUSR1' ? 'gw-usr1' : 'gw-stop' }).catch(() => { if (sig !== 'SIGUSR1') onExit({ code: -1 }); }); return true; };
    this.call({ op: 'gw-start' }).catch((e) => { this.emit('gwlog', { line: `level=ERROR msg="gw-start failed: ${e.message}"` }); onExit({ code: -1 }); });
    return ee;
  }

  close() { this.agentSrv?.close(); this.playerSrv?.close(); this.ctl?.destroy(); for (const [, w] of this.waiting) w.client.destroy(); }
}
