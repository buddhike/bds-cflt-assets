import {FormEvent, useCallback, useEffect, useState} from 'react';
import {api, ApiError, DEFAULT_INSTANCE, Demo, DemoState, errorText, MAX_INSTANCES, safeUrl, User} from '../api';
import {BUSY, statusText, tone} from '../status';
import {Icon} from './Icon';
import {Notice} from './Notice';

const MAX_LABEL = 40;

interface Props {
  user: User;
  onNeedCredentials: () => void;
  onShowLog: (id: string, instance: string) => void;
}

export function Demos({user, onNeedCredentials, onShowLog}: Props) {
  const [demos, setDemos] = useState<Demo[] | null>(null);
  const [error, setError] = useState('');

  const load = useCallback(async () => {
    try {
      setDemos((await api.demos()).demos);
      setError('');
    } catch (err) {
      setError(errorText(err));
    }
  }, []);

  useEffect(() => { void load(); }, [load]);

  // Poll quickly while something is changing, slowly otherwise.
  const changing = demos?.some((d) => d.instances.some((i) => BUSY.includes(i.status))) ?? false;
  useEffect(() => {
    const t = setInterval(() => { void load(); }, changing ? 4000 : 30000);
    return () => clearInterval(t);
  }, [changing, load]);

  async function refresh() {
    try {
      setDemos((await api.refreshDemos()).demos);
      setError('');
    } catch (err) {
      setError(errorText(err));
    }
  }

  function replace(updated: Demo) {
    setDemos((list) => list && list.map((d) => (d.id === updated.id ? updated : d)));
  }

  return (
    <section>
      <div className="page-head">
        <div>
          <h1>Demos</h1>
          <p>Launch a demo into this AWS account, update it when its code changes, and tear it down when you are done. A demo can run more than once at a time.</p>
        </div>
        {user.role === 'admin' && <button onClick={refresh}>Re-read repository</button>}
      </div>
      {error && <Notice tone="danger" alert>{error}</Notice>}
      {!demos && !error && <p className="muted">Loading…</p>}
      {demos && demos.length === 0 && <p className="muted">No demos were found in the repository.</p>}
      <div className="cards">
        {demos?.map((d) => (
          <DemoCard key={d.id} demo={d} user={user} onChange={replace} onNeedCredentials={onNeedCredentials} onShowLog={onShowLog} />
        ))}
      </div>
    </section>
  );
}

interface CardProps {
  demo: Demo;
  user: User;
  onChange: (d: Demo) => void;
  onNeedCredentials: () => void;
  onShowLog: (id: string, instance: string) => void;
}

function DemoCard({demo, user, onChange, onNeedCredentials, onShowLog}: CardProps) {
  const [working, setWorking] = useState(false);
  const [error, setError] = useState('');
  const [label, setLabel] = useState('');

  const instances = demo.instances;
  const none = instances.length === 0;
  const full = instances.length >= MAX_INSTANCES;
  const hasCredentials = user.credentials?.configured ?? false;
  const blocked = !demo.valid || (demo.needsConfluent && !hasCredentials);

  async function launch(e: FormEvent) {
    e.preventDefault();
    setWorking(true);
    setError('');
    try {
      onChange(await api.launch(demo.id, label.trim()));
      setLabel('');
    } catch (err) {
      setError(errorText(err));
    } finally {
      setWorking(false);
    }
  }

  return (
    <article className="card">
      <header className="card-head">
        <span className="tile" aria-hidden="true">{demo.name.slice(0, 1)}</span>
        <h3>{demo.name}</h3>
        {none && <span className="pill">Not deployed</span>}
      </header>
      {demo.description && <p className="muted">{demo.description}</p>}
      {demo.tags && demo.tags.length > 0 && (
        <ul className="tags" aria-label="Confluent Cloud products">
          {demo.tags.map((tag) => <li key={tag} className="tag">{tag}</li>)}
        </ul>
      )}
      {none && (
        <p className="small faint">
          Commit <code title={demo.ref}>{demo.ref.slice(0, 7)}</code>
          {' · '}{demo.latest ? 'Latest on main' : 'Not the latest on main'}
        </p>
      )}

      {!demo.valid && (
        <Notice tone="danger" title="Not a Launchpad demo.">
          It does not follow the Launchpad interface: {demo.problems.join('; ')}.
        </Notice>
      )}
      {demo.valid && demo.needsConfluent && !hasCredentials && (
        <Notice tone="warn" title="Needs your Confluent Cloud API key.">
          <button className="link" onClick={onNeedCredentials}>Save it</button>
        </Notice>
      )}

      {!none && (
        <ul className="instances" aria-label={`Instances of ${demo.name}`}>
          {instances.map((i) => (
            <li key={i.instance} className="instance">
              <Instance demo={demo} state={i} blocked={blocked} onChange={onChange} onShowLog={onShowLog} />
            </li>
          ))}
        </ul>
      )}

      {error && <Notice tone="danger" alert>{error}</Notice>}
      <form className="row actions" onSubmit={launch}>
        <input
          aria-label={`Name for a new instance of ${demo.name}, optional`}
          placeholder="Name (optional)"
          maxLength={MAX_LABEL}
          value={label}
          disabled={working || full}
          onChange={(e) => setLabel(e.target.value)}
        />
        {/* Each running instance has its own main button, so this one is the main button only when it is the only one. */}
        <button type="submit" className={none ? 'primary' : undefined} disabled={working || blocked || full}>
          {none ? 'Launch' : 'Launch another'}
        </button>
        {full && <span className="small faint">A demo can have {MAX_INSTANCES} instances. Tear one down to launch another.</span>}
      </form>
    </article>
  );
}

interface InstanceProps {
  demo: Demo;
  state: DemoState;
  blocked: boolean;
  onChange: (d: Demo) => void;
  onShowLog: (id: string, instance: string) => void;
}

/** What a person calls an instance: its label, or else a name made from its id. */
export function instanceName(state: DemoState): string {
  if (state.label) return state.label;
  return state.instance === DEFAULT_INSTANCE ? 'Default' : `Instance ${state.instance}`;
}

function Instance({demo, state, blocked, onChange, onShowLog}: InstanceProps) {
  const [working, setWorking] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [confirming, setConfirming] = useState(false);

  const transient = BUSY.includes(state.status);

  // What a message said is about the instance as it was.
  useEffect(() => { setError(''); setNotice(''); }, [state.status, state.ref]);

  async function act(fn: () => Promise<Demo>) {
    setWorking(true);
    setError('');
    setNotice('');
    try {
      onChange(await fn());
    } catch (err) {
      // Nothing to update is an answer, not a failure.
      if (err instanceof ApiError && err.code === 'up_to_date') setNotice(err.message);
      else setError(errorText(err));
    } finally {
      setWorking(false);
      setConfirming(false);
    }
  }

  const id = state.instance;
  const url = state.url ? safeUrl(state.url) : null;
  const commitLabel = state.status === 'running' ? 'Running commit ' : state.status === 'updating' ? 'Updating to commit ' : 'Commit ';
  // The address an instance had stays through an update, but nothing says it is up until the update ends.
  const oldAddress = (state.status === 'updating' || state.status === 'update_failed') && url;

  return (
    <>
      <div className="row">
        <strong className="instance-name">{instanceName(state)}</strong>
        {state.label && <code className="small faint" title="The instance id">{id}</code>}
        <span className="spacer" />
        {state.updateAvailable && <span className="pill warn">Update available</span>}
        <span className={`pill ${tone(state.status)}`}>{statusText(state.status)}</span>
      </div>
      <p className="small faint">
        {commitLabel}<code title={state.ref}>{state.ref.slice(0, 7)}</code>
        {state.updateAvailable && <>{' · '}Newer commit <code title={demo.ref}>{demo.ref.slice(0, 7)}</code> available</>}
        {' · '}Launched by {state.launchedBy}
      </p>
      {state.error && <Notice tone="danger" alert>{state.error}</Notice>}
      {error && <Notice tone="danger" alert>{error}</Notice>}
      {notice && <p className="small muted" role="status">{notice}</p>}

      <div className="row">
        {state.status === 'running' && url && (
          <a className="button primary" href={url} target="_blank" rel="noopener noreferrer">Open demo<Icon name="external" /></a>
        )}
        {state.status === 'running' && state.canUpdate && (
          // The repository is only read now and then, so a commit just pushed may not be in the
          // page yet. Asking for the update reads it, and says so when there is nothing new.
          <button disabled={working || !demo.valid} onClick={() => act(() => api.update(demo.id, id))}>
            {state.updateAvailable ? `Update to ${demo.ref.slice(0, 7)}` : 'Check for update'}
          </button>
        )}
        {state.status === 'update_failed' && state.canUpdate && (
          <button className="primary" disabled={working || !demo.valid} onClick={() => act(() => api.update(demo.id, id))}>
            {state.updateAvailable ? `Retry update with ${demo.ref.slice(0, 7)}` : 'Retry update'}
          </button>
        )}
        {oldAddress && (
          <a className="button" href={oldAddress} target="_blank" rel="noopener noreferrer"
             title="The address the demo had. It may not work until the update is done.">
            Open previous address<Icon name="external" />
          </a>
        )}
        {state.status === 'running' && !url && <span className="muted">No address was published.</span>}
        {state.status === 'launch_failed' && (
          <button className="primary" disabled={working || blocked} onClick={() => act(() => api.retryLaunch(demo.id, id))}>
            Retry launch
          </button>
        )}
        {state.status === 'teardown_failed' && state.canTearDown && (
          <button className="primary" disabled={working} onClick={() => act(() => api.teardown(demo.id, id))}>
            Retry tear down
          </button>
        )}
        {!transient && state.canTearDown && state.status !== 'teardown_failed' && (
          confirming ? (
            <span className="confirm">
              Delete everything this instance created?
              <button className="danger" disabled={working} onClick={() => act(() => api.teardown(demo.id, id))}>Tear down</button>
              <button onClick={() => setConfirming(false)}>Cancel</button>
            </span>
          ) : (
            <button className="quiet" disabled={working} onClick={() => setConfirming(true)}>Tear down</button>
          )
        )}
        <button className="link" onClick={() => onShowLog(demo.id, id)}>Show log</button>
      </div>
    </>
  );
}
