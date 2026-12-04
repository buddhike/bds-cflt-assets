import {useState} from 'react';
import {clinic, errorText, Patient, PatientInput} from '../../api';
import {emitGuideEvent} from '../../guide';
import {Notice} from '../Notice';
import {BLANK_PATIENT, PATIENT_PLAN, PatientFields} from './PatientFields';
import {sentence} from './text';
import {useTypist} from './useTypist';

type Stage = 'idle' | 'form' | 'saved';

/**
 * NewPatient registers a patient. "New patient" opens the form and fills it in
 * with made-up details, as if typed; "Create patient" saves it and shows the
 * patient's id and MRN.
 */
export function NewPatient({onRegistered}: {onRegistered: (mrn: string) => void}) {
  const [stage, setStage] = useState<Stage>('idle');
  const [form, setForm] = useState<PatientInput>(BLANK_PATIENT);
  const [saved, setSaved] = useState<Patient | null>(null);
  const [error, setError] = useState<{title: string; text: string} | null>(null);
  const [pending, setPending] = useState<'' | 'fake' | 'save'>('');
  const typist = useTypist(setForm);

  async function open() {
    setError(null);
    setSaved(null);
    setForm(BLANK_PATIENT);
    setStage('form');
    setPending('fake');
    try {
      const fake = await clinic.fakePatient();
      setPending('');
      await typist.fill(fake, PATIENT_PLAN);
    } catch (err) {
      setPending('');
      setError({title: 'Could not make up a patient.', text: errorText(err)});
    }
  }

  function close() {
    typist.cancel();
    setStage('idle');
    setError(null);
  }

  async function create() {
    setError(null);
    setPending('save');
    try {
      const p = await clinic.createPatient(form);
      setSaved(p);
      setStage('saved');
      onRegistered(p.mrn);
      emitGuideEvent('patient-created', {mrn: p.mrn}); // the guided tour waits for this
    } catch (err) {
      setError({title: 'Could not create the patient.', text: errorText(err)});
    } finally {
      setPending('');
    }
  }

  const locked = typist.filling || pending !== '';
  return (
    <section className="pane" aria-label="New patient" data-tour="new-patient-flow">
      {stage === 'idle' && (
        <>
          <p className="muted small">Register a patient at the front desk. The form fills itself in with made-up details; change any of them before saving.</p>
          <div className="row"><button className="primary" onClick={open}>New patient</button></div>
        </>
      )}

      {stage === 'form' && (
        <>
          <PatientFields value={form} onChange={(patch) => setForm((f) => ({...f, ...patch}))} locked={locked}/>
          <div className="row">
            <button className="primary" disabled={locked} onClick={create}>{pending === 'save' ? 'Creating…' : 'Create patient'}</button>
            <button disabled={pending === 'save'} onClick={close}>Cancel</button>
            {(typist.filling || pending === 'fake') && <span className="pill busy" role="status">Filling in the form…</span>}
          </div>
        </>
      )}

      {stage === 'saved' && saved && (
        <>
          <div className="kpis" role="status">
            <div className="kpi"><span className="kpi-label">Patient ID</span><span className="kpi-value">{saved.id}</span><span className="kpi-sub">the database's id for the row</span></div>
            <div className="kpi"><span className="kpi-label">MRN</span><span className="kpi-value mono">{saved.mrn}</span><span className="kpi-sub">medical record number</span></div>
          </div>
          <Notice tone="ok" title="Patient registered.">
            {saved.firstName} {saved.lastName} is in MySQL. Use the MRN to find them in the other tabs.
          </Notice>
          <div className="row"><button className="primary" onClick={open}>New patient</button></div>
        </>
      )}

      {error && <Notice tone="danger" alert title={error.title}>{sentence(error.text)}</Notice>}
    </section>
  );
}
