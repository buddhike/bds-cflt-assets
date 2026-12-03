import {useState} from 'react';
import {clinic, errorText, Patient, PatientInput} from '../../api';
import {Notice} from '../Notice';
import {MrnSearch, PatientLine} from './MrnSearch';
import {BLANK_PATIENT, PatientFields, toInput} from './PatientFields';
import {sentence, shortTime} from './text';

interface Props {
  initialMrn: string;
  onFound: (mrn: string) => void;
}

/** EditPatient finds a patient by MRN and lets the person change and save their details. */
export function EditPatient({initialMrn, onFound}: Props) {
  // patient is the record as last read or saved; form is what is on screen.
  const [patient, setPatient] = useState<Patient | null>(null);
  const [form, setForm] = useState<PatientInput>(BLANK_PATIENT);
  const [saving, setSaving] = useState(false);
  const [savedAt, setSavedAt] = useState('');
  const [error, setError] = useState('');

  function load(p: Patient) {
    setPatient(p);
    setForm(toInput(p));
    setError('');
  }

  function reset() {
    setPatient(null);
    setSavedAt('');
    setError('');
  }

  async function save() {
    if (!patient) return;
    setError('');
    setSaving(true);
    try {
      const p = await clinic.updatePatient(patient.mrn, form);
      load(p);
      setSavedAt(shortTime(p.updatedAt));
    } catch (err) {
      setError(errorText(err));
    } finally {
      setSaving(false);
    }
  }

  const dirty = patient !== null && (Object.keys(BLANK_PATIENT) as (keyof PatientInput)[]).some((k) => form[k] !== patient[k]);
  return (
    <section className="pane" aria-label="Edit patient">
      <MrnSearch initial={initialMrn} onFound={(p) => { load(p); setSavedAt(''); onFound(p.mrn); }} onReset={reset}/>

      {patient && (
        <>
          <PatientLine patient={patient}/>
          <PatientFields value={form} onChange={(patch) => { setSavedAt(''); setForm((f) => ({...f, ...patch})); }} locked={saving}/>
          <div className="row">
            <button className="primary" disabled={!dirty || saving} onClick={save}>{saving ? 'Saving…' : 'Save changes'}</button>
            <button disabled={!dirty || saving} onClick={() => setForm(toInput(patient))}>Revert</button>
          </div>
          {savedAt && !dirty && <Notice tone="ok" title="Changes saved.">Updated in MySQL at {savedAt}.</Notice>}
          {error && <Notice tone="danger" alert title="Could not save the changes.">{sentence(error)}</Notice>}
        </>
      )}
    </section>
  );
}
