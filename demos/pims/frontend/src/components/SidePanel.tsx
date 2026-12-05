import {ReactNode} from 'react';
import {LatencyResult, LogEntry} from '../api';
import {useResize} from '../useResize';
import {ActivityLog} from './ActivityLog';
import {DataFlow} from './DataFlow';
import {LatencyChart} from './LatencyChart';

/** A page fills the main area; exactly one shows at a time. */
export type PageId = 'console' | 'resources' | 'initialise' | 'duckdb' | 'simulate' | 'anomaly';

/** A drawer opens beside the page, and can stay open while the page changes. */
export type SideSection = 'metrics' | 'logs' | 'flow';

const icon = (paths: ReactNode) => (
  <svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    {paths}
  </svg>
);

// Console and Resources come first, as in every Launchpad demo; the pages only PIMS has follow. Initialise
// is before the pages that use its data: an administrator presses it once, before the demo is published. Normal day
// (the rail is 64 px wide, so its label has no question mark; the page's own title keeps it) is last: it needs the history and plays on its own clock, beside nothing else.
const PAGES: {id: PageId; label: string; icon: ReactNode}[] = [
  {id: 'console', label: 'Console', icon: icon(<><rect x="3" y="4" width="18" height="16" rx="2"/><path d="M7 10l3 2-3 2"/><path d="M13 15h4"/></>)},
  {id: 'resources', label: 'Resources', icon: icon(<><path d="M10 14a4 4 0 0 0 5.7 0l3-3a4 4 0 0 0-5.7-5.7l-1 1"/><path d="M14 10a4 4 0 0 0-5.7 0l-3 3a4 4 0 0 0 5.7 5.7l1-1"/></>)},
  {id: 'initialise', label: 'Initialise', icon: icon(<><path d="M12 3v12"/><path d="M7 11l5 5 5-5"/><path d="M5 20h14"/></>)},
  {id: 'duckdb', label: 'DuckDB', icon: icon(<><ellipse cx="12" cy="6" rx="7" ry="3"/><path d="M5 6v6c0 1.7 3.1 3 7 3s7-1.3 7-3V6"/><path d="M5 12v6c0 1.7 3.1 3 7 3s7-1.3 7-3v-6"/></>)},
  {id: 'simulate', label: 'Simulate', icon: icon(<><circle cx="12" cy="12" r="9"/><path d="M10 8.5l5 3.5-5 3.5z"/></>)},
  {id: 'anomaly', label: 'Normal day', icon: icon(<><path d="M3 12h4l3-7 4 14 3-7h4"/></>)},
];

const SECTIONS: {id: SideSection; label: string; icon: ReactNode; width: number}[] = [
  {id: 'metrics', label: 'Metrics', width: 500, icon: icon(<><path d="M4 20V4"/><path d="M4 20h16"/><path d="M8 15l4-5 3 3 5-7"/></>)},
  {id: 'logs', label: 'Logs', width: 560, icon: icon(<><path d="M8 6h12M8 12h12M8 18h12"/><path d="M4 6h.01M4 12h.01M4 18h.01"/></>)},
  // The diagram is drawn for about 760px; narrower and it scrolls sideways.
  {id: 'flow', label: 'Data flow', width: 800, icon: icon(<><rect x="3" y="4" width="6" height="6" rx="1.5"/><rect x="15" y="14" width="6" height="6" rx="1.5"/><path d="M9 7h3a3 3 0 0 1 3 3v4"/></>)},
];

const DRAWER_ID = 'side-drawer';

interface Props {
  /** The page showing in the main area. */
  page: PageId;
  onPage: (page: PageId) => void;
  /** The open section, or null when the drawer is drawn in. */
  section: SideSection | null;
  onSelect: (section: SideSection | null) => void;
  logs: LogEntry[];
  latency: LatencyResult;
  simRunning: boolean;
  /** A scenario plays (the rail shows it as it does a running simulation). */
  scenarioRunning: boolean;
  /** The history is loading, which the rail shows as it does a running simulation. */
  initLoading: boolean;
  errorCount: number;
  warnCount: number;
}

/**
 * SidePanel is a rail of buttons: the pages first, then the drawers, which it
 * draws out from the left edge beside the page.
 */
export function SidePanel({page, onPage, section, onSelect, logs, latency, simRunning, scenarioRunning, initLoading, errorCount, warnCount}: Props) {
  return (
    <>
      <nav className="rail" aria-label="Pages and panels">
        {PAGES.map((p) => {
          const active = p.id === page;
          return (
            <button
              key={p.id}
              className={active ? 'active' : undefined}
              aria-current={active ? 'page' : undefined}
              aria-controls={`page-${p.id}`}
              data-tour={`rail-${p.id}`}
              onClick={() => onPage(p.id)}
            >
              {p.icon}
              <span>{p.label}</span>
              {p.id === 'initialise' && initLoading && <span className="dot busy rail-dot" role="img" aria-label="loading"/>}
              {p.id === 'simulate' && simRunning && <span className="dot ok rail-dot" role="img" aria-label="running"/>}
              {p.id === 'anomaly' && scenarioRunning && <span className="dot ok rail-dot" role="img" aria-label="running"/>}
            </button>
          );
        })}
        <span className="rail-sep" role="separator"/>
        {SECTIONS.map((s) => {
          const active = s.id === section;
          return (
            <button
              key={s.id}
              aria-current={active}
              aria-expanded={active}
              aria-controls={DRAWER_ID}
              data-tour={`rail-${s.id}`}
              onClick={() => onSelect(active ? null : s.id)}
            >
              {s.icon}
              <span>{s.label}</span>
              {s.id === 'logs' && errorCount > 0
                ? <span className="badge-count" aria-label={`${errorCount} errors`}>{errorCount}</span>
                : s.id === 'logs' && warnCount > 0 && <span className="badge-count warn" aria-label={`${warnCount} warnings`}>{warnCount}</span>}
            </button>
          );
        })}
      </nav>

      {/* Keyed by section so each one is drawn out to the width the operator last gave it. */}
      {section && (
        <Drawer key={section} section={section}>
          {section === 'metrics' && <LatencyChart latency={latency}/>}
          {section === 'logs' && <ActivityLog logs={logs}/>}
          {section === 'flow' && <DataFlow active={simRunning}/>}
        </Drawer>
      )}
    </>
  );
}

function Drawer({section, children}: {section: SideSection; children: ReactNode}) {
  const spec = SECTIONS.find((s) => s.id === section)!;
  const {size, dragging, handleProps} = useResize({
    axis: 'x',
    initial: Math.min(spec.width, Math.round(window.innerWidth * 0.6)),
    min: 320,
    max: () => Math.round(window.innerWidth * 0.75),
    storageKey: `pims.drawer.${section}`,
  });
  return (
    <aside id={DRAWER_ID} className="drawer" style={{width: size}} aria-label={spec.label} data-tour="drawer">
      <div className="drawer-body">{children}</div>
      <div
        className={dragging ? 'resizer resizer-v is-dragging' : 'resizer resizer-v'}
        aria-label={`Resize the ${spec.label} panel`}
        {...handleProps}
      />
    </aside>
  );
}
