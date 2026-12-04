import type {MouseEvent, Ref} from 'react';
import {Icon, IconName} from './Icon';
import {Tip} from './Tip';

interface Props {
  /** The accessible name. Visible words first, then who: "Update to 1a2b3c4, PIMS Default". */
  label: string;
  /** What the tooltip says. For an unavailable action, say why. */
  tip: string;
  icon: IconName;
  onClick: () => void;
  /** Unavailable: aria-disabled, so the button stays focusable and `tip` (the reason) can be read. */
  unavailable?: boolean;
  /** The one main action of a row. */
  primary?: boolean;
  /** `sm` is for a compact row. */
  small?: boolean;
  /** A stable name for the first-visit tour to point at. */
  tour?: string;
  buttonRef?: Ref<HTMLButtonElement>;
  expanded?: boolean;
  controls?: string;
}

/** An icon-only button with its tooltip: the pattern of every list row's actions. */
export function IconAction({label, tip, icon, onClick, unavailable = false, primary = false, small = false, tour, buttonRef, expanded, controls}: Props) {
  return (
    <Tip text={tip} disabled={unavailable}>
      <button
        type="button"
        ref={buttonRef}
        className={['icon-btn', primary ? 'primary' : 'quiet', small ? 'sm' : ''].filter(Boolean).join(' ')}
        aria-label={label}
        aria-expanded={expanded}
        aria-controls={controls}
        data-tour={tour}
        onClick={(e: MouseEvent<HTMLButtonElement>) => {
          e.preventDefault();
          onClick();
        }}
      >
        <Icon name={icon} />
      </button>
    </Tip>
  );
}
