import {Patient, PatientInput} from '../../api';
import {Field} from './Field';
import {FieldPlan} from './useTypist';

export const BLANK_PATIENT: PatientInput = {
  firstName: '', lastName: '', dateOfBirth: '', sex: '', phone: '', email: '', address: '', city: '', state: '', postcode: '',
};

/** toInput is the part of a patient a form holds. */
export function toInput(p: Patient): PatientInput {
  return {
    firstName: p.firstName, lastName: p.lastName, dateOfBirth: p.dateOfBirth, sex: p.sex, phone: p.phone, email: p.email,
    address: p.address, city: p.city, state: p.state, postcode: p.postcode,
  };
}

/** The order a person fills the form in, and which fields they type. */
export const PATIENT_PLAN: FieldPlan<PatientInput>[] = [
  {key: 'firstName', typed: true},
  {key: 'lastName', typed: true},
  {key: 'dateOfBirth'},
  {key: 'sex'},
  {key: 'phone', typed: true},
  {key: 'email', typed: true},
  {key: 'address', typed: true},
  {key: 'city', typed: true},
  {key: 'state', typed: true},
  {key: 'postcode', typed: true},
];

interface Props {
  value: PatientInput;
  onChange: (patch: Partial<PatientInput>) => void;
  /** The form is being filled in or saved: it can be read but not changed. */
  locked: boolean;
}

/** PatientFields are the inputs of a patient's details, for registering and for editing. */
export function PatientFields({value, onChange, locked}: Props) {
  // The lengths are the columns' in schema.sql.
  const text = (key: keyof PatientInput, max: number, type = 'text') => (id: string) => (
    <input
      id={id}
      type={type}
      value={value[key]}
      maxLength={max}
      readOnly={locked}
      autoComplete="off"
      onChange={(e) => onChange({[key]: e.target.value})}
    />
  );
  return (
    <fieldset className={`form-grid${locked ? ' locked' : ''}`} aria-label="Patient details" aria-busy={locked}>
      <Field label="First name">{text('firstName', 100)}</Field>
      <Field label="Last name">{text('lastName', 100)}</Field>
      <Field label="Date of birth">{text('dateOfBirth', 10, 'date')}</Field>
      <Field label="Sex">
        {(id) => (
          <select id={id} value={value.sex} tabIndex={locked ? -1 : undefined} onChange={(e) => onChange({sex: e.target.value})}>
            <option value="" disabled>Choose…</option>
            <option value="F">Female</option>
            <option value="M">Male</option>
            <option value="X">Another</option>
          </select>
        )}
      </Field>
      <Field label="Phone">{text('phone', 32, 'tel')}</Field>
      <Field label="Email">{text('email', 255, 'email')}</Field>
      <div className="wide"><Field label="Address">{text('address', 255)}</Field></div>
      <Field label="City">{text('city', 100)}</Field>
      <Field label="State">{text('state', 64)}</Field>
      <Field label="Postcode">{text('postcode', 16)}</Field>
    </fieldset>
  );
}
