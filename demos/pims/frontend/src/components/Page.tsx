import {ReactNode} from 'react';
import {PageId} from './SidePanel';

/**
 * Page is one view of the main area. A page that is not showing stays mounted,
 * hidden, so a query or a half-filled form is still there on return.
 */
export function Page({id, current, children}: {id: PageId; current: PageId; children: ReactNode}) {
  return <div id={`page-${id}`} className="main-page" hidden={id !== current}>{children}</div>;
}
