// Bot runner for the B8X4 benchmark: one process that drives mineflayer bots
// (offline mode, test server only) and answers JSON-line commands on stdin:
//   {"id":1,"cmd":"connect","names":["a"],"port":25587,"vd":8}
// Replies {"id":1,"ok":true,"result":...} on stdout. Commands may overlap.
import readline from 'node:readline';
import mineflayer from 'mineflayer';

const VERSION = '1.21.11';
const bots = new Map(); // name -> state
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const events = []; // disconnects, kicks, errors

function track(name, bot) {
  const st = { bot, chunks: [], batches: [], packets: 0, entityPackets: 0, connected: false, ended: false, endReason: null };
  bot._client.on('chunk_batch_finished', (p) => st.batches.push({ t: Date.now(), size: p.batchSize }));
  bot.on('chunkColumnLoad', () => st.chunks.push(Date.now()));
  bot._client.on('packet', (_d, meta) => {
    st.packets++;
    if (/^(entity|rel_entity|sync_entity|spawn_entity|update_entity|move_entity|entity_)/.test(meta.name)) st.entityPackets++;
  });
  bot.on('end', (reason) => {
    st.ended = true;
    st.endReason = String(reason ?? '');
    events.push({ t: Date.now(), name, type: 'end', reason: st.endReason, expected: !!st.quitting });
  });
  bot.on('kicked', (reason) => events.push({ t: Date.now(), name, type: 'kicked', reason: JSON.stringify(reason).slice(0, 300) }));
  bot.on('error', (e) => events.push({ t: Date.now(), name, type: 'error', reason: String(e).slice(0, 300) }));
  return st;
}

function connectOne(name, port, vd, timeoutMs) {
  return new Promise((resolve) => {
    const t0 = Date.now();
    let done = false;
    const finish = (r) => { if (!done) { done = true; resolve(r); } };
    const bot = mineflayer.createBot({ host: '127.0.0.1', port, username: name, version: VERSION, auth: 'offline', viewDistance: vd, hideErrors: true });
    const st = track(name, bot);
    bots.set(name, st);
    bot.once('spawn', () => { st.connected = true; finish({ name, ok: true, loginMs: Date.now() - t0 }); });
    bot.once('end', (r) => finish({ name, ok: false, err: `ended: ${r}` }));
    bot.once('kicked', (r) => finish({ name, ok: false, err: `kicked: ${JSON.stringify(r).slice(0, 200)}` }));
    setTimeout(() => finish({ name, ok: false, err: 'login timeout' }), timeoutMs);
  });
}

// Chunks received since `since` (ms epoch): waits until none arrived for
// quietMs (or timeoutMs), returns count and time of the last one.
async function chunks(name, since, quietMs, timeoutMs) {
  const st = bots.get(name);
  const end = since + timeoutMs;
  for (;;) {
    const got = st.chunks.filter((t) => t >= since);
    const last = got.length ? got[got.length - 1] : since;
    const now = Date.now();
    if (now - Math.max(last, since) >= quietMs || now >= end) {
      return { name, count: got.length, lastMs: got.length ? last - since : null, timedOut: now >= end };
    }
    await sleep(100);
  }
}

async function walk(name, ms) {
  const { bot } = bots.get(name);
  const end = Date.now() + ms;
  bot.setControlState('forward', true);
  let i = 0;
  while (Date.now() < end && !bots.get(name).ended) {
    bot.look((i++ * 0.7) % (Math.PI * 2), 0, true);
    bot.setControlState('jump', i % 3 === 0);
    await sleep(500);
  }
  bot.clearControlStates();
  return { name };
}

async function chat(name, n, intervalMs, timeoutMs) {
  const { bot } = bots.get(name);
  const rtts = [];
  const samples = []; // {t: send time, rtt: ms or null}
  let timeouts = 0;
  for (let i = 0; i < n; i++) {
    const text = `b8x4-${name}-${i}-${Date.now()}`;
    const t0 = Date.now();
    const got = new Promise((resolve) => {
      const h = (msg) => { if (msg.includes(text)) { bot.removeListener('messagestr', h); resolve(Date.now() - t0); } };
      bot.on('messagestr', h);
      setTimeout(() => { bot.removeListener('messagestr', h); resolve(null); }, timeoutMs);
    });
    bot.chat(text);
    const r = await got;
    samples.push({ t: t0, rtt: r });
    if (r === null) timeouts++; else rtts.push(r);
    await sleep(intervalMs);
  }
  return { name, rtts, timeouts, samples };
}

function waitBlock(bot, pos, pred, timeoutMs) {
  return new Promise((resolve) => {
    const key = `blockUpdate:${pos}`;
    const b = bot.blockAt(pos);
    if (b && pred(b)) return resolve(true);
    const h = (_old, nb) => { if (nb && pred(nb)) { bot.removeListener(key, h); resolve(true); } };
    bot.on(key, h);
    setTimeout(() => { bot.removeListener(key, h); resolve(false); }, timeoutMs);
  });
}

// Places up to n stone blocks on the ground around the bot, then breaks them.
// Times are from the action to the server's block update.
async function blocks(name, n) {
  const { bot } = bots.get(name);
  const place = [];
  const brk = [];
  let failures = 0;
  const base = bot.entity.position.floored();
  const spots = [];
  for (let dx = -2; dx <= 2; dx++) for (let dz = -2; dz <= 2; dz++) if (Math.abs(dx) === 2 || Math.abs(dz) === 2) spots.push([dx, dz]);
  const placed = [];
  const why = [];
  for (const [dx, dz] of spots.slice(0, n)) {
    const ref = bot.blockAt(base.offset(dx, -1, dz));
    const above = base.offset(dx, 0, dz);
    if (!ref || ref.name === 'air' || bot.blockAt(above)?.name !== 'air') { failures++; why.push(`spot ${dx},${dz}: ${ref?.name}/${bot.blockAt(above)?.name}`); continue; }
    const stone = bot.inventory.items().find((it) => it.name === 'stone');
    if (!stone) { failures++; why.push('no stone'); break; }
    try {
      await bot.equip(stone, 'hand');
      await bot.lookAt(ref.position.offset(0.5, 1, 0.5), true); // turn first: time only the action
      const t0 = Date.now();
      bot.placeBlock(ref, { x: 0, y: 1, z: 0 }).catch(() => {});
      if (await waitBlock(bot, above, (b) => b.name === 'stone', 5000)) { place.push(Date.now() - t0); placed.push(above); } else { failures++; why.push('place not confirmed'); }
    } catch (e) { failures++; why.push(String(e).slice(0, 80)); }
  }
  for (const p of placed) {
    const b = bot.blockAt(p);
    if (!b || b.name === 'air') continue;
    const t0 = Date.now();
    bot.dig(b, true).catch(() => {});
    if (await waitBlock(bot, p, (x) => x.name === 'air', 5000)) brk.push(Date.now() - t0); else { failures++; why.push('break not confirmed'); }
  }
  return { name, place, break: brk, failures, why: why.slice(0, 5) };
}

// Creative inventory edits: set a slot, wait for the server's confirmation.
async function inventory(name, n) {
  const { bot } = bots.get(name);
  const Item = (await import('prismarine-item')).default(bot.registry);
  const ids = ['dirt', 'oak_planks', 'glass', 'torch'].map((x) => bot.registry.itemsByName[x].id);
  const times = [];
  let failures = 0;
  for (let i = 0; i < n; i++) {
    const slot = 36 + (i % 9);
    const t0 = Date.now();
    try {
      await bot.creative.setInventorySlot(slot, i % 5 === 4 ? null : new Item(ids[i % ids.length], 1 + (i % 16)));
      times.push(Date.now() - t0);
    } catch { failures++; }
  }
  return { name, times, failures };
}

// Inventory change confirmed by the server: "/give" one item, time until
// the slot update arrives.
async function give(name, n, intervalMs, timeoutMs = 10000) {
  const { bot } = bots.get(name);
  const times = [];
  const samples = []; // {t: send time, rtt: ms or null}
  let failures = 0;
  for (let i = 0; i < n; i++) {
    const t0 = Date.now();
    const got = new Promise((resolve) => {
      const h = (_slot, _old, nw) => { if (nw && nw.name === 'dirt') { bot.inventory.removeListener('updateSlot', h); resolve(Date.now() - t0); } };
      bot.inventory.on('updateSlot', h);
      setTimeout(() => { bot.inventory.removeListener('updateSlot', h); resolve(null); }, timeoutMs);
    });
    bot.chat(`/give ${name} minecraft:dirt 1`);
    const r = await got;
    samples.push({ t: t0, rtt: r });
    if (r === null) failures++; else times.push(r);
    await sleep(intervalMs);
  }
  return { name, times, failures, samples };
}

async function quit(name) {
  const st = bots.get(name);
  if (!st) return { name };
  st.quitting = true;
  if (!st.ended) {
    await Promise.race([new Promise((r) => st.bot.once('end', r)), (st.bot.quit(), sleep(5000))]);
  }
  bots.delete(name);
  return { name };
}

const handlers = {
  connect: ({ names, port, vd = 8, timeoutMs = 60000 }) => Promise.all(names.map((n) => connectOne(n, port, vd, timeoutMs))),
  chunks: ({ names, since, quietMs = 2000, timeoutMs = 120000 }) => Promise.all(names.map((n) => chunks(n, since, quietMs, timeoutMs))),
  setvd: ({ names, vd }) => { for (const n of names) bots.get(n).bot.setSettings({ viewDistance: vd }); return names.length; },
  walk: ({ names, ms }) => Promise.all(names.map((n) => walk(n, ms))),
  chat: ({ name, n = 10, intervalMs = 1000, timeoutMs = 10000 }) => chat(name, n, intervalMs, timeoutMs),
  blocks: ({ name, n = 12 }) => blocks(name, n),
  inventory: ({ name, n = 20 }) => inventory(name, n),
  give: ({ name, n = 10, intervalMs = 300, timeoutMs }) => give(name, n, intervalMs, timeoutMs),
  quit: ({ names }) => Promise.all(names.map(quit)),
  counters: () => {
    const out = {};
    for (const [n, st] of bots) out[n] = { packets: st.packets, entityPackets: st.entityPackets, ended: st.ended, entities: Object.keys(st.bot.entities).length };
    return out;
  },
  events: ({ since = 0 }) => events.filter((e) => e.t >= since),
  trace: ({ name, since = 0 }) => { const st = bots.get(name); return st ? { chunks: st.chunks.filter((t) => t >= since), batches: st.batches.filter((b) => b.t >= since) } : null; },
  below: ({ name }) => {
    const b = bots.get(name)?.bot;
    const p = b?.entity?.position;
    return p ? { x: Math.floor(p.x), y: Math.floor(p.y), z: Math.floor(p.z), below: b.blockAt(p.offset(0, -1, 0))?.name ?? null, onGround: b.entity.onGround } : null;
  },
  pos: ({ name }) => { const p = bots.get(name)?.bot.entity?.position; return p ? { x: p.x, y: p.y, z: p.z } : null; },
};

readline.createInterface({ input: process.stdin }).on('line', async (line) => {
  let msg;
  try { msg = JSON.parse(line); } catch { return; }
  try {
    const result = await handlers[msg.cmd](msg);
    process.stdout.write(JSON.stringify({ id: msg.id, ok: true, result }) + '\n');
  } catch (e) {
    process.stdout.write(JSON.stringify({ id: msg.id, ok: false, error: String(e?.stack || e).slice(0, 500) }) + '\n');
  }
});
process.stdin.on('end', async () => {
  await Promise.all([...bots.keys()].map(quit));
  process.exit(0);
});
process.on('uncaughtException', (e) => events.push({ t: Date.now(), type: 'uncaught', reason: String(e).slice(0, 300) }));
console.log(JSON.stringify({ ready: true }));
