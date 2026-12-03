import {useState} from 'react';
import {Provider} from '../../api';
import {Notice} from '../Notice';
import {EditPatient} from './EditPatient';
import {NewAppointment} from './NewAppointment';
import {NewPatient} from './NewPatient';
import {UpdateAppointment} from './UpdateAppointment';

type Flow = 'new-patient' | 'edit-patient' | 'new-appointment' | 'update-appointment';

const FLOWS: {id: Flow; label: string}[] = [
  {id: 'new-patient', label: 'New patient'},
  {id: 'edit-patient', label: 'Edit patient'},
  {id: 'new-appointment', label: 'New appointment'},
  {id: 'update-appointment', label: 'Update appointment'},
];

interface Props {
  /** The clinic's database exists: setup has installed the schema. */
  ready: boolean;
  /** Who appointments can be booked with. */
  providers: Provider[];
}

/**
 * ConsolePanel lets a person work the clinic's records by hand: register and
 * edit patients, book and change appointments. Each change goes to MySQL and so
 * down the same path as the simulator's, to Tableflow.
 */
export function ConsolePanel({ready, providers}: Props) {
  const [flow, setFlow] = useState<Flow>('new-patient');
  // The MRN last registered or looked up: the other tabs offer it again.
  const [mrn, setMrn] = useState('');

  return (
    <div className="pane console">
      <div className="panel-head">
        <h2>Console</h2>
        <span className="tag">Patients and appointments</span>
      </div>

      {!ready ? (
        <Notice tone="warn">The console works once setup has installed the schema.</Notice>
      ) : (
        <>
          <Notice title="Made-up details only.">
            Everything saved here is copied to Kafka and Tableflow, and the console cannot delete it.
          </Notice>
          <div className="tabs console-tabs" role="group" aria-label="Console actions">
            {FLOWS.map((f) => (
              <button key={f.id} className="tab" aria-current={f.id === flow ? 'true' : undefined} onClick={() => setFlow(f.id)}>{f.label}</button>
            ))}
          </div>
          {flow === 'new-patient' && <NewPatient onRegistered={setMrn}/>}
          {flow === 'edit-patient' && <EditPatient initialMrn={mrn} onFound={setMrn}/>}
          {flow === 'new-appointment' && <NewAppointment initialMrn={mrn} onFound={setMrn} providers={providers}/>}
          {flow === 'update-appointment' && <UpdateAppointment initialMrn={mrn} onFound={setMrn} providers={providers}/>}
        </>
      )}
    </div>
  );
}
