import {ReactNode} from 'react';
import {PageId} from './SidePanel';

interface Props {
  id: PageId;
  current: PageId;
  /** Draw the page as a card that scrolls by itself, for a page of forms and facts. */
  card?: boolean;
  children: ReactNode;
}

/**
 * Page is one view of the main area. A page that is not showing stays mounted,
 * hidden, so a query or a half-filled form is still there on return.
 */
export function Page({id, current, card, children}: Props) {
  return (
    <div id={`page-${id}`} className="main-page" hidden={id !== current}>
      {card ? <div className="main-page-scroll"><div className="card main-page-card">{children}</div></div> : children}
    </div>
  );
}
