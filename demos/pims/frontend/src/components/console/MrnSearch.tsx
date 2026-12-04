import {FormEvent, useState} from 'react';
import {clinic, errorText, Patient} from '../../api';
import {emitGuideEvent} from '../../guide';
import {Notice} from '../Notice';
import {Field} from './Field';
import {sentence} from './text';

interface Props {
  /** What the box starts with: the MRN last registered or looked up. */
  initial: string;
  onFound: (patient: Patient) => void;
  /** Called when the box is changed after a patient was found, so what hangs off that patient can go. */
  onReset: () => void;
}

/** MrnSearch finds a patient by medical record number, which every flow but registering starts with. */
export function MrnSearch({initial, onFound, onReset}: Props) {
  const [mrn, setMrn] = useState(initial);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState('');

  async function find(e: FormEvent) {
    e.preventDefault();
    setError('');
    setPending(true);
    try {
      const patient = await clinic.findPatient(mrn);
      onFound(patient);
      emitGuideEvent('patient-found', {mrn: patient.mrn}); // the guided tour waits for this
    } catch (err) {
      onReset();
      setError(errorText(err));
    } finally {
      setPending(false);
    }
  }

  return (
    <>
      <form className="mrn-search" onSubmit={find} data-tour="mrn-search">
        <Field label="Medical record number (MRN)">
          {(id) => (
            <input
              id={id}
              value={mrn}
              placeholder="MC000000001"
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => { setMrn(e.target.value); setError(''); onReset(); }}
            />
          )}
        </Field>
        <button type="submit" className="primary" disabled={pending || mrn.trim() === ''}>{pending ? 'Searching…' : 'Find patient'}</button>
      </form>
      {error && <Notice tone="danger" alert title="Could not find the patient.">{sentence(error)}</Notice>}
    </>
  );
}

/** PatientLine says who a flow is working on. */
export function PatientLine({patient}: {patient: Patient}) {
  return (
    <p className="patient-line">
      <b>{patient.firstName} {patient.lastName}</b>
      <span className="muted"> · MRN <span className="mono">{patient.mrn}</span> · born {patient.dateOfBirth} · ID {patient.id}</span>
    </p>
  );
}
