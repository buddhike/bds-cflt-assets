import {ReactNode, useId} from 'react';

interface Props {
  label: string;
  /** Rendered with the id the label points at. */
  children: (id: string) => ReactNode;
  hint?: string;
}

/** Field is a label above a control, as the design system lays a form out. */
export function Field({label, children, hint}: Props) {
  const id = useId();
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      {children(id)}
      {hint && <span className="hint">{hint}</span>}
    </div>
  );
}
