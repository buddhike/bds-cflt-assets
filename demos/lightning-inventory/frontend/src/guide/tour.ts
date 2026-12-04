// CANONICAL COPY: libs/guide. Each app keeps a copy at frontend/src/guide/.
// Edit it here, then run libs/design/sync.sh. CI fails when a copy differs.

/*
 * The browser half of the guide: it builds the ring and the card, keeps them on the target, and
 * feeds what happens (clicks, keys, events, timers) to the machine in logic.ts.
 *
 * It never uses innerHTML, eval or inline script: step text goes in with textContent, because the
 * apps run under a CSP of script-src 'self'. Styles are set through the CSSOM (element.style),
 * which that policy allows. The classes it uses are in graphite.css (.guide-*).
 */
import {GUIDE_EVENT} from './events';
import type {GuideEventDetail} from './events';
import {
  ADVANCE_DELAY_MS,
  DEFAULT_WAIT_MS,
  OWNS_KEYS,
  RING_PAD,
  announcement,
  canNext,
  canSkipStep,
  clampRect,
  createMachine,
  flagsOf,
  isInView,
  isLast,
  keyCommand,
  padRect,
  placeCard,
  progressPercent,
  reduce,
  sameRect,
  stepLabel,
} from './logic';
import type {Action, CardPlacement, Machine, Rect, Size} from './logic';
import {markSeen} from './storage';
import type {EndReason, GuideHandle, GuideOptions, GuideStep} from './types';

const TEXT = {
  region: 'Guided tour',
  back: 'Back',
  next: 'Next',
  done: 'Done',
  skipTour: 'Skip tour',
  skipStep: 'Skip this step',
  close: 'Close tour',
  doNow: 'Do this now',
  waitingLabel: 'Waiting',
  waiting: 'for this part of the screen to be ready.',
  tip: 'Tip',
  finished: 'Done',
  movingOn: 'Moving on.',
  noteLabel: 'Not available',
  missing: 'This part of the screen is not available right now, so there is nothing to point at. You can carry on.',
};

/** How often the target is checked even when nothing seems to have changed (ms): a transition may have ended. */
const RECHECK_MS = 500;
/** How often a function `waitFor` is asked (ms). A selector `waitFor` is also checked on every DOM change. */
const POLL_MS = 250;
const SVG_NS = 'http://www.w3.org/2000/svg';

interface Running {
  handle: GuideHandle;
  /** Ends it without `onEnd` or marking it seen. */
  stop(): void;
}

let running: Running | null = null;

/**
 * Starts a guided tour. Only one runs at a time: starting another ends the first silently.
 * It never throws for a missing target: that step shows with no ring.
 */
export function startGuide(steps: GuideStep[], options: GuideOptions): GuideHandle {
  running?.stop();
  running = null;
  if (typeof document === 'undefined' || steps.length === 0) {
    return {stop() {}, next() {}, back() {}, active: false};
  }
  const tour: Running = createTour(steps, options, () => {
    if (running === tour) running = null;
  });
  running = tour;
  return tour.handle;
}

function h<K extends keyof HTMLElementTagNameMap>(tag: K, className?: string, text?: string): HTMLElementTagNameMap[K] {
  const e = document.createElement(tag);
  if (className) e.className = className;
  if (text !== undefined) e.textContent = text;
  return e;
}

function button(label: string, className: string, onClick: () => void): HTMLButtonElement {
  const b = h('button', className, label);
  b.type = 'button';
  b.addEventListener('click', onClick);
  return b;
}

function setDisabled(b: HTMLElement, disabled: boolean): void {
  // aria-disabled, not disabled: the button keeps focus when a step finishes and it becomes usable.
  if (disabled) b.setAttribute('aria-disabled', 'true');
  else b.removeAttribute('aria-disabled');
}

function closeIcon(): SVGSVGElement {
  const svg = document.createElementNS(SVG_NS, 'svg');
  for (const [k, v] of [['class', 'icon'], ['viewBox', '0 0 16 16'], ['width', '16'], ['height', '16'], ['aria-hidden', 'true'], ['focusable', 'false']]) {
    svg.setAttribute(k, v);
  }
  const path = document.createElementNS(SVG_NS, 'path');
  path.setAttribute('d', 'M4 4l8 8M12 4l-8 8');
  svg.append(path);
  return svg;
}

function reducedMotion(): boolean {
  return typeof window.matchMedia === 'function' && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
}

function resolveTarget(step: GuideStep): Element | null {
  try {
    const t = step.target;
    if (!t) return null;
    const el = typeof t === 'string' ? document.querySelector(t) : t();
    return el instanceof Element ? el : null;
  } catch {
    // A bad selector or a throwing finder means there is no target, not a broken tour.
    return null;
  }
}

function isShown(el: Element): boolean {
  return el.getClientRects().length > 0 && getComputedStyle(el).visibility !== 'hidden';
}

function holds(wait: GuideStep['waitFor']): boolean {
  try {
    if (wait === undefined) return true;
    if (typeof wait === 'function') return Boolean(wait());
    const el = document.querySelector(wait);
    return el instanceof Element && isShown(el);
  } catch {
    return false;
  }
}

function visibleRect(el: Element): Rect | null {
  const r = el.getBoundingClientRect();
  return r.width > 0 && r.height > 0 && isShown(el) ? {left: r.left, top: r.top, width: r.width, height: r.height} : null;
}

function createTour(steps: readonly GuideStep[], options: GuideOptions, release: () => void): Running {
  let m: Machine = createMachine(steps.map(flagsOf));
  let alive = true;
  /** Bumped on every step change, so a late promise or timer for an old step does nothing. */
  let gen = 0;
  let target: Element | null = null;
  let observed: Element | null = null;
  let scrolled = false;
  let placed = false;
  let lastRing: Rect | null = null;
  let lastCard = '';
  let frame = 0;
  let advanceTimer = 0;
  let announceTimer = 0;
  let stopWaiting: () => void = () => {};
  const cleanups: Array<() => void> = [];
  const resizeObserver = typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(schedule);
  const previous = document.activeElement instanceof HTMLElement ? document.activeElement : null;

  // ---- the markup. Text goes in with textContent only. ----
  const root = h('div', 'guide-root');
  const ring = h('div', 'guide-ring');
  ring.hidden = true;
  ring.setAttribute('aria-hidden', 'true');

  const card = h('div', 'guide-card');
  card.setAttribute('role', 'region');
  card.setAttribute('aria-label', TEXT.region);
  const stepText = h('p', 'label guide-step');
  const closeBtn = button('', 'icon-btn quiet', () => act({type: 'close'}));
  closeBtn.setAttribute('aria-label', TEXT.close);
  closeBtn.append(closeIcon());
  const top = h('div', 'guide-top');
  top.append(stepText, closeBtn);
  const progress = h('div', 'guide-progress');
  progress.setAttribute('aria-hidden', 'true');
  const bar = h('i');
  progress.append(bar);
  const title = h('h3', 'guide-title');
  const body = h('p', 'guide-body');
  const hint = h('p', 'guide-hint');
  const hintLabel = h('b');
  const hintText = h('span');
  hint.append(hintLabel, ' ', hintText);
  const note = h('p', 'guide-note');
  note.append(h('b', undefined, TEXT.noteLabel), ' ', h('span', undefined, TEXT.missing));
  const dots = h('ol', 'guide-dots');
  dots.setAttribute('aria-hidden', 'true');
  const dotEls = steps.map(() => h('li'));
  dots.append(...dotEls);
  const foot = h('div', 'guide-foot');
  foot.append(dots);
  const skipTourBtn = button(TEXT.skipTour, 'quiet', () => act({type: 'skipTour'}));
  const skipStepBtn = button(TEXT.skipStep, 'quiet', () => act({type: 'skipStep'}));
  const backBtn = button(TEXT.back, '', () => act({type: 'back'}));
  const nextBtn = button(TEXT.next, 'primary', () => act({type: 'next'}));
  const nav = h('div', 'guide-nav');
  nav.append(backBtn, nextBtn);
  const actions = h('div', 'guide-actions');
  actions.append(skipTourBtn, skipStepBtn, nav);
  card.append(top, progress, title, body, hint, note, foot, actions);

  const live = h('div', 'sr-only');
  live.setAttribute('role', 'status');
  live.setAttribute('aria-live', 'polite');
  live.setAttribute('aria-atomic', 'true');

  root.append(ring, card, live);
  document.body.append(root);

  // ---- showing the current step ----
  function announce(text: string): void {
    window.clearTimeout(announceTimer);
    // A short delay, so a live region that has only just been added still speaks.
    announceTimer = window.setTimeout(() => {
      live.textContent = text;
    }, 120);
  }

  function showHint(label: string, text: string, done: boolean): void {
    hintLabel.textContent = label;
    hintText.textContent = text;
    hint.classList.toggle('done', done);
    hint.hidden = false;
  }

  function render(): void {
    const step = steps[m.index];
    const f = m.flags[m.index];
    card.dataset.step = step.id;
    stepText.textContent = stepLabel(m.index, m.flags.length);
    bar.style.setProperty('--p', String(progressPercent(m.index, m.flags.length)));
    title.textContent = step.title;
    body.textContent = step.body;
    dotEls.forEach((d, i) => {
      d.className = i < m.index ? 'done' : i === m.index ? 'on' : '';
    });

    if (m.satisfied) showHint(TEXT.finished, TEXT.movingOn, true);
    else if (m.phase === 'waiting') showHint(TEXT.waitingLabel, TEXT.waiting, false);
    else if (f.gated) showHint(TEXT.doNow, step.hint ?? '', false);
    else if (step.hint) showHint(TEXT.tip, step.hint, false);
    else hint.hidden = true;
    note.hidden = m.phase !== 'timedout';

    const last = isLast(m);
    nextBtn.textContent = last ? TEXT.done : TEXT.next;
    setDisabled(nextBtn, !canNext(m));
    setDisabled(backBtn, m.index === 0);
    skipStepBtn.hidden = !canSkipStep(m);
    skipTourBtn.hidden = last && canNext(m);
    // The ring pulses while the step waits for the person to act.
    ring.classList.toggle('pulse', f.gated && !m.satisfied);

    reposition();
  }

  // ---- keeping the ring and the card on the target ----
  function viewport(): Size {
    // The root is a fixed layer over the layout viewport, so its size is the space the ring and card live in.
    return {width: root.clientWidth, height: root.clientHeight};
  }

  function trackTarget(el: Element | null): void {
    if (observed === el) return;
    if (observed) resizeObserver?.unobserve(observed);
    observed = el;
    if (el) resizeObserver?.observe(el);
  }

  function setRing(box: Rect | null): void {
    if (!box || box.width <= 0 || box.height <= 0) {
      ring.hidden = true;
      lastRing = null;
      return;
    }
    if (!ring.hidden && sameRect(lastRing, box)) return;
    const first = ring.hidden;
    // On its first showing the ring jumps to the target; after that it glides.
    if (first) ring.classList.add('snap');
    ring.hidden = false;
    ring.style.left = `${Math.round(box.left)}px`;
    ring.style.top = `${Math.round(box.top)}px`;
    ring.style.width = `${Math.round(box.width)}px`;
    ring.style.height = `${Math.round(box.height)}px`;
    if (first) {
      void ring.offsetWidth;
      ring.classList.remove('snap');
    }
    lastRing = box;
  }

  function setCard(p: CardPlacement): void {
    const key = `${p.left},${p.top},${p.side}`;
    if (key === lastCard) return;
    const first = !placed;
    if (first) card.classList.add('snap');
    card.style.left = `${p.left}px`;
    card.style.top = `${p.top}px`;
    card.dataset.side = p.side;
    if (first) {
      void card.offsetWidth;
      card.classList.remove('snap');
    }
    placed = true;
    lastCard = key;
  }

  function reposition(): void {
    if (!alive) return;
    // While a step's `before` runs, leave things where they are (the first time, the card is centred).
    if (m.phase === 'entering' && placed) return;
    const step = steps[m.index];
    let rect: Rect | null = null;
    if (m.phase === 'ready') {
      if (!target || !target.isConnected) {
        target = resolveTarget(step);
        trackTarget(target);
        if (target && !scrolled) {
          scrolled = true;
          scrollIntoViewIfNeeded(target);
        }
      }
      rect = target ? visibleRect(target) : null;
    } else if (target) {
      target = null;
      trackTarget(null);
    }
    const vp = viewport();
    const box = rect ? clampRect(padRect(rect, RING_PAD), vp, 2) : null;
    setRing(box);
    setCard(placeCard({target: box && box.width > 0 && box.height > 0 ? box : null, card: {width: card.offsetWidth, height: card.offsetHeight}, viewport: vp, preferred: step.placement}));
  }

  function scrollIntoViewIfNeeded(el: Element): void {
    const r = visibleRect(el);
    if (!r || isInView(r, viewport())) return;
    el.scrollIntoView({block: 'center', inline: 'nearest', behavior: reducedMotion() ? 'auto' : 'smooth'});
  }

  function schedule(): void {
    if (!alive || frame) return;
    frame = window.requestAnimationFrame(() => {
      frame = 0;
      reposition();
    });
  }

  /** Calls `onChange` when the page changes outside the guide's own markup. */
  function watchPage(onChange: () => void): () => void {
    const mo = new MutationObserver((records) => {
      if (records.some((r) => !root.contains(r.target))) onChange();
    });
    mo.observe(document.documentElement, {
      childList: true,
      subtree: true,
      attributes: true,
      attributeFilter: ['class', 'style', 'hidden', 'open', 'aria-hidden', 'aria-expanded'],
    });
    return () => mo.disconnect();
  }

  // ---- moving through the steps ----
  function endWait(): void {
    stopWaiting();
    stopWaiting = () => {};
  }

  function clearStep(): void {
    endWait();
    window.clearTimeout(advanceTimer);
  }

  function startWait(mine: number): void {
    const step = steps[m.index];
    const check = (): void => {
      if (!alive || mine !== gen || m.phase !== 'waiting') return;
      if (!holds(step.waitFor)) return;
      endWait();
      act({type: 'ready'});
    };
    let pending = 0;
    const stopWatching = watchPage(() => {
      if (pending) return;
      pending = window.requestAnimationFrame(() => {
        pending = 0;
        check();
      });
    });
    const poll = window.setInterval(check, POLL_MS);
    const timeout = window.setTimeout(() => {
      if (!alive || mine !== gen || m.phase !== 'waiting') return;
      endWait();
      act({type: 'timeout'});
      announce(TEXT.missing);
    }, step.waitTimeoutMs ?? DEFAULT_WAIT_MS);
    stopWaiting = () => {
      stopWatching();
      window.cancelAnimationFrame(pending);
      window.clearInterval(poll);
      window.clearTimeout(timeout);
    };
    check();
  }

  function enterStep(): void {
    gen++;
    const mine = gen;
    clearStep();
    target = null;
    trackTarget(null);
    scrolled = false;
    const step = steps[m.index];
    render();
    announce(announcement(m.index, m.flags.length, step.title, step.body));
    Promise.resolve()
      .then(() => step.before?.())
      // A hook that fails must not end the tour: the step shows, with whatever is on the page.
      .catch(() => undefined)
      .then(() => {
        if (!alive || mine !== gen) return;
        act({type: 'entered'});
        if (m.phase === 'waiting') startWait(mine);
      });
  }

  /** Feeds an action to the machine and shows the result. Returns whether anything changed. */
  function act(a: Action): boolean {
    if (!alive) return false;
    const prev = m;
    m = reduce(m, a);
    if (m === prev) return false;
    if (m.end) {
      finish(m.end);
      return true;
    }
    if (m.index !== prev.index) enterStep();
    else render();
    return true;
  }

  // ---- ending ----
  function teardown(): boolean {
    if (!alive) return false;
    const hadFocus = root.contains(document.activeElement);
    alive = false;
    gen++;
    clearStep();
    window.clearTimeout(announceTimer);
    window.cancelAnimationFrame(frame);
    for (const c of cleanups) c();
    resizeObserver?.disconnect();
    root.remove();
    release();
    return hadFocus;
  }

  function restoreFocus(always: boolean, hadFocus: boolean): void {
    const idle = document.activeElement === null || document.activeElement === document.body;
    if (!always && !hadFocus && !idle) return;
    const to = options.launcher?.isConnected ? options.launcher : previous?.isConnected ? previous : null;
    try {
      to?.focus();
    } catch {
      // Focus is a courtesy. Nothing depends on it.
    }
  }

  function finish(reason: EndReason): void {
    const hadFocus = teardown();
    markSeen(options.key);
    restoreFocus(true, hadFocus);
    try {
      options.onEnd?.(reason);
    } catch {
      // The app's callback must not leave the guide half torn down.
    }
  }

  // ---- what the page does to the guide ----
  function onKey(e: KeyboardEvent): void {
    const owns = e.target instanceof Element && e.target.closest(OWNS_KEYS) !== null;
    const cmd = keyCommand(e, owns);
    if (!cmd) return;
    const changed = act(cmd === 'next' ? {type: 'next'} : cmd === 'back' ? {type: 'back'} : {type: 'close'});
    if (changed) e.preventDefault();
  }

  function onGuideEvent(e: Event): void {
    const d = (e as CustomEvent<GuideEventDetail | undefined>).detail;
    const on = steps[m.index].advanceOn;
    if (!on || !d || d.name !== on.event) return;
    try {
      if (on.matches && !on.matches(d.detail)) return;
    } catch {
      return;
    }
    const mine = gen;
    if (!act({type: 'event'})) return;
    announce(`${TEXT.finished}. ${TEXT.movingOn}`);
    // Leave the finished step on screen for a moment, then move on unless the person already did.
    advanceTimer = window.setTimeout(() => {
      if (alive && mine === gen && m.satisfied) act({type: 'next'});
    }, ADVANCE_DELAY_MS);
  }

  document.addEventListener('keydown', onKey);
  window.addEventListener(GUIDE_EVENT, onGuideEvent);
  window.addEventListener('resize', schedule);
  window.addEventListener('scroll', schedule, {capture: true, passive: true});
  document.addEventListener('transitionend', schedule, true);
  document.addEventListener('animationend', schedule, true);
  const stopWatchingPage = watchPage(schedule);
  const recheck = window.setInterval(schedule, RECHECK_MS);
  cleanups.push(() => {
    document.removeEventListener('keydown', onKey);
    window.removeEventListener(GUIDE_EVENT, onGuideEvent);
    window.removeEventListener('resize', schedule);
    window.removeEventListener('scroll', schedule, {capture: true});
    document.removeEventListener('transitionend', schedule, true);
    document.removeEventListener('animationend', schedule, true);
    stopWatchingPage();
    window.clearInterval(recheck);
  });

  const handle: GuideHandle = {
    stop() {
      const hadFocus = teardown();
      restoreFocus(false, hadFocus);
    },
    next() {
      act({type: 'next', force: true});
    },
    back() {
      act({type: 'back'});
    },
    get active() {
      return alive;
    },
  };

  enterStep();
  return {handle, stop: handle.stop};
}
