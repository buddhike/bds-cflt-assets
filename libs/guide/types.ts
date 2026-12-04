// CANONICAL COPY: libs/guide. Each app keeps a copy at frontend/src/guide/.
// Edit it here, then run libs/design/sync.sh. CI fails when a copy differs.

/** Where the step card sits relative to its target. `auto` picks the side with the most room. */
export type Placement = 'top' | 'bottom' | 'left' | 'right' | 'auto';

/** Why a guide ended: the last step was passed, "Skip tour" was pressed, or it was closed (Esc, the close button). */
export type EndReason = 'done' | 'skipped' | 'closed';

export interface GuideStep {
  /** Unique within the guide. Used for the step's `data-step` attribute and for tests. */
  id: string;
  /** What the ring points at: a CSS selector, or a function that finds it. No target: a centred card with no ring. */
  target?: string | (() => Element | null);
  /** Plain text. It is never parsed as HTML. */
  title: string;
  /** Plain text. It is never parsed as HTML. */
  body: string;
  placement?: Placement;
  /** Runs when the step is entered, before the target is looked for. This is where a step navigates. */
  before?: () => void | Promise<void>;
  /**
   * Wait until this holds before pointing at the target: a selector (the element exists and is
   * visible) or a function. While it does not hold, the card shows a waiting line.
   */
  waitFor?: string | (() => boolean);
  /** How long to wait, in milliseconds (default 15000). After that the step shows with no ring and a note. */
  waitTimeoutMs?: number;
  /**
   * The step asks the person to do something in the app. Next stays disabled until the app calls
   * `emitGuideEvent(event, detail)` (and `matches(detail)` is true, when given); then the guide moves on.
   */
  advanceOn?: {event: string; matches?: (detail: unknown) => boolean};
  /** What to do, in a few words. Shown as "Do this now" on a step with `advanceOn`. */
  hint?: string;
  /** Offer "Skip this step" on a step with `advanceOn` (default true). "Skip tour" and Esc always work. */
  skippable?: boolean;
}

export interface GuideOptions {
  /**
   * Names this guide in storage (`guide.seen.<key>`). Make it specific to the person and the tour,
   * for example `launchpad.<hash of the user>`, and never put a person's address in it: a storage
   * key is easy to read. Finishing, skipping or closing the guide marks it seen.
   */
  key: string;
  /** Called when the person ends the guide. Not called by `stop()`. */
  onEnd?(reason: EndReason): void;
  /** The button that started the guide. Focus returns to it when the guide ends. */
  launcher?: HTMLElement | null;
}

export interface GuideHandle {
  /** Ends the guide silently: no `onEnd`, and the key is not marked seen. For unmounting and restarting. */
  stop(): void;
  /** Moves to the next step, even when the step waits for an event. Past the last step the guide ends as `done`. */
  next(): void;
  /** Moves to the previous step. */
  back(): void;
  readonly active: boolean;
}
