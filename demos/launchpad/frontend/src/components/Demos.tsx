import {FormEvent, useCallback, useEffect, useId, useRef, useState} from 'react';
import {api, ApiError, DEFAULT_INSTANCE, Demo, DemoState, errorText, MAX_INSTANCES, openHref, safeUrl, STOP_SIMULATIONS, User} from '../api';
import {BUSY, headline, statusText, tone} from '../status';
import {Icon} from './Icon';
import {IconAction} from './IconAction';
import {Notice} from './Notice';
import {Tip} from './Tip';

const MAX_LABEL = 40;

/** What an action told the person, shown in one live line under the list. */
interface Result {
  tone: 'info' | 'ok' | 'danger';
  /** The demo and instance it is about. */
  who: string;
  text: string;
}
type Report = (result: Result | null) => void;

const INVALID_DEMO = 'This demo does not follow the Launchpad interface';
const NEEDS_KEY = 'Save your Confluent Cloud API key first';

interface Props {
  user: User;
  onNeedCredentials: () => void;
  onShowLog: (id: string, instance: string) => void;
}

/**
 * Every demo is one row, with its instances beneath it. The admin launches and manages them. Anyone else who is
 * signed in sees the same list and can open what is running. The server enforces that: the page only hides
 * what would be refused.
 */
export function Demos({user, onNeedCredentials, onShowLog}: Props) {
  const [demos, setDemos] = useState<Demo[] | null>(null);
  const [error, setError] = useState('');
  const [result, setResult] = useState<Result | null>(null);
  // Counts what was asked of the server, so that an answer that was overtaken by a newer one,
  // such as a poll that began before an action and ended after it, is dropped.
  const asked = useRef(0);
  const isAdmin = user.role === 'admin';
  const hasCredentials = user.credentials?.configured ?? false;

  const load = useCallback(async () => {
    const mine = ++asked.current;
    try {
      const {demos: fresh} = await api.demos();
      if (mine === asked.current) {
        setDemos(fresh);
        setError('');
      }
    } catch (err) {
      if (mine === asked.current) setError(errorText(err));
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
    const mine = ++asked.current;
    try {
      const {demos: fresh} = await api.refreshDemos();
      if (mine === asked.current) {
        setDemos(fresh);
        setError('');
      }
    } catch (err) {
      if (mine === asked.current) setError(errorText(err));
    }
  }

  function replace(updated: Demo) {
    asked.current++; // an answer that is still on its way is older than this one
    setDemos((list) => list && list.map((d) => (d.id === updated.id ? updated : d)));
  }

  return (
    <section>
      <div className="page-head">
        <div>
          <h1>Demos</h1>
          <p>
            {isAdmin
              ? 'Launch a demo into this AWS account, update it when its code changes, and tear it down when you are done. A demo can run more than once at a time.'
              : 'The demos in this AWS account. Open one that is available.'}
          </p>
        </div>
        {isAdmin && <button onClick={refresh}>Re-read repository</button>}
      </div>
      {!isAdmin && <p className="small muted">Only the admin can launch, update or tear down a demo.</p>}
      {error && <Notice tone="danger" alert>{error}</Notice>}
      {!demos && !error && <p className="muted">Loading…</p>}
      {demos && demos.length === 0 && <p className="muted">No demos were found in the repository.</p>}
      {demos && demos.length > 0 && (
        <ul className="list" aria-label="Demos">
          {demos.map((d) => (
            <DemoRows
              key={d.id}
              demo={d}
              isAdmin={isAdmin}
              hasCredentials={hasCredentials}
              onChange={replace}
              onReload={load}
              onNeedCredentials={onNeedCredentials}
              onShowLog={onShowLog}
              onResult={setResult}
            />
          ))}
        </ul>
      )}
      {/* The line exists before it has anything to say, so that a screen reader announces what appears in it. */}
      <div className="result" role="status">
        {result && <Notice tone={result.tone} title={`${result.who}.`}>{result.text}</Notice>}
      </div>
    </section>
  );
}

interface DemoRowsProps {
  demo: Demo;
  isAdmin: boolean;
  hasCredentials: boolean;
  onChange: (d: Demo) => void;
  /** Asks the server again. A request that failed may still have changed something. */
  onReload: () => void;
  onNeedCredentials: () => void;
  onShowLog: (id: string, instance: string) => void;
  onResult: Report;
}

/** A demo's row, then a row for each of its instances, then whatever needs saying about the demo. */
function DemoRows({demo, isAdmin, hasCredentials, onChange, onReload, onNeedCredentials, onShowLog, onResult}: DemoRowsProps) {
  const [working, setWorking] = useState(false);
  const [error, setError] = useState('');
  const [labelError, setLabelError] = useState('');
  const [label, setLabel] = useState('');
  // The row that asks what to call a new instance is open.
  const [naming, setNaming] = useState(false);
  const nameInput = useRef<HTMLInputElement>(null);
  const launchButton = useRef<HTMLButtonElement>(null);
  const wasWorking = useRef(false);
  const wasNaming = useRef(false);
  const formId = useId();
  const inputId = useId();
  const hintId = useId();

  const instances = demo.instances;
  const none = instances.length === 0;
  const full = instances.length >= MAX_INSTANCES;
  const unavailable = !demo.valid ? INVALID_DEMO : demo.needsConfluent && !hasCredentials ? NEEDS_KEY : '';
  const top = headline(instances);

  // The form's controls are disabled while it works, which drops the focus. Put it back: on the name when the
  // form is still open (a refusal), otherwise on the button that opened it.
  useEffect(() => {
    if (wasWorking.current && !working) (naming ? nameInput.current : launchButton.current)?.focus();
    wasWorking.current = working;
  }, [working, naming]);

  // Opening the row puts the cursor in it. Closing it without launching gives the focus back to its button.
  useEffect(() => {
    if (naming) nameInput.current?.focus();
    else if (wasNaming.current) launchButton.current?.focus();
    wasNaming.current = naming;
  }, [naming]);

  // A refusal is about the instances there were. Once they change it may no longer hold.
  useEffect(() => { setError(''); }, [instances.length]);

  async function launch(e: FormEvent) {
    e.preventDefault();
    setWorking(true);
    setError('');
    setLabelError('');
    onResult(null);
    try {
      onChange(await api.launch(demo.id, label.trim()));
      setLabel('');
      setNaming(false);
    } catch (err) {
      if (err instanceof ApiError && err.code === 'invalid_label') {
        setLabelError(err.message); // nothing was launched: the name is what to fix
      } else {
        setError(errorText(err));
        onReload(); // a launch whose runner could not start leaves a failed instance behind
      }
    } finally {
      setWorking(false);
    }
  }

  function cancel() {
    setNaming(false);
    setLabel('');
    setLabelError('');
  }

  const launchTip = working ? 'Launching…' : unavailable || (full ? `A demo can have ${MAX_INSTANCES} instances. Launch another once one is torn down.` : none ? 'Launch this demo' : 'Launch another instance');

  return (
    <>
      <li className="list-row" data-tour="demo-row">
        <span className="list-lead">
          {top ? <span className={`pill ${tone(top)}`}>{statusText(top)}</span> : <span className="pill">{isAdmin ? 'Not deployed' : 'Not available yet'}</span>}
        </span>
        <div className="list-main">
          <span className="list-title">{demo.name}</span>
          {demo.description && <span className="list-desc">{demo.description}</span>}
        </div>
        {demo.tags && demo.tags.length > 0 && (
          <ul className="tags" aria-label="Confluent Cloud products">
            {demo.tags.map((tag) => <li key={tag} className="tag">{tag}</li>)}
          </ul>
        )}
        <span className="list-meta" title={demo.latest ? 'The latest commit on main' : 'Not the latest commit on main'}>
          {instances.length > 1 && <>{instances.length} instances{' · '}</>}
          <span className="sr-only">Commit </span><code>{demo.ref.slice(0, 7)}</code>
          {!demo.latest && <> not latest</>}
        </span>
        {isAdmin && (
          <div className="list-actions">
            <IconAction
              icon="play"
              label={`${none ? 'Launch' : 'Launch another'} ${demo.name}`}
              tip={launchTip}
              unavailable={working || !!unavailable || full}
              // Each instance row has its own main action, and the open name row has Launch.
              primary={none && !naming}
              tour="launch"
              buttonRef={launchButton}
              expanded={naming}
              controls={naming ? formId : undefined}
              onClick={() => (naming ? cancel() : setNaming(true))}
            />
          </div>
        )}
      </li>

      {isAdmin && !demo.valid && (
        <li className="list-row detail">
          <Notice tone="danger" title="Not a Launchpad demo.">
            It does not follow the Launchpad interface: {demo.problems.join('; ')}.
          </Notice>
        </li>
      )}
      {isAdmin && demo.valid && demo.needsConfluent && !hasCredentials && (
        <li className="list-row detail">
          <Notice tone="warn" title="Needs your Confluent Cloud API key.">
            <button className="link" onClick={onNeedCredentials}>Save it</button>
          </Notice>
        </li>
      )}

      {instances.map((i) => (
        <InstanceRows
          key={i.instance}
          demo={demo}
          state={i}
          isAdmin={isAdmin}
          unavailable={unavailable}
          onChange={onChange}
          onReload={onReload}
          onShowLog={onShowLog}
          onResult={onResult}
        />
      ))}

      {isAdmin && naming && (
        <li className="list-row sub" id={formId}>
          <form className="launch-form" onSubmit={launch}>
            <label htmlFor={inputId}>Name (optional)</label>
            <input
              id={inputId}
              ref={nameInput}
              maxLength={MAX_LABEL}
              value={label}
              disabled={working}
              aria-invalid={labelError ? true : undefined}
              aria-describedby={labelError ? hintId : undefined}
              onChange={(e) => { setLabel(e.target.value); setLabelError(''); }}
            />
            <button type="submit" className="primary sm" disabled={working}>{working ? 'Launching…' : 'Launch'}</button>
            <button type="button" className="sm" disabled={working} onClick={cancel}>Cancel</button>
            {labelError && <div className="field invalid launch-hint"><span className="hint" id={hintId}>{labelError}</span></div>}
          </form>
        </li>
      )}
      {error && (
        <li className="list-row detail">
          <Notice tone="danger" alert>{error}</Notice>
        </li>
      )}
    </>
  );
}

/** What a person calls an instance: its label, or else a name made from its id. */
export function instanceName(state: DemoState): string {
  if (state.label) return state.label;
  return state.instance === DEFAULT_INSTANCE ? 'Default' : `Instance ${state.instance}`;
}

interface InstanceProps {
  demo: Demo;
  state: DemoState;
  isAdmin: boolean;
  /** Why this demo cannot be launched now, or empty. A launch that is retried is blocked for the same reasons. */
  unavailable: string;
  onChange: (d: Demo) => void;
  onReload: () => void;
  onShowLog: (id: string, instance: string) => void;
  onResult: Report;
}

function InstanceRows({demo, state, isAdmin, unavailable, onChange, onReload, onShowLog, onResult}: InstanceProps) {
  const [working, setWorking] = useState(false);
  const [stopping, setStopping] = useState(false);
  // The demo said it cannot be stopped from here. True until the instance changes, as an update gives it the means.
  const [cannotStop, setCannotStop] = useState(false);
  const [error, setError] = useState('');
  const [confirming, setConfirming] = useState(false);
  const trashButton = useRef<HTMLButtonElement>(null);
  const cancelButton = useRef<HTMLButtonElement>(null);
  const restoreTrash = useRef(false);

  const transient = BUSY.includes(state.status);

  // What a message said is about the instance as it was, and so is a question about it.
  useEffect(() => { setError(''); setConfirming(false); setCannotStop(false); }, [state.status, state.ref, state.updateAvailable]);

  // The question puts the cursor on Cancel, the safe answer. Cancelling puts it back on the button that asked.
  useEffect(() => {
    if (confirming) cancelButton.current?.focus();
    else if (restoreTrash.current) {
      restoreTrash.current = false;
      trashButton.current?.focus();
    }
  }, [confirming]);

  const id = state.instance;
  // The buttons of every row would otherwise have the same names. The visible words come first.
  const who = `${demo.name}, ${instanceName(state)}`;
  // Whether the instance can be opened is its status. The address is not the test: a person who may only open demos
  // is sent none, and Open goes through the server, which makes the link. The admin's address is real, so an admin
  // is told when a running demo published none.
  const noAddress = isAdmin && !safeUrl(state.url);
  const short = demo.ref.slice(0, 7);

  async function act(fn: () => Promise<Demo>) {
    setWorking(true);
    setError('');
    onResult(null);
    try {
      onChange(await fn());
    } catch (err) {
      // Nothing to update is an answer, not a failure.
      if (err instanceof ApiError && err.code === 'up_to_date') {
        onResult({tone: 'info', who, text: err.message});
      } else {
        setError(errorText(err));
        if (confirming) restoreTrash.current = true; // the question closes, and the person is back where they asked it
        onReload(); // the instance may be gone, or in another state than the page says
      }
    } finally {
      setWorking(false);
      setConfirming(false);
    }
  }

  async function stop() {
    setStopping(true);
    onResult(null);
    try {
      const done = await api.control(demo.id, id, STOP_SIMULATIONS);
      const text = done.message || (done.status === 'noop' ? 'Nothing was running.' : 'Simulations stopped.');
      onResult({tone: 'ok', who, text});
    } catch (err) {
      if (err instanceof ApiError && err.code === 'control_not_supported') setCannotStop(true);
      onResult({tone: 'danger', who, text: errorText(err)});
      // The instance is not where the page thought, if it is gone or not running.
      if (err instanceof ApiError && (err.status === 404 || err.status === 409)) onReload();
    } finally {
      setStopping(false);
    }
  }

  function cancelConfirm() {
    restoreTrash.current = true;
    setConfirming(false);
  }

  const retryReason = unavailable;
  const updateReason = !demo.valid ? INVALID_DEMO : '';

  return (
    <>
      <li className="list-row sub">
        <span className="list-lead"><span className={`pill ${tone(state.status)}`}>{statusText(state.status)}</span></span>
        <div className="list-main">
          <span className="list-title">
            {instanceName(state)}
            {state.label && <code className="small faint" title="The instance id">{id}</code>}
          </span>
          {/* A person who may only open demos is not told who launched it, and the field is empty. */}
          {state.launchedBy && <span className="list-desc">Launched by {state.launchedBy}</span>}
        </div>
        {/* Only the admin sees an instance that members do not. A member sees published ones only. */}
        {isAdmin && state.published === false && <span className="pill">Admin only</span>}
        {isAdmin && state.published === true && <span className="pill ok">Published</span>}
        {state.updateAvailable && <span className="pill warn">Update available</span>}
        <span
          className="list-meta"
          title={state.updateAvailable ? `Newer commit ${short} is available` : undefined}
        >
          <span className="sr-only">{state.status === 'updating' ? 'Updating to commit ' : 'Commit '}</span>
          <code>{state.ref.slice(0, 7)}</code>
        </span>
        <div className="list-actions" data-tour="instance-actions">
          {confirming ? (
            <span
              className="confirm"
              onKeyDown={(e) => {
                if (e.key === 'Escape') cancelConfirm();
              }}
            >
              Delete everything this instance created?
              <button type="button" className="danger sm" disabled={working} onClick={() => act(() => api.teardown(demo.id, id))} aria-label={`Tear down, ${who}`}>
                Tear down
              </button>
              <button type="button" className="sm" ref={cancelButton} onClick={cancelConfirm} aria-label={`Cancel tearing down, ${who}`}>
                Cancel
              </button>
            </span>
          ) : (
            <>
              {state.status === 'running' && !noAddress && (
                <Tip text="Open the demo in a new tab">
                  <a className="button icon-btn primary" href={openHref(demo.id, id)} target="_blank" rel="noopener noreferrer" aria-label={`Open demo, ${who}`} data-tour="open">
                    <Icon name="external" />
                  </a>
                </Tip>
              )}
              {(state.status === 'updating' || state.status === 'update_failed') && !noAddress && (
                <Tip text="Open the address the demo had. It may not work until the update is done.">
                  <a className="button icon-btn quiet" href={openHref(demo.id, id)} target="_blank" rel="noopener noreferrer" aria-label={`Open previous address, ${who}`} data-tour="open">
                    <Icon name="external" />
                  </a>
                </Tip>
              )}
              {state.status === 'running' && noAddress && (
                <IconAction icon="external" label={`Open demo, ${who}`} tip="No address was published" unavailable onClick={() => undefined} />
              )}

              {state.canPublish && (
                <IconAction
                  icon="eye"
                  label={`Publish, ${who}`}
                  tip="Publish: let members see and open this instance"
                  unavailable={working}
                  onClick={() => act(() => api.publish(demo.id, id))}
                />
              )}
              {isAdmin && state.published === true && (
                <IconAction
                  icon="eye-off"
                  label={`Unpublish, ${who}`}
                  tip="Unpublish: hide this instance from members"
                  unavailable={working}
                  onClick={() => act(() => api.unpublish(demo.id, id))}
                />
              )}

              {state.status === 'running' && state.canUpdate && (
                // The repository is only read now and then, so a commit just pushed may not be in the
                // page yet. Asking for the update reads it, and says so when there is nothing new.
                <IconAction
                  icon="refresh"
                  label={`${state.updateAvailable ? `Update to ${short}` : 'Check for update'}, ${who}`}
                  tip={updateReason || (state.updateAvailable ? `Update to the newer commit ${short}` : 'Check for a newer commit, and update to it')}
                  unavailable={working || !!updateReason}
                  onClick={() => act(() => api.update(demo.id, id))}
                />
              )}
              {state.status === 'update_failed' && state.canUpdate && (
                <IconAction
                  icon="refresh"
                  primary
                  label={`${state.updateAvailable ? `Retry update with ${short}` : 'Retry update'}, ${who}`}
                  tip={updateReason || 'Try the update again'}
                  unavailable={working || !!updateReason}
                  onClick={() => act(() => api.update(demo.id, id))}
                />
              )}
              {state.status === 'launch_failed' && isAdmin && (
                <IconAction
                  icon="play"
                  primary
                  label={`Retry launch, ${who}`}
                  tip={retryReason || 'Try the launch again'}
                  unavailable={working || !!retryReason}
                  onClick={() => act(() => api.retryLaunch(demo.id, id))}
                />
              )}
              {state.status === 'teardown_failed' && state.canTearDown && (
                <IconAction
                  icon="refresh"
                  primary
                  label={`Retry tear down, ${who}`}
                  tip="Try the tear down again"
                  unavailable={working}
                  onClick={() => act(() => api.teardown(demo.id, id))}
                />
              )}

              {isAdmin && (state.status === 'running' || state.status === 'update_failed') && (
                <IconAction
                  icon="stop"
                  label={`Stop simulations, ${who}`}
                  tip={
                    stopping
                      ? 'Stopping…'
                      : state.canControl && !cannotStop
                        ? 'Stop every simulation this demo is running'
                        : 'Update this demo to enable stopping from here'
                  }
                  unavailable={stopping || !state.canControl || cannotStop}
                  onClick={stop}
                />
              )}
              {isAdmin && (
                <IconAction icon="terminal" label={`Show log, ${who}`} tip="Show what Terraform did" onClick={() => onShowLog(demo.id, id)} />
              )}
              {!transient && state.canTearDown && state.status !== 'teardown_failed' && (
                <IconAction
                  icon="trash"
                  label={`Tear down, ${who}`}
                  tip="Tear down: delete everything this instance created"
                  unavailable={working}
                  buttonRef={trashButton}
                  onClick={() => setConfirming(true)}
                />
              )}
            </>
          )}
        </div>
      </li>
      {((isAdmin && state.error) || error) && (
        <li className="list-row sub detail">
          <div className="detail-body">
            {/* What went wrong is for the admin, like the log. A person who may only open demos sees the status. */}
            {isAdmin && state.error && <Notice tone="danger" alert>{state.error}</Notice>}
            {error && <Notice tone="danger" alert>{error}</Notice>}
          </div>
        </li>
      )}
    </>
  );
}
