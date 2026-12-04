// The Narrate tour: one patient followed from the console, through MySQL, Debezium, Kafka and
// Tableflow, to a DuckDB query. It is built on the shared guide module (./guide, a copy of
// libs/guide: never edit it here). The steps point at elements by `data-tour="..."`, which the
// components carry, and move the app with the same state setters a click uses. A step whose target
// is not on screen shows without a ring, so nothing here can throw for a missing element.
import type {GuideStep} from './guide';
import {SET_QUERY_EVENT} from './components/QueryPanel';
import type {ConsoleFlow} from './components/console/ConsolePanel';
import type {PageId, SideSection} from './components/SidePanel';

/** How the tour moves the app, and what it may ask of it. */
export interface TourControls {
  page: (page: PageId) => void;
  flow: (flow: ConsoleFlow) => void;
  side: (section: SideSection | null) => void;
  /** Whether setup has finished. It reads the latest state, so it is a function. */
  ready: () => boolean;
}

/** The longest the tour waits for setup, which takes a few minutes and can take twenty. */
const SETUP_WAIT_MS = 30 * 60 * 1000;
/** What a medical record number looks like, before one goes into SQL. */
const MRN = /^[A-Za-z0-9]{1,16}$/;

/**
 * patientQuery is the ready-made query the tour puts in the editor: the patient the person
 * registered and the appointment booked for them, in the Tableflow tables. It uses the ready-made
 * queries' `{patients}` and `{appointments}` placeholders. With no MRN (the person skipped
 * registering) it shows the most recent appointments instead, so it still returns rows.
 */
export function patientQuery(mrn: string): string {
  if (MRN.test(mrn)) {
    return `SELECT p.mrn, p.first_name, p.last_name, a.id AS appointment_id, a.scheduled_at, a.provider, a.status
FROM {patients} p
JOIN {appointments} a ON a.patient_id = p.id
WHERE p.mrn = '${mrn}'
ORDER BY a.scheduled_at;`;
  }
  return `SELECT p.mrn, p.first_name, p.last_name, a.id AS appointment_id, a.scheduled_at, a.provider, a.status
FROM {appointments} a
JOIN {patients} p ON p.id = a.patient_id
ORDER BY a.updated_at DESC
LIMIT 10;`;
}

/** pimsTour makes the steps of one run of the tour. Each run follows its own patient. */
export function pimsTour(c: TourControls): GuideStep[] {
  // The patient the person registers. Later steps follow them, and ask for them by MRN.
  let mrn = '';
  const forThePatient = (detail: unknown) => !mrn || (detail as {mrn?: string} | null)?.mrn === mrn;

  return [
    {
      id: 'welcome',
      title: 'PIMS, from MySQL to Iceberg',
      body:
        "A clinic's records live in MySQL. Debezium reads every change from MySQL's log and writes it to a Kafka topic in Confluent Cloud. " +
        'Tableflow turns each topic into an Iceberg table, and DuckDB queries those tables. ' +
        'This tour follows one patient along that path. It takes a few minutes, and you can skip any step.',
    },
    {
      id: 'setup',
      target: '[data-tour="status"]',
      waitFor: c.ready,
      waitTimeoutMs: SETUP_WAIT_MS,
      title: 'Setup builds the path once',
      body:
        'When the demo starts it waits for MySQL, Kafka Connect and DuckDB, installs the schema, registers the Debezium connector and writes one patient, ' +
        'one appointment and one visit, so that every topic has a schema. Then it enables Tableflow. ' +
        'This bar is its progress, and it takes a few minutes. Nothing is simulated yet. The tour goes on when setup is done, or press Next to go on now.',
    },
    {
      id: 'new-patient',
      before: () => { c.page('console'); c.flow('new-patient'); },
      target: '[data-tour="new-patient-flow"]',
      waitFor: '[data-tour="new-patient-flow"]',
      title: 'Register a patient',
      body:
        'The console writes to the same MySQL database the simulator uses. Press New patient and the form fills itself in with made-up details, ' +
        'then press Create patient. The row goes into MySQL, and Debezium is already reading it.',
      hint: 'Press New patient, then Create patient.',
      advanceOn: {
        event: 'patient-created',
        matches: (d) => { mrn = (d as {mrn?: string} | null)?.mrn ?? ''; return true; },
      },
    },
    {
      id: 'find-patient',
      before: () => { c.page('console'); c.flow('new-appointment'); },
      target: '[data-tour="mrn-search"]',
      waitFor: '[data-tour="mrn-search"]',
      title: 'Find them by MRN',
      body: 'Appointments belong to a patient, and a patient is found by medical record number. The MRN of the patient you just made is filled in.',
      hint: 'Press Find patient.',
      advanceOn: {event: 'patient-found', matches: forThePatient},
    },
    {
      id: 'new-appointment',
      target: '[data-tour="new-appointment-flow"]',
      waitFor: '[data-tour="new-appointment-flow"]',
      title: 'Book an appointment',
      body:
        'Press New appointment for a provider and a free slot, then Book appointment. That is a second table, appointments, ' +
        'with its own topic, linked to the patient by an id.',
      hint: 'Press New appointment, then Book appointment.',
      advanceOn: {event: 'appointment-created', matches: forThePatient},
    },
    {
      id: 'simulate',
      before: () => c.page('simulate'),
      target: '[data-tour="simulate-controls"]',
      waitFor: '[data-tour="simulate-controls"]',
      title: 'The simulator is off',
      body:
        'Nothing runs by itself. Press Start to make a busy clinic: patients register, book, check in and leave, at the rate you choose. ' +
        'Events reach MySQL within a second, and the Iceberg tables a few minutes later. A simulation costs money while it runs, so this tour does not start one. ' +
        'If a second person presses Start while one is running, their Start is ignored.',
    },
    {
      id: 'data-flow',
      before: () => { c.page('console'); c.side('flow'); },
      target: '[data-tour="drawer"]',
      waitFor: '[data-tour="drawer"]',
      placement: 'right',
      title: 'Data flow',
      body: 'The path your patient took: MySQL, the Debezium connector, Kafka topics with Avro schemas in Schema Registry, then Tableflow and the Iceberg tables. DuckDB reads them from the side.',
    },
    {
      id: 'metrics',
      before: () => c.side('metrics'),
      target: '[data-tour="drawer"]',
      waitFor: '[data-tour="drawer"]',
      placement: 'right',
      title: 'How fresh the tables are',
      body:
        "These charts are Tableflow's own freshness metrics for each table. They move only when Tableflow commits, and Confluent Cloud reports them about three minutes late, " +
        'so they stay empty for the first minutes after setup.',
    },
    {
      id: 'duckdb',
      before: () => {
        c.side(null);
        c.page('duckdb');
        // The editor takes SQL through this event: there is no API for it.
        window.dispatchEvent(new CustomEvent(SET_QUERY_EVENT, {detail: {sql: patientQuery(mrn)}}));
      },
      target: '[data-tour="query-editor"]',
      waitFor: '[data-tour="query-editor"]',
      title: 'Ask DuckDB for your patient',
      body:
        'A query for your patient and their appointment is in the editor. Press Run. ' +
        'Tableflow copies data into Iceberg in batches, so a row you wrote a moment ago is usually not there yet: it can take a few minutes. ' +
        'If it returns no rows, wait a little and press Run again.',
    },
    {
      id: 'resources',
      before: () => c.page('resources'),
      target: '[data-tour="resources-list"]',
      waitFor: '[data-tour="resources-list"]',
      title: 'Find it all in Confluent Cloud',
      body:
        'These are the environment, cluster, topics and Tableflow tables the demo made, each with a link into the Confluent Cloud console. ' +
        'Links marked Unverified have not been checked against a live console yet.',
    },
    {
      id: 'done',
      before: () => c.page('console'),
      title: 'That is the path',
      body: 'A row went from the console into MySQL, through Debezium and Kafka, and into an Iceberg table that DuckDB can query. Press Narrate to take the tour again.',
    },
  ];
}
