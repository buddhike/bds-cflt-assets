import {useEffect, useState} from 'react';
import {SampleQuery} from '../sampleQueries';

/**
 * What already takes the arrow keys, so the carousel leaves them alone: text
 * that moves a caret, and regions that scroll (the results, the drawers).
 */
const KEEPS_ARROWS = 'input, textarea, select, [contenteditable], [role="tab"], [role="slider"], [role="region"], [role="listbox"], .drawer';

interface Props {
  queries: SampleQuery[];
  /** The query showing. */
  index: number;
  onChange: (index: number) => void;
  /** Whether the page is showing. The page stays mounted when it is not, so its keys must stop. */
  active: boolean;
}

/**
 * QueryCarousel shows one ready-made query at a time, described in plain
 * English, and steps through them with its arrows or the left and right keys.
 * It wraps round at either end.
 */
export function QueryCarousel({queries, index, onChange, active}: Props) {
  // Which way the last step went, so the next description slides in from that side.
  const [dir, setDir] = useState<'next' | 'prev'>('next');
  const count = queries.length;
  const current = queries[index];

  function step(by: 1 | -1) {
    setDir(by === 1 ? 'next' : 'prev');
    onChange((index + by + count) % count);
  }

  useEffect(() => {
    if (!active) return;
    function onKey(e: KeyboardEvent) {
      if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
      // A modified arrow selects text or jumps a word; it is not a step.
      if (e.defaultPrevented || e.isComposing || e.altKey || e.ctrlKey || e.metaKey || e.shiftKey) return;
      if (e.target instanceof Element && e.target.closest(KEEPS_ARROWS)) return;
      e.preventDefault();
      step(e.key === 'ArrowRight' ? 1 : -1);
    }
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  });

  if (!current) return null;
  return (
    <div className="carousel" role="group" aria-roledescription="carousel" aria-label="Ready-made queries">
      <button className="carousel-step" aria-label="Previous query" title="Previous query (←)" onClick={() => step(-1)}>
        <svg viewBox="0 0 12 12" aria-hidden="true">
          <path d="M8 2 4 6l4 4" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round"/>
        </svg>
      </button>
      <div className="carousel-viewport" aria-live="polite" aria-atomic="true">
        <div className="carousel-slide" key={index} data-dir={dir}>
          <div className="carousel-meta">
            <span className="carousel-tag">{current.category}</span>
            <span className="small faint num">{index + 1} of {count}</span>
            <span className="small faint carousel-hint" aria-hidden="true">
              <kbd className="kbd">←</kbd> <kbd className="kbd">→</kbd> to browse
            </span>
          </div>
          <p className="carousel-title">{current.title}</p>
        </div>
      </div>
      <button className="carousel-step" aria-label="Next query" title="Next query (→)" onClick={() => step(1)}>
        <svg viewBox="0 0 12 12" aria-hidden="true">
          <path d="M4 2l4 4-4 4" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round"/>
        </svg>
      </button>
    </div>
  );
}
