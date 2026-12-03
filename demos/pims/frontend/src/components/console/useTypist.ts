import {Dispatch, SetStateAction, useCallback, useEffect, useRef, useState} from 'react';

/** One field of a form for the typist to fill. Free text is typed key by key; anything else (a select, a date) is set at once. */
export interface FieldPlan<T> {
  key: keyof T & string;
  typed?: boolean;
}

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));
const prefersReducedMotion = () => window.matchMedia('(prefers-reduced-motion: reduce)').matches;

// A field takes about this long to type however long it is, so a form fills in a few seconds.
const TYPING_BUDGET_MS = 700;
const MIN_KEY_MS = 6;
const MAX_KEY_MS = 28;
const PAUSE_MS = 140;

/**
 * useTypist fills a form as a person would: it empties the planned fields, then
 * puts the target's values in one field after another, typing the free-text ones.
 * People who ask for less motion get the finished form at once. A new fill, or
 * leaving the page, stops the one running.
 */
export function useTypist<T extends {[K in keyof T]: string}>(setForm: Dispatch<SetStateAction<T>>) {
  const [filling, setFilling] = useState(false);
  const run = useRef(0);

  useEffect(() => () => { run.current++; }, []);

  const cancel = useCallback(() => {
    run.current++;
    setFilling(false);
  }, []);

  const fill = useCallback(async (target: T, plan: FieldPlan<T>[]) => {
    const id = ++run.current;
    const current = () => run.current === id;
    if (prefersReducedMotion()) {
      setForm(target);
      setFilling(false);
      return;
    }
    setFilling(true);
    setForm((form) => ({...form, ...Object.fromEntries(plan.map((p) => [p.key, '']))}));
    for (const {key, typed} of plan) {
      const value = target[key];
      if (typed) {
        const delay = Math.min(MAX_KEY_MS, Math.max(MIN_KEY_MS, TYPING_BUDGET_MS / Math.max(value.length, 1)));
        for (let i = 1; i <= value.length; i++) {
          await sleep(delay);
          if (!current()) return;
          setForm((form) => ({...form, [key]: value.slice(0, i)}));
        }
      } else {
        await sleep(PAUSE_MS);
        if (!current()) return;
        setForm((form) => ({...form, [key]: value}));
      }
    }
    if (current()) setFilling(false);
  }, [setForm]);

  return {filling, fill, cancel};
}
