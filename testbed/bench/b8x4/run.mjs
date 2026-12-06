// B8X4: FCN v4 benchmark with a real Minecraft server (Paper 1.21.11) and
// mineflayer bots. Compares RAW, v3, v4, v4 without compression and v4
// without cache on the same world and the same bot actions.
//
// Run it only through the disk guard:
//   scripts/safe-test.sh --class mc -- node testbed/bench/b8x4/run.mjs --plan main
//
// Plans:
//   pregen  create the test world and fix the measurement spots (not measured)
//   smoke   one short run of each mode (checks the setup)
//   main    scenarios A (chunks), B (players), C (high-frequency), E (cache)
//           at full speed, --reps rounds, Paper restarted every round
//   rates   scenario D (join, reconnect, interactive) at --rates limits
//
// Everything runs from testbed/b8x4-server (its own world, no plugins,
// 127.0.0.1 only, ports below), all processes are started here and only
// those are stopped. Nothing outside testbed/b8x4-server and the results
// directory is written; nothing existing is deleted.
import { spawn, execFile, execFileSync } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import readline from 'node:readline';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import * as disk from '../diskguard.mjs';

const execFileP = promisify(execFile);
const HERE = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.resolve(HERE, '../../..');
const TESTBED = path.join(ROOT, 'testbed');
const BASE_SERVER = path.join(TESTBED, 'server'); // Paper install (jar, libraries) shared read-only
const SERVER_DIR = path.join(TESTBED, 'b8x4-server');
const JAVA = '/opt/homebrew/opt/openjdk@21/bin/java';
const WORLD = 'b8x4-world';
const SEED = '20261205';

export const PORTS = { paper: 25610, gateway: 25587, origin: 17710, shaperRaw: 25620, shaperTunnel: 17720, velocity: 25630, velocityAlt: 25631, capture: 25641 };
const MODES = {
  raw: null,
  v3: { mode: 'v3', extra: '' },
  v4: { mode: 'v4', extra: '' },
  'v4-nocomp': { mode: 'v4', extra: '  compress_level: 0\n' },
  'v4-nocache': { mode: 'v4', extra: '  no_cache: true\n' },
  // V6K2: players connect to a Velocity proxy (as on the VPS); Velocity's
  // backend connection crosses the limited link (vraw) or FCN (vv3, vv4).
  // vv4z: Paper's own compression off (threshold -1), FCN compresses.
  vraw: { velocity: true },
  vv3: { mode: 'v3', extra: '', velocity: true },
  vv4: { mode: 'v4', extra: '', velocity: true },
  vv4z: { mode: 'v4', extra: '', velocity: true, threshold: -1 },
  // FCN-S (this repository): Velocity -> fcns-gateway (disk cache) -> limited
  // link -> fcns-origin -> Paper. The cache and the origin's known set live in
  // the run directory, so they survive process restarts within a run (F4, F5).
  vfcns: { velocity: true, fcns: true },
  // F7D1: the same, but the gateway runs on a remote host (WAN_HOST) and all
  // traffic between Velocity, gateway and origin crosses the real WAN through
  // ssh port forwards (loopback only on the remote side, no public port).
  vfcnswan: { velocity: true, fcns: true, wan: true },
  vrawwan: { velocity: true, wan: true },
};
const WAN = { host: process.env.WAN_HOST, key: process.env.WAN_KEY, rport: 17721, home: null };
const sshArgs = () => ['-F', '/dev/null', '-i', WAN.key, '-o', 'IdentitiesOnly=yes', '-o', 'IdentityAgent=none', '-o', 'BatchMode=yes', '-o', 'StrictHostKeyChecking=yes', '-o', 'ServerAliveInterval=15', WAN.host];
const sshRun = (cmd, input) => execFileSync('ssh', [...sshArgs(), cmd], { input, encoding: 'utf8', timeout: 60000 });

// ---------- limits and safety thresholds ----------
const LIMITS = {
  startFreeGiB: 15, stopFreeGiB: 10, haltFreeGiB: 3,
  maxDiskDropGiB: 3, // unexpected writes: free space may fall at most this much during a campaign
  maxWorldGiB: 2,
  maxSwapGrowMiB: 1024,
  minIdlePct: 10, idleSamples: 5, // 5 x ~2 s below 10 % idle CPU
  maxLoad1: 14,
  minTps: 15, tpsSamples: 3,
  paperHeap: '2G', paperCpus: 4, goProcs: 2,
};

// ---------- args ----------
const args = Object.fromEntries(process.argv.slice(2).reduce((acc, a, i, all) => {
  if (a.startsWith('--')) acc.push([a.slice(2), all[i + 1] && !all[i + 1].startsWith('--') ? all[i + 1] : 'true']);
  return acc;
}, []));
const PLAN = args.plan ?? 'smoke';
const REPS = Number(args.reps ?? (PLAN === 'main' ? 5 : PLAN === 'rates' ? 3 : 1));
const MODE_LIST = (args.modes ?? (['velocity', 'vellight'].includes(args.plan) ? 'vraw,vv3,vv4,vv4z' : ['sendrate', 'fcnsbase'].includes(args.plan) ? 'vraw,vv4' : args.plan === 'wan' ? 'vrawwan,vfcnswan' : 'raw,v3,v4,v4-nocomp,v4-nocache')).split(',');
const RATES = (args.rates ?? '12500000,1250000,625000,125000,64000').split(',').map(Number);
const MAX_BOTS = Number(args['max-bots'] ?? 8);
const CAMPAIGN = args.id ?? `${PLAN}-${new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19)}`;
const OUT_DIR = path.join(TESTBED, 'results', 'b8x4', CAMPAIGN);
for (const m of MODE_LIST) if (!(m in MODES)) throw new Error(`unknown mode ${m}`);

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const log = (...a) => console.error(`[b8x4 ${new Date().toISOString().slice(11, 19)}]`, ...a);

// ---------- owned processes ----------
const owned = []; // {name, proc}
const procInfo = []; // for the record: name, pid, ports, command
function own(name, proc, ports, cmd) {
  owned.push({ name, proc });
  procInfo.push({ name, pid: proc.pid, ports, cmd, startedAt: new Date().toISOString() });
  return proc;
}
async function stopProc(p, graceMs = 8000) {
  if (!p || p.exitCode !== null || p.signalCode !== null) return;
  if (p.wanRemote) { // remote gateway: EOF on stdin makes the wrapper send SIGTERM and wait
    p.stdin.end();
    await Promise.race([new Promise((r) => p.once('exit', r)), sleep(20000)]);
    if (p.exitCode === null && p.signalCode === null) p.kill('SIGTERM');
    return;
  }
  p.kill('SIGTERM');
  await Promise.race([new Promise((r) => p.once('exit', r)), sleep(graceMs)]);
  if (p.exitCode === null && p.signalCode === null) p.kill('SIGKILL');
}
function lines(stream, fn) {
  readline.createInterface({ input: stream }).on('line', fn);
}

// ---------- safety monitor ----------
const safety = { log: [], stopReason: null, baseline: null, idleLow: 0, tpsLow: 0 };
class SafetyStop extends Error {}
function checkStop() {
  if (safety.stopReason) throw new SafetyStop(safety.stopReason);
}
async function sysSample() {
  const [pl, sw] = await Promise.all([
    execFileP('sysctl', ['-n', 'kern.memorystatus_vm_pressure_level']).then((r) => Number(r.stdout.trim())).catch(() => null),
    execFileP('sysctl', ['-n', 'vm.swapusage']).then((r) => r.stdout).catch(() => ''),
  ]);
  const used = /used = ([\d.]+)M/.exec(sw);
  return { t: Date.now(), freeGiB: disk.freeGiB(ROOT), pressure: pl, swapUsedMiB: used ? Number(used[1]) : null, load1: os.loadavg()[0] };
}
async function cpuIdle() {
  // second sample of top is the one measured over the interval
  const { stdout } = await execFileP('top', ['-l', '2', '-n', '0', '-s', '1']).catch(() => ({ stdout: '' }));
  const m = [...stdout.matchAll(/CPU usage: ([\d.]+)% user, ([\d.]+)% sys, ([\d.]+)% idle/g)];
  return m.length ? Number(m[m.length - 1][3]) : null;
}
let monitorTimer = null;
function startMonitor() {
  let busy = false;
  monitorTimer = setInterval(async () => {
    if (busy || safety.stopReason) return;
    busy = true;
    try {
      const s = await sysSample();
      s.idle = await cpuIdle();
      safety.log.push(s);
      if (safety.log.length > 4000) safety.log.splice(0, 1000);
      const b = safety.baseline;
      const stop = (why) => { if (!safety.stopReason) { safety.stopReason = why; log('SAFETY STOP:', why); } };
      if (s.freeGiB < LIMITS.haltFreeGiB) stop(`free disk ${s.freeGiB.toFixed(2)} GiB < ${LIMITS.haltFreeGiB} GiB: all work stopped`);
      else if (s.freeGiB < LIMITS.stopFreeGiB) stop(`free disk ${s.freeGiB.toFixed(2)} GiB < ${LIMITS.stopFreeGiB} GiB`);
      else if (b.freeGiB - s.freeGiB > LIMITS.maxDiskDropGiB) stop(`free disk fell ${(b.freeGiB - s.freeGiB).toFixed(2)} GiB during the campaign (unexpected writes)`);
      if (s.pressure !== null && s.pressure >= 4) stop(`memory pressure critical (${s.pressure})`);
      if (s.pressure !== null && s.pressure >= 2) { safety.pressureHigh = (safety.pressureHigh ?? 0) + 1; if (safety.pressureHigh >= 3) stop(`memory pressure warning for ${safety.pressureHigh} samples`); } else safety.pressureHigh = 0;
      if (s.swapUsedMiB !== null && b.swapUsedMiB !== null && s.swapUsedMiB - b.swapUsedMiB > LIMITS.maxSwapGrowMiB) stop(`swap grew ${(s.swapUsedMiB - b.swapUsedMiB).toFixed(0)} MiB`);
      if (s.idle !== null && s.idle < LIMITS.minIdlePct) { safety.idleLow++; if (safety.idleLow >= LIMITS.idleSamples) stop(`CPU idle below ${LIMITS.minIdlePct}% for ${safety.idleLow} samples`); } else safety.idleLow = 0;
      if (WAN.enabled && (++WAN.tick % 5 === 0)) await wanSample(stop);
      if (s.load1 > LIMITS.maxLoad1) stop(`load average ${s.load1.toFixed(1)} > ${LIMITS.maxLoad1}`);
      const worldGiB = dirGiB(path.join(SERVER_DIR, WORLD));
      if (worldGiB > LIMITS.maxWorldGiB) stop(`test world grew to ${worldGiB.toFixed(2)} GiB`);
    } finally { busy = false; }
  }, 2000);
}
function dirGiB(dir) {
  let total = 0;
  const walk = (d) => {
    let ents;
    try { ents = fs.readdirSync(d, { withFileTypes: true }); } catch { return; }
    for (const e of ents) {
      const p = path.join(d, e.name);
      if (e.isDirectory()) walk(p); else if (e.isFile()) { try { total += fs.statSync(p).size; } catch { /* gone */ } }
    }
  };
  walk(dir);
  return total / 2 ** 30;
}

// ---------- process sampling (CPU time, RSS) ----------
const procStats = new Map(); // pid -> {cpu (s), rss (KiB), maxRss}
function parseCpuTime(s) {
  const p = s.trim().split(/[:-]/).map(Number); // [[d-]h:]m:s.xx
  return p.reduce((acc, x) => acc * 60 + x, 0);
}
let sampleTimer = null;
function startSampler() {
  sampleTimer = setInterval(async () => {
    const pids = owned.filter((o) => o.proc.exitCode === null).map((o) => o.proc.pid);
    if (!pids.length) return;
    const { stdout } = await execFileP('ps', ['-o', 'pid=,time=,rss=', '-p', pids.join(',')]).catch(() => ({ stdout: '' }));
    for (const l of stdout.trim().split('\n')) {
      const [pid, time, rss] = l.trim().split(/\s+/);
      if (!pid) continue;
      const st = procStats.get(Number(pid)) ?? { maxRss: 0 };
      st.cpu = parseCpuTime(time);
      st.rss = Number(rss);
      st.maxRss = Math.max(st.maxRss, st.rss);
      procStats.set(Number(pid), st);
    }
  }, 1000);
}

// ---------- Paper ----------
let paper = null;
const paperOut = [];
function paperListen(re, timeoutMs) {
  return new Promise((resolve, reject) => {
    const start = paperOut.length;
    const t0 = Date.now();
    const iv = setInterval(() => {
      for (let i = start; i < paperOut.length; i++) {
        const m = re.exec(paperOut[i]);
        if (m) { clearInterval(iv); return resolve({ m, i }); }
      }
      if (Date.now() - t0 > timeoutMs) { clearInterval(iv); reject(new Error(`paper: no ${re} in ${timeoutMs} ms`)); }
    }, 50);
  });
}
function console_(cmd) { paper.stdin.write(cmd + '\n'); }

let paperThreshold = 256; // the same for every mode except vv4z
function setupServerDir() {
  fs.mkdirSync(SERVER_DIR, { recursive: true });
  for (const n of ['paper.jar', 'libraries', 'versions', 'cache']) {
    const dst = path.join(SERVER_DIR, n);
    if (!fs.existsSync(dst)) fs.symlinkSync(path.join(BASE_SERVER, n), dst);
  }
  fs.writeFileSync(path.join(SERVER_DIR, 'eula.txt'), 'eula=true\n');
  fs.writeFileSync(path.join(SERVER_DIR, 'server.properties'), `server-ip=127.0.0.1
server-port=${PORTS.paper}
online-mode=false
enforce-secure-profile=false
level-name=${WORLD}
level-seed=${SEED}
level-type=minecraft:normal
generate-structures=true
gamemode=creative
force-gamemode=true
difficulty=peaceful
spawn-monsters=false
spawn-animals=false
spawn-npcs=false
spawn-protection=0
view-distance=12
simulation-distance=6
max-players=20
network-compression-threshold=${paperThreshold}
enable-rcon=false
enable-query=false
enable-status=true
white-list=false
sync-chunk-writes=true
`);
  fs.mkdirSync(path.join(SERVER_DIR, 'plugins'), { recursive: true });
}

async function startPaper() {
  paperOut.length = 0;
  const cmd = ['-n', '10', 'taskpolicy', '-d', 'utility', JAVA, `-Xms1G`, `-Xmx${LIMITS.paperHeap}`,
    `-XX:ActiveProcessorCount=${LIMITS.paperCpus}`, '-XX:+UseG1GC', '-jar', 'paper.jar', '--nogui'];
  paper = own('paper', spawn('nice', cmd, { cwd: SERVER_DIR, stdio: ['pipe', 'pipe', 'pipe'] }), [PORTS.paper], `nice ${cmd.join(' ')}`);
  lines(paper.stdout, (l) => { paperOut.push(l.replace(/\x1b\[[0-9;]*m/g, '')); if (paperOut.length > 20000) paperOut.splice(0, 5000); });
  lines(paper.stderr, (l) => paperOut.push(l));
  await paperListen(/Done \([\d.]+s\)!/, 300000);
  for (const c of ['gamerule doDaylightCycle false', 'gamerule advance_time false', 'gamerule doWeatherCycle false',
    'gamerule advance_weather false', 'gamerule doMobSpawning false', 'gamerule spawn_mobs false',
    'time set 6000', 'weather clear']) console_(c);
  await sleep(1000);
  log(`paper ready (pid ${paper.pid})`);
}
async function stopPaper() {
  if (!paper || paper.exitCode !== null) return;
  console_('stop');
  await Promise.race([new Promise((r) => paper.once('exit', r)), sleep(60000)]);
  await stopProc(paper);
  paper = null;
}
async function tpsMspt() {
  if (!paper) return null;
  console_('tps');
  const t = await paperListen(/TPS from last 1m, 5m, 15m: ([\d.*]+), ([\d.*]+), ([\d.*]+)/, 5000).catch(() => null);
  console_('mspt');
  const head = await paperListen(/Server tick times/, 5000).catch(() => null);
  let mspt = null;
  if (head) {
    await sleep(200);
    const nxt = paperOut[head.i + 1] ?? '';
    const nums = [...nxt.matchAll(/([\d.]+)\/([\d.]+)\/([\d.]+)/g)].map((m) => ({ avg: Number(m[1]), min: Number(m[2]), max: Number(m[3]) }));
    if (nums.length) mspt = { last5s: nums[0], last10s: nums[1], last1m: nums[2] };
  }
  const tps = t ? Number(t.m[1].replace('*', '')) : null;
  if (tps !== null && tps < LIMITS.minTps) { safety.tpsLow++; if (safety.tpsLow >= LIMITS.tpsSamples) safety.stopReason ??= `Paper TPS ${tps} < ${LIMITS.minTps} in ${safety.tpsLow} consecutive checks`; } else safety.tpsLow = 0;
  return { tps1m: tps, mspt };
}

// ---------- FCN ----------
const fcn = { gateway: null, origin: null, out: { gateway: [], origin: [] } };
let fcnPrefix = 'fcn'; // 'fcns' while an FCN-S run is active
let wanRun = false;
function startFCNS(dir) {
  fcnPrefix = 'fcns';
  const key = path.join(dir, 'fcns.key');
  fs.writeFileSync(key, crypto.randomBytes(24).toString('hex'), { mode: 0o600 });
  let gwCfg = `gateway:\n  listen: "127.0.0.1:${PORTS.gateway}"\n  origin_addr: "127.0.0.1:${PORTS.shaperTunnel}"\n  auth_key_file: "${key}"\n` +
    `cache:\n  dir: "${path.join(dir, 'fcns-cache')}"\n  max_bytes: 512MiB\n  min_free_bytes: 5GiB\n  segment_bytes: 64MiB\n  ram_cache_bytes: 8MiB\n`;
  if (wanRun) {
    // the gateway's files live in ~/fcns-wan on the remote host (created by us)
    WAN.home ??= sshRun('echo $HOME').trim();
    const rd = `${WAN.home}/fcns-wan`;
    gwCfg = `gateway:\n  listen: "127.0.0.1:${PORTS.gateway}"\n  origin_addr: "127.0.0.1:${PORTS.shaperTunnel}"\n  auth_key_file: "${rd}/key"\n` +
      `cache:\n  dir: "${rd}/cache"\n  max_bytes: 512MiB\n  min_free_bytes: 5GiB\n  segment_bytes: 64MiB\n  ram_cache_bytes: 8MiB\n`;
    sshRun(`cd "$HOME/fcns-wan" && rm -rf cache key gateway.yaml && umask 077 && cat > key`, fs.readFileSync(key));
    sshRun(`cd "$HOME/fcns-wan" && cat > gateway.yaml`, gwCfg);
  }
  const orCfg = `origin:\n  listen: "127.0.0.1:${PORTS.origin}"\n  target_addr: "127.0.0.1:${PORTS.paper}"\n  auth_key_file: "${key}"\n  known_file: "${path.join(dir, 'known.fcsk')}"\n`;
  fs.writeFileSync(path.join(dir, 'gateway.yaml'), gwCfg);
  fs.writeFileSync(path.join(dir, 'origin.yaml'), orCfg);
  if (WAN.active) return { gwCfg: WAN.gwCfg, orCfg }; // gateway: started by withRun on the VPS
  for (const role of ['origin', 'gateway']) spawnFCN(role, dir);
  return { gwCfg, orCfg };
}
function startFCN(modeKey, dir) {
  const m = MODES[modeKey];
  if (m.fcns) return startFCNS(dir);
  fcnPrefix = 'fcn';
  const common = `  chunk_size: 4096\n  cache_bytes: 67108864\n  cache_resume: false\n${m.extra}`;
  const gwCfg = `gateway:\n  listen: "127.0.0.1:${PORTS.gateway}"\n  origin_addr: "127.0.0.1:${PORTS.shaperTunnel}"\n  mode: "${m.mode}"\n${common}`;
  const orCfg = `origin:\n  listen: "127.0.0.1:${PORTS.origin}"\n  target_addr: "127.0.0.1:${PORTS.paper}"\n${common}`;
  fs.writeFileSync(path.join(dir, 'gateway.yaml'), gwCfg);
  fs.writeFileSync(path.join(dir, 'origin.yaml'), orCfg);
  for (const role of ['origin', 'gateway']) spawnFCN(role, dir);
  return { gwCfg, orCfg };
}
function spawnFCN(role, dir) {
  if (role === 'gateway' && WAN.active) return spawnRemoteGateway(dir);
  const env = { ...process.env, GOMAXPROCS: String(LIMITS.goProcs), GOMEMLIMIT: '512MiB' };
  {
    const bin = wanRun && role === 'gateway' ? path.join(HERE, 'wan-gateway.sh') : path.join(ROOT, 'bin', `${fcnPrefix}-${role}`);
    const cfg = path.join(dir, `${role}.yaml`);
    const p = own(role, spawn('nice', ['-n', '10', bin, '-c', cfg], { env: wanRun ? { ...env, WAN_HOST: WAN.host, WAN_KEY: WAN.key } : env, stdio: ['ignore', 'pipe', 'pipe'] }),
      role === 'origin' ? [PORTS.origin] : [PORTS.gateway], `nice -n 10 ${bin} -c ${cfg}`);
    fcn[role] = p;
    fcn.out[role] = [];
    lines(p.stderr, (l) => { fcn.out[role].push(l); if (fcn.out[role].length > 5000) fcn.out[role].splice(0, 1000); });
  }
}
// Restart FCN processes (their RAM caches are lost; the configs stay).
async function restartFCN(roles, dir) {
  await Promise.all(roles.map((r) => stopProc(fcn[r])));
  for (const r of ['origin', 'gateway']) {
    if (!roles.includes(r)) continue;
    spawnFCN(r, dir);
    await waitLine(fcn.out[r], `${fcnPrefix}-${r} listening`, 10000);
  }
}
async function fcnDump(role) {
  const p = fcn[role];
  if (!p || p.exitCode !== null) return null;
  const out = fcn.out[role];
  const start = out.length;
  if (p.wanRemote) p.stdin.write('usr1\n'); else p.kill('SIGUSR1');
  const end = Date.now() + 3000;
  while (Date.now() < end) {
    for (let i = start; i < out.length; i++) {
      if (out[i].includes('msg="stats dump"')) {
        const tun = /tunnel="((?:[^"\\]|\\.)*)"/.exec(out[i]);
        const rt = /runtime="((?:[^"\\]|\\.)*)"/.exec(out[i]);
        const parse = (m) => (m ? JSON.parse(JSON.parse(`"${m[1]}"`)) : null);
        return { tunnel: parse(tun), runtime: parse(rt) };
      }
    }
    await sleep(20);
  }
  return null;
}
function fcnProblems() {
  const n = (role) => fcn.out[role].filter((l) => /level=(ERROR|WARN)/.test(l)).length;
  return { gatewayWarnErr: n('gateway'), originWarnErr: n('origin') };
}
async function stopFCN() {
  await Promise.all([stopProc(fcn.gateway), stopProc(fcn.origin)]);
  fcn.gateway = fcn.origin = null;
}

// ---------- Velocity (V6K2, test only: 127.0.0.1) ----------
const VEL_JAVA = '/opt/homebrew/opt/openjdk@27/bin/java'; // Velocity 4.3.1 needs Java 25+ (class file 69); Paper stays on Java 21
const VEL_JAR = path.join(TESTBED, 'velocity', 'velocity-4.3.1-45.jar');
const VEL_BASE = path.join(TESTBED, 'velocity', 'run'); // gitignored; holds the generated secret
let velocityEnabled = false; // Paper's proxies.velocity.enabled for this campaign
const velocities = new Map(); // port -> {proc, out}
let velSecret = null;
function velocitySecret() {
  // random per campaign, never printed or recorded
  if (!velSecret) velSecret = [...crypto.getRandomValues(new Uint8Array(24))].map((b) => b.toString(16).padStart(2, '0')).join('');
  return velSecret;
}
function velocityToml(port, backend, onlineMode) {
  const tpl = execFileSyncText('unzip', ['-p', VEL_JAR, 'default-velocity.toml']);
  let t = tpl
    .replace(/^bind = .*$/m, `bind = "127.0.0.1:${port}"`)
    .replace(/^online-mode = .*$/m, `online-mode = ${onlineMode}`)
    .replace(/^force-key-authentication = .*$/m, `force-key-authentication = ${onlineMode}`)
    .replace(/^player-info-forwarding-mode = .*$/m, 'player-info-forwarding-mode = "MODERN"')
    .replace(/^login-ratelimit = .*$/m, 'login-ratelimit = 0') // bots log in from one address
    .replace(/^enable-player-address-logging = .*$/m, 'enable-player-address-logging = false');
  // only one backend; no forced hosts
  t = t.replace(/\[servers\][\s\S]*?\[advanced\]/, `[servers]\nlobby = "127.0.0.1:${backend}"\ntry = [\n    "lobby"\n]\n\n[forced-hosts]\n\n[advanced]`);
  return t;
}
function execFileSyncText(cmd, a) { return execFileSync(cmd, a, { encoding: 'utf8', maxBuffer: 1 << 20 }); }
async function startVelocity(port, backend, { onlineMode = false, secret = velocitySecret() } = {}) {
  const dir = path.join(VEL_BASE, String(port));
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, 'velocity.toml'), velocityToml(port, backend, onlineMode));
  fs.writeFileSync(path.join(dir, 'forwarding.secret'), secret, { mode: 0o600 });
  // no usage metrics from test proxies
  fs.mkdirSync(path.join(dir, 'plugins', 'bStats'), { recursive: true });
  // (all keys present, or Velocity rewrites the file with enabled=true)
  fs.writeFileSync(path.join(dir, 'plugins', 'bStats', 'config.txt'),
    `enabled=false\nserver-uuid=${crypto.randomUUID()}\nlog-errors=false\nlog-sent-data=false\nlog-response-status-text=false\n`);
  const cmd = ['-n', '10', VEL_JAVA, '-Xms256M', '-Xmx512M', '-XX:ActiveProcessorCount=2', '-XX:+UseG1GC', '-jar', VEL_JAR];
  const proc = own('velocity', spawn('nice', cmd, { cwd: dir, stdio: ['pipe', 'pipe', 'pipe'] }), [port], `nice ${cmd.join(' ')} (online-mode=${onlineMode}, backend ${backend})`);
  const out = [];
  lines(proc.stdout, (l) => { out.push(l.replace(/\x1b\[[0-9;]*m/g, '')); if (out.length > 5000) out.splice(0, 1000); });
  lines(proc.stderr, (l) => out.push(l));
  velocities.set(port, { proc, out });
  await waitLine(out, 'Done (', 60000);
  return out;
}
function velocityProblems() {
  const v = velocities.get(PORTS.velocity);
  if (!v) return null;
  return { warnErr: v.out.filter((l) => /\b(WARN|ERROR)\b/.test(l)).length, sample: v.out.filter((l) => /\b(WARN|ERROR)\b/.test(l)).slice(0, 5) };
}
async function stopVelocity(port = PORTS.velocity) {
  const v = velocities.get(port);
  if (!v) return;
  v.proc.stdin.write('shutdown\n');
  await Promise.race([new Promise((r) => v.proc.once('exit', r)), sleep(10000)]);
  await stopProc(v.proc, 3000);
  velocities.delete(port);
}
// Paper side of modern forwarding (test server only; restored afterwards)
function setPaperVelocity(enabled, secret) {
  const f = path.join(SERVER_DIR, 'config', 'paper-global.yml');
  const s = fs.readFileSync(f, 'utf8');
  const m = /(  velocity:\n    enabled: )(\w+)(\n    online-mode: )(\w+)(\n    secret: )([^\n]*)/.exec(s);
  if (!m) throw new Error('paper-global.yml: proxies.velocity section not found');
  const prev = { enabled: m[2], onlineMode: m[4], secret: m[6] };
  // proxies.velocity.online-mode must match velocity.toml; the test proxies run offline (bots have no accounts)
  fs.writeFileSync(f, s.replace(m[0], `${m[1]}${enabled}${m[3]}${enabled ? 'false' : m[4]}${m[5]}${enabled ? `'${secret}'` : prev.secret}`), { mode: 0o600 });
  velocityEnabled = enabled;
  return prev;
}
function restorePaperVelocity(prev) {
  const f = path.join(SERVER_DIR, 'config', 'paper-global.yml');
  const s = fs.readFileSync(f, 'utf8');
  fs.writeFileSync(f, s.replace(/(  velocity:\n    enabled: )\w+(\n    online-mode: )\w+(\n    secret: )[^\n]*/, `$1${prev.enabled}$2${prev.onlineMode}$3${prev.secret}`));
  velocityEnabled = false;
}

// ---------- shaper ----------
let shaper = null;
const shaperOut = [];
async function startShaper(listen, target, rate) {
  shaperOut.length = 0;
  const cmd = ['-n', '10', process.execPath, path.join(HERE, 'shaper.mjs'), String(listen), String(target), String(rate)];
  shaper = own('shaper', spawn('nice', cmd, { stdio: ['pipe', 'pipe', 'inherit'] }), [listen], `nice ${cmd.join(' ')}`);
  lines(shaper.stdout, (l) => shaperOut.push(l));
  const end = Date.now() + 5000;
  while (!shaperOut.some((l) => l.includes('"ready"'))) { if (Date.now() > end) throw new Error('shaper did not start'); await sleep(50); }
}
async function shaperStats() {
  const start = shaperOut.length;
  shaper.stdin.write('stats\n');
  const end = Date.now() + 3000;
  while (Date.now() < end) {
    for (let i = start; i < shaperOut.length; i++) if (shaperOut[i].includes('"down"')) return JSON.parse(shaperOut[i]);
    await sleep(10);
  }
  throw new Error('shaper stats timeout');
}
async function stopShaper() { if (shaper) { shaper.stdin.end(); await stopProc(shaper, 3000); shaper = null; } }

// ---------- bots ----------
let botsProc = null;
const pending = new Map();
let rpcId = 0;
async function startBots() {
  const cmd = ['-n', '10', process.execPath, '--max-old-space-size=1536', path.join(HERE, 'bots.mjs')];
  botsProc = own('bots', spawn('nice', cmd, { cwd: TESTBED, stdio: ['pipe', 'pipe', 'inherit'] }), [], `nice ${cmd.join(' ')}`);
  let ready;
  const readyP = new Promise((r) => { ready = r; });
  lines(botsProc.stdout, (l) => {
    let m;
    try { m = JSON.parse(l); } catch { return; }
    if (m.ready) return ready();
    const p = pending.get(m.id);
    if (p) { pending.delete(m.id); m.ok ? p.resolve(m.result) : p.reject(new Error(m.error)); }
  });
  botsProc.once('exit', () => { for (const [id, p] of pending) { pending.delete(id); p.reject(new Error('bot runner exited')); } });
  await Promise.race([readyP, sleep(15000).then(() => { throw new Error('bots did not start'); })]);
}
function bot(cmd, params = {}, timeoutMs = 300000) {
  const id = ++rpcId;
  return new Promise((resolve, reject) => {
    if (!botsProc || botsProc.exitCode !== null) return reject(new Error('bot runner is not running'));
    pending.set(id, { resolve, reject });
    botsProc.stdin.write(JSON.stringify({ id, cmd, ...params }) + '\n');
    setTimeout(() => { if (pending.delete(id)) reject(new Error(`bot ${cmd} timed out`)); }, timeoutMs);
  });
}
async function stopBots() { if (botsProc) { botsProc.stdin.end(); await stopProc(botsProc, 10000); botsProc = null; } }

// ---------- world spots ----------
const META = path.join(SERVER_DIR, 'b8x4-spots.json');
let spots = null;
async function tp(name, s) { console_(`tp ${name} ${s.x + 0.5} ${s.y} ${s.z + 0.5}`); }

// ---------- measured steps ----------
function pidOf(name) { return owned.filter((o) => o.name === name && o.proc.exitCode === null).map((o) => o.proc.pid).pop(); }
function cpuSnap() {
  const out = {};
  for (const n of ['paper', 'gateway', 'origin', 'shaper', 'bots', 'velocity']) {
    const pid = pidOf(n);
    if (pid && procStats.has(pid)) { const s = procStats.get(pid); out[n] = { cpu: s.cpu, rss: s.rss }; }
  }
  return out;
}
function resetMaxRss() { for (const s of procStats.values()) s.maxRss = s.rss ?? 0; }
function maxRss() {
  const out = {};
  for (const n of ['paper', 'gateway', 'origin', 'shaper', 'bots', 'velocity']) {
    const pid = pidOf(n);
    if (pid && procStats.has(pid)) out[n] = procStats.get(pid).maxRss;
  }
  return out;
}
async function snapshot(ctx) {
  const [sh, go, gg, bc] = await Promise.all([
    shaperStats(),
    ctx.fcn ? fcnDump('origin') : null,
    ctx.fcn ? fcnDump('gateway') : null,
    bot('counters'),
  ]);
  await sleep(1100); // let the CPU sampler catch up
  return { t: Date.now(), shaper: sh, origin: go, gateway: gg, bots: bc, cpu: cpuSnap(), freeGiB: disk.freeGiB(ROOT) };
}
// b - a per numeric field; a missing "before" (tunnel not up yet) counts as
// zero, and a counter that went down was reset (bot reconnected): use b.
function delta(a, b) {
  if (!b) return null;
  const out = {};
  for (const k of Object.keys(b)) if (typeof b[k] === 'number') { const d = b[k] - (a?.[k] ?? 0); out[k] = d < 0 ? b[k] : d; }
  return out;
}
async function step(ctx, name, fn) {
  checkStop();
  const before = await snapshot(ctx);
  resetMaxRss();
  const t0 = Date.now();
  let info = null;
  let error = null;
  try { info = await fn(t0); } catch (e) { if (e instanceof SafetyStop) throw e; error = String(e.message ?? e); }
  await sleep(1500); // trailing frames
  const after = await snapshot(ctx);
  const perf = await tpsMspt();
  const sys = safety.log[safety.log.length - 1] ?? null;
  const cpu = {};
  for (const n of Object.keys(after.cpu)) cpu[n] = { cpuSec: +(after.cpu[n].cpu - (before.cpu[n]?.cpu ?? after.cpu[n].cpu)).toFixed(2) };
  const rss = maxRss();
  for (const n of Object.keys(rss)) (cpu[n] ??= {}).maxRssKiB = rss[n];
  const rec = {
    step: name, durationMs: Date.now() - t0, info, error,
    wire: delta(before.shaper, after.shaper),
    origin: ctx.fcn ? { tunnel: delta(before.origin?.tunnel, after.origin?.tunnel), runtime: delta(before.origin?.runtime, after.origin?.runtime) } : null,
    gateway: ctx.fcn ? { tunnel: delta(before.gateway?.tunnel, after.gateway?.tunnel), runtime: delta(before.gateway?.runtime, after.gateway?.runtime) } : null,
    botPackets: Object.fromEntries(Object.keys(after.bots).map((n) => [n, delta(before.bots[n] ?? {}, after.bots[n])])),
    processes: cpu,
    paper: perf,
    system: sys ? { pressure: sys.pressure, swapUsedMiB: sys.swapUsedMiB, idlePct: sys.idle, load1: sys.load1 } : null,
    diskFreeDeltaGiB: +(after.freeGiB - before.freeGiB).toFixed(3),
    events: await bot('events', { since: t0 }),
  };
  ctx.steps.push(rec);
  const unexpected = rec.events.filter((e) => e.type === 'end' && !e.expected).length;
  log(`${ctx.label} ${name}: down ${rec.wire?.down} up ${rec.wire?.up} B, ${rec.durationMs} ms${error ? ` ERROR ${error}` : ''}${unexpected ? ` disconnects ${unexpected}` : ''}`);
  if (ctx.expectBots && unexpected * 2 >= ctx.expectBots) safety.stopReason ??= `${unexpected} of ${ctx.expectBots} bots disconnected in ${name}`;
  checkStop();
  return rec;
}

// ---------- run setup ----------
let runSeq = 0;
async function withRun(modeKey, rate, label, fn) {
  checkStop();
  runSeq++;
  const dir = path.join(process.env.TMPDIR ?? os.tmpdir(), `b8x4-run-${runSeq}`);
  fs.mkdirSync(dir, { recursive: true });
  const m = MODES[modeKey];
  const isFcn = !!(m?.mode || m?.fcns);
  const viaVelocity = !!m?.velocity;
  const ctx = { mode: modeKey, rate, label, fcn: isFcn, steps: [], run: runSeq, prefix: `r${runSeq}`, startedAt: new Date().toISOString() };
  Object.defineProperty(ctx, 'dir', { value: dir, enumerable: false }); // not saved: a local path
  let cfgs = null;
  wanRun = !!m?.wan;
  let tunnel = null;
  let vpsMon = null;
  try {
    if (wanRun) {
      if (!WAN.host || !WAN.key) throw new Error('WAN_HOST and WAN_KEY are required');
      sshRun('mkdir -p "$HOME/fcns-wan" && test -x "$HOME/fcns-wan/fcns-gateway"');
      // loopback-only forwards: players' side -> remote gateway (or raw path),
      // remote -> home shaper (counts the bytes that cross the WAN)
      const fw = isFcn
        ? ['-L', `${PORTS.gateway}:127.0.0.1:${PORTS.gateway}`, '-R', `${PORTS.shaperTunnel}:127.0.0.1:${PORTS.shaperTunnel}`]
        : ['-L', `${PORTS.gateway}:127.0.0.1:${WAN.rport}`, '-R', `${WAN.rport}:127.0.0.1:${PORTS.shaperRaw}`];
      tunnel = own('wan-tunnel', spawn('ssh', ['-N', '-o', 'ExitOnForwardFailure=yes', ...fw, ...sshArgs()], { stdio: ['ignore', 'ignore', 'pipe'] }), [PORTS.gateway], 'ssh -N (WAN forwards)');
      lines(tunnel.stderr, (l) => log('wan-tunnel:', l));
      ctx.vps = [];
      vpsMon = spawn('ssh', [...sshArgs(), 'bash -s'], { stdio: ['pipe', 'pipe', 'ignore'] });
      vpsMon.stdin.write(`while :; do echo "$(date +%s) $(awk '/MemAvailable/{print $2}' /proc/meminfo) $(cut -d' ' -f1 /proc/loadavg) $(ps -C fcns-gateway -o rss=,cputime= | head -1 | awk '{print $1" "$2}')"; sleep 5; done\n`);
      lines(vpsMon.stdout, (l) => {
        const [t, mem, load, rss, cpu] = l.split(' ');
        ctx.vps.push({ t: Number(t) * 1000, memAvailKiB: Number(mem), load1: Number(load), gwRssKiB: Number(rss) || null, gwCpu: cpu ?? null });
        if (Number(load) > 3) safety.stopReason ??= `VPS load ${load} > 3`;
        if (Number(mem) < 120000) safety.stopReason ??= `VPS MemAvailable ${mem} KiB < 120000`;
      });
      await sleep(1500);
      if (tunnel.exitCode !== null) throw new Error('ssh forward failed to start');
    }
    if (m?.wan) await wanPrepareRun(ctx);
    if (isFcn && m?.wan) {
      cfgs = startFCN(modeKey, dir);
      spawnFCN('origin', dir);
      await startShaper(PORTS.shaperTunnel, PORTS.origin, rate);
      await waitLine(fcn.out.origin, 'fcns-origin listening', 10000);
      await startWanTunnel();
      spawnFCN('gateway', dir);
      await waitLine(fcn.out.gateway, 'fcns-gateway listening', 30000);
      ctx.port = PORTS.gateway;
      ctx.wan = { host: 'VPS (ConoHa)', path: 'SSH -L/-R (not WireGuard)', remoteGateway: `127.0.0.1:${WAN.gwPort}`, remoteTunnel: `127.0.0.1:${WAN.tunPort}` };
    } else if (isFcn) {
      cfgs = startFCN(modeKey, dir);
      await startShaper(PORTS.shaperTunnel, PORTS.origin, rate);
      await waitLine(fcn.out.origin, `${fcnPrefix}-origin listening`, 10000);
      await waitLine(fcn.out.gateway, `${fcnPrefix}-gateway listening`, 15000);
      ctx.port = PORTS.gateway;
    } else {
      await startShaper(PORTS.shaperRaw, PORTS.paper, rate);
      ctx.port = wanRun ? PORTS.gateway : PORTS.shaperRaw;
    }
    if (viaVelocity) {
      // players reach Velocity; Velocity's backend is the FCN gateway or the raw link
      await startVelocity(PORTS.velocity, ctx.port, { onlineMode: false });
      ctx.backendPort = ctx.port;
      ctx.port = PORTS.velocity;
      ctx.velocity = true;
    }
    await startBots();
    await fn(ctx);
  } catch (e) {
    ctx.error = String(e.stack ?? e);
    if (e instanceof SafetyStop) { ctx.safetyStop = e.message; }
    log(`${label} failed: ${e.message}`);
  } finally {
    await stopBots();
    if (viaVelocity) { ctx.velocityProblems = velocityProblems(); await stopVelocity(); }
    if (isFcn) { ctx.fcnProblems = fcnProblems(); await stopFCN(); }
    await stopShaper();
    if (vpsMon) vpsMon.kill('SIGTERM');
    if (tunnel) await stopProc(tunnel, 3000);
    wanRun = false;
  }
  ctx.configs = cfgs;
  return ctx;
}
async function waitLine(arr, text, ms) {
  const end = Date.now() + ms;
  while (Date.now() < end) { if (arr.some((l) => l.includes(text))) return; await sleep(50); }
  throw new Error(`no "${text}"`);
}
function saveRun(ctx, plan, rep) {
  const dir = path.join(OUT_DIR, 'runs');
  fs.mkdirSync(dir, { recursive: true });
  const f = path.join(dir, `${plan}-rep${rep}-${ctx.mode}-rate${ctx.rate}.json`);
  fs.writeFileSync(f, JSON.stringify({ plan, rep, ...ctx }, null, 1));
}

// ---------- scenarios ----------
const QUIET = (rate) => (rate && rate < 1000000 ? 6000 : 4000);

// A (chunks) + E (cache situations), one bot, then a second bot in the same area.
async function scenarioA(ctx) {
  const a = `${ctx.prefix}a`;
  const b = `${ctx.prefix}b`;
  const q = QUIET(ctx.rate);
  ctx.expectBots = 1;
  await step(ctx, 'A1_first_join_vd8', async (t0) => {
    const [c] = await bot('connect', { names: [a], port: ctx.port, vd: 8 });
    if (!c.ok) throw new Error(c.err);
    await tp(a, spots.spawn);
    const [ch] = await bot('chunks', { names: [a], since: t0, quietMs: q });
    return { login: c, chunks: ch };
  });
  await step(ctx, 'A2_new_area_vd8', async (t0) => { await tp(a, spots.area1); return (await bot('chunks', { names: [a], since: t0, quietMs: q }))[0]; });
  await step(ctx, 'A3_revisit_vd8', async (t0) => { await tp(a, spots.spawn); return (await bot('chunks', { names: [a], since: t0, quietMs: q }))[0]; });
  await step(ctx, 'A4_reconnect_vd8', async (t0) => {
    await bot('quit', { names: [a] });
    const [c] = await bot('connect', { names: [a], port: ctx.port, vd: 8 });
    if (!c.ok) throw new Error(c.err);
    const [ch] = await bot('chunks', { names: [a], since: t0, quietMs: q });
    return { login: c, chunks: ch };
  });
  for (const vd of [4, 8, 12]) {
    await step(ctx, `A5_view_distance_${vd}`, async (t0) => {
      await bot('setvd', { names: [a], vd });
      if (vd === 4) await tp(a, spots.area2);
      return (await bot('chunks', { names: [a], since: t0, quietMs: q }))[0];
    });
  }
  ctx.expectBots = 2;
  await step(ctx, 'A6_second_bot_same_area', async (t0) => {
    const [c] = await bot('connect', { names: [b], port: ctx.port, vd: 12 });
    if (!c.ok) throw new Error(c.err);
    await tp(b, spots.area2);
    const [ch] = await bot('chunks', { names: [b], since: t0, quietMs: q });
    return { login: c, chunks: ch };
  });
  await bot('quit', { names: [a, b] });
}

// B: 1, 2, 4, 8 players joining together and moving in one area.
async function scenarioB(ctx) {
  for (const n of [1, 2, 4, 8].filter((x) => x <= MAX_BOTS)) {
    const names = Array.from({ length: n }, (_, i) => `${ctx.prefix}p${n}_${i}`);
    ctx.expectBots = n;
    const rec = await step(ctx, `B_players_${n}`, async (t0) => {
      const logins = await bot('connect', { names, port: ctx.port, vd: 6 });
      const ok = logins.filter((l) => l.ok).map((l) => l.name);
      for (const nm of ok) await tp(nm, spots.areaB);
      const ch = await bot('chunks', { names: ok, since: t0, quietMs: QUIET(ctx.rate) });
      await bot('walk', { names: ok, ms: 10000 });
      const chats = ok.length ? await bot('chat', { name: ok[0], n: 5, intervalMs: 500 }) : null;
      return { logins, chunks: ch, chat: chats };
    });
    await bot('quit', { names });
    const fails = rec.info?.logins?.filter((l) => !l.ok).length ?? n;
    const tps = rec.paper?.tps1m;
    if (fails || (tps !== null && tps < 18) || rec.error) { ctx.bStoppedAt = { n, reason: rec.error ?? `logins failed ${fails}, tps ${tps}` }; log(`B: not going beyond ${n} players: ${ctx.bStoppedAt.reason}`); break; }
  }
}

// C: four bots acting at once next to 30 moving entities.
async function scenarioC(ctx) {
  const names = [1, 2, 3, 4].map((i) => `${ctx.prefix}c${i}`);
  ctx.expectBots = 4;
  await bot('connect', { names, port: ctx.port, vd: 6 });
  // c1 builds at the platform centre, c2/c3 stand at its corners, c4 walks on
  // the ground below; the chickens are on the ground too (entity updates
  // reach every bot, but nothing stands on the build spots)
  const st = stand(spots.areaC);
  await tp(names[0], st);
  await tp(names[1], { ...st, x: st.x + 3, z: st.z + 3 });
  await tp(names[2], { ...st, x: st.x - 3, z: st.z + 3 });
  await tp(names[3], spots.areaC);
  console_(`give ${names[0]} minecraft:stone 64`);
  console_(`op ${names[1]}`);
  await bot('chunks', { names, since: Date.now(), quietMs: QUIET(ctx.rate) });
  await step(ctx, 'C_high_frequency', async () => {
    const g = spots.areaC;
    for (let i = 0; i < 30; i++) console_(`summon minecraft:chicken ${g.x + (i % 6) - 3} ${g.y + 1} ${g.z + Math.floor(i / 6) - 3}`);
    const [blocks, inv, chat] = await Promise.all([
      bot('blocks', { name: names[0], n: 12 }),
      bot('give', { name: names[1], n: 20, intervalMs: 300 }),
      bot('chat', { name: names[2], n: 15, intervalMs: 700 }),
      bot('walk', { names: [names[3]], ms: 15000 }),
    ]);
    return { blocks, inventory: inv, chat };
  });
  console_('kill @e[type=minecraft:chicken]');
  await bot('quit', { names });
}

// D: on a limited link: join with chat probes during the load, reconnect,
// then interactive actions on a loaded area.
async function scenarioD(ctx) {
  const a = `${ctx.prefix}a`;
  const q = QUIET(ctx.rate);
  ctx.expectBots = 1;
  const probe = Math.max(10, Math.ceil(16_000_000 / Math.max(ctx.rate, 64000) / 8)); // enough probes to cover the load
  await step(ctx, 'D1_join_load_vd8', async (t0) => {
    const [c] = await bot('connect', { names: [a], port: ctx.port, vd: 8, timeoutMs: 120000 });
    if (!c.ok) throw new Error(c.err);
    await tp(a, spots.spawn);
    const [ch, chat] = await Promise.all([
      bot('chunks', { names: [a], since: t0, quietMs: q, timeoutMs: 400000 }, 450000),
      bot('chat', { name: a, n: Math.min(probe, 60), intervalMs: 1000, timeoutMs: 15000 }, 450000),
    ]);
    return { login: c, chunks: ch[0], chat };
  });
  await step(ctx, 'D2_reconnect_vd8', async (t0) => {
    await bot('quit', { names: [a] });
    const [c] = await bot('connect', { names: [a], port: ctx.port, vd: 8, timeoutMs: 120000 });
    if (!c.ok) throw new Error(c.err);
    const [ch] = await bot('chunks', { names: [a], since: t0, quietMs: q, timeoutMs: 400000 }, 450000);
    return { login: c, chunks: ch };
  });
  console_(`give ${a} minecraft:stone 64`);
  console_(`op ${a}`);
  await tp(a, stand(spots.spawn)); // same chunks, on the platform
  await sleep(1500);
  await step(ctx, 'D3_interactive', async () => {
    const blocks = await bot('blocks', { name: a, n: 8 });
    const inv = await bot('give', { name: a, n: 10, intervalMs: 300 });
    const chat = await bot('chat', { name: a, n: 10, intervalMs: 500, timeoutMs: 15000 });
    return { blocks, inventory: inv, chat };
  });
  await bot('quit', { names: [a] });
}

// ---------- probe: where does an interactive packet wait on a slow link? ----------
// Samples every 250 ms during a D1-style join: kernel socket queues of every
// hop (netstat Recv-Q/Send-Q), the shaper queue, FCN bytes in flight, and
// the client's chunk batches and chat round trips.
async function netQueues() {
  const { stdout } = await execFileP('netstat', ['-an', '-p', 'tcp']).catch(() => ({ stdout: '' }));
  const ports = new Set(Object.values(PORTS).map(String));
  const out = [];
  for (const l of stdout.split('\n')) {
    const f = l.trim().split(/\s+/);
    if (f.length < 6 || !f[0].startsWith('tcp') || f[5] !== 'ESTABLISHED') continue;
    const lp = f[3].split('.').pop();
    const rp = f[4].split('.').pop();
    if (!f[3].startsWith('127.0.0.1') || !(ports.has(lp) || ports.has(rp))) continue;
    out.push({ local: Number(lp), remote: Number(rp), recvQ: Number(f[1]), sendQ: Number(f[2]) });
  }
  return out;
}
// opt.n: chat messages (1 s apart); opt.give: also time "/give" round trips
// (an operation the server must confirm), offset by 0.5 s from the chat.
async function scenarioProbe(ctx, opt = {}) {
  const n = opt.n ?? 30;
  const a = `${ctx.prefix}a`;
  ctx.expectBots = 1;
  const timeline = [];
  let sampling = true;
  const sampler = (async () => {
    while (sampling) {
      const t = Date.now();
      const [nq, sh, od, gd] = await Promise.all([netQueues(), shaperStats(), ctx.fcn ? fcnDump('origin') : null, ctx.fcn ? fcnDump('gateway') : null]);
      timeline.push({ t, net: nq, shaper: sh, originAppIn: od?.tunnel?.AppIn ?? null, originWireOut: od?.tunnel?.WireOut ?? null, gatewayAppOut: gd?.tunnel?.AppOut ?? null });
      await sleep(Math.max(0, 250 - (Date.now() - t)));
    }
  })();
  await step(ctx, 'P1_join_load_vd8', async (t0) => {
    const [c] = await bot('connect', { names: [a], port: ctx.port, vd: 8, timeoutMs: 120000 });
    if (!c.ok) throw new Error(c.err);
    if (opt.give) console_(`op ${a}`);
    await tp(a, spots.spawn);
    const rpcMs = n * 31000 + 60000;
    const [ch, chat, give] = await Promise.all([
      bot('chunks', { names: [a], since: t0, quietMs: QUIET(ctx.rate), timeoutMs: 400000 }, 450000),
      bot('chat', { name: a, n, intervalMs: 1000, timeoutMs: 30000 }, rpcMs),
      opt.give ? sleep(500).then(() => bot('give', { name: a, n, intervalMs: 1000, timeoutMs: 30000 }, rpcMs)) : null,
    ]);
    const trace = await bot('trace', { name: a, since: t0 });
    return { login: c, chunks: ch[0], chat, give, trace };
  });
  sampling = false;
  await sampler;
  ctx.timeline = timeline;
  await bot('quit', { names: [a] });
}
function setSendRate(r) {
  const f = path.join(SERVER_DIR, 'config', 'paper-global.yml');
  if (!fs.existsSync(f)) return null;
  const s = fs.readFileSync(f, 'utf8');
  const old = /player-max-chunk-send-rate: ([-\d.]+)/.exec(s)?.[1];
  fs.writeFileSync(f, s.replace(/player-max-chunk-send-rate: [-\d.]+/, `player-max-chunk-send-rate: ${r}`));
  return old;
}

// ---------- plans ----------
function rotate(list, k) { return list.map((_, i) => list[(i + k) % list.length]); }

async function pregen() {
  // Visit every measurement area at view distance 12 so later runs read the
  // same generated chunks; record a landing spot on solid ground for each.
  const out = {};
  await withRun('raw', 0, 'pregen', async (ctx) => {
    const n = `${ctx.prefix}gen`;
    const [c] = await bot('connect', { names: [n], port: ctx.port, vd: 12 });
    if (!c.ok) throw new Error(c.err);
    const want = { spawn: [0, 0], area1: [1600, 0], area2: [0, 1600], areaB: [-1600, 0], areaC: [0, -1600] };
    for (const [k, [x0, z0]] of Object.entries(want)) {
      let found = null;
      for (let i = 0; i < 12 && !found; i++) {
        const x = x0 + i * 48;
        const z = z0;
        const t0 = Date.now();
        console_(`tp ${n} ${x + 0.5} 200 ${z + 0.5}`);
        await bot('chunks', { names: [n], since: t0, quietMs: 3000, timeoutMs: 180000 }, 200000);
        await sleep(6000); // fall to the ground
        const b = await bot('below', { name: n });
        log(`pregen ${k} try ${x},${z}: ${JSON.stringify(b)}`);
        if (b && b.onGround && b.below && !/water|lava|leaves|ice/.test(b.below)) found = { x: b.x, y: b.y, z: b.z, below: b.below };
      }
      if (!found) throw new Error(`no solid spot for ${k}`);
      out[k] = found;
    }
    await bot('quit', { names: [n] });
  });
  console_('save-all flush');
  await paperListen(/Saved the game|save-all|Saving/, 60000).catch(() => {});
  fs.writeFileSync(META, JSON.stringify(out, null, 1));
  log('spots', JSON.stringify(out));
}

// A floating stone floor (y 149) where bots place blocks, so block actions
// do not depend on terrain or water. Idempotent; needs the chunks loaded.
const STAND_Y = 150;
const stand = (c) => ({ x: c.x, y: STAND_Y, z: c.z });
function platform(c) {
  console_(`fill ${c.x - 4} ${STAND_Y - 1} ${c.z - 4} ${c.x + 4} ${STAND_Y - 1} ${c.z + 4} minecraft:stone`);
}

async function warm() {
  // Discarded pass after each Paper start (JIT, OS file cache).
  const ctx = await withRun(velocityEnabled ? 'vraw' : 'raw', 0, 'warm', async (c) => {
    const a = `${c.prefix}w`;
    await bot('connect', { names: [a], port: c.port, vd: 12 });
    for (const s of [spots.spawn, spots.area1, spots.area2, spots.areaB, spots.areaC]) {
      const t0 = Date.now();
      await tp(a, s);
      await bot('chunks', { names: [a], since: t0, quietMs: 1500 });
      if (s === spots.spawn || s === spots.areaC) { platform(s); await sleep(500); }
    }
    await bot('quit', { names: [a] });
  });
  if (ctx.error) throw new Error(`warm-up failed: ${ctx.error}`);
}

async function planMain(modes, reps, label) {
  for (let rep = 1; rep <= reps; rep++) {
    await startPaper();
    await warm();
    for (const m of rotate(modes, rep - 1)) {
      const ctx = await withRun(m, 0, `${label} rep${rep} ${m}`, async (c) => {
        await scenarioA(c);
        await scenarioB(c);
        await scenarioC(c);
      });
      saveRun(ctx, label, rep);
      if (ctx.safetyStop) return;
    }
    await stopPaper();
  }
}

async function planRates(modes, rates, reps) {
  for (const rate of rates) {
    // the slow rates compare all variants; the fast ones only raw, v3, v4
    const ms = rate >= 1000000 ? modes.filter((m) => ['raw', 'v3', 'v4'].includes(m)) : modes;
    await startPaper();
    await warm();
    for (let rep = 1; rep <= reps; rep++) {
      for (const m of rotate(ms, rep - 1)) {
        const ctx = await withRun(m, rate, `rates ${rate} rep${rep} ${m}`, scenarioD);
        saveRun(ctx, 'rates', rep);
        if (ctx.safetyStop) return;
      }
    }
    await stopPaper();
  }
}

// ---------- V6K2: Velocity ----------
// Checks with 1-2 bots: login through Velocity with modern forwarding, and
// three ways around it that must fail.
async function planVelAuth() {
  const prev = setPaperVelocity(true, velocitySecret());
  const res = { checks: {} };
  const velLines = (port, name) => (velocities.get(port)?.out ?? []).filter((l) => l.includes(name) || /disconnect|kick|verify|authenticat/i.test(l)).slice(-8);
  try {
    await startPaper();
    for (const mode of ['vraw', 'vv4']) {
      const ctx = await withRun(mode, 0, `velauth ${mode}`, async (c) => {
        const ok = `${c.prefix}ok`;
        const [r1] = await bot('connect', { names: [ok], port: c.port, vd: 4, timeoutMs: 30000 });
        await sleep(1500);
        res.checks[`${mode}: login through Velocity (modern forwarding)`] = { expect: 'joins', result: r1, paperLog: paperOut.filter((l) => l.includes(ok)).slice(0, 4) };
        await bot('quit', { names: [ok] });
        // bypass Velocity: straight to the backend entry point (FCN gateway or the link to Paper)
        const byp = `${c.prefix}bypass`;
        const [r2] = await bot('connect', { names: [byp], port: c.backendPort, vd: 4, timeoutMs: 20000 });
        await sleep(1000);
        res.checks[`${mode}: client connects to the backend entry (port ${c.backendPort}) without Velocity`] = { expect: 'refused by Paper', result: r2, paperLog: paperOut.filter((l) => l.includes(byp) || /velocity|forward/i.test(l)).slice(-4) };
        await bot('quit', { names: [byp] });
        if (mode !== 'vraw') return;
        const dir = `${c.prefix}direct`;
        const [r3] = await bot('connect', { names: [dir], port: PORTS.paper, vd: 4, timeoutMs: 20000 });
        res.checks['client connects to Paper directly'] = { expect: 'refused', result: r3, paperLog: paperOut.filter((l) => l.includes(dir)).slice(-4) };
        await bot('quit', { names: [dir] });
        // a proxy that does not know the secret
        await startVelocity(PORTS.velocityAlt, c.backendPort, { onlineMode: false, secret: `wrong-${crypto.randomUUID()}` });
        const ws = `${c.prefix}wrongsec`;
        const [r4] = await bot('connect', { names: [ws], port: PORTS.velocityAlt, vd: 4, timeoutMs: 20000 });
        res.checks['proxy with a wrong forwarding secret'] = { expect: 'refused by Paper', result: r4, velocityLog: velLines(PORTS.velocityAlt, ws) };
        await bot('quit', { names: [ws] });
        await stopVelocity(PORTS.velocityAlt);
        // Velocity in online mode: a client without a Microsoft account session
        await startVelocity(PORTS.velocityAlt, c.backendPort, { onlineMode: true });
        const un = `${c.prefix}unauth`;
        const [r5] = await bot('connect', { names: [un], port: PORTS.velocityAlt, vd: 4, timeoutMs: 20000 });
        res.checks['online-mode Velocity, unauthenticated (offline) client'] = { expect: 'refused (no Mojang session)', result: r5, velocityLog: velLines(PORTS.velocityAlt, un) };
        await bot('quit', { names: [un] });
        await stopVelocity(PORTS.velocityAlt);
      });
      if (ctx.error) res.checks[`${mode}: run error`] = ctx.error.slice(0, 300);
    }
    // what listens where
    const pids = owned.filter((o) => o.proc.exitCode === null).map((o) => o.proc.pid).join(',');
    res.listening = (await execFileP('lsof', ['-nP', '-a', '-iTCP', '-sTCP:LISTEN', '-p', pids]).catch((e) => ({ stdout: e.stdout ?? '' }))).stdout
      .split('\n').slice(1).filter(Boolean).map((l) => { const f = l.split(/\s+/); return `${f[0]} ${f[8]}`; });
  } finally {
    await stopPaper();
    restorePaperVelocity(prev);
  }
  res.velocityJar = { file: path.basename(VEL_JAR), sha256: crypto.createHash('sha256').update(fs.readFileSync(VEL_JAR)).digest('hex') };
  fs.writeFileSync(path.join(OUT_DIR, 'auth.json'), JSON.stringify(res, null, 1));
  for (const [k, v] of Object.entries(res.checks)) log(`${k}: expect ${v.expect ?? ''} -> ${JSON.stringify(v.result ?? v)}`);
}

// Measurements: A+B at full speed and D at --rates[0] (1 Mbps), each mode,
// --reps rounds. vv4z needs Paper restarted with compression off.
async function planVelocity(modes, reps) {
  const prev = setPaperVelocity(true, velocitySecret());
  try {
    for (const thr of [256, -1]) {
      const ms = modes.filter((m) => (MODES[m].threshold ?? 256) === thr);
      if (!ms.length) continue;
      paperThreshold = thr;
      setupServerDir();
      await startPaper();
      await warm();
      for (let rep = 1; rep <= reps; rep++) {
        for (const m of rotate(ms, rep - 1)) {
          const a = await withRun(m, 0, `velocity rep${rep} ${m}`, async (c) => { await scenarioA(c); await scenarioB(c); });
          saveRun(a, 'velmain', rep);
          if (a.safetyStop) return;
          const d = await withRun(m, RATES[0], `velocity ${RATES[0]} rep${rep} ${m}`, scenarioD);
          saveRun(d, 'velrates', rep);
          if (d.safetyStop) return;
        }
      }
      await stopPaper();
    }
  } finally {
    await stopPaper();
    paperThreshold = 256;
    setupServerDir();
    restorePaperVelocity(prev);
  }
}

// ---------- N7V4: encryption termination, light runs ----------
function offlineUUID(name) {
  const h = crypto.createHash('md5').update(`OfflinePlayer:${name}`).digest();
  h[6] = (h[6] & 0x0f) | 0x30;
  h[8] = (h[8] & 0x3f) | 0x80;
  const x = h.toString('hex');
  return `${x.slice(0, 8)}-${x.slice(8, 12)}-${x.slice(12, 16)}-${x.slice(16, 20)}-${x.slice(20)}`;
}
function readVarInt(b, o) {
  let v = 0;
  for (let i = 0; i < 5 && o + i < b.length; i++) {
    v |= (b[o + i] & 0x7f) << (7 * i);
    if (!(b[o + i] & 0x80)) return [v, i + 1];
  }
  return [null, 0];
}
function entropy(b) {
  if (!b.length) return null;
  const n = new Array(256).fill(0);
  for (const x of b) n[x]++;
  return -n.filter(Boolean).reduce((a, c) => a + (c / b.length) * Math.log2(c / b.length), 0);
}
// What an observer between player and Velocity sees (records from SHAPER_DUMP).
function analyzeCapture(file, markers) {
  const raw = fs.existsSync(file) ? fs.readFileSync(file) : Buffer.alloc(0);
  const dir = { up: [], down: [] };
  for (let o = 0; o + 5 <= raw.length;) { const len = raw.readUInt32BE(o + 1); dir[raw[o] ? 'down' : 'up'].push(raw.subarray(o + 5, o + 5 + len)); o += 5 + len; }
  const up = Buffer.concat(dir.up);
  const down = Buffer.concat(dir.down);
  const firstPackets = (b, n) => { const out = []; let o = 0; for (let i = 0; i < n && o < b.length; i++) { const [len, k] = readVarInt(b, o); if (len == null || len <= 0 || o + k + len > b.length) break; const [id] = readVarInt(b, o + k); out.push({ len, id }); o += k + len; } return { packets: out, plainBytes: o }; };
  const d = firstPackets(down, 1);
  const u = firstPackets(up, 3);
  const after = down.subarray(d.plainBytes);
  return {
    bytes: { up: up.length, down: down.length },
    firstServerPacket: d.packets[0] ?? null, // 0x01 Encryption Request, 0x03 Set Compression
    firstClientPackets: u.packets, // handshake 0x00, login start 0x00, then 0x01 Encryption Response if any
    serverBytesAfterFirstPacket: after.length,
    entropyAfterFirstPacket: after.length ? +entropy(after).toFixed(3) : null,
    markersInPlaintext: Object.fromEntries(Object.entries(markers).map(([k, v]) => [k, up.includes(Buffer.from(v)) || down.includes(Buffer.from(v))])),
  };
}
async function captureProxy(listen, target, file) {
  const p = own('capture', spawn(process.execPath, [path.join(HERE, 'shaper.mjs'), String(listen), String(target), '0'], { env: { ...process.env, SHAPER_DUMP: file }, stdio: ['pipe', 'pipe', 'inherit'] }), [listen], `node shaper.mjs ${listen} ${target} 0 (SHAPER_DUMP)`);
  await new Promise((r) => p.stdout.once('data', r));
  return p;
}
// 3.1/3.2: is player<->Velocity encrypted (online mode) and plaintext otherwise?
async function planVelCrypt() {
  const prev = setPaperVelocity(true, velocitySecret());
  const res = {};
  try {
    await startPaper();
    const ctx = await withRun('vraw', 0, 'velcrypt', async (c) => {
      for (const online of [false, true]) {
        const label = online ? 'online-mode Velocity' : 'offline-mode Velocity (test proxies)';
        const file = path.join(process.env.TMPDIR ?? os.tmpdir(), `capture-${online}.bin`);
        await startVelocity(PORTS.velocityAlt, c.backendPort, { onlineMode: online });
        const cap = await captureProxy(PORTS.capture, PORTS.velocityAlt, file);
        const name = `${c.prefix}cap${online ? 1 : 0}`;
        const marker = `b8x4-plaintext-marker-${online ? 1 : 0}`;
        const [r1] = await bot('connect', { names: [name], port: PORTS.capture, vd: 2, timeoutMs: 20000 });
        if (r1.ok) { await bot('chat', { name, n: 1, intervalMs: 300 }).catch(() => null); await bot('quit', { names: [name] }); }
        await sleep(1000);
        cap.stdin.end();
        await stopProc(cap, 3000);
        await stopVelocity(PORTS.velocityAlt);
        res[label] = { login: r1, capture: analyzeCapture(file, { playerName: name, chatMarker: 'b8x4-' + name, kickText: '無効なセッション' }) };
        void marker;
      }
    });
    if (ctx.error) res.error = ctx.error.slice(0, 300);
  } finally {
    await stopPaper();
    restorePaperVelocity(prev);
  }
  fs.writeFileSync(path.join(OUT_DIR, 'encryption.json'), JSON.stringify(res, null, 1));
  for (const [k, v] of Object.entries(res)) log(k, JSON.stringify(v).slice(0, 600));
}

// Light scenarios (1-2 bots)
async function scenarioALight(ctx) {
  const a = `${ctx.prefix}a`;
  const q = QUIET(ctx.rate);
  ctx.expectBots = 1;
  await step(ctx, 'A1_first_join_vd8', async (t0) => {
    const [c] = await bot('connect', { names: [a], port: ctx.port, vd: 8 });
    if (!c.ok) throw new Error(c.err);
    await tp(a, spots.spawn);
    return { login: c, chunks: (await bot('chunks', { names: [a], since: t0, quietMs: q }))[0] };
  });
  await step(ctx, 'A2_new_area_vd8', async (t0) => { await tp(a, spots.area1); return (await bot('chunks', { names: [a], since: t0, quietMs: q }))[0]; });
  await step(ctx, 'A3_revisit_vd8', async (t0) => { await tp(a, spots.spawn); return (await bot('chunks', { names: [a], since: t0, quietMs: q }))[0]; });
  await step(ctx, 'A4_reconnect_vd8', async (t0) => {
    await bot('quit', { names: [a] });
    const [c] = await bot('connect', { names: [a], port: ctx.port, vd: 8 });
    if (!c.ok) throw new Error(c.err);
    return { login: c, chunks: (await bot('chunks', { names: [a], since: t0, quietMs: q }))[0] };
  });
  await bot('quit', { names: [a] });
}
// Round trips on a loaded, idle connection (what Velocity / FCN add)
async function scenarioLatency(ctx) {
  const a = `${ctx.prefix}l`;
  ctx.expectBots = 1;
  await bot('connect', { names: [a], port: ctx.port, vd: 4 });
  await tp(a, stand(spots.spawn));
  await bot('chunks', { names: [a], since: Date.now(), quietMs: 3000 });
  console_(`give ${a} minecraft:stone 64`);
  console_(`op ${a}`);
  await sleep(1000);
  await step(ctx, 'L_idle_round_trips', async () => ({
    chat: await bot('chat', { name: a, n: 30, intervalMs: 200 }),
    inventory: await bot('give', { name: a, n: 20, intervalMs: 200 }),
    blocks: await bot('blocks', { name: a, n: 8 }),
  }));
  await bot('quit', { names: [a] });
}
// 3.5: two players, repeated logins: Paper must see each player's own
// identity (forwarding verified by Paper's MAC check) every time.
async function scenarioIntegrity(ctx) {
  const names = [`${ctx.prefix}i1`, `${ctx.prefix}i2`];
  ctx.expectBots = 2;
  await step(ctx, 'I_identity_repeated_logins', async () => {
    const logins = [];
    for (let round = 0; round < 3; round++) {
      logins.push(...await bot('connect', { names, port: ctx.port, vd: 2, timeoutMs: 30000 }));
      await sleep(1500);
      await bot('quit', { names });
      await sleep(500);
    }
    const seen = {};
    for (const n of names) seen[n] = [...new Set(paperOut.map((l) => new RegExp(`UUID of player ${n} is ([0-9a-f-]+)`).exec(l)?.[1]).filter(Boolean))];
    const expected = Object.fromEntries(names.map((n) => [n, offlineUUID(n)]));
    const ok = names.every((n) => seen[n].length === 1 && seen[n][0] === expected[n]);
    return { logins: logins.map((l) => ({ name: l.name, ok: l.ok, err: l.err })), uuidsSeenByPaper: seen, expected, identityOk: ok, loginFailures: logins.filter((l) => !l.ok).length };
  });
}
async function planVelLight() {
  const run = async (m, rate, label, fn, tag) => { const c = await withRun(m, rate, label, fn); saveRun(c, tag, 1); if (c.safetyStop) throw new SafetyStop(c.safetyStop); return c; };
  // baseline without Velocity
  await startPaper();
  await warm();
  for (const m of ['raw', 'v4']) await run(m, 0, `vellight direct ${m}`, async (c) => { await scenarioALight(c); await scenarioLatency(c); }, 'vl-full');
  await stopPaper();
  const prev = setPaperVelocity(true, velocitySecret());
  try {
    for (const thr of [256, -1]) {
      const ms = MODE_LIST.filter((m) => (MODES[m].threshold ?? 256) === thr);
      if (!ms.length) continue;
      paperThreshold = thr;
      setupServerDir();
      await startPaper();
      await warm();
      for (const m of ms) {
        await run(m, 0, `vellight ${m}`, async (c) => { await scenarioALight(c); await scenarioLatency(c); if (MODES[m].mode) await scenarioIntegrity(c); }, 'vl-full');
        await run(m, RATES[0], `vellight ${RATES[0]} ${m}`, scenarioD, 'vl-1mbps');
        const p = await withRun(m, RATES[0], `vellight probe ${m}`, scenarioProbe);
        p.probe = { sendRate: 'default', shaperQmax: 'default' };
        saveRun(p, 'probe', 1);
      }
      await stopPaper();
    }
  } finally {
    await stopPaper();
    paperThreshold = 256;
    setupServerDir();
    restorePaperVelocity(prev);
  }
}

// fcnsbase: the FCN v4 side of the FCN-S comparison (COMPARISON_FCNS.md).
// One bot, view distance 8: first join (cold), re-login, revisit, then
// re-login after restarting the VPS-side process (gateway) and after
// restarting both FCN processes. RAW has no cache: its "restart" steps are
// plain re-logins.
async function scenarioFcnsBase(ctx) {
  const a = `${ctx.prefix}a`;
  const q = QUIET(ctx.rate);
  ctx.expectBots = 1;
  // S9M5: chat round trips (1 per second, 15) while chunks load
  const chunksWithChat = async (t0, chat) => {
    const c = bot('chunks', { names: [a], since: t0, quietMs: q, timeoutMs: 400000 }, 450000);
    if (!chat) return { chunks: (await c)[0] };
    const [cc, ch] = await Promise.all([c, bot('chat', { name: a, n: 15, intervalMs: 1000, timeoutMs: 30000 }, 90000)]);
    return { chunks: cc[0], chat: ch };
  };
  const join = async (t0, chat = false) => {
    const [c] = await bot('connect', { names: [a], port: ctx.port, vd: 8, timeoutMs: 120000 });
    if (!c.ok) throw new Error(c.err);
    return { login: c, ...(await chunksWithChat(t0, chat)) };
  };
  await step(ctx, 'F1_first_join', async (t0) => { const r = await join(t0); await tp(a, spots.spawn); await bot('chunks', { names: [a], since: Date.now(), quietMs: q, timeoutMs: 400000 }, 450000); return r; });
  await step(ctx, 'F2_relogin', async (t0) => { await bot('quit', { names: [a] }); return join(t0); });
  await step(ctx, 'F3a_new_area', async (t0) => { await tp(a, spots.area1); return chunksWithChat(t0, true); });
  await step(ctx, 'F3b_revisit', async (t0) => { await tp(a, spots.spawn); return chunksWithChat(t0, true); });
  await bot('quit', { names: [a] });
  if (ctx.fcn) await restartFCN(['gateway'], ctx.dir);
  await step(ctx, 'F4_relogin_after_vps_restart', (t0) => join(t0, true));
  await bot('quit', { names: [a] });
  if (ctx.fcn) await restartFCN(['gateway', 'origin'], ctx.dir);
  await step(ctx, 'F5_relogin_after_both_restart', (t0) => join(t0, true));
  await bot('quit', { names: [a] });
}
async function planFcnsBase(modes, reps) {
  const prev = setPaperVelocity(true, velocitySecret());
  try {
    await startPaper();
    await warm();
    for (let rep = 1; rep <= reps; rep++) {
      for (const m of rotate(modes, rep - 1)) {
        const ctx = await withRun(m, RATES[0], `fcnsbase rep${rep} ${m}`, scenarioFcnsBase);
        saveRun(ctx, 'fcnsbase', rep);
        if (ctx.safetyStop) throw new SafetyStop(ctx.safetyStop);
      }
    }
  } finally {
    await stopPaper();
    restorePaperVelocity(prev);
  }
}

// F7D1: 30-minute WAN soak with 3 bots (multi-player), periodic movement and
// chat, two reconnects, then the rollback to the raw path (Velocity straight
// to Paper) in the same test environment.
const SOAK_MIN = Number(args['soak-min'] ?? 30);
async function scenarioWanSoak(ctx) {
  const names = ['a', 'b', 'c'].map((x) => `${ctx.prefix}${x}`);
  const q = QUIET(ctx.rate);
  ctx.expectBots = 3;
  const login = async (ns, t0) => { const rs = await bot('connect', { names: ns, port: ctx.port, vd: 8, timeoutMs: 120000 }); for (const r of rs) if (!r.ok) throw new Error(r.err); return rs; };
  await step(ctx, 'W1_join_3_players', async (t0) => {
    const login3 = await login(names, t0);
    await tp(names[0], spots.spawn); await tp(names[1], spots.spawn); await tp(names[2], spots.area1);
    const ch = await bot('chunks', { names, since: t0, quietMs: q, timeoutMs: 400000 }, 450000);
    return { login: login3, chunks: ch };
  });
  const cycles = [];
  const end = Date.now() + SOAK_MIN * 60000;
  let n = 0;
  await step(ctx, `W2_soak_${SOAK_MIN}min`, async () => {
    while (Date.now() < end) {
      checkStop();
      const c0 = Date.now();
      n++;
      // walk 10 s (loads new chunks), chat from two players, return to spawn
      const [, ch1, ch2] = await Promise.all([bot('walk', { names, ms: 10000 }, 60000), bot('chat', { name: names[0], n: 8, intervalMs: 1000, timeoutMs: 20000 }, 60000), bot('chat', { name: names[1], n: 8, intervalMs: 1000, timeoutMs: 20000 }, 60000)]);
      cycles.push({ t: c0, chat: [ch1, ch2].map((c) => ({ rtts: c.rtts, timeouts: c.timeouts })) });
      await tp(names[0], spots.spawn); await tp(names[1], spots.spawn);
      if (n === 10 || n === 20) { // reconnect one player
        await bot('quit', { names: [names[2]] });
        await sleep(2000);
        const [r] = await login([names[2]]);
        cycles.push({ t: Date.now(), reconnect: names[2], ok: r.ok });
      }
      const spent = Date.now() - c0;
      if (spent < 60000) await sleep(Math.min(60000 - spent, end - Date.now()) > 0 ? 60000 - spent : 0);
    }
    return { cycles: n, samples: cycles, counters: await bot('counters', {}) };
  });
  await bot('quit', { names });
}
async function scenarioRollback(ctx) {
  // roll back in the test environment: Velocity's backend goes from the FCN-S
  // gateway to the raw path (Paper directly), as in the production rollback
  const a = `${ctx.prefix}r`;
  await step(ctx, 'R1_rollback_to_raw', async (t0) => {
    await stopVelocity();
    await startVelocity(PORTS.velocity, PORTS.paper, { onlineMode: false });
    const [c] = await bot('connect', { names: [a], port: PORTS.velocity, vd: 8, timeoutMs: 120000 });
    if (!c.ok) throw new Error(c.err);
    const ch = await bot('chunks', { names: [a], since: t0, quietMs: QUIET(ctx.rate), timeoutMs: 400000 }, 450000);
    const chat = await bot('chat', { name: a, n: 5, intervalMs: 500, timeoutMs: 20000 }, 60000);
    await bot('quit', { names: [a] });
    return { login: c, chunks: ch[0], chat };
  });
}
async function planWan(modes, reps) {
  const prev = setPaperVelocity(true, velocitySecret());
  try {
    await startPaper();
    await warm();
    for (let rep = 1; rep <= reps; rep++) {
      for (const m of modes) {
        const ctx = await withRun(m, 0, `wan rep${rep} ${m}`, scenarioFcnsBase);
        saveRun(ctx, 'wan', rep);
        if (ctx.safetyStop) throw new SafetyStop(ctx.safetyStop);
      }
    }
    if (!args['no-soak']) {
      const ctx = await withRun('vfcnswan', 0, 'wan soak vfcnswan', async (c) => { await scenarioWanSoak(c); await scenarioRollback(c); });
      saveRun(ctx, 'wan-soak', 1);
    }
  } finally {
    await stopPaper();
    restorePaperVelocity(prev);
  }
}

// sendrate: Paper's per-player chunk send rate at 1 Mbps, through Velocity.
// One bot joins (cold FCN cache) at view distance 8 while chat and "/give"
// round trips are timed throughout loading. Paper restarts per rate.
async function planSendRate(modes, reps, rates) {
  const f = path.join(SERVER_DIR, 'config', 'paper-global.yml');
  const orig = /player-max-chunk-send-rate: ([-\d.]+)/.exec(fs.readFileSync(f, 'utf8'))?.[1];
  if (orig == null) throw new Error('paper-global.yml: player-max-chunk-send-rate not found');
  const prev = setPaperVelocity(true, velocitySecret());
  try {
    for (const sr of rates) {
      const value = sr === 'default' ? orig : sr;
      setSendRate(value);
      await startPaper();
      await warm();
      // enough 1 s samples to cover loading (about 290 chunks) plus 15 s
      const n = Math.min(180, Math.max(40, Math.ceil(300 / Number(value)) + 15));
      for (let rep = 1; rep <= reps; rep++) {
        for (const m of rotate(modes, rep - 1)) {
          const ctx = await withRun(m, RATES[0], `sendrate ${sr} rep${rep} ${m}`, (c) => scenarioProbe(c, { n, give: true }));
          ctx.probe = { sendRate: sr, sendRateValue: Number(value), shaperQmax: process.env.SHAPER_QMAX ?? 'default' };
          saveRun(ctx, `sendrate${sr}`, rep);
          if (ctx.safetyStop) throw new SafetyStop(ctx.safetyStop);
        }
      }
      await stopPaper();
    }
  } finally {
    await stopPaper();
    setSendRate(orig);
    restorePaperVelocity(prev);
  }
}

// ---------- F7D1: WAN test with the gateway on the VPS (SSH, not WireGuard) ----------
// The VPS side is only: a directory ~/fcns-wan owned by the SSH user, one
// fcns-gateway process listening on 127.0.0.1, and SSH port forwards bound to
// 127.0.0.1 on both ends. Nothing public, no root, no service changes.
const WAN = {
  enabled: false, active: false, tick: 0, samples: [], highLoad: 0,
  host: process.env.FCNS_WAN_HOST ?? '', key: path.join(os.homedir(), '.ssh', 'conoha_ed25519'),
  dir: 'fcns-wan', gwPort: 27587, tunPort: 27710, tunnel: null, tunnelOut: [], run: 0, gwCfg: null,
  limits: { minMemAvailMiB: 128, maxLoad1: 2.0, loadSamples: 2, minDiskGiB: 5, maxGatewayRssMiB: 200 },
};
function sshArgs() {
  return ['-o', 'BatchMode=yes', '-o', 'StrictHostKeyChecking=yes', '-o', 'IdentitiesOnly=yes', '-o', 'ConnectTimeout=10',
    '-o', 'ServerAliveInterval=5', '-o', 'ServerAliveCountMax=3', '-i', WAN.key];
}
function ssh(cmd, input = null, timeoutMs = 60000) {
  return new Promise((resolve, reject) => {
    const p = spawn('ssh', [...sshArgs(), WAN.host, cmd], { stdio: ['pipe', 'pipe', 'pipe'] });
    let out = '', err = '';
    p.stdout.on('data', (d) => { out += d; });
    p.stderr.on('data', (d) => { err += d; });
    const t = setTimeout(() => p.kill('SIGKILL'), timeoutMs);
    p.on('exit', (code) => { clearTimeout(t); code === 0 ? resolve(out) : reject(new Error(`ssh exit ${code}: ${err.trim().slice(0, 300)}`)); });
    p.stdin.end(input ?? undefined);
  });
}
function scp(local, remote) {
  return execFileP('scp', [...sshArgs(), '-q', local, `${WAN.host}:${remote}`], { timeout: 300000 });
}
function portOpen(port) {
  return new Promise((r) => { const c = net.connect(port, '127.0.0.1'); c.once('connect', () => { c.destroy(); r(true); }); c.once('error', () => r(false)); });
}
async function wanSetup() {
  if (!WAN.host) throw new Error('FCNS_WAN_HOST is not set (user@host)');
  WAN.enabled = true;
  const bin = path.join(ROOT, '.tmp', 'f7d1');
  for (const b of ['fcns-gateway']) if (!fs.existsSync(path.join(bin, b))) throw new Error(`missing ${bin}/${b} (GOOS=linux GOARCH=amd64 build)`);
  const pre = await ssh(`set -e; ss -ltnH | awk '{print $4}' | grep -E ':(${WAN.gwPort}|${WAN.tunPort})$' || true; test ! -e ~/${WAN.dir} && echo fresh || echo exists`);
  if (/:\d+/.test(pre)) throw new Error(`VPS port ${WAN.gwPort} or ${WAN.tunPort} in use: ${pre.trim()}`);
  if (!pre.includes('fresh')) throw new Error(`~/${WAN.dir} already exists on the VPS; refusing to reuse it`);
  await ssh(`mkdir -m 700 ~/${WAN.dir}`);
  await scp(path.join(bin, 'fcns-gateway'), `${WAN.dir}/fcns-gateway`);
  const local = crypto.createHash('sha256').update(fs.readFileSync(path.join(bin, 'fcns-gateway'))).digest('hex');
  const remote = (await ssh(`sha256sum ~/${WAN.dir}/fcns-gateway`)).split(' ')[0];
  if (local !== remote) throw new Error('gateway binary checksum differs after copy');
  WAN.binarySha256 = local;
  log(`VPS: ~/${WAN.dir} created, gateway binary copied (sha256 ${local.slice(0, 12)}...)`);
}
async function wanTeardown() {
  if (!WAN.enabled) return;
  await stopWanTunnel().catch(() => {});
  // the test's own directory only, after its gateway has exited
  const left = await ssh(`pgrep -u "$(id -u)" -f '${WAN.dir}/|fcns-gateway' -l || true`).catch((e) => `?${e.message}`);
  if (left.trim()) { log(`VPS: processes still present, directory kept: ${left.trim()}`); WAN.teardown = { leftProcesses: left.trim(), removed: false }; return; }
  await ssh(`rm -rf -- ~/${WAN.dir}`);
  const ports = await ssh(`ss -ltnH | awk '{print $4}' | grep -E ':(${WAN.gwPort}|${WAN.tunPort})$' || true`);
  WAN.teardown = { removed: true, portsLeft: ports.trim() };
  log(`VPS: ~/${WAN.dir} removed; test ports still bound: ${ports.trim() || 'none'}`);
}
// Each run gets its own key and cache directory on the VPS (a cold cache for F1).
async function wanPrepareRun(ctx) {
  WAN.active = true;
  WAN.run++;
  const rd = `${WAN.dir}/run${WAN.run}`;
  const key = fs.readFileSync(path.join(ctx.dir, 'fcns.key'), 'utf8');
  WAN.gwCfg = `gateway:\n  listen: "127.0.0.1:${WAN.gwPort}"\n  origin_addr: "127.0.0.1:${WAN.tunPort}"\n  auth_key_file: "key"\n` +
    `cache:\n  dir: "cache"\n  max_bytes: 256MiB\n  min_free_bytes: 5GiB\n  segment_bytes: 64MiB\n  ram_cache_bytes: 8MiB\n`;
  await ssh(`umask 077; mkdir ~/${rd} && cat > ~/${rd}/key`, key);
  await ssh(`umask 077; cat > ~/${rd}/gateway.yaml`, WAN.gwCfg);
  WAN.runDir = rd;
}
function spawnRemoteGateway(_dir) {
  const rc = `cd ~/${WAN.runDir} && { GOMAXPROCS=1 GOMEMLIMIT=128MiB nice -n 10 ../fcns-gateway -c gateway.yaml </dev/null & p=$!; ` +
    `while read l; do [ "$l" = usr1 ] && kill -USR1 $p; done; kill -TERM $p; wait $p; }`;
  const p = own('gateway', spawn('ssh', [...sshArgs(), WAN.host, rc], { stdio: ['pipe', 'ignore', 'pipe'] }), [], `ssh VPS: fcns-gateway (127.0.0.1:${WAN.gwPort})`);
  p.wanRemote = true;
  fcn.gateway = p;
  fcn.out.gateway = [];
  lines(p.stderr, (l) => { fcn.out.gateway.push(l); if (fcn.out.gateway.length > 5000) fcn.out.gateway.splice(0, 1000); });
  return p;
}
async function startWanTunnel() {
  for (let attempt = 1; attempt <= 6; attempt++) {
    const a = [...sshArgs(), '-N', '-o', 'ExitOnForwardFailure=yes',
      '-L', `127.0.0.1:${PORTS.gateway}:127.0.0.1:${WAN.gwPort}`, '-R', `127.0.0.1:${WAN.tunPort}:127.0.0.1:${PORTS.shaperTunnel}`, WAN.host];
    const p = own('sshtunnel', spawn('ssh', a, { stdio: ['ignore', 'ignore', 'pipe'] }), [PORTS.gateway], 'ssh -N -L 127.0.0.1 -R 127.0.0.1 (F7D1 tunnel)');
    const out = [];
    lines(p.stderr, (l) => out.push(l));
    for (let i = 0; i < 100 && p.exitCode === null; i++) {
      if (await portOpen(PORTS.gateway)) { await sleep(1500); break; }
      await sleep(100);
    }
    if (p.exitCode === null && await portOpen(PORTS.gateway)) { WAN.tunnel = p; return; }
    await stopProc(p, 2000);
    log(`ssh tunnel attempt ${attempt} failed: ${out.join(' ').slice(0, 200)}`);
    await sleep(5000);
  }
  throw new Error('ssh tunnel could not be established');
}
async function stopWanTunnel() { if (WAN.tunnel) { await stopProc(WAN.tunnel, 3000); WAN.tunnel = null; } }
async function wanSample(stop) {
  try {
    const o = await ssh(`cat /proc/loadavg; grep -E '^(MemAvailable|SwapFree|SwapTotal):' /proc/meminfo; df -Pk ~ | tail -1; ps -o rss= -C fcns-gateway | head -1; du -sk ~/${WAN.dir} 2>/dev/null | cut -f1`, null, 15000);
    const ln = o.trim().split('\n');
    const kb = (re) => Number((re.exec(o) ?? [])[1] ?? NaN);
    const s = {
      t: Date.now(), load1: Number(ln[0].split(' ')[0]), memAvailMiB: kb(/MemAvailable:\s+(\d+)/) / 1024,
      swapUsedMiB: (kb(/SwapTotal:\s+(\d+)/) - kb(/SwapFree:\s+(\d+)/)) / 1024,
      diskFreeGiB: Number(ln[4]?.trim().split(/\s+/)[3]) / 2 ** 20, gatewayRssMiB: ln[5] ? Number(ln[5]) / 1024 : null,
      testDirMiB: ln[6] ? Number(ln[6]) / 1024 : null,
    };
    WAN.samples.push(s);
    const L = WAN.limits;
    if (s.memAvailMiB < L.minMemAvailMiB) stop(`VPS MemAvailable ${s.memAvailMiB.toFixed(0)} MiB < ${L.minMemAvailMiB}`);
    if (s.diskFreeGiB < L.minDiskGiB) stop(`VPS free disk ${s.diskFreeGiB.toFixed(1)} GiB < ${L.minDiskGiB}`);
    if (s.gatewayRssMiB !== null && s.gatewayRssMiB > L.maxGatewayRssMiB) stop(`VPS gateway RSS ${s.gatewayRssMiB.toFixed(0)} MiB > ${L.maxGatewayRssMiB}`);
    if (s.load1 > L.maxLoad1) { if (++WAN.highLoad >= L.loadSamples) stop(`VPS load ${s.load1} > ${L.maxLoad1}`); } else WAN.highLoad = 0;
  } catch (e) { WAN.samples.push({ t: Date.now(), error: String(e.message).slice(0, 200) }); }
}

// One run through the VPS: connect, re-login, two bots, link loss, gateway
// restart (disk cache restore), both restart, then a soak with two bots.
async function scenarioWan(ctx) {
  const a = `${ctx.prefix}a`, b = `${ctx.prefix}b`;
  const q = 4000;
  const soakMin = Number(args['soak-min'] ?? 30);
  const join = async (names, t0) => {
    const r = await bot('connect', { names, port: ctx.port, vd: 8, timeoutMs: 120000 }, 180000);
    for (const c of r) if (!c.ok) throw new Error(`${c.name}: ${c.err}`);
    const ch = await bot('chunks', { names, since: t0, quietMs: q, timeoutMs: 400000 }, 450000);
    return { login: r, chunks: ch };
  };
  const quitAll = (names) => bot('quit', { names });
  await step(ctx, 'W1_first_join', async (t0) => { const r = await join([a], t0); await tp(a, spots.spawn); await bot('chunks', { names: [a], since: Date.now(), quietMs: q, timeoutMs: 400000 }, 450000); return r; });
  await step(ctx, 'W2_relogin', async (t0) => { await quitAll([a]); return join([a], t0); });
  await step(ctx, 'W3_second_bot', async (t0) => { const r = await join([b], t0); await tp(b, spots.spawn); const chat = await bot('chat', { name: a, n: 10, intervalMs: 1000, timeoutMs: 20000 }, 60000); return { ...r, chat }; });
  await step(ctx, 'W4_link_loss_and_relogin', async (t0) => {
    await stopProc(WAN.tunnel, 1); // SIGTERM: the SSH connection (both forwards) drops at once
    WAN.tunnel = null;
    await sleep(8000);
    const ev = await bot('events', {}).catch(() => null);
    await quitAll([a, b]);
    const down = Date.now() - t0;
    await startWanTunnel();
    const t1 = Date.now();
    const r = await join([a, b], t1);
    return { downMs: down, events: ev, ...r };
  });
  await quitAll([a, b]);
  await restartFCN(['gateway'], ctx.dir);
  await step(ctx, 'W5_relogin_after_gateway_restart', (t0) => join([a], t0));
  await quitAll([a]);
  await restartFCN(['gateway', 'origin'], ctx.dir);
  await step(ctx, 'W6_relogin_after_both_restart', (t0) => join([a, b], t0));
  await step(ctx, `W7_soak_${soakMin}min`, async () => {
    const end = Date.now() + soakMin * 60000;
    const rounds = [];
    let i = 0;
    while (Date.now() < end) {
      checkStop();
      const who = i++ % 2 ? b : a;
      const t = Date.now();
      const [chat] = await Promise.all([bot('chat', { name: who, n: 5, intervalMs: 1000, timeoutMs: 15000 }, 60000), bot('walk', { name: who === a ? b : a, ms: 15000 }, 60000)]);
      const perf = await tpsMspt();
      const c = await bot('counters').catch(() => null);
      const ended = c ? Object.entries(c).filter(([, v]) => v?.ended).map(([k]) => k) : [];
      rounds.push({ t, chatMed: chat?.rtts?.length ? chat.rtts.slice().sort((x, y) => x - y)[chat.rtts.length >> 1] : null, chatTimeouts: chat?.timeouts ?? null, tps: perf?.tps1m ?? null, ended });
      if (ended.length) throw new Error(`bot disconnected during the soak: ${ended.join(',')}`);
      await sleep(Math.max(0, 60000 - (Date.now() - t)));
    }
    return { rounds };
  });
  await quitAll([a, b]);
}
// Rollback rehearsal: FCN-S stopped, Velocity's backend pointed straight at
// Paper (the Raw path), a player logs in and chats.
async function scenarioRawFallback(ctx) {
  const a = `${ctx.prefix}a`;
  await step(ctx, 'R1_login_via_raw', async (t0) => {
    const r = await bot('connect', { names: [a], port: ctx.port, vd: 8, timeoutMs: 120000 }, 180000);
    if (!r[0].ok) throw new Error(r[0].err);
    const ch = await bot('chunks', { names: [a], since: t0, quietMs: 4000, timeoutMs: 400000 }, 450000);
    const chat = await bot('chat', { name: a, n: 5, intervalMs: 1000, timeoutMs: 15000 }, 60000);
    return { login: r, chunks: ch, chat };
  });
  await bot('quit', { names: [a] });
}
async function planWan() {
  const prev = setPaperVelocity(true, velocitySecret());
  try {
    await wanSetup();
    await startPaper();
    await warm();
    const ctx = await withRun('vfcnswan', RATES[0], 'wan vfcnswan', scenarioWan);
    saveRun(ctx, 'wan', 1);
    if (ctx.safetyStop) throw new SafetyStop(ctx.safetyStop);
    const fb = await withRun('vraw', RATES[0], 'wan raw fallback', scenarioRawFallback);
    saveRun(fb, 'wan-fallback', 1);
  } finally {
    await stopPaper();
    restorePaperVelocity(prev);
    await wanTeardown().catch((e) => { WAN.teardown = { error: String(e.message) }; log(`VPS teardown failed: ${e.message}`); });
    fs.mkdirSync(OUT_DIR, { recursive: true });
    fs.writeFileSync(path.join(OUT_DIR, 'vps.json'), JSON.stringify({ binarySha256: WAN.binarySha256, limits: WAN.limits, teardown: WAN.teardown, samples: WAN.samples }, null, 1));
  }
}

// ---------- main ----------
async function main() {
  const free = disk.freeGiB(ROOT);
  // velauth is a light check (1-2 bots, no load): 10 GiB like the disk guard's mc class
  const need = ['velauth', 'velcrypt', 'vellight', 'sendrate', 'fcnsbase', 'wan'].includes(PLAN) ? 10 : LIMITS.startFreeGiB;
  if (free < need) throw new Error(`only ${free.toFixed(2)} GiB free; plan ${PLAN} needs ${need} GiB to start`);
  for (const [k, p] of Object.entries(PORTS)) {
    const ok = await new Promise((r) => { const s = net.createServer(); s.once('error', () => r(false)); s.listen(p, '127.0.0.1', () => s.close(() => r(true))); });
    if (!ok) throw new Error(`port ${p} (${k}) is in use; refusing to start`);
  }
  safety.baseline = await sysSample();
  if (safety.baseline.pressure !== null && safety.baseline.pressure >= 2) throw new Error(`memory pressure already ${safety.baseline.pressure}`);
  fs.mkdirSync(OUT_DIR, { recursive: true });
  const worldBefore = dirGiB(path.join(SERVER_DIR, WORLD));
  startMonitor();
  startSampler();
  setupServerDir();
  const started = Date.now();
  try {
    if (PLAN === 'pregen') {
      await startPaper();
      await pregen();
    } else {
      spots = JSON.parse(fs.readFileSync(META, 'utf8'));
      if (PLAN === 'smoke') {
        await startPaper();
        await warm();
        for (const m of MODE_LIST) {
          const ctx = await withRun(m, 0, `smoke ${m}`, async (c) => { await scenarioA(c); await scenarioC(c); });
          saveRun(ctx, 'smoke', 1);
          if (ctx.safetyStop) break;
        }
      } else if (PLAN === 'smokeD') {
        await startPaper();
        await warm();
        for (const m of MODE_LIST) { const ctx = await withRun(m, RATES[0], `smokeD ${m}`, scenarioD); saveRun(ctx, 'smokeD', 1); if (ctx.safetyStop) break; }
      } else if (PLAN === 'probe') {
        // test server only: optionally cap Paper's per-player chunk send rate
        const sendRate = args['send-rate'];
        const prev = sendRate ? setSendRate(sendRate) : null;
        try {
          await startPaper();
          await warm();
          for (let rep = 1; rep <= REPS; rep++) {
            for (const m of rotate(MODE_LIST, rep - 1)) {
              const ctx = await withRun(m, RATES[0], `probe ${RATES[0]} rep${rep} ${m}`, scenarioProbe);
              ctx.probe = { sendRate: sendRate ?? 'default', shaperQmax: process.env.SHAPER_QMAX ?? 'default' };
              saveRun(ctx, 'probe', rep);
              if (ctx.safetyStop) break;
            }
          }
        } finally {
          await stopPaper();
          if (prev !== null) setSendRate(prev);
        }
      } else if (PLAN === 'velauth') {
        await planVelAuth();
      } else if (PLAN === 'velcrypt') {
        await planVelCrypt();
      } else if (PLAN === 'vellight') {
        await planVelLight();
      } else if (PLAN === 'wan') {
        await planWan();
      } else if (PLAN === 'fcnsbase') {
        await planFcnsBase(MODE_LIST, REPS);
      } else if (PLAN === 'wan') {
        await planWan(MODE_LIST, REPS);
      } else if (PLAN === 'sendrate') {
        await planSendRate(MODE_LIST, REPS, (args['send-rates'] ?? 'default,10,5,2').split(','));
      } else if (PLAN === 'velocity') {
        await planVelocity(MODE_LIST, REPS);
      } else if (PLAN === 'main') {
        await planMain(MODE_LIST, REPS, 'main');
      } else if (PLAN === 'rates') {
        await planRates(MODE_LIST, RATES, REPS);
      } else throw new Error(`unknown plan ${PLAN}`);
    }
  } finally {
    await stopPaper().catch(() => {});
    const campaign = {
      id: CAMPAIGN, plan: PLAN, reps: REPS, modes: MODE_LIST, rates: RATES, maxBots: MAX_BOTS,
      command: process.argv.join(' '), seed: SEED, world: WORLD, ports: PORTS, limits: LIMITS,
      processes: procInfo, startedAt: new Date(started).toISOString(), endedAt: new Date().toISOString(),
      host: { cpus: os.cpus().length, cpuModel: os.cpus()[0]?.model, memGiB: +(os.totalmem() / 2 ** 30).toFixed(1), os: `${os.type()} ${os.release()}`, node: process.version },
      safetyStop: safety.stopReason,
      safetyBaseline: safety.baseline,
      safetySamples: safety.log.filter((_, i) => i % 5 === 0),
      worldGiB: { before: +worldBefore.toFixed(3), after: +dirGiB(path.join(SERVER_DIR, WORLD)).toFixed(3) },
      freeGiB: { start: +safety.baseline.freeGiB.toFixed(2), end: +disk.freeGiB(ROOT).toFixed(2) },
    };
    fs.writeFileSync(path.join(OUT_DIR, 'campaign.json'), JSON.stringify(campaign, null, 1));
  }
  if (safety.stopReason) { log(`stopped for safety: ${safety.stopReason}`); process.exitCode = 75; }
}

let finishing = false;
async function finish(code) {
  if (finishing) return;
  finishing = true;
  clearInterval(monitorTimer);
  clearInterval(sampleTimer);
  for (const o of [...owned].reverse()) await stopProc(o.proc, 5000).catch(() => {});
  log(`stopped ${owned.length} owned processes`);
  process.exit(code ?? process.exitCode ?? 0);
}
process.on('SIGTERM', () => { safety.stopReason ??= 'SIGTERM'; finish(143); });
process.on('SIGINT', () => { safety.stopReason ??= 'SIGINT'; finish(130); });
main().catch((e) => { log('FAILED', e.stack ?? e); process.exitCode = 1; }).finally(() => finish());
