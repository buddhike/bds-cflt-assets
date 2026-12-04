// CANONICAL COPY: libs/guide. Each app keeps a copy at frontend/src/guide/.
// Edit it here, then run libs/design/sync.sh. CI fails when a copy differs.

/** Which guides a person has seen. Nothing here may throw: a blocked store only means the guide shows again. */

const PREFIX = 'guide.seen.';

// Kept as well as the stored flag, so a browser that blocks storage still remembers for the page's lifetime.
const memory = new Set<string>();

export function hasSeen(key: string): boolean {
  if (memory.has(key)) return true;
  try {
    return localStorage.getItem(PREFIX + key) === '1';
  } catch {
    return false;
  }
}

export function markSeen(key: string): void {
  memory.add(key);
  try {
    localStorage.setItem(PREFIX + key, '1');
  } catch {
    // Storage is blocked or full. The guide will show again next visit.
  }
}

/** Forgets that a guide was seen, so it starts again. A replay button does not need this: it can call startGuide. */
export function clearSeen(key: string): void {
  memory.delete(key);
  try {
    localStorage.removeItem(PREFIX + key);
  } catch {
    // Nothing to clear if storage is blocked.
  }
}
