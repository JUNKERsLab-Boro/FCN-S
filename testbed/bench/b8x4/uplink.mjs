// Home -> VPS view of the B8X4 results (U9P4): bytes the home side writes
// toward the VPS, average Mbps over the time the data was being delivered,
// and what the same bytes would take on a 1 Mbps uplink.
//
// "link bytes" = TCP payload counted by the shaper in the server->client
// direction: RAW = Paper -> player, FCN = fcn-origin -> fcn-gateway (tunnel
// frames). TCP/IP and WireGuard headers are NOT included (see estimate()).
// "app bytes" = what Paper wrote (fcn-origin AppIn; RAW: the link bytes).
//
// usage: node uplink.mjs <campaign dir>... > out.md
import fs from 'node:fs';
import path from 'node:path';

const runs = [];
for (const d of process.argv.slice(2)) {
  const rd = path.join(d, 'runs');
  for (const f of fs.readdirSync(rd).filter((x) => x.endsWith('.json'))) runs.push(JSON.parse(fs.readFileSync(path.join(rd, f), 'utf8')));
}
const q = (xs, p) => {
  const v = xs.filter((x) => Number.isFinite(x)).sort((a, b) => a - b);
  if (!v.length) return null;
  const i = (v.length - 1) * p;
  const lo = Math.floor(i);
  return v[lo] + (v[Math.ceil(i)] - v[lo]) * (i - lo);
};
const med = (xs) => q(xs, 0.5);
// WireGuard over IPv4: 20 IP + 8 UDP + 32 WG + inner 20 IP + 20 TCP (+12
// options) per packet; ~1380-byte payload per packet at MTU 1420.
const estimate = (payload) => payload + Math.ceil(payload / 1380) * (20 + 8 + 32 + 20 + 32);
const mbps = (bytes, ms) => (ms > 0 ? (bytes * 8) / (ms * 1000) : null);
const MODES = ['raw', 'v3', 'v4', 'v4-nocomp', 'v4-nocache'];

function loadMs(s) {
  const c = s.info?.chunks;
  if (Array.isArray(c)) return Math.max(...c.map((x) => x.lastMs ?? 0));
  return c?.lastMs ?? s.info?.lastMs ?? null;
}

const rows = new Map();
for (const r of runs) {
  for (const s of r.steps ?? []) {
    const k = `${r.plan}|${r.rate}|${s.step}|${r.mode}`;
    if (!rows.has(k)) rows.set(k, []);
    const lm = loadMs(s);
    rows.get(k).push({
      down: s.wire.down, up: s.wire.up, app: s.origin?.tunnel?.AppIn ?? s.wire.down,
      loadMs: lm, durMs: s.durationMs,
      avgLoadMbps: lm ? mbps(s.wire.down, lm) : null,
      avgStepMbps: mbps(s.wire.down, s.durationMs),
      at1Mbps: s.wire.down / 125000,
    });
  }
}

let md = '| plan @ rate | step | mode | n | app bytes | link bytes (min–max) | +headers est. | avg Mbps while loading | avg Mbps over step | s at 1 Mbps (est.) |\n|---|---|---|---|---|---|---|---|---|---|\n';
const keys = [...rows.keys()].sort();
for (const k of keys) {
  const [plan, rate, step, mode] = k.split('|');
  const v = rows.get(k);
  const f = (key) => med(v.map((x) => x[key]));
  const mn = Math.min(...v.map((x) => x.down));
  const mx = Math.max(...v.map((x) => x.down));
  const kb = (x) => (x == null ? '—' : x >= 1e6 ? `${(x / 1e6).toFixed(2)} MB` : `${(x / 1e3).toFixed(1)} kB`);
  const n2 = (x) => (x == null ? '—' : x.toFixed(2));
  md += `| ${plan} @ ${rate === '0' ? 'unlimited' : `${(rate * 8 / 1e6).toFixed(3)} Mbps`} | ${step} | ${mode} | ${v.length} | ${kb(f('app'))} | ${kb(f('down'))} (${kb(mn)}–${kb(mx)}) | ${kb(estimate(f('down')))} | ${n2(f('avgLoadMbps'))} | ${n2(f('avgStepMbps'))} | ${n2(f('at1Mbps'))} |\n`;
}
process.stdout.write(md);
