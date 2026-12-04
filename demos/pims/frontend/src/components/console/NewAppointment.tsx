import {useState} from 'react';
import {Appointment, clinic, errorText, Patient, Provider} from '../../api';
import {emitGuideEvent} from '../../guide';
import {Notice} from '../Notice';
import {APPOINTMENT_PLAN, AppointmentFields, AppointmentForm, appointmentInput, BLANK_APPOINTMENT, toForm} from './AppointmentFields';
import {MrnSearch, PatientLine} from './MrnSearch';
import {clinicTime, sentence} from './text';
import {useTypist} from './useTypist';

type Stage = 'idle' | 'form' | 'saved';

interface Props {
  initialMrn: string;
  onFound: (mrn: string) => void;
  providers: Provider[];
}

/**
 * NewAppointment books an appointment for a patient found by MRN. "New
 * appointment" opens the form and fills it in with a slot the clinic's rules
 * allow, as if typed; "Book appointment" saves it and shows the appointment's id.
 */
export function NewAppointment({initialMrn, onFound, providers}: Props) {
  const [patient, setPatient] = useState<Patient | null>(null);
  const [stage, setStage] = useState<Stage>('idle');
  const [form, setForm] = useState<AppointmentForm>(BLANK_APPOINTMENT);
  const [saved, setSaved] = useState<Appointment | null>(null);
  const [error, setError] = useState<{title: string; text: string} | null>(null);
  const [pending, setPending] = useState<'' | 'fake' | 'save'>('');
  const typist = useTypist(setForm);

  function reset() {
    typist.cancel();
    setPatient(null);
    setStage('idle');
    setError(null);
  }

  async function open() {
    if (!patient) return;
    setError(null);
    setSaved(null);
    setForm(BLANK_APPOINTMENT);
    setStage('form');
    setPending('fake');
    try {
      const fake = await clinic.fakeAppointment(patient.mrn);
      setPending('');
      await typist.fill(toForm(fake), APPOINTMENT_PLAN);
    } catch (err) {
      setPending('');
      setError({title: 'Could not make up an appointment.', text: errorText(err)});
    }
  }

  function close() {
    typist.cancel();
    setStage('idle');
    setError(null);
  }

  async function book() {
    if (!patient) return;
    setError(null);
    setPending('save');
    try {
      const booked = await clinic.bookAppointment(patient.mrn, appointmentInput(form));
      setSaved(booked);
      setStage('saved');
      emitGuideEvent('appointment-created', {mrn: patient.mrn, id: booked.id}); // the guided tour waits for this
    } catch (err) {
      setError({title: 'Could not book the appointment.', text: errorText(err)});
    } finally {
      setPending('');
    }
  }

  const locked = typist.filling || pending !== '';
  return (
    <section className="pane" aria-label="New appointment" data-tour="new-appointment-flow">
      <MrnSearch initial={initialMrn} onFound={(p) => { reset(); setPatient(p); onFound(p.mrn); }} onReset={reset}/>

      {patient && (
        <>
          <PatientLine patient={patient}/>

          {stage === 'idle' && (
            <>
              <p className="muted small">The form fills itself in with a provider and a free slot; change any of it before booking.</p>
              <div className="row"><button className="primary" onClick={open}>New appointment</button></div>
            </>
          )}

          {stage === 'form' && (
            <>
              <AppointmentFields value={form} onChange={(patch) => setForm((f) => ({...f, ...patch}))} providers={providers} locked={locked}/>
              <div className="row">
                <button className="primary" disabled={locked} onClick={book}>{pending === 'save' ? 'Booking…' : 'Book appointment'}</button>
                <button disabled={pending === 'save'} onClick={close}>Cancel</button>
                {(typist.filling || pending === 'fake') && <span className="pill busy" role="status">Filling in the form…</span>}
              </div>
            </>
          )}

          {stage === 'saved' && saved && (
            <>
              <div className="kpis" role="status">
                <div className="kpi"><span className="kpi-label">Appointment ID</span><span className="kpi-value">{saved.id}</span><span className="kpi-sub">the database's id for the row</span></div>
                <div className="kpi"><span className="kpi-label">When</span><span className="kpi-value kpi-text">{clinicTime(saved.scheduledAt)}</span><span className="kpi-sub">{saved.durationMinutes} minutes</span></div>
                <div className="kpi"><span className="kpi-label">With</span><span className="kpi-value kpi-text">{saved.provider}</span><span className="kpi-sub">{saved.department}</span></div>
              </div>
              <Notice tone="ok" title="Appointment booked.">It is in MySQL as scheduled. Find it again under Update appointment.</Notice>
              <div className="row"><button className="primary" onClick={open}>New appointment</button></div>
            </>
          )}

          {error && <Notice tone="danger" alert title={error.title}>{sentence(error.text)}</Notice>}
        </>
      )}
    </section>
  );
}
