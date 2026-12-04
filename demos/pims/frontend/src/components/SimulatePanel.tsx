import {useEffect, useState} from 'react';
import {api, AppState, errorText, SimStats} from '../api';
import {Notice} from './Notice';

const KIND_LABELS: Record<string, string> = {
  register_patient: 'Registrations',
  update_patient: 'Contact updates',
  book_appointment: 'Bookings',
  cancel_appointment: 'Cancellations',
  check_in: 'Check-ins',
  walk_in: 'Walk-ins',
  no_show: 'No-shows',
  complete_visit: 'Completed visits',
};

// The slider is logarithmic so both 0.5/s and 150/s are easy to pick.
const STEPS = 1000;
function toRate(v: number, min: number, max: number) {
  return min * Math.pow(max / min, v / STEPS);
}
function toSlider(rate: number, min: number, max: number) {
  return Math.round((Math.log(rate / min) / Math.log(max / min)) * STEPS);
}
function round(rate: number) {
  return rate < 10 ? Math.round(rate * 10) / 10 : Math.round(rate);
}

interface Props {
  sim: SimStats;
  limits: AppState['limits'];
  /** The clinic's database exists, so the simulator can write to it. */
  ready: boolean;
}

function Kpi({label, value, sub, text}: {label: string; value: string; sub: string; text?: boolean}) {
  return (
    <div className="kpi">
      <span className="kpi-label">{label}</span>
      <span className={text ? 'kpi-value kpi-text' : 'kpi-value'}>{value}</span>
      <span className="kpi-sub">{sub}</span>
    </div>
  );
}

/**
 * SimulatePanel starts and stops the simulator and sets its rate. Nothing starts the
 * simulator but a person: setup runs none, and a restart leaves it off. Once it has run,
 * the panel also shows its counts, which outlive a stop.
 */
export function SimulatePanel({sim, limits, ready}: Props) {
  const [rate, setRate] = useState(sim.rate || limits.defaultRate);
  const [error, setError] = useState('');
  const [note, setNote] = useState('');
  const [editing, setEditing] = useState(false);

  // Follow the backend's rate unless the operator is dragging the slider.
  useEffect(() => {
    if (!editing && sim.rate) setRate(sim.rate);
  }, [sim.rate, editing]);

  async function call(fn: () => Promise<unknown>) {
    setError('');
    setNote('');
    try {
      await fn();
    } catch (err) {
      setError(errorText(err));
    }
  }

  // The server starts one simulation. A start that arrives while one runs, from another tab or
  // another person, is ignored, rate and all, and says so.
  async function start() {
    await call(async () => {
      const res = await api.startSimulation(rate);
      if (!res.started) setNote('A simulation was already running, started from another tab or by someone else, so this start was ignored and its rate was not applied.');
    });
  }

  function commitRate(r: number) {
    setEditing(false);
    const clamped = Math.min(limits.maxRate, Math.max(limits.minRate, r));
    setRate(clamped);
    call(() => api.setRate(clamped));
  }

  const simulated = sim.simulatedAt && !sim.simulatedAt.startsWith('0001')
    ? new Date(sim.simulatedAt).toLocaleString(undefined, {weekday: 'short', day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit', timeZone: 'UTC'})
    : '—';
  // The counts outlive a stop, so they stay until there is nothing to count.
  const showStats = sim.running || sim.events > 0;

  return (
    <section className="pane simulate" aria-labelledby="sim-title">
      <div className="panel-head">
        <h2 id="sim-title">Simulator</h2>
        <span className={`pill ${sim.running ? 'ok' : ''}`}>{sim.running ? 'Running' : 'Stopped'}</span>
      </div>

      <p className="muted small">
        Plays a busy outpatient clinic: patients register, book, cancel, turn up, miss appointments, walk in and are
        discharged. Its events go to MySQL and on to Tableflow, beside what you save in the console.
      </p>
      <p className="muted small">
        <b>Nothing runs until you press Start.</b> Setup writes one patient, one appointment and one visit and no more, and a restart
        leaves the simulator off. After Start, events reach MySQL within a second. They reach the Iceberg tables you query in DuckDB
        a few minutes later, once Tableflow has committed them. If someone else starts it first, your Start is ignored.
      </p>

      <div className="row sim-controls" data-tour="simulate-controls">
        <div className="rate">
          <label htmlFor="rate">Events per second</label>
          <input
            id="rate"
            type="range"
            min={0}
            max={STEPS}
            value={toSlider(rate, limits.minRate, limits.maxRate)}
            disabled={!ready}
            onChange={(e) => { setEditing(true); setRate(round(toRate(+e.target.value, limits.minRate, limits.maxRate))); }}
            onPointerUp={() => commitRate(rate)}
            onKeyUp={() => commitRate(rate)}
          />
          <input
            className="rate-number"
            type="number"
            min={limits.minRate}
            max={limits.maxRate}
            step="0.1"
            value={rate}
            disabled={!ready}
            onFocus={() => setEditing(true)}
            onChange={(e) => setRate(+e.target.value)}
            onBlur={() => commitRate(rate)}
            onKeyDown={(e) => e.key === 'Enter' && commitRate(rate)}
            aria-label="Events per second"
          />
        </div>
        {sim.running
          ? <button onClick={() => call(api.stopSimulation)}>Stop</button>
          : <button className="primary" disabled={!ready} onClick={start}>Start</button>}
        {!ready && <span className="small faint">Available once setup has installed the schema.</span>}
      </div>

      {error && <p className="small text-danger" role="alert">{error}</p>}
      {note && <Notice>{note}</Notice>}
      {sim.lastError && <p className="small text-danger">Last error: {sim.lastError}</p>}

      {showStats ? (
        <>
          <div className="kpis">
            <Kpi label="Clinic clock (UTC)" value={simulated} sub="simulated time" text/>
            <Kpi label="Events" value={sim.events.toLocaleString()} sub="since the last start"/>
            <Kpi label="Patients" value={sim.patients.toLocaleString()} sub="known to the simulator"/>
            <Kpi label="Upcoming" value={sim.scheduled.toLocaleString()} sub="scheduled appointments"/>
            <Kpi label="In clinic" value={sim.inClinic.toLocaleString()} sub="open visits"/>
            <Kpi label="Conflicts / errors" value={`${sim.conflicts} / ${sim.errors}`} sub="collisions / failed writes"/>
          </div>
          <h3 className="small-head">Events by kind</h3>
          <div className="table-box">
            <table className="data">
              <thead><tr><th>Kind</th><th className="r">Events</th></tr></thead>
              <tbody>
                {Object.entries(KIND_LABELS).map(([k, label]) => (
                  <tr key={k}><td>{label}</td><td className="r">{(sim.byKind?.[k] ?? 0).toLocaleString()}</td></tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      ) : (
        <p className="small faint">Nothing simulated yet. Start the simulator and its counts appear here.</p>
      )}
    </section>
  );
}
