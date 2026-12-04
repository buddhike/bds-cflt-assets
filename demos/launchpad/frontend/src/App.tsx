import {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import {api, ApiError, DEFAULT_INSTANCE, SIGNED_OUT, User} from './api';
import {hasSeen, startGuide} from './guide';
import type {GuideHandle} from './guide';
import {Approvals, pendingCount, useRequests} from './components/Approvals';
import {CredentialsPage} from './components/CredentialsPage';
import {Demos} from './components/Demos';
import {Icon} from './components/Icon';
import {Logo} from './components/Logo';
import {LogView} from './components/LogView';
import {Notice} from './components/Notice';
import {SignIn} from './components/SignIn';
import {tourKey, tourSteps} from './tourSteps';

type View = 'demos' | 'approvals' | 'credentials';
const VIEWS: View[] = ['demos', 'approvals', 'credentials'];

// An instance's log has a page of its own: #log/<demo id>/<instance id>. An address without
// the instance, from before instances existed, is for the default one.
type Route = {view: View} | {log: string; instance: string};
const LOG_PREFIX = 'log/';

// The address bar holds the page in the hash, so the page has no routes for the host to know about.
const fromHash = (): Route => {
  const h = window.location.hash.slice(1);
  if (h.startsWith(LOG_PREFIX) && h.length > LOG_PREFIX.length) {
    try {
      const [log, instance] = h.slice(LOG_PREFIX.length).split('/');
      if (!log) return {view: 'demos'};
      return {log: decodeURIComponent(log), instance: instance ? decodeURIComponent(instance) : DEFAULT_INSTANCE};
    } catch {
      return {view: 'demos'};
    }
  }
  return {view: VIEWS.includes(h as View) ? (h as View) : 'demos'};
};

export default function App() {
  // undefined while loading, null when signed out.
  const [user, setUser] = useState<User | null | undefined>(undefined);
  const [view, setView] = useState<Route>(fromHash);
  const [loadError, setLoadError] = useState('');
  const [touring, setTouring] = useState(false);
  const tourButton = useRef<HTMLButtonElement>(null);
  const guide = useRef<GuideHandle | null>(null);

  const isAdmin = user?.role === 'admin';
  const requests = useRequests(isAdmin);

  const loadUser = useCallback(async () => {
    try {
      setUser(await api.me());
      setLoadError('');
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) setUser(null);
      else setLoadError(err instanceof Error ? err.message : String(err));
    }
  }, []);

  useEffect(() => { void loadUser(); }, [loadUser]);
  useEffect(() => {
    const on = () => setView(fromHash());
    window.addEventListener('hashchange', on);
    return () => window.removeEventListener('hashchange', on);
  }, []);
  // Any call that is refused as not signed in ends the session here: it expired, or access was withdrawn.
  useEffect(() => {
    const on = () => setUser(null);
    window.addEventListener(SIGNED_OUT, on);
    return () => window.removeEventListener(SIGNED_OUT, on);
  }, []);

  const email = user?.email;
  const role = user?.role;
  const key = email ? tourKey(email) : '';

  // A person who may not see a page that is in the address, because it was copied from the admin or is stale, lands on Demos.
  const allowed = role === 'admin' || ('view' in view && view.view === 'demos');
  useEffect(() => {
    if (role && !allowed) {
      window.history.replaceState(null, '', '#demos');
      setView({view: 'demos'});
    }
  }, [role, allowed]);

  const steps = useMemo(() => (role ? tourSteps(role) : []), [role]);

  /** Starts the tour. `stop()` of a tour that is replaced or unmounted is silent and does not mark it seen. */
  const tour = useCallback(() => {
    guide.current?.stop();
    setTouring(true);
    guide.current = startGuide(steps, {key, launcher: tourButton.current, onEnd: () => setTouring(false)});
  }, [steps, key]);

  // The first visit of each person starts the tour by itself, once the page they are looking at is up.
  // React's StrictMode runs this twice in development: the first run is stopped, silently, so it uses up nothing.
  useEffect(() => {
    if (!key || steps.length === 0 || hasSeen(key)) return;
    tour();
    return () => {
      guide.current?.stop();
      guide.current = null;
      setTouring(false);
    };
  }, [key, steps, tour]);

  const go = (v: View) => { window.location.hash = v; };
  const showLog = (id: string, instance: string) => {
    window.location.hash = `${LOG_PREFIX}${encodeURIComponent(id)}/${encodeURIComponent(instance)}`;
  };

  if (loadError) return <main className="gate"><Notice tone="danger" alert>{loadError}</Notice><div><button onClick={loadUser}>Retry</button></div></main>;
  if (user === undefined) return <main className="gate"><p className="muted">Loading…</p></main>;
  if (user === null) return <SignIn onSignedIn={loadUser} />;

  // What the page shows: the admin's pages are for the admin only. The server refuses a user who asks anyway.
  const route: Route = allowed ? view : {view: 'demos'};
  // The log belongs to the demos, so that tab stays lit while one is open.
  const current: View = 'view' in route ? route.view : 'demos';
  const pending = pendingCount(requests.requests);
  const tabs: [View, string][] = isAdmin
    ? [['demos', 'Demos'], ['approvals', 'Approvals'], ['credentials', 'Confluent Cloud key']]
    : [['demos', 'Demos']];

  return (
    <div className="app">
      <header className="topbar">
        <span className="brand" data-tour="brand"><Logo />Launchpad</span>
        <nav className="tabs" aria-label="Main" data-tour="tabs">
          {tabs.map(([v, label]) => (
            <button key={v} className="tab" aria-current={current === v ? 'page' : undefined} onClick={() => go(v)}>
              {label}
              {v === 'approvals' && pending > 0 && (
                <span className="badge-count warn">{pending}<span className="sr-only"> waiting</span></span>
              )}
            </button>
          ))}
        </nav>
        <button type="button" className="guide-launch sm" ref={tourButton} aria-pressed={touring} data-tour="tour" onClick={tour}>
          <Icon name="help" />Tour
        </button>
        <span className="who">
          {user.email}
          <span className="pill">{isAdmin ? 'Admin' : 'Member'}</span>
          <button className="quiet sm" onClick={async () => { await api.logout().catch(() => undefined); setUser(null); }}>Sign out</button>
        </span>
      </header>
      <main className={`page${'log' in route ? ' wide' : ''}`}>
        {isAdmin && 'log' in route && <LogView key={`${route.log}/${route.instance}`} id={route.log} instance={route.instance} onBack={() => go('demos')} />}
        {'view' in route && route.view === 'demos' && <Demos user={user} onNeedCredentials={() => go('credentials')} onShowLog={showLog} />}
        {isAdmin && 'view' in route && route.view === 'approvals' && <Approvals data={requests} />}
        {isAdmin && 'view' in route && route.view === 'credentials' && <CredentialsPage current={user.credentials} onChanged={loadUser} />}
      </main>
    </div>
  );
}
