// Run with: node --test libs/guide/   (Node 22.18 or later runs TypeScript as it is)
import assert from 'node:assert/strict';
import {describe, it} from 'node:test';
import {
  announcement,
  canNext,
  canSkipStep,
  clampRect,
  createMachine,
  flagsOf,
  isInView,
  isLast,
  keyCommand,
  MARGIN,
  OWNS_KEYS,
  padRect,
  placeCard,
  progressPercent,
  reduce,
  sameRect,
  sideOrder,
  stepLabel,
} from './logic.ts';
import type {Action, Machine, PlaceInput, StepFlags} from './logic.ts';

const plain: StepFlags = {waits: false, gated: false, skippable: true};
const waits: StepFlags = {waits: true, gated: false, skippable: true};
const gated: StepFlags = {waits: false, gated: true, skippable: true};
const stuck: StepFlags = {waits: false, gated: true, skippable: false};

function run(m: Machine, ...actions: Action[]): Machine {
  return actions.reduce(reduce, m);
}

describe('flagsOf', () => {
  it('reads the three facts the machine needs from a step', () => {
    assert.deepEqual(flagsOf({}), {waits: false, gated: false, skippable: true});
    assert.deepEqual(flagsOf({waitFor: '#x'}), {waits: true, gated: false, skippable: true});
    assert.deepEqual(flagsOf({waitFor: () => true}).waits, true);
    assert.deepEqual(flagsOf({advanceOn: {event: 'e'}}), {waits: false, gated: true, skippable: true});
    assert.equal(flagsOf({advanceOn: {event: 'e'}, skippable: false}).skippable, false);
  });
});

describe('the step machine', () => {
  it('a guide with no steps is over before it starts', () => {
    assert.equal(createMachine([]).end, 'done');
  });

  it('starts on the first step, entering it', () => {
    const m = createMachine([plain, plain]);
    assert.equal(m.index, 0);
    assert.equal(m.phase, 'entering');
    assert.equal(m.end, null);
  });

  it('a step with nothing to wait for is ready once its before hook has run', () => {
    assert.equal(run(createMachine([plain]), {type: 'entered'}).phase, 'ready');
  });

  it('a step with a waitFor waits, then is ready when the target shows', () => {
    const waiting = run(createMachine([waits]), {type: 'entered'});
    assert.equal(waiting.phase, 'waiting');
    assert.equal(reduce(waiting, {type: 'ready'}).phase, 'ready');
  });

  it('a step whose wait ran out shows with no ring', () => {
    assert.equal(run(createMachine([waits]), {type: 'entered'}, {type: 'timeout'}).phase, 'timedout');
  });

  it('ready and timeout mean nothing unless the step is waiting', () => {
    const entering = createMachine([waits]);
    assert.equal(reduce(entering, {type: 'ready'}), entering);
    assert.equal(reduce(entering, {type: 'timeout'}), entering);
    const ready = run(createMachine([plain]), {type: 'entered'});
    assert.equal(reduce(ready, {type: 'timeout'}), ready);
    const late = run(createMachine([waits]), {type: 'entered'}, {type: 'ready'});
    assert.equal(reduce(late, {type: 'timeout'}), late, 'a timer that fires after the target showed does nothing');
  });

  it('next moves on, and past the last step the guide is done', () => {
    let m = run(createMachine([plain, plain]), {type: 'entered'});
    m = reduce(m, {type: 'next'});
    assert.equal(m.index, 1);
    assert.equal(m.phase, 'entering', 'the new step has not run its before hook yet');
    assert.equal(isLast(m), true);
    m = run(m, {type: 'entered'}, {type: 'next'});
    assert.equal(m.end, 'done');
  });

  it('back returns to the previous step and enters it again', () => {
    let m = run(createMachine([gated, plain]), {type: 'entered'}, {type: 'event'}, {type: 'next'}, {type: 'entered'});
    m = reduce(m, {type: 'back'});
    assert.equal(m.index, 0);
    assert.equal(m.phase, 'entering');
    assert.equal(m.satisfied, false, 'going back asks the person to do it again');
  });

  it('back on the first step does nothing', () => {
    const m = createMachine([plain, plain]);
    assert.equal(reduce(m, {type: 'back'}), m);
  });

  describe('a step that waits for an event', () => {
    const ready = () => run(createMachine([gated, plain]), {type: 'entered'});

    it('does not move on with Next or the arrow key until the event arrives', () => {
      const m = ready();
      assert.equal(canNext(m), false);
      assert.equal(reduce(m, {type: 'next'}), m);
    });

    it('moves on once the event has arrived', () => {
      const m = run(ready(), {type: 'event'});
      assert.equal(m.satisfied, true);
      assert.equal(canNext(m), true);
      assert.equal(canSkipStep(m), false, 'Skip is for a step still waiting for the person');
      assert.equal(reduce(m, {type: 'next'}).index, 1);
    });

    it('ignores an event that arrives while the step is still being entered', () => {
      const entering = createMachine([gated]);
      assert.equal(reduce(entering, {type: 'event'}), entering);
    });

    it('ignores an event on a step that waits for nothing', () => {
      const m = run(createMachine([plain]), {type: 'entered'});
      assert.equal(reduce(m, {type: 'event'}), m);
    });

    it('can always be skipped, and Skip moves on without the event', () => {
      const m = ready();
      assert.equal(canSkipStep(m), true);
      assert.equal(reduce(m, {type: 'skipStep'}).index, 1);
    });

    it('is not skippable when the step says so, but the app can still force it on', () => {
      const m = run(createMachine([stuck, plain]), {type: 'entered'});
      assert.equal(canSkipStep(m), false);
      assert.equal(reduce(m, {type: 'skipStep'}), m);
      assert.equal(reduce(m, {type: 'next', force: true}).index, 1);
    });

    it('forced next on the last step ends the guide', () => {
      assert.equal(run(createMachine([stuck]), {type: 'entered'}, {type: 'next', force: true}).end, 'done');
    });

    it('may receive the event while it is still waiting for its target', () => {
      const m = run(createMachine([{waits: true, gated: true, skippable: true}]), {type: 'entered'}, {type: 'event'});
      assert.equal(m.satisfied, true);
      assert.equal(m.phase, 'waiting');
    });
  });

  it('closing and skipping end the guide with their own reasons', () => {
    assert.equal(reduce(createMachine([plain, plain]), {type: 'close'}).end, 'closed');
    assert.equal(reduce(createMachine([plain, plain]), {type: 'skipTour'}).end, 'skipped');
  });

  it('nothing changes a guide that has ended', () => {
    const over = reduce(createMachine([plain, plain]), {type: 'close'});
    for (const a of [{type: 'next', force: true}, {type: 'back'}, {type: 'entered'}, {type: 'skipTour'}] as Action[]) {
      assert.equal(reduce(over, a), over);
    }
    assert.equal(canNext(over), false);
    assert.equal(canSkipStep(over), false);
  });
});

describe('where the card goes', () => {
  const vp = {width: 1280, height: 800};
  const card = {width: 368, height: 220};
  const place = (over: Partial<PlaceInput>) => placeCard({target: {left: 600, top: 300, width: 100, height: 40}, card, viewport: vp, ...over});

  it('is centred when there is no target', () => {
    assert.deepEqual(place({target: null}), {left: 456, top: 290, side: 'center'});
  });

  it('goes below the target by default, centred on it', () => {
    const p = place({});
    assert.equal(p.side, 'bottom');
    assert.equal(p.top, 300 + 40 + 14);
    assert.equal(p.left, 600 + 50 - 184);
  });

  it('goes above when there is no room below', () => {
    const p = place({target: {left: 600, top: 700, width: 100, height: 40}});
    assert.equal(p.side, 'top');
    assert.equal(p.top, 700 - 14 - 220);
  });

  it('honours a preferred side that fits, and a placement of top', () => {
    assert.equal(place({preferred: 'top'}).side, 'top');
    const p = place({preferred: 'right'});
    assert.equal(p.side, 'right');
    assert.equal(p.left, 600 + 100 + 14);
    assert.equal(p.top, 300 + 20 - 110);
  });

  it('moves to the other side when the preferred one does not fit', () => {
    assert.equal(place({target: {left: 20, top: 300, width: 100, height: 40}, preferred: 'left'}).side, 'right');
    assert.equal(place({target: {left: 1150, top: 300, width: 100, height: 40}, preferred: 'right'}).side, 'left');
  });

  it('keeps the card inside the viewport along the other axis', () => {
    const near = place({target: {left: 0, top: 100, width: 40, height: 30}});
    assert.equal(near.left, MARGIN);
    const far = place({target: {left: 1240, top: 100, width: 40, height: 30}});
    assert.equal(far.left, 1280 - 368 - MARGIN);
  });

  it('falls back to the corner when the target leaves no room on any side', () => {
    const p = place({target: {left: 0, top: 0, width: 1280, height: 800}});
    assert.deepEqual(p, {left: 1280 - 368 - MARGIN, top: 800 - 220 - MARGIN, side: 'corner'});
  });

  describe('on a narrow screen', () => {
    const narrow = {width: 400, height: 800};
    const c = {width: 368, height: 260};
    const at = (top: number, height = 40) => placeCard({target: {left: 20, top, width: 120, height}, card: c, viewport: narrow});

    it('docks at the bottom when the target is in the top half', () => {
      assert.deepEqual(at(60), {left: 16, top: 800 - 260 - MARGIN, side: 'dock-bottom'});
    });

    it('docks at the top when the target is in the bottom half', () => {
      assert.deepEqual(at(600), {left: 16, top: MARGIN, side: 'dock-top'});
    });

    it('docks where it hides less of the target', () => {
      assert.equal(at(500, 300).side, 'dock-top', 'a tall target reaching the bottom edge');
      assert.equal(at(20, 300).side, 'dock-bottom', 'a tall target reaching the top edge');
    });

    it('is centred, not docked, when there is no target', () => {
      assert.equal(placeCard({target: null, card: c, viewport: narrow}).side, 'center');
    });

    it('uses the whole width and never leaves the screen', () => {
      for (const top of [0, 200, 400, 700]) {
        const p = at(top);
        assert.ok(p.left >= 0 && p.left + c.width <= narrow.width);
        assert.ok(p.top >= 0 && p.top + c.height <= narrow.height);
      }
    });
  });

  it('puts the card where the whole of it is visible, for any target on a 1280 by 800 screen', () => {
    for (const left of [0, 300, 900, 1240]) {
      for (const top of [0, 200, 500, 770]) {
        for (const preferred of ['auto', 'top', 'bottom', 'left', 'right'] as const) {
          const p = place({target: {left, top, width: 40, height: 30}, preferred});
          assert.ok(p.left >= MARGIN && p.left + card.width <= vp.width - MARGIN, `${left},${top},${preferred}: horizontally inside`);
          assert.ok(p.top >= MARGIN && p.top + card.height <= vp.height - MARGIN, `${left},${top},${preferred}: vertically inside`);
        }
      }
    }
  });
});

describe('rectangles', () => {
  const vp = {width: 400, height: 300};

  it('pads a rect on every side', () => {
    assert.deepEqual(padRect({left: 10, top: 10, width: 20, height: 20}, 4), {left: 6, top: 6, width: 28, height: 28});
  });

  it('leaves a rect that is inside the viewport as it is', () => {
    assert.deepEqual(clampRect({left: 20, top: 20, width: 100, height: 50}, vp, 2), {left: 20, top: 20, width: 100, height: 50});
  });

  it('cuts a rect to the part that is on screen, an inset from the edge', () => {
    assert.deepEqual(clampRect({left: -50, top: 250, width: 100, height: 100}, vp, 2), {left: 2, top: 250, width: 48, height: 48});
  });

  it('collapses a rect that is wholly off screen', () => {
    const r = clampRect({left: 500, top: 500, width: 50, height: 50}, vp, 2);
    assert.equal(r.width, 0);
    assert.equal(r.height, 0);
  });

  it('says whether a rect is wholly on screen', () => {
    assert.equal(isInView({left: 0, top: 0, width: 400, height: 300}, vp), true);
    assert.equal(isInView({left: 0, top: 0, width: 401, height: 300}, vp), false);
    assert.equal(isInView({left: 0, top: -1, width: 10, height: 10}, vp), false);
  });

  it('compares rects, and null with null', () => {
    const r = {left: 1, top: 2, width: 3, height: 4};
    assert.equal(sameRect(r, {...r}), true);
    assert.equal(sameRect(r, {...r, width: 5}), false);
    assert.equal(sameRect(null, null), true);
    assert.equal(sameRect(r, null), false);
  });

  it('tries the preferred side first and the opposite next', () => {
    assert.deepEqual(sideOrder('auto'), ['bottom', 'top', 'right', 'left']);
    assert.deepEqual(sideOrder('bottom'), ['bottom', 'top', 'right', 'left']);
    assert.deepEqual(sideOrder('top').slice(0, 2), ['top', 'bottom']);
    assert.deepEqual(sideOrder('left').slice(0, 2), ['left', 'right']);
    assert.deepEqual(sideOrder('right').slice(0, 2), ['right', 'left']);
  });
});

describe('which keys count', () => {
  const key = (k: string, extra: Record<string, boolean> = {}) => ({key: k, ...extra});

  it('maps the arrows to next and back and Escape to close', () => {
    assert.equal(keyCommand(key('ArrowRight'), false), 'next');
    assert.equal(keyCommand(key('ArrowLeft'), false), 'back');
    assert.equal(keyCommand(key('Escape'), false), 'close');
  });

  it('ignores every other key', () => {
    for (const k of ['Enter', ' ', 'Tab', 'ArrowUp', 'ArrowDown', 'a', 'n']) assert.equal(keyCommand(key(k), false), null, k);
  });

  it('ignores a key typed where the page uses it', () => {
    for (const k of ['ArrowRight', 'ArrowLeft', 'Escape']) assert.equal(keyCommand(key(k), true), null, k);
  });

  it('ignores a modified key, which is a shortcut for something else', () => {
    for (const mod of ['altKey', 'ctrlKey', 'metaKey', 'shiftKey']) assert.equal(keyCommand(key('ArrowRight', {[mod]: true}), false), null, mod);
  });

  it('ignores a held key, so one press cannot skip several steps', () => {
    assert.equal(keyCommand(key('ArrowRight', {repeat: true}), false), null);
  });

  it('ignores a key that is part of composing text, or that something else already handled', () => {
    assert.equal(keyCommand(key('ArrowLeft', {isComposing: true}), false), null);
    assert.equal(keyCommand(key('Escape', {defaultPrevented: true}), false), null);
  });

  it('names the elements that keep the keys for themselves, and not the guide card', () => {
    for (const el of ['input', 'textarea', 'select', '[contenteditable]', '[role="slider"]', '[role="tab"]', '[role="listbox"]']) {
      assert.ok(OWNS_KEYS.includes(el), el);
    }
    assert.ok(!OWNS_KEYS.includes('[role="region"]'), 'the card is a region and its buttons must work');
  });
});

describe('words', () => {
  it('numbers the steps from one', () => {
    assert.equal(stepLabel(0, 8), 'Step 1 of 8');
    assert.equal(stepLabel(7, 8), 'Step 8 of 8');
  });

  it('shows progress that reaches the end on the last step', () => {
    assert.equal(progressPercent(0, 4), 25);
    assert.equal(progressPercent(3, 4), 100);
    assert.equal(progressPercent(0, 0), 0);
  });

  it('tells a screen reader the step, its title and its text', () => {
    assert.equal(announcement(1, 5, 'Launch', 'Press the button.'), 'Step 2 of 5. Launch. Press the button.');
  });
});
