// CANONICAL COPY: libs/guide. Each app keeps a copy at frontend/src/guide/.
// Edit it here, then run libs/design/sync.sh. CI fails when a copy differs.

/*
 * The parts of the guide that need no browser: the step machine, where the card goes, which
 * keys count. They are plain functions of their arguments so logic.test.ts can run them under
 * Node. This file may import types only (`import type`), never code, so Node can load it as it is.
 */
import type {EndReason, GuideStep, Placement} from './types';

export const DEFAULT_WAIT_MS = 15000;
/** How long a finished "do this now" step stays on screen before the guide moves on by itself. */
export const ADVANCE_DELAY_MS = 700;
/** The ring stands this far (px) outside its target. */
export const RING_PAD = 4;
/** At or below this viewport width (px, 30rem) the card docks to the top or bottom edge. */
export const NARROW_PX = 480;
/** The card keeps this far (px) from the edge of the viewport, and this far from its target. */
export const MARGIN = 16;
export const GAP = 14;

// ---- the step machine -------------------------------------------------------------------------

export interface StepFlags {
  /** The step has a `waitFor`. */
  waits: boolean;
  /** The step has an `advanceOn`: Next stays disabled until the event arrives. */
  gated: boolean;
  /** "Skip this step" is offered while the step is gated. */
  skippable: boolean;
}

/**
 * entering: the step's `before` has not finished.
 * waiting: its `waitFor` does not hold yet.
 * ready: the target (if any) is looked for and the ring shows.
 * timedout: the wait ran out. The step shows with no ring and a note.
 */
export type Phase = 'entering' | 'waiting' | 'ready' | 'timedout';

export interface Machine {
  readonly flags: readonly StepFlags[];
  readonly index: number;
  readonly phase: Phase;
  /** The `advanceOn` event arrived for the current step. */
  readonly satisfied: boolean;
  readonly end: EndReason | null;
}

export type Action =
  | {type: 'entered'}
  | {type: 'ready'}
  | {type: 'timeout'}
  | {type: 'event'}
  | {type: 'next'; force?: boolean}
  | {type: 'skipStep'}
  | {type: 'back'}
  | {type: 'close'}
  | {type: 'skipTour'};

export function flagsOf(step: Pick<GuideStep, 'waitFor' | 'advanceOn' | 'skippable'>): StepFlags {
  return {waits: step.waitFor !== undefined, gated: step.advanceOn !== undefined, skippable: step.skippable !== false};
}

/** A guide with no steps is over before it starts. */
export function createMachine(flags: readonly StepFlags[]): Machine {
  return {flags, index: 0, phase: 'entering', satisfied: false, end: flags.length === 0 ? 'done' : null};
}

export function isLast(m: Machine): boolean {
  return m.index >= m.flags.length - 1;
}

/** Next works unless the step waits for an event that has not come. */
export function canNext(m: Machine): boolean {
  const f = m.flags[m.index];
  return !m.end && (!f.gated || m.satisfied);
}

/** "Skip this step" is for a step that is waiting for the person. Once it is done, Next is the way on. */
export function canSkipStep(m: Machine): boolean {
  const f = m.flags[m.index];
  return !m.end && f.gated && !m.satisfied && f.skippable;
}

function enter(m: Machine, index: number): Machine {
  return {...m, index, phase: 'entering', satisfied: false};
}

function advance(m: Machine): Machine {
  return m.index + 1 >= m.flags.length ? {...m, end: 'done'} : enter(m, m.index + 1);
}

/** The only place a step changes. An action that makes no sense in the current state returns the same machine. */
export function reduce(m: Machine, a: Action): Machine {
  if (m.end) return m;
  const f = m.flags[m.index];
  switch (a.type) {
    case 'entered':
      return m.phase === 'entering' ? {...m, phase: f.waits ? 'waiting' : 'ready'} : m;
    case 'ready':
      return m.phase === 'waiting' ? {...m, phase: 'ready'} : m;
    case 'timeout':
      return m.phase === 'waiting' ? {...m, phase: 'timedout'} : m;
    case 'event':
      // An event that comes while the step is still being entered is not for this step.
      return f.gated && m.phase !== 'entering' && !m.satisfied ? {...m, satisfied: true} : m;
    case 'next':
      return a.force || canNext(m) ? advance(m) : m;
    case 'skipStep':
      return canNext(m) || canSkipStep(m) ? advance(m) : m;
    case 'back':
      return m.index > 0 ? enter(m, m.index - 1) : m;
    case 'close':
      return {...m, end: 'closed'};
    case 'skipTour':
      return {...m, end: 'skipped'};
  }
}

// ---- geometry ---------------------------------------------------------------------------------

export interface Rect {
  left: number;
  top: number;
  width: number;
  height: number;
}

export interface Size {
  width: number;
  height: number;
}

/** Where the card sits. `center` and `corner` have no target to face; `dock-*` is the narrow-screen layout. */
export type Side = 'top' | 'bottom' | 'left' | 'right' | 'center' | 'corner' | 'dock-top' | 'dock-bottom';

export interface CardPlacement {
  left: number;
  top: number;
  side: Side;
}

export function clamp(n: number, lo: number, hi: number): number {
  return Math.min(Math.max(n, lo), Math.max(lo, hi));
}

export function padRect(r: Rect, pad: number): Rect {
  return {left: r.left - pad, top: r.top - pad, width: r.width + 2 * pad, height: r.height + 2 * pad};
}

/** The part of `r` that is inside the viewport, kept `inset` away from its edges. A rect wholly outside collapses to nothing. */
export function clampRect(r: Rect, vp: Size, inset: number): Rect {
  const left = clamp(r.left, inset, vp.width - inset);
  const top = clamp(r.top, inset, vp.height - inset);
  const right = clamp(r.left + r.width, inset, vp.width - inset);
  const bottom = clamp(r.top + r.height, inset, vp.height - inset);
  return {left, top, width: Math.max(0, right - left), height: Math.max(0, bottom - top)};
}

/** Whether all of `r` is inside the viewport. */
export function isInView(r: Rect, vp: Size): boolean {
  return r.left >= 0 && r.top >= 0 && r.left + r.width <= vp.width && r.top + r.height <= vp.height;
}

export function sameRect(a: Rect | null, b: Rect | null): boolean {
  if (!a || !b) return a === b;
  return a.left === b.left && a.top === b.top && a.width === b.width && a.height === b.height;
}

function overlap(a0: number, a1: number, b0: number, b1: number): number {
  return Math.max(0, Math.min(a1, b1) - Math.max(a0, b0));
}

/** The sides to try, best first. `auto` favours below, then above, then beside. */
export function sideOrder(preferred: Placement): Array<'top' | 'bottom' | 'left' | 'right'> {
  switch (preferred) {
    case 'top':
      return ['top', 'bottom', 'right', 'left'];
    case 'left':
      return ['left', 'right', 'bottom', 'top'];
    case 'right':
      return ['right', 'left', 'bottom', 'top'];
    default:
      return ['bottom', 'top', 'right', 'left'];
  }
}

export interface PlaceInput {
  /** The target's rect in viewport coordinates, or null when there is nothing to point at. */
  target: Rect | null;
  card: Size;
  viewport: Size;
  preferred?: Placement;
  gap?: number;
  margin?: number;
  narrow?: number;
}

/**
 * Where to put the card, in viewport coordinates. On a wide screen it goes on the preferred side of
 * the target if it fits there, else the opposite side, else beside it; and when nothing fits (a
 * target as big as the screen) in the corner. On a narrow screen it docks to the top or bottom edge,
 * whichever hides less of the target. With no target it is centred.
 */
export function placeCard(i: PlaceInput): CardPlacement {
  const {card, viewport: vp, target: t} = i;
  const gap = i.gap ?? GAP;
  const margin = i.margin ?? MARGIN;
  const x = (n: number) => Math.round(clamp(n, margin, vp.width - card.width - margin));
  const y = (n: number) => Math.round(clamp(n, margin, vp.height - card.height - margin));

  if (!t) return {left: x((vp.width - card.width) / 2), top: y((vp.height - card.height) / 2), side: 'center'};

  if (vp.width <= (i.narrow ?? NARROW_PX)) {
    const left = x((vp.width - card.width) / 2);
    const bottomTop = y(vp.height - card.height - margin);
    const topTop = margin;
    const hideBottom = overlap(t.top, t.top + t.height, bottomTop, bottomTop + card.height);
    const hideTop = overlap(t.top, t.top + t.height, topTop, topTop + card.height);
    const lower = hideBottom < hideTop || (hideBottom === hideTop && t.top + t.height / 2 < vp.height / 2);
    return lower ? {left, top: bottomTop, side: 'dock-bottom'} : {left, top: y(topTop), side: 'dock-top'};
  }

  const cx = t.left + t.width / 2;
  const cy = t.top + t.height / 2;
  for (const side of sideOrder(i.preferred ?? 'auto')) {
    switch (side) {
      case 'bottom': {
        const top = t.top + t.height + gap;
        if (top + card.height <= vp.height - margin) return {left: x(cx - card.width / 2), top: Math.round(top), side};
        break;
      }
      case 'top': {
        const top = t.top - gap - card.height;
        if (top >= margin) return {left: x(cx - card.width / 2), top: Math.round(top), side};
        break;
      }
      case 'right': {
        const left = t.left + t.width + gap;
        if (left + card.width <= vp.width - margin) return {left: Math.round(left), top: y(cy - card.height / 2), side};
        break;
      }
      case 'left': {
        const left = t.left - gap - card.width;
        if (left >= margin) return {left: Math.round(left), top: y(cy - card.height / 2), side};
        break;
      }
    }
  }
  return {left: x(vp.width), top: y(vp.height), side: 'corner'};
}

// ---- keys -------------------------------------------------------------------------------------

/**
 * Elements that already use these keys (a caret moves, a list opens, a slider slides). The guide
 * leaves them alone. The guide's own card is a region, so it is not in this list.
 */
export const OWNS_KEYS =
  'input, textarea, select, [contenteditable]:not([contenteditable="false"]), [role="textbox"], [role="searchbox"], ' +
  '[role="combobox"], [role="spinbutton"], [role="slider"], [role="tab"], [role="listbox"], [role="menu"], ' +
  '[role="menubar"], [role="tree"], [role="grid"]';

export interface KeyLike {
  key: string;
  altKey?: boolean;
  ctrlKey?: boolean;
  metaKey?: boolean;
  shiftKey?: boolean;
  isComposing?: boolean;
  defaultPrevented?: boolean;
  repeat?: boolean;
}

export type KeyCommand = 'next' | 'back' | 'close';

/**
 * What a key press means to the guide, if anything. A modified key is something else (select a word,
 * switch tabs), a repeat would skip several steps, and a key typed where the page uses it is not ours.
 */
export function keyCommand(e: KeyLike, ownsKeys: boolean): KeyCommand | null {
  if (e.defaultPrevented || e.isComposing || e.repeat || e.altKey || e.ctrlKey || e.metaKey || e.shiftKey) return null;
  if (ownsKeys) return null;
  switch (e.key) {
    case 'ArrowRight':
      return 'next';
    case 'ArrowLeft':
      return 'back';
    case 'Escape':
      return 'close';
    default:
      return null;
  }
}

// ---- text -------------------------------------------------------------------------------------

export function stepLabel(index: number, count: number): string {
  return `Step ${index + 1} of ${count}`;
}

/** 0 to 100, how far through the guide the current step is. The first step already shows some. */
export function progressPercent(index: number, count: number): number {
  return count <= 0 ? 0 : Math.round(((index + 1) / count) * 100);
}

/** What a screen reader is told when a step appears. */
export function announcement(index: number, count: number, title: string, body: string): string {
  return `${stepLabel(index, count)}. ${title}. ${body}`;
}
