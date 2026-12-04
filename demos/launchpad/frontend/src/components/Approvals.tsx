import {useCallback, useEffect, useRef, useState} from 'react';
import {AccessRequest, api, errorText, RequestStatus} from '../api';
import {ago, stamp} from '../time';
import {Icon} from './Icon';
import {IconAction} from './IconAction';
import {Notice} from './Notice';

/** How often the admin's page asks whether anyone is waiting, while the page is in view (ms). */
const POLL_MS = 60000;

export interface Requests {
  /** Null until the first answer. */
  requests: AccessRequest[] | null;
  /** The server sent only the first 200: older ones that are decided are not in the list. */
  truncated: boolean;
  error: string;
  reload: () => Promise<void>;
}

/**
 * The access requests, for the admin. They are fetched once, then every minute while the page is in view, and when
 * the page comes back into view. The tab's badge counts the pending ones, so the list is kept above the page that
 * shows it. Nothing is fetched when `enabled` is false: a user may not ask.
 */
export function useRequests(enabled: boolean): Requests {
  const [requests, setRequests] = useState<AccessRequest[] | null>(null);
  const [truncated, setTruncated] = useState(false);
  const [error, setError] = useState('');
  // Counts what was asked, so that an answer overtaken by a newer one is dropped.
  const asked = useRef(0);

  const reload = useCallback(async () => {
    const mine = ++asked.current;
    try {
      const {requests: fresh, truncated: more} = await api.adminRequests();
      if (mine === asked.current) {
        setRequests(fresh);
        setTruncated(more === true); // an older server does not say
        setError('');
      }
    } catch (err) {
      if (mine === asked.current) setError(errorText(err));
    }
  }, []);

  useEffect(() => {
    if (!enabled) {
      asked.current++;
      setRequests(null);
      setTruncated(false);
      setError('');
      return;
    }
    void reload();
    const tick = () => { if (!document.hidden) void reload(); };
    const t = setInterval(tick, POLL_MS);
    document.addEventListener('visibilitychange', tick);
    return () => {
      clearInterval(t);
      document.removeEventListener('visibilitychange', tick);
    };
  }, [enabled, reload]);

  return {requests, truncated, error, reload};
}

/** How many are waiting for a decision. */
export const pendingCount = (requests: AccessRequest[] | null): number => requests?.filter((r) => r.status === 'pending').length ?? 0;

const PILL: Record<RequestStatus, {tone: string; word: string}> = {
  pending: {tone: ' warn', word: 'Pending'},
  approved: {tone: ' ok', word: 'Approved'},
  denied: {tone: '', word: 'Denied'},
};

interface Props {
  data: Requests;
}

/** Who asked for access, and the admin's decision on each. Pending ones come first. */
export function Approvals({data}: Props) {
  const {requests, truncated, error, reload} = data;
  const [message, setMessage] = useState<{tone: 'ok' | 'warn' | 'danger'; text: string} | null>(null);
  const [working, setWorking] = useState('');
  // The address whose approval the admin is being asked to withdraw.
  const [confirming, setConfirming] = useState('');
  const [failure, setFailure] = useState('');

  // Pending first. The server sends newest first, and the order within each group is kept.
  const sorted = requests && [...requests.filter((r) => r.status === 'pending'), ...requests.filter((r) => r.status !== 'pending')];

  async function decide(email: string, decision: 'approve' | 'deny') {
    setWorking(email);
    setFailure('');
    setMessage(null);
    try {
      if (decision === 'approve') {
        const done = await api.approve(email);
        setMessage(
          done.emailed
            ? {tone: 'ok', text: `Approved ${email}, mail sent.`}
            : {tone: 'warn', text: `Approved ${email}, but the mail could not be sent. Tell them they can sign in.`},
        );
      } else {
        await api.deny(email);
        setMessage({tone: 'ok', text: `Denied ${email}. Their access ended.`});
      }
    } catch (err) {
      setFailure(errorText(err));
    } finally {
      setWorking('');
      setConfirming('');
      await reload(); // what the server has now, whether or not the call worked
    }
  }

  return (
    <section>
      <div className="page-head">
        <div>
          <h1>Approvals</h1>
          <p>People on an allowed domain who asked for access. Someone you approve can open demos, and nothing more.</p>
        </div>
      </div>
      {error && <Notice tone="danger" alert>{error}</Notice>}
      {failure && <Notice tone="danger" alert>{failure}</Notice>}
      {/* The line exists before it has anything to say, so that a screen reader announces what appears in it. */}
      <div className="result" role="status">
        {message && <Notice tone={message.tone}>{message.text}</Notice>}
      </div>
      {!sorted && !error && <p className="muted">Loading…</p>}
      {sorted && sorted.length === 0 && (
        <div className="empty">
          <Icon name="inbox" />
          <p>No one has asked for access yet. When someone does, they are listed here.</p>
        </div>
      )}
      {sorted && sorted.length > 0 && (
        <ul className="list" aria-label="Access requests">
          {sorted.map((r) => (
            <Row
              key={r.email}
              request={r}
              busy={working === r.email}
              locked={working !== ''}
              confirming={confirming === r.email}
              onConfirm={(on) => setConfirming(on ? r.email : '')}
              onDecide={(d) => decide(r.email, d)}
            />
          ))}
        </ul>
      )}
      {truncated && <p className="small muted">Showing the newest 200 requests. Older approved or denied ones are not listed.</p>}
    </section>
  );
}

interface RowProps {
  request: AccessRequest;
  busy: boolean;
  /** Some request is being decided: wait for it. */
  locked: boolean;
  confirming: boolean;
  onConfirm: (on: boolean) => void;
  onDecide: (decision: 'approve' | 'deny') => void;
}

function Row({request: r, busy, locked, confirming, onConfirm, onDecide}: RowProps) {
  const pill = PILL[r.status];
  const askButton = useRef<HTMLButtonElement>(null);
  const cancelButton = useRef<HTMLButtonElement>(null);
  const restore = useRef(false);

  // The question puts the cursor on Cancel, the safe answer. Cancelling puts it back on the button that asked.
  useEffect(() => {
    if (confirming) cancelButton.current?.focus();
    else if (restore.current) {
      restore.current = false;
      askButton.current?.focus();
    }
  }, [confirming]);

  function cancel() {
    restore.current = true;
    onConfirm(false);
  }

  return (
    <li className="list-row">
      <span className="list-lead"><span className={`pill${pill.tone}`}>{pill.word}</span></span>
      <div className="list-main">
        <span className="list-title">{r.email}</span>
        <span className="list-desc">
          Asked <time dateTime={new Date(r.requestedAt * 1000).toISOString()} title={stamp(r.requestedAt)}>{ago(r.requestedAt)}</time>
          {r.decidedAt !== null && r.status !== 'pending' && (
            <>
              {', '}{r.status}{' '}
              <time dateTime={new Date(r.decidedAt * 1000).toISOString()} title={stamp(r.decidedAt)}>{ago(r.decidedAt)}</time>
            </>
          )}
        </span>
      </div>
      <div className="list-actions">
        {confirming ? (
          <span
            className="confirm"
            onKeyDown={(e) => {
              if (e.key === 'Escape') cancel();
            }}
          >
            Withdraw their access? They are signed out at once.
            <button type="button" className="danger sm" disabled={busy} onClick={() => onDecide('deny')} aria-label={`Deny ${r.email}`}>
              Deny
            </button>
            <button type="button" className="sm" ref={cancelButton} onClick={cancel} aria-label={`Cancel denying ${r.email}`}>
              Cancel
            </button>
          </span>
        ) : (
          <>
            <IconAction
              icon="user-check"
              label={`Approve ${r.email}`}
              tip={r.status === 'approved' ? 'Already approved' : r.status === 'denied' ? 'Approve, and let them in after all' : 'Approve, and email them that they can sign in'}
              unavailable={r.status === 'approved' || locked}
              onClick={() => onDecide('approve')}
            />
            <IconAction
              icon="x"
              label={`Deny ${r.email}`}
              tip={r.status === 'denied' ? 'Already denied' : r.status === 'approved' ? 'Deny, and withdraw their access' : 'Deny this request'}
              unavailable={r.status === 'denied' || locked}
              buttonRef={askButton}
              // An approved address has access: withdrawing it is asked about first.
              onClick={() => (r.status === 'approved' ? onConfirm(true) : onDecide('deny'))}
            />
          </>
        )}
      </div>
    </li>
  );
}
