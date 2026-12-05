import {useEffect, useRef, useState} from 'react';
import {AnomalyReport, api, errorText, ScenarioState} from '../api';
import {carriedClock, clockText, dayText, timeText} from '../scenarioTime';
import {SET_QUERY_EVENT} from './QueryPanel';
import {AlertCard, BlocksChart, ContrastLane, practiceOf} from './AnomalyReportView';
import {Notice} from './Notice';

interface Props {
  scenario: ScenarioState;
  /** The latest check, null before the first. */
  report: AnomalyReport | null;
  /** A state the server answered a press with: it is the newest one there is. */
  onScenario: (s: ScenarioState) => void;
  /** A check's report, from a press of Check now. */
  onReport: (r: AnomalyReport) => void;
  /** Open the DuckDB page, which has the check's SQL in its editor. */
  onShowQuery: () => void;
  /** Read the state again, for a press that was answered "already running" (the run is everybody's). */
  onRefresh: () => void;
}

/**
 * useClock is the scenario clock, carried on between the server's updates. The server sends its clock
 * with each `scenario` event, once a second while it plays; this adds what has passed since the update
 * arrived, at the scenario's speed, so the clock moves smoothly and a missed event does not stop it.
 */
function useClock(s: ScenarioState): number | null {
  const arrived = useRef(Date.now());
  const [, tick] = useState(0);
  useEffect(() => { arrived.current = Date.now(); }, [s.clock, s.serverTime, s.speed, s.status]);
  useEffect(() => {
    if (!s.running) return;
    const t = setInterval(() => tick((n) => n + 1), 1000);
    return () => clearInterval(t);
  }, [s.running]);
  return carriedClock(s, arrived.current, Date.now());
}

const PILL: Record<ScenarioState['status'], {tone: string; label: string}> = {
  idle: {tone: '', label: 'Not started'},
  running: {tone: 'ok', label: 'Running'},
  stopped: {tone: 'warn', label: 'Stopped'},
  finished: {tone: '', label: 'Day finished'},
  failed: {tone: 'danger', label: 'Failed'},
};

/**
 * AnomalyPanel is the "Normal day?" page. It only reads the scenario: one run is the instance's, the
 * same for every viewer, and nothing starts it but the press of Start Tuesday. Opening or reloading the
 * page shows whatever the server is doing (from /api/state and the `scenario` event) and starts nothing.
 */
export function AnomalyPanel({scenario, report, onScenario, onReport, onShowQuery, onRefresh}: Props) {
  const running = scenario.running;
  // The choice before a start. Once a run plays, the toggle shows the run's own (and others can change it).
  const [wantFail, setWantFail] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [note, setNote] = useState('');
  const clock = useClock(scenario);

  const fail = running ? scenario.fail : wantFail;
  const locked = running && scenario.locked;
  const pill = PILL[scenario.status];

  async function start() {
    setError('');
    setNote('');
    setBusy(true);
    try {
      onScenario(await api.startScenario(wantFail));
    } catch (err) {
      const text = errorText(err);
      // Someone else's press won: that run is everybody's, so show it and say so.
      if (/already running/i.test(text)) {
        setNote('A scenario was already running, started from another tab or by someone else. This page now shows that run, and your choice was not applied.');
        onRefresh();
      } else {
        setError(text);
      }
    } finally {
      setBusy(false);
    }
  }

  async function stop() {
    setError('');
    setBusy(true);
    try {
      await api.stopScenario();
      onRefresh();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function toggle(next: boolean) {
    setError('');
    if (!running) {
      setWantFail(next);
      return;
    }
    try {
      onScenario(await api.setScenarioFail(next));
    } catch (err) {
      setError(errorText(err));
      onRefresh();
    }
  }

  const reason = scenario.available ? '' : scenario.reason || 'Start Tuesday is not available now.';

  return (
    <section className="pane anomaly" aria-labelledby="anomaly-title" data-tour="anomaly-panel">
      <div className="panel-head">
        <h2 id="anomaly-title">Normal day?</h2>
        <span className={`pill ${pill.tone}`}>{pill.label}</span>
      </div>

      <p className="muted small">
        Plays one Tuesday of the clinic group on a clock of its own, and compares that Tuesday&apos;s appointment confirmation rate with
        the same weekday&apos;s history, every few seconds, by one SQL query over the Iceberg tables. On a normal Tuesday the rate climbs
        after the 08:00 reminder batch. If the reminder service fails at 08:00, it does not, and the page finds it.
      </p>
      <p className="muted small">
        <b>Nothing plays until you press Start Tuesday.</b> Opening or reloading this page only shows the run, if there is one. There is
        one run for the whole demo, and everyone sees the same one.
      </p>

      <div className="row anomaly-controls" data-tour="anomaly-controls">
        <label className="anomaly-toggle">
          <input
            type="checkbox"
            checked={fail}
            aria-describedby="anomaly-hint"
            disabled={locked || (!running && busy)}
            onChange={(e) => toggle(e.target.checked)}
          />
          The reminder service fails at 08:00
        </label>
        {!running && <button className="primary" disabled={!scenario.available || busy} onClick={start}>Start Tuesday</button>}
        {running && <button disabled={busy} onClick={stop}>Stop</button>}
      </div>
      <p className="small faint anomaly-hint" id="anomaly-hint">
        {locked
          ? 'The clock has passed 08:00, so the choice is locked.'
          : running
            ? `You can change this until the clock reaches 08:00.`
            : 'You can change this until the clock reaches 08:00, also after the start.'}
        {!running && reason && <> <b>Not available:</b> {reason}</>}
      </p>

      {note && <Notice>{note}</Notice>}
      {error && <p className="small text-danger" role="alert">{error}</p>}
      {scenario.status === 'failed' && <Notice tone="danger" alert>{scenario.message || 'The scenario stopped because the database kept refusing its writes.'}</Notice>}
      {scenario.status === 'stopped' && <Notice tone="warn">The scenario was stopped. Start Tuesday plays the next Tuesday.</Notice>}

      <div className="kpis" data-tour="anomaly-clock">
        <Kpi label="Scenario clock" value={scenario.day ? clockText(clock) : '—'} sub={scenario.day ? `${dayText(scenario.day)}, UTC` : 'starts at 07:30'} />
        <Kpi label="Speed" value={scenario.day ? `${scenario.speed}×` : '—'} sub={scenario.day ? 'scenario minutes per minute' : 'six times real time'} />
        <Kpi label="Reminders" value={scenario.day ? String(scenario.reminders) : '—'} sub="sent on the 08:00 batch" />
        <Kpi label="Confirmations" value={scenario.day ? String(scenario.confirmations) : '—'} sub={scenario.suppressed > 0 ? `${scenario.suppressed} held back by the failure` : 'after the batch'} />
      </div>

      <CheckBar scenario={scenario} report={report} onReport={onReport} onShowQuery={onShowQuery}/>
      <Findings scenario={scenario} report={report}/>
    </section>
  );
}

/**
 * CheckBar is the check's own controls: press it now rather than wait for the server's loop, and see its
 * SQL. A press returns the cached result if it is a few seconds old, and any number of viewers make one
 * query, so it is safe to press.
 */
function CheckBar({scenario, report, onReport, onShowQuery}: {
  scenario: ScenarioState;
  report: AnomalyReport | null;
  onReport: (r: AnomalyReport) => void;
  onShowQuery: () => void;
}) {
  const [checking, setChecking] = useState(false);
  const [error, setError] = useState('');

  async function check() {
    setError('');
    setChecking(true);
    try {
      onReport(await api.checkAnomaly());
    } catch (err) {
      const text = errorText(err);
      // A query of the DuckDB page holds the one slot: the server's loop will check again by itself.
      const sentence = text.charAt(0).toUpperCase() + text.slice(1);
      setError(/already running/i.test(text) ? `${sentence}. The check goes on by itself in a few seconds, or press Check now again.` : sentence);
    } finally {
      setChecking(false);
    }
  }

  // The SQL has {appointments} and the like in place of the tables: the DuckDB page names them.
  function showQuery() {
    if (!report?.sql) return;
    window.dispatchEvent(new CustomEvent(SET_QUERY_EVENT, {detail: {sql: report.sql}}));
    onShowQuery();
  }

  return (
    <div className="stack anomaly-check">
      <div className="row">
        <button disabled={!scenario.running || checking} onClick={check} aria-busy={checking}>{checking ? 'Checking…' : 'Check now'}</button>
        <button disabled={!report?.sql} onClick={showQuery}>Show the query</button>
        <span className="small faint">
          {scenario.running
            ? `The check also runs by itself, about every ${scenario.checkEverySeconds || 20} seconds. It is one query for everyone.`
            : 'Check now works while the scenario runs.'}
          {!report?.sql && ' The query shows after the first check.'}
        </span>
      </div>
      {error && <p className="small text-danger" role="alert">{error}</p>}
      {report && report.status !== 'error' && (
        <p className="small faint">
          Last check at {timeText(report.clock)} on the scenario clock, reading the tables as of {timeText(report.asOf)}; the query took {(report.elapsedMs / 1000).toFixed(1)} s.
        </p>
      )}
    </div>
  );
}

/** What the check has found, or what is to come: the chart, the alert and the contrast with an hourly refresh. */
function Findings({scenario, report}: {scenario: ScenarioState; report: AnomalyReport | null}) {
  const practice = report?.status === 'ok' ? practiceOf(report) : undefined;
  const alert = practice?.alert ?? null;
  return (
    <>
      <Waiting scenario={scenario} report={report}/>
      {/* Always on the page, so that an alert appearing in it is announced. */}
      <div className="anomaly-live" aria-live="polite" aria-atomic="false">
        {report && practice && alert && <AlertCard alert={alert} practice={practice}/>}
      </div>
      {report && practice && !alert && report.status === 'ok' && (
        <Notice tone="ok" title="Nothing flagged.">
          {practice.name} is at {practice.rate == null ? '—' : Math.round(practice.rate * 100)}% confirmed as of {timeText(report.asOf)}, in line with a normal Tuesday so far.
          {scenario.running ? ' The check goes on every few seconds.' : ''}
        </Notice>
      )}
      {report && practice && <BlocksChart practice={practice} report={report}/>}
      {report && report.status === 'ok' && <ContrastLane report={report}/>}
    </>
  );
}

/** Idle, waiting and failed checks, in plain language: what is happening and what comes next. */
function Waiting({scenario, report}: {scenario: ScenarioState; report: AnomalyReport | null}) {
  if (report?.status === 'error') {
    return <Notice tone="danger" alert>{report.message || 'The check could not run: the tables did not answer, and it will try again.'}</Notice>;
  }
  if (report?.status === 'waiting') {
    return (
      <Notice title="Waiting for the day to reach the tables.">
        {report.message || "Today's appointments have not reached the tables yet."} They are written to MySQL first, then Debezium and Tableflow carry them to Iceberg,
        which takes a few minutes. The check starts by itself.
      </Notice>
    );
  }
  if (report) {
    if (scenario.running) return null;
    return (
      <Notice>
        The scenario is not running, so this is the last check of the run on {dayText(report.day)}.
        {scenario.status === 'finished' && ' The day is over.'}
        {report.flagged === 0 && ' It never flagged anything: a normal Tuesday looks normal.'}
      </Notice>
    );
  }
  if (scenario.running) {
    return (
      <Notice title="Getting the day into the tables.">
        The day&apos;s appointments are written to MySQL first. The first check runs about four minutes after the start, once Debezium and
        Tableflow have carried them to the Iceberg tables.
      </Notice>
    );
  }
  return (
    <Notice title="What happens when you press Start Tuesday.">
      The clock starts at 07:30 on a Tuesday, six times faster than real time. The clinic&apos;s appointments for the day are written, and at 08:00 the
      reminder batch goes out and patients confirm over the next minutes. With the failure on, the batch never goes at Riverside Family
      Practice. About four minutes later the check starts, and a few minutes after that it flags the 09:00 and 09:30 blocks and lists the
      patients to call. With the failure off, it stays quiet.
    </Notice>
  );
}

function Kpi({label, value, sub}: {label: string; value: string; sub: string}) {
  return (
    <div className="kpi">
      <span className="kpi-label">{label}</span>
      <span className="kpi-value">{value}</span>
      <span className="kpi-sub">{sub}</span>
    </div>
  );
}
