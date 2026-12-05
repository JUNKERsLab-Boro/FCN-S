// Disk-space guard for the Minecraft benchmark (same policy as
// scripts/lib/disk.sh): it may start only with at least 10 GiB free and stops
// as soon as free space falls below that.
import fs from 'node:fs';

export const MIN_FREE_GIB = 10;
export const STOP_GIB = 2;

export function freeGiB(dir) {
  const s = fs.statfsSync(dir);
  let gib = (s.bavail * s.bsize) / 2 ** 30;
  // Test hook (lower only), as in scripts/lib/disk.sh.
  const fake = process.env.FCN_FAKE_FREE_FILE;
  if (fake && fs.existsSync(fake)) {
    const digits = fs.readFileSync(fake, 'utf8').replace(/\D/g, '');
    if (digits !== '') gib = Math.min(gib, Number(digits) / 2 ** 20);
  }
  return gib;
}

export function checkStart(dir) {
  const g = freeGiB(dir);
  if (g < MIN_FREE_GIB) {
    throw new Error(`only ${g.toFixed(2)} GiB free; the Minecraft benchmark needs ${MIN_FREE_GIB} GiB (see scripts/check-disk.sh)`);
  }
  return g;
}

// Calls onLow(message) once when free space drops below MIN_FREE_GIB.
export function watch(dir, onLow, intervalMs = 5000) {
  let fired = false;
  const t = setInterval(() => {
    if (fired) return;
    const g = freeGiB(dir);
    if (g < MIN_FREE_GIB) {
      fired = true;
      const stop = g < STOP_GIB ? ` (below ${STOP_GIB} GiB: stop all work and report to the user)` : '';
      onLow(`free space fell to ${g.toFixed(2)} GiB, below ${MIN_FREE_GIB} GiB${stop}`);
    }
  }, intervalMs);
  return t;
}
