import assert from 'node:assert/strict';
import {describe, it} from 'node:test';
import {clearSeen, hasSeen, markSeen} from './storage.ts';

function store(over: Partial<Storage> = {}): Map<string, string> {
  const data = new Map<string, string>();
  const fake = {
    getItem: (k: string) => data.get(k) ?? null,
    setItem: (k: string, v: string) => void data.set(k, v),
    removeItem: (k: string) => void data.delete(k),
    ...over,
  };
  Object.defineProperty(globalThis, 'localStorage', {value: fake, configurable: true, writable: true});
  return data;
}

describe('which guides have been seen', () => {
  it('has seen nothing before anything is marked', () => {
    store();
    assert.equal(hasSeen('a.never'), false);
  });

  it('remembers a guide under a namespaced key, per name', () => {
    const data = store();
    markSeen('launchpad.07503bb0');
    assert.equal(hasSeen('launchpad.07503bb0'), true);
    assert.equal(hasSeen('launchpad.e40c292c'), false);
    assert.deepEqual([...data.keys()], ['guide.seen.launchpad.07503bb0']);
  });

  it('reads what an earlier visit stored', () => {
    store().set('guide.seen.b.stored', '1');
    assert.equal(hasSeen('b.stored'), true);
  });

  it('forgets a guide when asked, so it starts again', () => {
    const data = store();
    markSeen('c.replay');
    clearSeen('c.replay');
    assert.equal(hasSeen('c.replay'), false);
    assert.equal(data.size, 0);
  });

  it('does not throw when storage is blocked, and still remembers for the life of the page', () => {
    const boom = () => {
      throw new DOMException('blocked', 'SecurityError');
    };
    store({getItem: boom, setItem: boom, removeItem: boom});
    assert.equal(hasSeen('d.blocked'), false);
    assert.doesNotThrow(() => markSeen('d.blocked'));
    assert.equal(hasSeen('d.blocked'), true);
    assert.doesNotThrow(() => clearSeen('d.blocked'));
    assert.equal(hasSeen('d.blocked'), false);
  });

  it('does not throw when there is no storage at all', () => {
    Object.defineProperty(globalThis, 'localStorage', {value: undefined, configurable: true, writable: true});
    assert.equal(hasSeen('e.none'), false);
    assert.doesNotThrow(() => markSeen('e.none'));
    assert.doesNotThrow(() => clearSeen('e.none'));
  });
});
