import {useEffect, useRef, useState} from 'react';
import {api, errorText, InitState} from '../api';
import {Notice} from './Notice';

interface Props {
  init: InitState;
  /** The simulator is running: the history is not loaded beside it. */
  simRunning: boolean;
}

/** A duration as people read it: 45 s, 3 min 05 s, 1 h 02 min. */
export function duration(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s} s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m} min ${String(s % 60).padStart(2, '0')} s`;
  return `${Math.floor(m / 60)} h ${String(m % 60).padStart(2, '0')} min`;
}

/** A day like 2021-12-05 as 5 Dec 2021, in UTC so the day does not move with the viewer. */
function day(d?: string): string {
  if (!d) return '';
  return new Date(`${d}T00:00:00Z`).toLocaleDateString(undefined, {day: 'numeric', month: 'short', year: 'numeric', timeZone: 'UTC'});
}

/**
 * Elapsed time that keeps counting between the server's updates while the load runs. The server
 * sends the time spent so far with each update; this adds what has passed since it arrived.
 */
function useElapsed(init: InitState): number {
  const arrived = useRef(Date.now());
  const [, tick] = useState(0);
  useEffect(() => { arrived.current = Date.now(); }, [init.elapsedMs, init.rows, init.status]);
  useEffect(() => {
    if (init.status !== 'loading') return;
    const t = setInterval(() => tick((n) => n + 1), 1000);
    return () => clearInterval(t);
  }, [init.status]);
  return init.elapsedMs + (init.status === 'loading' ? Date.now() - arrived.current : 0);
}

/**
 * InitPanel is the Initialise step: it loads five years of the clinic's history into MySQL, once,
 * so the demo has a past to compare today with. An administrator presses it after setup, then
 * publishes the demo in Launchpad. Nothing starts it but that press: setup, a restart and loading the
 * page leave it alone. The server decides whether a press is allowed, so a second press, from
 * another tab or person, is answered with a sentence and changes nothing.
 */
export function InitPanel({init, simRunning}: Props) {
  const [error, setError] = useState('');
  const [pressing, setPressing] = useState(false);
  const elapsed = useElapsed(init);

  // The same stop as the Stop button of the simulator and Launchpad's control hook: it stops the load too.
  async function stop() {
    setError('');
    try {
      await api.stopSimulation();
    } catch (err) {
      setError(errorText(err));
    }
  }

  async function press() {
    setError('');
    setPressing(true);
    try {
      await api.initialise();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setPressing(false);
    }
  }

  const loading = init.status === 'loading';
  const unfinished = init.status === 'stopped' || init.status === 'failed';
  const pct = init.total > 0 ? Math.min(100, Math.floor((init.rows / init.total) * 100)) : 0;
  const tone = {not_started: '', loading: 'busy', stopped: 'warn', failed: 'danger', done: 'ok'}[init.status];
  const label = {not_started: 'Not initialised', loading: 'Loading', stopped: 'Stopped', failed: 'Failed', done: 'Initialised'}[init.status];

  return (
    <section className="pane init" aria-labelledby="init-title" data-tour="init-panel">
      <div className="panel-head">
        <h2 id="init-title">Initialise</h2>
        <span className={`pill ${tone}`}>{label}</span>
      </div>

      <p className="muted small">
        Loads five years of the clinic&apos;s past into MySQL: about 25,000 patients and 1.3 million appointments and visits across eight
        practices, ending the day before the simulator&apos;s clock starts. Debezium and Tableflow carry it to the Iceberg tables like any other data.
        It is done once for the whole demo.
      </p>
      <p className="muted small">
        <b>Nothing loads until you press Initialise.</b> Setup does not do it, and neither does opening this page. A second press, from
        another tab or by someone else, is refused. If the load stops, press Initialise again and it carries on from the last month it wrote.
      </p>

      {init.status === 'not_started' && (
        <div className="row">
          <button className="primary" disabled={!init.ready || simRunning || pressing} onClick={press}>Initialise</button>
          {!init.ready && <span className="small faint">Available once setup has finished.</span>}
          {init.ready && simRunning && <span className="small faint">Stop the simulation first: the two do not run together.</span>}
        </div>
      )}

      {unfinished && (
        <>
          <Notice tone={init.status === 'failed' ? 'danger' : 'warn'} alert={init.status === 'failed'}>
            {init.message || 'The load did not finish.'}
          </Notice>
          <div className="row">
            <button className="primary" disabled={simRunning || pressing} onClick={press}>Initialise</button>
            <span className="small faint">
              {init.rows > 0 ? `${init.rows.toLocaleString()} rows are written (${init.month} months). ` : ''}It carries on from there.
            </span>
          </div>
        </>
      )}

      {loading && (
        <>
          <div className="init-meter" role="progressbar" aria-label="History loaded" aria-valuemin={0} aria-valuemax={100} aria-valuenow={pct}>
            <i style={{width: `${pct}%`}}/>
          </div>
          <div className="kpis">
            <Kpi label="Phase" value={init.phase === 'planning' ? 'Planning' : 'Writing to MySQL'} sub={init.phase === 'planning' ? 'counting the rows' : `${pct}% done`} text/>
            <Kpi label="Rows" value={init.rows.toLocaleString()} sub={init.total > 0 ? `of ${init.total.toLocaleString()}` : 'counting'}/>
            <Kpi label="Month" value={init.months > 0 ? `${init.month} of ${init.months}` : '—'} sub="written to MySQL" text/>
            <Kpi label="Elapsed" value={duration(elapsed)} sub="since you pressed" text/>
          </div>
          <div className="row">
            <button onClick={stop}>Stop</button>
            <span className="small faint">Stopping keeps what is written. Initialise carries on from the last month.</span>
          </div>
          <Notice>
            Writing to MySQL is the quick part. Debezium and Tableflow then work through the same rows, which takes longer (several minutes, more
            while Confluent Cloud is busy). Tables in DuckDB fill up as they go, and their freshness shows in Metrics.
          </Notice>
        </>
      )}

      {init.status === 'done' && (
        <>
          <Notice tone="ok" title="The history is loaded.">
            {init.rows.toLocaleString()} rows
            {init.from && init.to ? <>, {day(init.from)} to {day(init.to)}</> : null}
            , written to MySQL in {duration(init.elapsedMs)}.
          </Notice>
          <p className="muted small">
            That time is MySQL&apos;s. Debezium and Tableflow need longer to bring the same rows to the Iceberg tables, so a query in DuckDB may
            show part of the history for a while; the charts under Metrics show how far behind they are. When the tables have caught up, publish
            the demo in Launchpad so members can open it.
          </p>
        </>
      )}

      {error && <p className="small text-danger" role="alert">{error}</p>}
    </section>
  );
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
