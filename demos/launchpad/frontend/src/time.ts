const UNITS: [number, string][] = [
  [86400, 'day'],
  [3600, 'hour'],
  [60, 'minute'],
];

/** "5 minutes ago" for a time in seconds since the epoch. Older than a month, the date. */
export function ago(seconds: number, now: number = Date.now()): string {
  const diff = Math.max(0, Math.round(now / 1000 - seconds));
  if (diff < 60) return 'just now';
  if (diff >= 30 * 86400) return new Date(seconds * 1000).toLocaleDateString(undefined, {dateStyle: 'medium'});
  for (const [size, name] of UNITS) {
    if (diff >= size) {
      const n = Math.floor(diff / size);
      return `${n} ${name}${n === 1 ? '' : 's'} ago`;
    }
  }
  return 'just now';
}

/** The full date and time, for a tooltip. */
export function stamp(seconds: number): string {
  return new Date(seconds * 1000).toLocaleString(undefined, {dateStyle: 'medium', timeStyle: 'short'});
}
