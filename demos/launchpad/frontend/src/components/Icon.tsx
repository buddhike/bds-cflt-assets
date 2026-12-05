const PATHS = {
  info: <><circle cx="8" cy="8" r="6.5" /><path d="M8 7.2v4M8 4.9v.1" /></>,
  warn: <><path d="M8 2.2 14.6 13.6H1.4z" /><path d="M8 6.6v3.2M8 11.7v.1" /></>,
  error: <><circle cx="8" cy="8" r="6.5" /><path d="M5.8 5.8l4.4 4.4M10.2 5.8l-4.4 4.4" /></>,
  check: <><circle cx="8" cy="8" r="6.5" /><path d="M5.2 8.2l2 2 3.6-4" /></>,
  external: <path d="M9 3h4v4M13 3 7.5 8.5M6.5 4H3.5v8.5H12V9.5" />,
  play: <path d="M5 3.2v9.6L12.8 8z" />,
  eye: <><path d="M1.5 8S4 3.5 8 3.5 14.5 8 14.5 8 12 12.5 8 12.5 1.5 8 1.5 8z" /><circle cx="8" cy="8" r="2" /></>,
  'eye-off': <><path d="M2.5 2.5l11 11M6.4 4a6.5 6.5 0 0 1 1.6-.5c4 0 6.5 4.5 6.5 4.5a11 11 0 0 1-2 2.4M9.6 12a6.5 6.5 0 0 1-1.6.5C4 12.5 1.5 8 1.5 8a11 11 0 0 1 2-2.4M6.6 6.6a2 2 0 0 0 2.8 2.8" /></>,
  stop: <rect x="3.5" y="3.5" width="9" height="9" rx="1.2" />,
  refresh: <><path d="M13.2 9.8A5.5 5.5 0 1 1 11.9 4.1L14 6.2" /><path d="M14 2.7v3.5h-3.5" /></>,
  trash: <path d="M2.5 4.5h11M6 4.5V3h4v1.5M4 4.5l.6 8.5h6.8l.6-8.5M6.8 7v3.5M9.2 7v3.5" />,
  terminal: <><rect x="1.75" y="2.75" width="12.5" height="10.5" rx="1.5" /><path d="M4.5 6l2.3 2-2.3 2M8.5 10.5h3" /></>,
  key: <><circle cx="5" cy="10.5" r="2.7" /><path d="M7 8.6 13.5 2.2M11.2 4.5l1.8 1.8M9.4 6.3l1.3 1.3" /></>,
  'user-check': <><circle cx="6" cy="5" r="2.5" /><path d="M1.8 13.5c0-2.5 1.9-4 4.2-4s4.2 1.5 4.2 4M10.3 7.6l1.6 1.6 2.9-3" /></>,
  x: <path d="M4 4l8 8M12 4l-8 8" />,
  plus: <path d="M8 3v10M3 8h10" />,
  help: <><circle cx="8" cy="8" r="6.5" /><path d="M6.2 6.3a1.9 1.9 0 1 1 2.7 1.7c-.6.3-.9.7-.9 1.4M8 11.6v.1" /></>,
  inbox: <path d="M2 9l1.8-5.5h8.4L14 9v3.5H2zM2 9h3.5l.8 1.5h3.4L10.5 9H14" />,
  list: <path d="M5.5 4h8M5.5 8h8M5.5 12h8M2.5 4v.1M2.5 8v.1M2.5 12v.1" />,
};

export type IconName = keyof typeof PATHS;

/** A 16px icon from the design system: 1.5px stroke, in the colour of the text around it. */
export function Icon({name}: {name: IconName}) {
  return <svg className="icon" viewBox="0 0 16 16" width="16" height="16" aria-hidden="true" focusable="false">{PATHS[name]}</svg>;
}
