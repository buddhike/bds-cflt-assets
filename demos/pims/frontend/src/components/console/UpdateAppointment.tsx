import {useState} from 'react';
import {Appointment, AppointmentStatus, clinic, errorText, Patient, Provider} from '../../api';
import {Notice} from '../Notice';
import {AppointmentFields, AppointmentForm, appointmentInput, BLANK_APPOINTMENT, toForm} from './AppointmentFields';
import {MrnSearch, PatientLine} from './MrnSearch';
import {clinicTime, sentence, shortTime} from './text';

interface Props {
  initialMrn: string;
  onFound: (mrn: string) => void;
  providers: Provider[];
}

const STATUS_LABEL: Record<AppointmentStatus, string> = {
  SCHEDULED: 'Scheduled',
  CHECKED_IN: 'Checked in',
  COMPLETED: 'Completed',
  CANCELLED: 'Cancelled',
  NO_SHOW: 'No-show',
};

const STATUS_TONE: Record<AppointmentStatus, string> = {
  SCHEDULED: '',
  CHECKED_IN: 'busy',
  COMPLETED: 'ok',
  CANCELLED: 'warn',
  NO_SHOW: 'warn',
};

/**
 * UpdateAppointment finds a patient by MRN, lists their appointments, and lets
 * the person change or cancel a scheduled one. Once a patient has checked in the
 * appointment follows their visit, so the others can be read but not changed.
 */
export function UpdateAppointment({initialMrn, onFound, providers}: Props) {
  const [patient, setPatient] = useState<Patient | null>(null);
  const [appointments, setAppointments] = useState<Appointment[]>([]);
  const [selected, setSelected] = useState<Appointment | null>(null);
  const [form, setForm] = useState<AppointmentForm>(BLANK_APPOINTMENT);
  const [pending, setPending] = useState<'' | 'list' | 'save' | 'cancel'>('');
  const [confirming, setConfirming] = useState(false);
  const [savedAt, setSavedAt] = useState('');
  const [error, setError] = useState('');

  function reset() {
    setPatient(null);
    setAppointments([]);
    setSelected(null);
    setConfirming(false);
    setSavedAt('');
    setError('');
  }

  function select(a: Appointment | null) {
    setSelected(a);
    setForm(a ? toForm(a) : BLANK_APPOINTMENT);
    setConfirming(false);
    setSavedAt('');
    setError('');
  }

  async function found(p: Patient) {
    reset();
    setPatient(p);
    onFound(p.mrn);
    setPending('list');
    try {
      setAppointments(await clinic.appointments(p.mrn));
    } catch (err) {
      setError(errorText(err));
    } finally {
      setPending('');
    }
  }

  // save sends the form, or the cancellation of the appointment as it was last read.
  async function save(cancel: boolean) {
    if (!selected) return;
    setError('');
    setConfirming(false);
    setPending(cancel ? 'cancel' : 'save');
    try {
      const a = await clinic.updateAppointment(selected.id, appointmentInput(cancel ? toForm(selected) : form, cancel ? 'CANCELLED' : 'SCHEDULED'));
      setAppointments((list) => list.map((x) => (x.id === a.id ? a : x)));
      setSelected(a);
      setForm(toForm(a));
      setSavedAt(shortTime(a.updatedAt));
    } catch (err) {
      setError(errorText(err));
    } finally {
      setPending('');
    }
  }

  const editable = selected?.status === 'SCHEDULED';
  const dirty = selected !== null && (Object.keys(form) as (keyof AppointmentForm)[]).some((k) => form[k] !== toForm(selected)[k]);
  const busy = pending === 'save' || pending === 'cancel';
  return (
    <section className="pane" aria-label="Update appointment">
      <MrnSearch initial={initialMrn} onFound={found} onReset={reset}/>

      {patient && (
        <>
          <PatientLine patient={patient}/>

          {pending === 'list' ? (
            <p className="muted small" role="status">Loading appointments…</p>
          ) : appointments.length === 0 ? (
            !error && <p className="muted small">This patient has no appointments. Book one under New appointment.</p>
          ) : (
            <div className="table-box">
              <table className="data" aria-label="Appointments, latest first">
                <thead><tr><th scope="col">Appointment</th><th scope="col">When (UTC)</th><th scope="col">Provider</th><th scope="col">Status</th></tr></thead>
                <tbody>
                  {appointments.map((a) => (
                    <tr key={a.id} className={a.id === selected?.id ? 'is-selected' : undefined}>
                      <td>
                        <button className="sm" aria-pressed={a.id === selected?.id} disabled={busy} onClick={() => select(a.id === selected?.id ? null : a)}>#{a.id}</button>
                      </td>
                      <td>{a.scheduledAt.replace('T', ' ')}</td>
                      <td>{a.provider}</td>
                      <td><span className={`pill ${STATUS_TONE[a.status]}`}>{STATUS_LABEL[a.status]}</span></td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}

          {selected && (
            <>
              <h3 className="small-head">Appointment #{selected.id}</h3>
              {!editable && (
                <Notice tone="info">
                  Only a scheduled appointment can be changed. This one is {STATUS_LABEL[selected.status].toLowerCase()}.
                </Notice>
              )}
              <AppointmentFields value={form} onChange={(patch) => { setSavedAt(''); setForm((f) => ({...f, ...patch})); }} providers={providers} locked={busy || !editable}/>
              {editable && (
                <div className="row">
                  <button className="primary" disabled={!dirty || busy} onClick={() => save(false)}>{pending === 'save' ? 'Saving…' : 'Save changes'}</button>
                  <button disabled={!dirty || busy} onClick={() => setForm(toForm(selected))}>Revert</button>
                  {confirming ? (
                    <span className="confirm" role="alert">
                      Cancel this appointment?
                      <button className="danger sm" disabled={busy} onClick={() => save(true)}>Yes, cancel it</button>
                      <button className="sm" onClick={() => setConfirming(false)}>Keep it</button>
                    </span>
                  ) : (
                    <button className="spacer-start" disabled={busy} onClick={() => setConfirming(true)}>{pending === 'cancel' ? 'Cancelling…' : 'Cancel appointment'}</button>
                  )}
                </div>
              )}
              {savedAt && !dirty && (
                <Notice tone="ok" title={selected.status === 'CANCELLED' ? 'Appointment cancelled.' : 'Changes saved.'}>
                  Updated in MySQL at {savedAt}. It is {STATUS_LABEL[selected.status].toLowerCase()} for {clinicTime(selected.scheduledAt)}.
                </Notice>
              )}
            </>
          )}

          {error && <Notice tone="danger" alert title="Could not complete that.">{sentence(error)}</Notice>}
        </>
      )}
    </section>
  );
}
