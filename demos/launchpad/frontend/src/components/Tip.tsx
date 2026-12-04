import {cloneElement, useEffect, useId, useRef, useState} from 'react';
import type {MouseEvent, ReactElement} from 'react';

interface ChildProps {
  onClick?: (e: MouseEvent<HTMLElement>) => void;
  'aria-describedby'?: string;
  'aria-disabled'?: boolean | 'true' | 'false';
}

interface Props {
  /** What the tooltip says. For an unavailable action, say why. */
  text: string;
  /** Where it sits. Default: above the button. */
  placement?: 'below' | 'left' | 'right';
  /** Aligns it to an edge of the button instead of centring it, for a button near the edge of the screen. */
  align?: 'start' | 'end';
  /**
   * The action is unavailable. The child gets aria-disabled, not disabled, so it stays focusable
   * and the reason (the tooltip) can be reached with the keyboard and read by a screen reader;
   * its click does nothing. Give an unavailable link a button instead: a link's href cannot be undone.
   */
  disabled?: boolean;
  /** One button (or link), which carries its own aria-label. */
  children: ReactElement<ChildProps>;
}

/** Keep the tooltip this far (px) from the edge of the screen. */
const EDGE = 8;

/**
 * A Graphite tooltip (.tip) for an icon-only button. The markup is the contract in
 * docs/specs/002_visual_design.md: the tooltip shows on hover and keyboard focus (CSS), and this
 * component adds what CSS cannot: it links the tooltip to the button (aria-describedby), hides it
 * on Escape (whether the pointer or the keyboard brought it up) without closing anything else, and
 * nudges it back on screen near the edge.
 */
export function Tip({text, placement, align, disabled = false, children}: Props) {
  const id = useId();
  const tip = useRef<HTMLSpanElement>(null);
  const [dismissed, setDismissed] = useState(false);
  const [hover, setHover] = useState(false);
  const [focus, setFocus] = useState(false);

  // Escape dismisses a tooltip that is showing, even when the pointer put it there and focus is elsewhere.
  // It is heard in the capture phase so the tooltip goes first and a tour or menu behind it stays open.
  useEffect(() => {
    if (!hover && !focus) {
      setDismissed(false);
      return;
    }
    function onKey(e: globalThis.KeyboardEvent) {
      if (e.key !== 'Escape' || !tip.current || getComputedStyle(tip.current).visibility !== 'visible') return;
      e.preventDefault();
      e.stopPropagation();
      setDismissed(true);
    }
    document.addEventListener('keydown', onKey, true);
    return () => document.removeEventListener('keydown', onKey, true);
  }, [hover, focus]);

  /** A centred tip next to a button at the edge of the screen would be cut off: shift it inside. */
  function nudge() {
    const el = tip.current;
    if (!el) return;
    el.style.setProperty('--tip-shift', '0px');
    const r = el.getBoundingClientRect();
    const width = document.documentElement.clientWidth;
    const shift = r.left < EDGE ? EDGE - r.left : r.right > width - EDGE ? width - EDGE - r.right : 0;
    el.style.setProperty('--tip-shift', `${Math.round(shift)}px`);
  }

  const described = [children.props['aria-describedby'], id].filter(Boolean).join(' ');
  const trigger = cloneElement(children, {
    'aria-describedby': described,
    ...(disabled ? {'aria-disabled': true, onClick: (e: MouseEvent<HTMLElement>) => e.preventDefault()} : {}),
  });

  return (
    <span
      className="tip-wrap"
      data-tip-dismissed={dismissed ? '' : undefined}
      onPointerEnter={() => {
        setHover(true);
        nudge();
      }}
      onPointerLeave={() => setHover(false)}
      onFocus={() => {
        setFocus(true);
        nudge();
      }}
      onBlur={() => setFocus(false)}
    >
      {trigger}
      <span ref={tip} role="tooltip" id={id} className={['tip', placement, align].filter(Boolean).join(' ')}>{text}</span>
    </span>
  );
}
