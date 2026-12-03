import {Appointment, AppointmentInput, Provider} from '../../api';
import {Field} from './Field';
import {FieldPlan} from './useTypist';

/** An appointment as a form holds it: all text, the length too. */
export interface AppointmentForm {
  provider: string;
  scheduledAt: string;
  durationMinutes: string;
  reason: string;
}

export const BLANK_APPOINTMENT: AppointmentForm = {provider: '', scheduledAt: '', durationMinutes: '', reason: ''};

/** The order a person fills the form in, and which fields they type. */
export const APPOINTMENT_PLAN: FieldPlan<AppointmentForm>[] = [
  {key: 'provider'},
  {key: 'scheduledAt'},
  {key: 'durationMinutes'},
  {key: 'reason', typed: true},
];

export const DURATIONS = [15, 30, 45, 60];

export function toForm(a: AppointmentInput | Appointment): AppointmentForm {
  return {provider: a.provider, scheduledAt: a.scheduledAt, durationMinutes: String(a.durationMinutes), reason: a.reason};
}

export function appointmentInput(f: AppointmentForm, status?: AppointmentInput['status']): AppointmentInput {
  return {provider: f.provider, scheduledAt: f.scheduledAt, durationMinutes: Number(f.durationMinutes), reason: f.reason, status};
}

interface Props {
  value: AppointmentForm;
  onChange: (patch: Partial<AppointmentForm>) => void;
  providers: Provider[];
  /** The form is being filled in or saved, or the appointment is past changing: it can be read but not changed. */
  locked: boolean;
}

/** AppointmentFields are the inputs of an appointment, for booking and for editing. */
export function AppointmentFields({value, onChange, providers, locked}: Props) {
  const departments = [...new Set(providers.map((p) => p.department))];
  const department = providers.find((p) => p.name === value.provider)?.department;
  return (
    <fieldset className={`form-grid${locked ? ' locked' : ''}`} aria-label="Appointment details" aria-busy={locked}>
      <div className="wide">
        <Field label="Provider" hint={department ? `Department: ${department}` : undefined}>
          {(id) => (
            <select id={id} value={value.provider} tabIndex={locked ? -1 : undefined} onChange={(e) => onChange({provider: e.target.value})}>
              <option value="" disabled>Choose…</option>
              {departments.map((d) => (
                <optgroup key={d} label={d}>
                  {providers.filter((p) => p.department === d).map((p) => <option key={p.name} value={p.name}>{p.name}</option>)}
                </optgroup>
              ))}
            </select>
          )}
        </Field>
      </div>
      <Field label="Date and time" hint="Clinic time (UTC), weekdays 08:00 to 17:00">
        {(id) => <input id={id} type="datetime-local" step={900} value={value.scheduledAt} readOnly={locked} onChange={(e) => onChange({scheduledAt: e.target.value})}/>}
      </Field>
      <Field label="Length">
        {(id) => (
          <select id={id} value={value.durationMinutes} tabIndex={locked ? -1 : undefined} onChange={(e) => onChange({durationMinutes: e.target.value})}>
            <option value="" disabled>Choose…</option>
            {DURATIONS.map((m) => <option key={m} value={m}>{m} minutes</option>)}
          </select>
        )}
      </Field>
      <div className="wide">
        <Field label="Reason">
          {(id) => <input id={id} value={value.reason} maxLength={255} readOnly={locked} autoComplete="off" onChange={(e) => onChange({reason: e.target.value})}/>}
        </Field>
      </div>
    </fieldset>
  );
}
