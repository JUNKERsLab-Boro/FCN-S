// usage: node gclient.mjs <host> <port> <secs> [name]  -> one JSON line
// F9A7: also records why chunk packets repeat (respawns, deaths, teleports, unloads, repeats per position)
// and chat round trips (CHAT=1: says a line every 2 s and times its echo).
import crypto from 'node:crypto';
const MF = process.env.MINEFLAYER || '/m/node_modules/mineflayer/index.js';
// F9A8: minecraft-protocol's parser writes into the buffer it reads (top-bit-terminated arrays, e.g.
// entity_equipment), so parse a copy and hand the untouched bytes to the 'raw' listener
const { FullPacketParser } = (await import('node:module')).createRequire(MF)('protodef');
const parse = FullPacketParser.prototype.parsePacketBuffer;
FullPacketParser.prototype.parsePacketBuffer = function (buf) { const r = parse.call(this, Buffer.from(buf)); r.buffer = buf; return r; };
const mineflayer = (await import(MF)).default;
const [host, port, secs, name] = [process.argv[2], Number(process.argv[3]), Number(process.argv[4]), process.argv[5] || 'gbot'];
const t0 = Date.now(); const now = () => (Date.now() - t0) / 1000;
const b = mineflayer.createBot({ host, port, username: name, version: '1.21.11', auth: 'offline', disableChatSigning: true, viewDistance: 8, hideErrors: true });
const st = { spawn: null, chunks: 0, lastChunk: 0, hash: crypto.createHash('sha256'), order: crypto.createHash('sha256'), ka: [], probes: 0, probeBad: 0, names: {}, ended: null, kaGapMax: 0 };
let lastKa = null; const kaAt = [];
const ev = { respawn: 0, login: 0, position: 0, unload_chunk: 0, start_configuration: 0, death_combat_event: 0, chunk_batch_start: 0 };
const chat = []; const sent = new Map();
b._client.on('packet', (p, meta) => { if (meta.state === 'play' && meta.name in ev) ev[meta.name]++; });
b._client.on('update_health', (p) => { if (p.health <= 0) ev.dead = (ev.dead || 0) + 1; });
b.on('messagestr', (m) => { for (const [k, t] of sent) if (m.includes(k)) { chat.push(now() - t); sent.delete(k); } });
if (process.env.CHAT) b.once('spawn', () => { let n = 0; setInterval(() => { const k = `f9a7-${name}-${n++}`; sent.set(k, now()); b.chat(`/help ${k}`); }, 2000); }); // a command: unsigned chat is refused; the reply names k
function repeats(list) { const c = new Map(); for (const [x, z] of list) c.set(x + ',' + z, (c.get(x + ',' + z) || 0) + 1); const h = {}; for (const v of c.values()) h[v] = (h[v] || 0) + 1; return { positions: c.size, timesSent: h }; }
b._client.on('raw', (buf, meta) => {
  if (meta.state !== 'play') return;
  (st.seq ||= []).push([crypto.createHash('sha256').update(buf).digest('hex').slice(0, 12), meta.name]);
  st.names[meta.name] = (st.names[meta.name] || 0) + 1; if (meta.name === 'respawn') (st.epochs ||= [0]).push(0); else if (meta.name === 'map_chunk') (st.epochs ||= [0])[st.epochs.length - 1]++; st.bytes = (st.bytes || 0) + buf.length; if (meta.name === 'map_chunk') { const c = st.chunks + 1; if (c === 100) st.t100 = now(); if (c === 250) st.t250 = now(); }
  if (meta.name === 'map_chunk') { const x = buf.readInt32BE(1), z = buf.readInt32BE(5); const h = crypto.createHash('sha256').update(buf).digest('hex').slice(0, 12); (st.list ||= []).push([x, z, h]); st.chunks++; st.lastChunk = now(); }
});
b._client.on('keep_alive', () => { const t = now(); kaAt.push(+t.toFixed(3)); if (lastKa !== null) { st.ka.push(t - lastKa); st.kaGapMax = Math.max(st.kaGapMax, t - lastKa); } lastKa = t; });
b._client.on('ping', (p) => { if ((p.id >>> 24) === 0x46) st.probes++; b._client.write('pong', { id: p.id }); });
b.once('spawn', () => { st.spawn = now(); if (process.env.DIG) setTimeout(async () => { let n = 0; const end = Date.now() + Number(process.env.DIG) * 1000; try { while (Date.now() < end) { const p = b.entity.position.floored(); const blk = b.findBlock({ matching: (x) => x && x.name !== 'air' && x.name !== 'bedrock' && x.name !== 'water' && x.name !== 'lava' && x.name !== 'cave_air', maxDistance: 5, point: p.offset(0, -1, 0) }); if (!blk) break; if (blk.position.y >= p.y) { try { await b.dig(blk, true); n++; } catch (e) {} } else { try { await b.dig(blk, true); n++; } catch (e) {} } } } catch (e) {} st.dug = n; }, 3000); if (process.env.WALK) { b.setControlState('forward', true); b.setControlState('sprint', true); let i = 0; setInterval(() => { b.look((i++) * 0.7, 0); b.setControlState('jump', i % 2 == 0); }, 4000); } });
b.on('end', (r) => { st.ended = st.ended || 'end:' + r; }); b.on('kicked', (r) => { st.ended = 'kicked:' + JSON.stringify(r).slice(0, 120); }); b.on('error', (e) => { st.ended = st.ended || 'err:' + e.message; });
setTimeout(async () => { const ka = st.ka.slice().sort((x, y) => x - y);
  if (process.env.SEQ) (await import('node:fs')).writeFileSync(process.env.SEQ, JSON.stringify(st.seq||[]));
  if (process.env.DUMP) (await import('node:fs')).writeFileSync(process.env.DUMP, JSON.stringify(st.list||[]));
  console.log(JSON.stringify({ name, dug: st.dug ?? null, bytes: st.bytes || 0, t100: st.t100 ?? null, t250: st.t250 ?? null, spawn: st.spawn, chunks: st.chunks, chunksPerLife: st.epochs || [0], lastChunk: st.lastChunk, orderHash: crypto.createHash('sha256').update(JSON.stringify((st.list||[]).map(c=>c[0]+','+c[1]))).digest('hex').slice(0,12), setHash: crypto.createHash('sha256').update(JSON.stringify((st.list||[]).map(c=>c.join(',')).sort())).digest('hex').slice(0,12), posHash: crypto.createHash('sha256').update(JSON.stringify((st.list||[]).map(c=>c[0]+','+c[1]).sort())).digest('hex').slice(0,12), probes: st.probes, events: ev, ...repeats(st.list||[]), chatN: chat.length, chatLost: sent.size, chat: chat.map(x=>+x.toFixed(3)), kaTimes: kaAt, kaN: ka.length, kaMin: ka[0] ?? null, kaMax: ka[ka.length - 1] ?? null, ended: st.ended, secs: now() }));
  process.exit(0); }, secs * 1000);
