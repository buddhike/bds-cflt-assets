import {FormEvent, useEffect, useRef, useState} from 'react';
import {api, ApiError, errorText} from '../api';
import {Logo} from './Logo';
import {Notice} from './Notice';

interface Props {
  onSignedIn: () => void;
}

type Step =
  | 'email' // the way in for most people
  | 'email-code' // the code that was emailed to an approved address
  | 'pending' // asked for access, and the admin has not decided
  | 'denied'
  | 'phone' // the admin's way in
  | 'phone-code';

const PENDING = 'Your request is recorded and waiting for the admin to review it. You can come back and sign in with the same address once it is approved.';
const DENIED = 'Access has not been granted.';

/**
 * What to say to a person for each way the email steps can fail. Calm and specific, and never a list of the
 * domains that are allowed, nor a hint of whether an address is approved before it says so.
 */
function emailMessage(err: unknown): string {
  if (err instanceof ApiError) {
    switch (err.code) {
      case 'invalid_email':
        return 'That does not look like an email address. Check it and try again.';
      case 'domain_not_allowed':
        return 'Please use your work email address.';
      case 'invalid_json':
        return 'Something went wrong with that request. Try again.';
      case 'too_soon':
        return 'Please wait a moment before asking for another code.';
      case 'too_many':
        return 'Too many codes have been sent. Please try again in a while.';
      case 'too_many_requests':
        return 'Too many access requests are waiting right now. Please try again later or contact the admin.';
      case 'mail_failed':
        return 'We could not send the code. Try again in a minute, or ask the admin.';
      case 'invalid_code':
        return 'That code is wrong or has run out. Check it, or use another address to ask for a new one.';
      default:
        if (err.status === 429) return 'Too many tries. Wait a moment, then try again.';
    }
  }
  return errorText(err);
}

/**
 * A person signs in with their work email. An address the admin has not approved asks for access and waits. An
 * approved one is emailed a code. The admin signs in with the phone number, by a link that is easy to miss on
 * purpose: the owner's number, then the code texted to it. The page is told the code was sent whatever the
 * number is, so it cannot be used to find the right one.
 */
export function SignIn({onSignedIn}: Props) {
  const [step, setStep] = useState<Step>('email');
  const [email, setEmail] = useState('');
  const [phone, setPhone] = useState('');
  const [code, setCode] = useState('');
  const [error, setError] = useState('');
  const [note, setNote] = useState('');
  const [busy, setBusy] = useState(false);
  // Said to a screen reader when the step changes to a panel, which has no field to take the focus.
  const [announcement, setAnnouncement] = useState('');
  const back = useRef<HTMLButtonElement>(null);

  // A panel replaces the form that had the focus. Give it to the way back.
  useEffect(() => {
    if (step === 'pending' || step === 'denied') back.current?.focus();
  }, [step]);

  // The address the server sees: it trims and lower-cases too.
  const address = email.trim().toLowerCase();

  async function run(fn: () => Promise<void>, describe: (err: unknown) => string = errorText) {
    setBusy(true);
    setError('');
    try {
      await fn();
    } catch (err) {
      setError(describe(err));
    } finally {
      setBusy(false);
    }
  }

  function go(next: Step, message = '') {
    setStep(next);
    setCode('');
    setError('');
    setNote(message);
  }

  const askEmail = (e: FormEvent) => {
    e.preventDefault();
    return run(async () => {
      const {state} = await api.emailStart(address);
      switch (state) {
        case 'code_sent':
          go('email-code');
          break;
        case 'pending':
          setAnnouncement(PENDING);
          go('pending');
          break;
        case 'denied':
          setAnnouncement(DENIED);
          go('denied');
          break;
        case 'admin':
          // The admin has no code by email.
          go('phone', 'That address is the admin’s. Sign in with the admin’s phone number.');
          break;
        default:
          throw new Error('The server gave an answer this page does not know. Reload the page and try again.');
      }
    }, emailMessage);
  };

  const verifyEmail = (e: FormEvent) => {
    e.preventDefault();
    return run(async () => {
      try {
        await api.emailVerify(address, code);
        onSignedIn();
      } catch (err) {
        setCode('');
        throw err;
      }
    }, emailMessage);
  };

  const sendCode = (e: FormEvent) => {
    e.preventDefault();
    return run(async () => {
      await api.start(phone);
      go('phone-code');
    });
  };

  const verify = (e: FormEvent) => {
    e.preventDefault();
    return run(async () => {
      try {
        await api.verify(code);
        onSignedIn();
      } catch (err) {
        setCode('');
        throw err;
      }
    });
  };

  const codeField = (
    <div className="field">
      <label htmlFor="code">Code</label>
      <input
        id="code"
        className="mono"
        inputMode="numeric"
        autoComplete="one-time-code"
        autoFocus
        required
        pattern="[0-9]{6}"
        maxLength={6}
        value={code}
        onChange={(e) => setCode(e.target.value.replace(/\D/g, ''))}
      />
    </div>
  );

  return (
    <main className="gate">
      <span className="brand"><Logo />Launchpad</span>
      <div>
        <h1>Sign in</h1>
        <p className="muted">Launch and tear down demos in AWS.</p>
      </div>
      <div className="sr-only" role="status">{announcement}</div>

      {step === 'email' && (
        <form className="stack" onSubmit={askEmail}>
          <div className="field">
            <label htmlFor="email">Work email address</label>
            <input
              id="email"
              type="email"
              inputMode="email"
              autoComplete="email"
              autoCapitalize="none"
              spellCheck={false}
              autoFocus
              required
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              placeholder="you@company.com"
            />
            <span className="hint">If you are new, your request is recorded for the admin to review.</span>
          </div>
          <div className="row">
            <button className="primary" disabled={busy}>{busy ? 'Checking…' : 'Continue'}</button>
            <button type="button" className="link" disabled={busy} onClick={() => go('phone')}>Admin sign-in</button>
          </div>
        </form>
      )}

      {step === 'email-code' && (
        <form className="stack" onSubmit={verifyEmail}>
          <p>We emailed a six digit code to <strong>{address}</strong>. It works for 10 minutes.</p>
          {codeField}
          <div className="row">
            <button className="primary" disabled={busy || code.length !== 6}>{busy ? 'Checking…' : 'Sign in'}</button>
            <button type="button" className="quiet" disabled={busy} onClick={() => go('email')}>Use another address</button>
          </div>
        </form>
      )}

      {(step === 'pending' || step === 'denied') && (
        <div className="stack">
          <Notice tone="info">{step === 'pending' ? PENDING : DENIED}</Notice>
          <div>
            <button type="button" className="quiet" ref={back} onClick={() => go('email')}>Use another address</button>
          </div>
        </div>
      )}

      {step === 'phone' && (
        <form className="stack" onSubmit={sendCode}>
          {note && <p className="small muted">{note}</p>}
          <div className="field">
            <label htmlFor="phone">Phone number</label>
            <input
              id="phone"
              type="tel"
              autoComplete="tel"
              autoFocus
              required
              value={phone}
              onChange={(e) => setPhone(e.target.value)}
              placeholder="+61400000000"
            />
            <span className="hint">The admin’s number, with the country code.</span>
          </div>
          <div className="row">
            <button className="primary" disabled={busy}>{busy ? 'Sending…' : 'Text me a code'}</button>
            <button type="button" className="link" disabled={busy} onClick={() => go('email')}>Sign in with email</button>
          </div>
        </form>
      )}

      {step === 'phone-code' && (
        <form className="stack" onSubmit={verify}>
          <p>We sent a six digit code to <strong>{phone}</strong>.</p>
          {codeField}
          <div className="row">
            <button className="primary" disabled={busy || code.length !== 6}>{busy ? 'Checking…' : 'Sign in'}</button>
            <button type="button" className="quiet" disabled={busy} onClick={() => go('phone')}>Use another number</button>
          </div>
        </form>
      )}

      {error && <Notice tone="danger" alert>{error}</Notice>}
    </main>
  );
}
