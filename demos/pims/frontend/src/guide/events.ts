// CANONICAL COPY: libs/guide. Each app keeps a copy at frontend/src/guide/.
// Edit it here, then run libs/design/sync.sh. CI fails when a copy differs.

/** The DOM event a guided step listens for. The app dispatches it on `window`. */
export const GUIDE_EVENT = 'guide';

export interface GuideEventDetail {
  name: string;
  detail?: unknown;
}

/**
 * Tells the running guide that something happened in the app, for example `emitGuideEvent('patient-created', {mrn})`.
 * A step with `advanceOn: {event: 'patient-created'}` moves on when it hears it. It is harmless when no guide is running.
 */
export function emitGuideEvent(name: string, detail?: unknown): void {
  if (typeof window === 'undefined') return;
  const payload: GuideEventDetail = {name, detail};
  window.dispatchEvent(new CustomEvent<GuideEventDetail>(GUIDE_EVENT, {detail: payload}));
}
