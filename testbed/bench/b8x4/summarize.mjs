// Summarize B8X4 runs: median and p95 over repetitions per (plan, rate,
// step, mode), reductions against RAW and v3, pooled latency percentiles.
// usage: node summarize.mjs <campaign dir> [more campaign dirs...]
// Writes summary.json and summary.md into the first directory.
import fs from 'node:fs';
import path from 'node:path';

const dirs = process.argv.slice(2);
if (!dirs.length) { console.error('usage: node summarize.mjs <campaign dir>...'); process.exit(2); }

const runs = [];
for (const d of dirs) {
  const rd = path.join(d, 'runs');
  for (const f of fs.readdirSync(rd).filter((x) => x.endsWith('.json'))) runs.push(JSON.parse(fs.readFileSync(path.join(rd, f), 'utf8')));
}

const q = (xs, p) => {
  const v = xs.filter((x) => typeof x === 'number' && Number.isFinite(x)).sort((a, b) => a - b);
  if (!v.length) return null;
  const i = (v.length - 1) * p;
  const lo = Math.floor(i);
  return v[lo] + (v[Math.ceil(i)] - v[lo]) * (i - lo);
};
const stat = (xs) => {
  const v = xs.filter((x) => typeof x === 'number' && Number.isFinite(x));
  return v.length ? { n: v.length, median: q(v, 0.5), p95: q(v, 0.95), min: Math.min(...v), max: Math.max(...v) } : null;
};

const chunkInfo = (info) => info?.chunks ?? (info && 'lastMs' in info ? info : null);
function chunksOf(info) {
  if (Array.isArray(info?.chunks)) return { count: info.chunks.reduce((a, c) => a + c.count, 0), lastMs: Math.max(...info.chunks.map((c) => c.lastMs ?? 0)) };
  return chunkInfo(info);
}
function latencies(info) {
  const out = { chat: [], chatDuringLoad: [], chatAfterLoad: [], chatTimeouts: 0, place: [], break: [], inventory: [], blockFailures: 0 };
  if (!info) return out;
  const chats = [info.chat].flat().filter(Boolean);
  const loadEnd = chunkInfo(info)?.lastMs;
  for (const c of chats) {
    out.chat.push(...c.rtts);
    out.chatTimeouts += c.timeouts;
    if (c.samples && loadEnd != null && info.chunks) {
      const t0 = Math.min(...c.samples.map((s) => s.t));
      for (const s of c.samples) if (s.rtt != null) (s.t - t0 < loadEnd ? out.chatDuringLoad : out.chatAfterLoad).push(s.rtt);
    }
  }
  if (info.blocks) { out.place.push(...info.blocks.place); out.break.push(...info.blocks.break); out.blockFailures += info.blocks.failures; }
  if (info.inventory) out.inventory.push(...info.inventory.times);
  return out;
}

// group
const groups = new Map();
for (const r of runs) {
  for (const s of r.steps ?? []) {
    const key = `${r.plan}|${r.rate}|${s.step}`;
    if (!groups.has(key)) groups.set(key, { plan: r.plan, rate: r.rate, step: s.step, modes: {} });
    const g = groups.get(key);
    (g.modes[r.mode] ??= []).push({ run: r, s });
  }
}

const summary = [];
for (const g of groups.values()) {
  const row = { plan: g.plan, rate: g.rate, step: g.step, modes: {} };
  for (const [mode, items] of Object.entries(g.modes)) {
    const m = {};
    const pick = (f) => stat(items.map((x) => { try { return f(x.s, x.run); } catch { return null; } }));
    m.reps = items.length;
    m.down = pick((s) => s.wire.down);
    m.up = pick((s) => s.wire.up);
    m.total = pick((s) => s.wire.down + s.wire.up);
    m.durationMs = pick((s) => s.durationMs);
    m.chunkLastMs = pick((s) => chunksOf(s.info)?.lastMs);
    m.chunkCount = pick((s) => chunksOf(s.info)?.count);
    m.loginMs = pick((s) => s.info?.login?.loginMs ?? (Array.isArray(s.info?.logins) ? Math.max(...s.info.logins.map((l) => l.loginMs ?? NaN)) : null));
    m.appBytes = pick((s) => s.origin?.tunnel?.AppIn);
    // link bytes per byte Paper sent: comparable even when the game traffic
    // itself differs between runs (moving entities, walking)
    m.downPerApp = pick((s) => (s.origin ? (s.origin.tunnel?.AppIn ? s.wire.down / s.origin.tunnel.AppIn : null) : 1));
    m.hitRate = pick((s) => (s.origin?.tunnel?.AppIn ? s.origin.tunnel.RefBytes / s.origin.tunnel.AppIn : null));
    m.compressRatio = pick((s) => {
      const t = s.origin?.tunnel;
      if (!t) return null;
      const raw = t.ZRaw ?? t.LitZRaw;
      const wire = t.ZWire ?? t.LitZWire;
      return raw ? wire / raw : null;
    });
    for (const p of ['paper', 'gateway', 'origin', 'shaper', 'bots']) {
      m[`cpu_${p}`] = pick((s) => s.processes?.[p]?.cpuSec);
      m[`rss_${p}`] = pick((s) => s.processes?.[p]?.maxRssKiB);
    }
    m.goNumGC = pick((s) => (s.origin ? (s.origin.runtime?.NumGC ?? 0) + (s.gateway?.runtime?.NumGC ?? 0) : null));
    m.goAllocMB = pick((s) => (s.origin ? ((s.origin.runtime?.TotalAlloc ?? 0) + (s.gateway?.runtime?.TotalAlloc ?? 0)) / 1e6 : null));
    m.tps = pick((s) => s.paper?.tps1m);
    m.mspt10s = pick((s) => s.paper?.mspt?.last10s?.avg);
    m.msptMax10s = pick((s) => s.paper?.mspt?.last10s?.max);
    m.diskDeltaMiB = pick((s) => s.diskFreeDeltaGiB * 1024);
    const lat = items.map((x) => latencies(x.s.info));
    const pool = (k) => lat.flatMap((l) => l[k]);
    const lstat = (xs) => (xs.length ? { n: xs.length, p50: q(xs, 0.5), p95: q(xs, 0.95), p99: q(xs, 0.99), max: Math.max(...xs) } : null);
    m.chatRtt = lstat(pool('chat'));
    m.chatDuringLoad = lstat(pool('chatDuringLoad'));
    m.chatAfterLoad = lstat(pool('chatAfterLoad'));
    m.chatTimeouts = lat.reduce((a, l) => a + l.chatTimeouts, 0);
    m.place = lstat(pool('place'));
    m.break = lstat(pool('break'));
    m.inventory = lstat(pool('inventory'));
    m.blockFailures = lat.reduce((a, l) => a + l.blockFailures, 0);
    m.stepErrors = items.filter((x) => x.s.error).map((x) => x.s.error);
    m.disconnects = items.reduce((a, x) => a + x.s.events.filter((e) => e.type === 'end' && !e.expected).length, 0);
    m.kicks = items.reduce((a, x) => a + x.s.events.filter((e) => e.type === 'kicked').length, 0);
    m.botErrors = items.reduce((a, x) => a + x.s.events.filter((e) => e.type === 'error').length, 0);
    m.loginFailures = items.reduce((a, x) => a + (x.s.info?.logins?.filter((l) => !l.ok).length ?? (x.s.info?.login && !x.s.info.login.ok ? 1 : 0)), 0);
    m.memPressureMax = pick((s) => s.system?.pressure);
    m.idleMin = pick((s) => s.system?.idlePct);
    row.modes[mode] = m;
  }
  const red = (mode, base, k = 'total') => {
    const a = row.modes[mode]?.[k]?.median;
    const b = row.modes[base]?.[k]?.median;
    return a != null && b ? 1 - a / b : null;
  };
  row.reduction = {};
  for (const mode of Object.keys(row.modes)) row.reduction[mode] = { vsRaw: red(mode, 'raw'), vsV3: red(mode, 'v3'), downVsRaw: red(mode, 'raw', 'down') };
  summary.push(row);
}
const order = ['A1', 'A2', 'A3', 'A4', 'A5', 'A6', 'B_', 'C_', 'D1', 'D2', 'D3'];
summary.sort((a, b) => a.plan.localeCompare(b.plan) || b.rate - a.rate || order.findIndex((o) => a.step.startsWith(o)) - order.findIndex((o) => b.step.startsWith(o)) || a.step.localeCompare(b.step, 'en', { numeric: true }));

// totals per run (whole run, all steps) for the main plan
const totals = {};
for (const r of runs) {
  const k = `${r.plan}|${r.rate}|${r.mode}`;
  (totals[k] ??= []).push((r.steps ?? []).reduce((a, s) => a + s.wire.down + s.wire.up, 0));
}
const runTotals = Object.fromEntries(Object.entries(totals).map(([k, v]) => [k, stat(v)]));

const out = dirs[0];
fs.writeFileSync(path.join(out, 'summary.json'), JSON.stringify({ generated: new Date().toISOString(), runs: runs.length, runTotals, steps: summary }, null, 1));

// markdown
const MODES = ['raw', 'v3', 'v4', 'v4-nocomp', 'v4-nocache'];
const fmtB = (x) => (x == null ? '—' : x >= 1e6 ? `${(x / 1e6).toFixed(2)} MB` : x >= 1e3 ? `${(x / 1e3).toFixed(1)} kB` : `${x.toFixed(0)} B`);
const pct = (x) => (x == null ? '—' : `${(x * 100).toFixed(1)}%`);
const ms = (x) => (x == null ? '—' : `${Math.round(x)}`);
const rateName = (r) => (!r ? 'unlimited' : r >= 125000 ? `${(r * 8 / 1e6).toFixed(r * 8 % 1e6 ? 1 : 0)} Mbps` : `${Math.round(r * 8 / 1000)} kbps`);
let md = `# B8X4 summary\n\nruns: ${runs.length}. Values: median over repetitions (p95 in parentheses where shown). Bytes are measured on the limited link (RAW: bot<->Paper, FCN: gateway<->origin), both directions.\n`;
let cur = '';
for (const row of summary) {
  const head = `${row.plan} @ ${rateName(row.rate)}`;
  if (head !== cur) {
    cur = head;
    md += `\n## ${head}\n\n| step | mode | n | link bytes (p95) | down / up | vs RAW | vs v3 | link/app | hit | chunks | last chunk ms (p95) | chat p50/p95/p99 ms | errors |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|\n`;
  }
  for (const mode of MODES) {
    const m = row.modes[mode];
    if (!m) continue;
    const r = row.reduction[mode];
    const chat = m.chatRtt ? `${ms(m.chatRtt.p50)}/${ms(m.chatRtt.p95)}/${ms(m.chatRtt.p99)}` : '—';
    const errs = m.stepErrors.length + m.disconnects + m.kicks + m.loginFailures + m.chatTimeouts + m.blockFailures;
    md += `| ${row.step} | ${mode} | ${m.reps} | ${fmtB(m.total?.median)} (${fmtB(m.total?.p95)}) | ${fmtB(m.down?.median)} / ${fmtB(m.up?.median)} | ${mode === 'raw' ? '—' : pct(r.vsRaw)} | ${mode === 'v3' || mode === 'raw' ? '—' : pct(r.vsV3)} | ${m.downPerApp?.median == null ? '—' : m.downPerApp.median.toFixed(3)} | ${pct(m.hitRate?.median)} | ${ms(m.chunkCount?.median)} | ${ms(m.chunkLastMs?.median)} (${ms(m.chunkLastMs?.p95)}) | ${chat} | ${errs || ''} |\n`;
  }
}
md += `\n## Whole runs (sum of all steps)\n\n| plan @ rate | mode | n | median | p95 |\n|---|---|---|---|---|\n`;
for (const [k, v] of Object.entries(runTotals).sort()) { const [p, rate, mode] = k.split('|'); md += `| ${p} @ ${rateName(Number(rate))} | ${mode} | ${v?.n} | ${fmtB(v?.median)} | ${fmtB(v?.p95)} |\n`; }
fs.writeFileSync(path.join(out, 'summary.md'), md);
console.log(`wrote ${path.join(out, 'summary.md')} (${runs.length} runs, ${summary.length} step groups)`);
