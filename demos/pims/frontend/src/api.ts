// Typed access to the Go backend and its events. The server under cmd/server
// answers calls over HTTP and pushes events over SSE; this module narrows both
// to the shapes the UI uses.

export type StepStatus = 'pending' | 'running' | 'done' | 'failed';

export interface Step {
  id: string;
  title: string;
  status: StepStatus;
  detail?: string;
  startedAt?: string;
  finishedAt?: string;
}

export interface SimStats {
  running: boolean;
  rate: number;
  events: number;
  byKind: Record<string, number>;
  conflicts: number;
  errors: number;
  lastError?: string;
  simulatedAt: string;
  patients: number;
  scheduled: number;
  inClinic: number;
}

export interface LogEntry {
  time: string;
  level: string;
  message: string;
  attrs: string;
}

/** Tableflow's reading of a freshness metric for one table, for the minute starting at `time`. */
export interface LatencySample {
  table: string;
  time: string;
  ms: number;
}

/**
 * Tableflow's two freshness metrics over the last 5 hours, oldest sample first.
 * A table Tableflow has not reported on yet has no samples.
 */
export interface LatencyResult {
  /** io.confluent.tableflow/event_freshness_latency_milliseconds */
  event: LatencySample[] | null;
  /** io.confluent.tableflow/processing_freshness_latency_milliseconds */
  processing: LatencySample[] | null;
  /** When PIMS last read the metrics; absent before the first poll. */
  observedAt?: string;
  /** Why the latest poll failed. The samples are those of the last good poll. */
  error?: string;
}

/** What the query window can reach: the Tableflow tables, once Tableflow is enabled. */
export interface QueryInfo {
  /** The DuckDB catalog the tables are attached as. */
  catalog?: string;
  /** The schema in `catalog` that holds the tables: the Kafka cluster id. */
  namespace?: string;
  tables?: string[];
}

/** The last result set of a query. Cells are DuckDB's own text, or null for NULL. */
export interface QueryResult {
  columns: string[];
  /** At most the first 1000 rows. */
  rows: (string | null)[][];
  /** How many rows the statement returned. */
  totalRows: number;
  elapsedMs: number;
}

/** What a person fills in to register or edit a patient. Every field is text, as a form holds it. */
export interface PatientInput {
  firstName: string;
  lastName: string;
  /** A date like 1980-01-31. */
  dateOfBirth: string;
  /** F, M or X. */
  sex: string;
  phone: string;
  email: string;
  address: string;
  city: string;
  state: string;
  postcode: string;
}

/** A registered patient. `id` is the database's, `mrn` the clinic's medical record number. */
export interface Patient extends PatientInput {
  id: number;
  mrn: string;
  createdAt: string;
  updatedAt: string;
}

/** A clinician who takes appointments; the department follows from the provider. */
export interface Provider {
  name: string;
  department: string;
  /** The practice (`practices.id`) the provider works at. */
  practiceId: number;
}

export type AppointmentStatus = 'SCHEDULED' | 'CHECKED_IN' | 'COMPLETED' | 'CANCELLED' | 'NO_SHOW';

/** What a person fills in to book or edit an appointment. */
export interface AppointmentInput {
  provider: string;
  /** A clinic time (UTC) like 2030-01-31T09:15, on a 15-minute slot. */
  scheduledAt: string;
  durationMinutes: number;
  reason: string;
  /** Read when updating: SCHEDULED keeps the appointment, CANCELLED cancels it. */
  status?: 'SCHEDULED' | 'CANCELLED';
}

export interface Appointment {
  id: number;
  patientId: number;
  provider: string;
  department: string;
  scheduledAt: string;
  durationMinutes: number;
  reason: string;
  status: AppointmentStatus;
  updatedAt: string;
}

/**
 * A Confluent Cloud object the demo made, and a link into the console for it. This is what
 * GET /api/resources returns (internal/server/consolelinks.go). Confluent does not document its
 * console addresses, so `verified` is false until someone has opened the pattern against a live
 * console; the Resources page says so beside each link that is not.
 */
export interface Resource {
  /** The heading it is listed under. */
  group: string;
  name: string;
  kind: 'environment' | 'kafka-cluster' | 'topic' | 'tableflow' | 'schema-registry';
  url: string;
  /** What the link opens. Where there is no link to the thing itself it says which nearby page opens instead. */
  description: string;
  verified: boolean;
}

/** What starting the simulator answers: `started` is false when it was already running, and the call changed nothing. */
export interface StartResult {
  started: boolean;
  running: boolean;
}

/**
 * Where the Initialise step is (server.State.Init, pipeline.InitState). It loads five years of
 * clinic history into MySQL, once, when a person presses Initialise. `stopped` and `failed` are
 * unfinished: pressing Initialise again carries on from the last month that was written.
 */
export interface InitState {
  status: 'not_started' | 'loading' | 'stopped' | 'failed' | 'done';
  /** Setup has finished (Debezium registered, Tableflow on), so the step may be started. */
  ready: boolean;
  /** `planning` while the history is counted, then `loading`. */
  phase?: 'planning' | 'loading';
  rows: number;
  total: number;
  month: number;
  months: number;
  /** Time spent loading over every run of it; it grows while one runs. */
  elapsedMs: number;
  /** First and last day of the history, like 2021-12-05, once known. */
  from?: string;
  to?: string;
  /** A fixed sentence for a stopped or failed load. */
  message?: string;
}

/**
 * Where the "Normal day?" scenario is (server.State.Scenario, pipeline.ScenarioState). There is one
 * scenario per instance, not one per viewer: everybody sees the same run, and a start while one plays
 * is answered 409 with `already running`. Times are the scenario's clock (UTC), never the wall clock,
 * except `serverTime` and `startedAt`, which are wall time: a page can carry `clock` on between events as
 * `clock + (now - serverTime) * speed` minutes.
 */
export interface ScenarioState {
  status: 'idle' | 'running' | 'stopped' | 'finished' | 'failed';
  running: boolean;
  /** Start Tuesday would be accepted now; when not, `reason` says why in a sentence. */
  available: boolean;
  reason?: string;
  /** The Tuesday played, like 2026-12-08 (empty while idle). */
  day: string;
  /** The scenario's clock, from 07:30 on `day`; it stops where a run ended. */
  clock: string;
  /** Scenario minutes per minute of wall time. */
  speed: number;
  /** The failure toggle, and whether it is locked (the clock has reached 08:00). */
  fail: boolean;
  locked: boolean;
  /** 08:00 on `day`, when the demo practice's same-day reminders would go out. */
  failAt?: string;
  startedAt?: string;
  serverTime: string;
  appointments: number;
  demoAppointments: number;
  reminders: number;
  confirmations: number;
  suppressed: number;
  conflicts: number;
  errors: number;
  checkEverySeconds: number;
  /** A fixed sentence for a run that failed. */
  message?: string;
}

export interface AnomalyBlock {
  start: string;
  appointments: number;
  confirmed: number;
  rate: number;
  /** Median rate of the same half hour over the prior weeks, as of the same time of day; null if too few. */
  baseline: number | null;
  baselineDays: number;
  upcoming: boolean;
  watched: boolean;
  flagged: boolean;
}

export interface AtRiskPatient {
  name: string;
  phone: string;
  scheduledAt: string;
  provider: string;
}

export interface AnomalyAlert {
  rate: number;
  baseline: number;
  blocks: string[];
  appointments: number;
  confirmed: number;
  unconfirmed: number;
  /** How many more than a normal day would have. */
  excess: number;
  /** "Confirmation rate 32% vs 78% normal; 19 patients at risk for the 9:00 and 9:30 blocks" */
  message: string;
  patients: AtRiskPatient[];
  truncated?: boolean;
}

export interface AnomalyPractice {
  id: number;
  name: string;
  appointments: number;
  confirmed: number;
  rate: number | null;
  baseline: number | null;
  flagged: boolean;
  blocks: AnomalyBlock[];
  alert: AnomalyAlert | null;
}

/** One check (anomaly.Report), from `POST /api/anomaly/check`, `AppState.anomaly` or the `anomaly:result` event. */
export interface AnomalyReport {
  /** `waiting`: today's rows are not in the tables yet. `error`: the check could not run, `message` says so. */
  status: 'ok' | 'waiting' | 'error';
  message?: string;
  /** Wall time of the check; the scenario's clock then; and the clock the data is read as of. */
  checkedAt: string;
  clock: string;
  asOf: string;
  lagMinutes: number;
  /** About Tableflow's commit lag and what time the check reads as of. */
  freshness: string;
  day: string;
  threshold: number;
  minBlock: number;
  baselineWeeks: number;
  horizonMinutes: number;
  practices: AnomalyPractice[];
  flagged: number;
  failureBeganAt?: string;
  sinceFailureMinutes?: number;
  contrast: {
    liveFlaggedAt: string | null;
    liveAsOf: string | null;
    hourlyNextAt: string;
    hourlyFlaggedAt: string | null;
    gapMinutes: number | null;
  };
  /** The check's SQL with {appointments}, {patients} and {practices} for the tables: for `pims:set-query`. */
  sql: string;
  elapsedMs: number;
}

export interface AppState {
  awsRegion: string;
  /**
   * Launchpad runs the demo's life, so setup starts by itself and nothing here tears it down. Setup
   * runs no simulation: nothing but a person starts one.
   */
  busy: '' | 'setup';
  lastError: string;
  steps: Step[];
  sim: SimStats;
  logs: LogEntry[] | null;
  latency: LatencyResult;
  limits: {minRate: number; maxRate: number; defaultRate: number};
  query: QueryInfo;
  init: InitState;
  /** Who the console can book appointments with. */
  providers: Provider[];
  scenario: ScenarioState;
  /** The latest check of the scenario, null before the first. */
  anomaly: AnomalyReport | null;
}

async function http<T>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(path, {
    method,
    credentials: 'same-origin',
    headers: {'X-PIMS': '1', ...(body === undefined ? {} : {'Content-Type': 'application/json'})},
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  let data: unknown = null;
  try {
    data = await res.json();
  } catch {
    // Reported by status below.
  }
  if (!res.ok) {
    throw new Error((data as {error?: string} | null)?.error ?? `The request failed (${res.status})`);
  }
  return data as T;
}

export const api = {
  getState: () => http<AppState>('GET', '/api/state'),
  setup: async () => { await http('POST', '/api/setup'); },
  /** Starts the simulator. A start that loses to one already running is answered 200 with `started: false`. */
  startSimulation: (rate: number) => http<StartResult>('POST', '/api/simulation/start', {rate}),
  setRate: async (rate: number) => { await http('POST', '/api/simulation/rate', {rate}); },
  stopSimulation: async () => { await http('POST', '/api/simulation/stop'); },
  /** Starts loading the history, once. Answers 409 with a sentence if it was already loaded or is loading. */
  initialise: () => http<InitState>('POST', '/api/init'),
  /** Starts the scenario, for everyone. A start while one plays is answered 409 `already running`. */
  startScenario: (fail: boolean, speed?: number) => http<ScenarioState>('POST', '/api/scenario/start', speed === undefined ? {fail} : {fail, speed}),
  /** Turns the failure at 08:00 on or off, until 08:00 on the scenario's clock (409 after). */
  setScenarioFail: (fail: boolean) => http<ScenarioState>('POST', '/api/scenario/fail', {fail}),
  /** The one stop: it ends the scenario and the simulator for everyone. */
  stopScenario: async () => { await http('POST', '/api/scenario/stop'); },
  /** The cached check if it is under 5 seconds old, else a fresh one. 409 when no scenario plays. */
  checkAnomaly: () => http<AnomalyReport>('POST', '/api/anomaly/check'),
  runQuery: (sql: string) => http<QueryResult>('POST', '/api/query', {sql}),
  resources: () => http<Resource[]>('GET', '/api/resources'),
};

const patientPath = (mrn: string) => `/api/console/patients/${encodeURIComponent(mrn.trim())}`;

/**
 * The console's calls: patients and appointments in the clinic's database. The
 * fake* calls make up what the forms are filled with; nothing is saved by them.
 */
export const clinic = {
  fakePatient: () => http<PatientInput>('GET', '/api/console/fake/patient'),
  createPatient: (p: PatientInput) => http<Patient>('POST', '/api/console/patients', p),
  findPatient: (mrn: string) => http<Patient>('GET', patientPath(mrn)),
  updatePatient: (mrn: string, p: PatientInput) => http<Patient>('PUT', patientPath(mrn), p),
  appointments: (mrn: string) => http<Appointment[]>('GET', `${patientPath(mrn)}/appointments`),
  fakeAppointment: (mrn: string) => http<AppointmentInput>('GET', `${patientPath(mrn)}/fake-appointment`),
  bookAppointment: (mrn: string, a: AppointmentInput) => http<Appointment>('POST', `${patientPath(mrn)}/appointments`, a),
  updateAppointment: (id: number, a: AppointmentInput) => http<Appointment>('PUT', `/api/console/appointments/${id}`, a),
};

// One event stream serves every listener. The browser reconnects by itself, and
// whatever was sent in between is gone, so a reconnect makes the UI reload its state.
let stream: EventSource | null = null;
const reconnectListeners = new Set<() => void>();

function webStream(): EventSource {
  if (!stream) {
    stream = new EventSource('/api/events');
    let opened = false;
    stream.onopen = () => {
      if (opened) reconnectListeners.forEach((fn) => fn());
      opened = true;
    };
  }
  return stream;
}

function subscribe<T>(name: string, fn: (v: T) => void): () => void {
  const src = webStream();
  const listener = (e: Event) => fn(JSON.parse((e as MessageEvent<string>).data) as T);
  src.addEventListener(name, listener);
  return () => src.removeEventListener(name, listener);
}

export const events = {
  onLog: (fn: (e: LogEntry) => void) => subscribe('log', fn),
  onStep: (fn: (s: Step) => void) => subscribe('step', fn),
  onLatency: (fn: (r: LatencyResult) => void) => subscribe('latency', fn),
  onSim: (fn: (s: SimStats) => void) => subscribe('sim', fn),
  /** The load's progress, its end and its failure or stop each carry the whole state. */
  onInit: (fn: (s: InitState) => void) => {
    const offs = ['init:progress', 'init:done', 'init:failed'].map((name) => subscribe(name, fn));
    return () => offs.forEach((off) => off());
  },
  /** The scenario's state: on every change, and once a second while it plays. */
  onScenario: (fn: (s: ScenarioState) => void) => subscribe('scenario', fn),
  /** The server's check loop and every "Check now" push their result here. */
  onAnomaly: (fn: (r: AnomalyReport) => void) => subscribe('anomaly:result', fn),
  onSetupDone: (fn: (r: {error: string}) => void) => subscribe('setup:done', fn),
  /** Called when the event stream reconnects after a break. */
  onReconnect: (fn: () => void) => {
    reconnectListeners.add(fn);
    return () => { reconnectListeners.delete(fn); };
  },
};

/** errorText turns a rejected call into a readable message. */
export function errorText(err: unknown): string {
  if (typeof err === 'string') return err;
  if (err instanceof Error) return err.message;
  return JSON.stringify(err);
}
