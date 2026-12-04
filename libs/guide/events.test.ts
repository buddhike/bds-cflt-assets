import assert from 'node:assert/strict';
import {describe, it} from 'node:test';
import {GUIDE_EVENT, emitGuideEvent} from './events.ts';
import type {GuideEventDetail} from './events.ts';

describe('telling the guide something happened', () => {
  it('does nothing, and does not throw, where there is no window', () => {
    assert.doesNotThrow(() => emitGuideEvent('patient-created'));
  });

  it('sends a guide event on window carrying the name and the detail', () => {
    const target = new EventTarget();
    Object.defineProperty(globalThis, 'window', {value: target, configurable: true, writable: true});
    const heard: GuideEventDetail[] = [];
    target.addEventListener(GUIDE_EVENT, (e) => heard.push((e as CustomEvent<GuideEventDetail>).detail));

    emitGuideEvent('patient-created', {mrn: 'MRN1'});
    emitGuideEvent('simulation-started');

    assert.equal(GUIDE_EVENT, 'guide');
    assert.deepEqual(heard, [{name: 'patient-created', detail: {mrn: 'MRN1'}}, {name: 'simulation-started', detail: undefined}]);
  });
});
