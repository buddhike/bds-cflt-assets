import type {ScenarioState} from './api';

/** The scenario day ends by itself at 17:00 UTC. */
const DAY_END_HOUR = 17;

/** clockText shows a time of the scenario's clock (UTC) as 08:05, or a dash when there is none. */
export function clockText(ms: number | null | undefined): string {
  if (ms == null || Number.isNaN(ms)) return '—';
  const d = new Date(ms);
  return `${String(d.getUTCHours()).padStart(2, '0')}:${String(d.getUTCMinutes()).padStart(2, '0')}`;
}

/** clockOf reads a time the server sent (RFC 3339), or null if it is missing or the zero time. */
export function clockOf(iso: string | null | undefined): number | null {
  if (!iso || iso.startsWith('0001')) return null;
  const t = Date.parse(iso);
  return Number.isNaN(t) ? null : t;
}

/** timeText is clockText for a time the server sent. */
export function timeText(iso: string | null | undefined): string {
  return clockText(clockOf(iso));
}

/** dayText shows a scenario day like 2026-12-08 as Tue 8 Dec 2026, in UTC so it does not move with the viewer. */
export function dayText(day: string | undefined): string {
  if (!day) return '—';
  return new Date(`${day}T00:00:00Z`).toLocaleDateString(undefined, {weekday: 'short', day: 'numeric', month: 'short', year: 'numeric', timeZone: 'UTC'});
}

/**
 * carriedClock is the scenario clock now. The server sends `clock` with each update (once a second while
 * the scenario plays); between updates the page carries it on at `speed` scenario minutes per wall
 * minute, from when the update arrived (`arrivedAt`, the browser's own clock, so a browser whose clock is
 * wrong does not move it). It never passes the end of the day, where the server ends the run.
 */
export function carriedClock(s: ScenarioState, arrivedAt: number, now: number): number | null {
  const base = clockOf(s.clock);
  if (base == null) return null;
  if (!s.running) return base;
  const end = clockOf(s.day ? `${s.day}T${DAY_END_HOUR}:00:00Z` : undefined);
  const t = base + Math.max(0, now - arrivedAt) * s.speed;
  return end == null ? t : Math.min(t, end);
}
