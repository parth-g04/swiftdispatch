import type { Frame } from './types';

// Driver status colours (RGBA), indexed by status code.
export const STATUS_COLORS: [number, number, number, number][] = [
  [52, 211, 153, 220], // AVAILABLE  – green
  [251, 191, 36, 255], // OFFERED    – amber
  [96, 165, 250, 230], // ON_TRIP    – blue
  [100, 116, 139, 120], // OFFLINE   – slate
];
export const STATUS_NAMES = ['Available', 'Offered', 'On trip', 'Offline'];

interface DriverState {
  lng: number;
  lat: number;
  s: number;
}

/**
 * FleetBuffer applies snapshot/delta frames and exposes the drivers as
 * typed arrays, which deck.gl consumes directly as binary attributes
 * (no per-object accessor calls, so 20k points update cheaply).
 */
export class FleetBuffer {
  private drivers = new Map<number, DriverState>();
  positions = new Float32Array(0);
  colors = new Uint8Array(0);
  length = 0;
  version = 0;
  counts = [0, 0, 0, 0];

  apply(f: Frame): void {
    if (f.type === 'snapshot') this.drivers.clear();
    const d = f.drivers;
    for (let i = 0; i < d.id.length; i++) {
      this.drivers.set(d.id[i], { lng: d.lng[i], lat: d.lat[i], s: d.s[i] });
    }
    for (const id of f.removed) this.drivers.delete(id);
    this.rebuild();
  }

  reset(): void {
    this.drivers.clear();
    this.rebuild();
  }

  private rebuild(): void {
    const n = this.drivers.size;
    if (this.positions.length < n * 2) {
      this.positions = new Float32Array(Math.ceil(n * 1.25) * 2);
      this.colors = new Uint8Array(Math.ceil(n * 1.25) * 4);
    }
    this.counts = [0, 0, 0, 0];
    let i = 0;
    for (const v of this.drivers.values()) {
      this.positions[i * 2] = v.lng;
      this.positions[i * 2 + 1] = v.lat;
      const c = STATUS_COLORS[v.s] ?? STATUS_COLORS[3];
      this.colors.set(c, i * 4);
      this.counts[v.s] = (this.counts[v.s] ?? 0) + 1;
      i++;
    }
    this.length = n;
    this.version++;
  }
}

/** Surge multiplier → RGBA (yellow → orange → red). */
export function surgeColor(m: number): [number, number, number, number] {
  const t = Math.max(0, Math.min(1, (m - 1) / 1.5));
  const r = 250;
  const g = Math.round(204 - 170 * t);
  const b = Math.round(21 + 20 * (1 - t));
  return [r, g, b, Math.round(60 + 120 * t)];
}

export function fmtSeconds(s: number): string {
  if (!Number.isFinite(s) || s <= 0) return '–';
  const m = Math.floor(s / 60);
  const sec = Math.round(s % 60);
  return m > 0 ? `${m}m ${sec.toString().padStart(2, '0')}s` : `${sec}s`;
}
