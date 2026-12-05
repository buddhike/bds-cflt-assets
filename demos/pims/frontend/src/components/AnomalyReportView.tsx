import {AnomalyAlert, AnomalyBlock, AnomalyPractice, AnomalyReport} from '../api';
import {clockOf, timeText} from '../scenarioTime';

/** The demo practice, Riverside Family Practice, is the one the page follows (history.DemoPracticeID). */
const DEMO_PRACTICE = 1;

/** practiceOf is the practice the page shows: the demo practice, or the first one if it is not in the report. */
export function practiceOf(r: AnomalyReport): AnomalyPractice | undefined {
  return r.practices.find((p) => p.id === DEMO_PRACTICE) ?? r.practices[0];
}

/** How far past the as-of time the chart reaches: the check only watches 90 minutes, and a normal day's later blocks add noise. */
const SHOW_AHEAD_MIN = 180;

const pct = (f: number | null | undefined) => (f == null ? '—' : `${Math.round(f * 100)}%`);

/**
 * BlocksChart is today's confirmation rate for each half hour of the practice, as of the time the
 * tables hold, against the median of the same half hour on earlier Tuesdays as of the same time of day.
 * A flagged block's bar is in the danger colour and also says so in words.
 */
export function BlocksChart({practice, report}: {practice: AnomalyPractice; report: AnomalyReport}) {
  // The day has eighteen half hours. Those that matter are the ones that have started and the next few hours.
  const limit = (clockOf(report.asOf) ?? 0) + SHOW_AHEAD_MIN * 60_000;
  const blocks = practice.blocks.filter((b) => (clockOf(b.start) ?? 0) <= limit);
  const hidden = practice.blocks.length - blocks.length;
  return (
    <div className="anomaly-chart" data-tour="anomaly-chart">
      <div className="panel-head">
        <h3 id="anomaly-chart-title">{practice.name}: today against a normal Tuesday</h3>
      </div>
      <p className="muted small">
        Each bar is the share of that half hour&apos;s appointments confirmed <b>as of {timeText(report.asOf)}</b>, the time the tables hold. The tick
        is what the same half hour had reached by the same time on the last {report.baselineWeeks} Tuesdays (the
        median). A block is flagged when it starts in the next {report.horizonMinutes} minutes and is below {Math.round(report.threshold * 100)}% of normal.
      </p>
      {blocks.length === 0 ? (
        <p className="small faint">This practice has no appointments in the tables yet.</p>
      ) : (
        <ol className="blocks" aria-labelledby="anomaly-chart-title">
          {blocks.map((b) => <BlockRow key={b.start} block={b} />)}
        </ol>
      )}
      {hidden > 0 && <p className="small faint">The {hidden} later half hours of the day are not shown: the check does not watch them yet.</p>}
      <ul className="legend">
        <li><span className="swatch swatch-today"/> Today, as of {timeText(report.asOf)}</li>
        <li><span className="swatch swatch-flagged"/> Flagged</li>
        <li><span className="swatch swatch-normal"/> Normal for this time</li>
      </ul>
    </div>
  );
}

function status(b: AnomalyBlock): string {
  if (b.flagged) return 'Flagged';
  if (b.watched) return 'Watching';
  if (!b.upcoming) return 'Started';
  return 'Later';
}

function BlockRow({block: b}: {block: AnomalyBlock}) {
  const rate = Math.max(0, Math.min(1, b.rate));
  const text = b.baseline == null
    ? `${pct(b.rate)}, no baseline (${b.confirmed} of ${b.appointments})`
    : `${pct(b.rate)} against ${pct(b.baseline)} normal (${b.confirmed} of ${b.appointments})`;
  return (
    <li className={`block${b.flagged ? ' flagged' : ''}${b.upcoming ? '' : ' past'}`}>
      <span className="block-time"><b>{timeText(b.start)}</b><span className="small faint">{status(b)}</span></span>
      <span className="block-track" aria-hidden="true">
        <i className="block-fill" style={{width: `${rate * 100}%`}}/>
        {b.baseline != null && <i className="block-normal" style={{left: `${Math.min(1, b.baseline) * 100}%`}}/>}
      </span>
      <span className="block-text small">{text}</span>
    </li>
  );
}

/**
 * AlertCard is the alert the practice manager would get: the server's sentence, then the patients to
 * call. It sits in a region that is always on the page so that a screen reader announces it when it
 * appears (the page does not send it anywhere: that is out of scope for the demo).
 */
export function AlertCard({alert, practice}: {alert: AnomalyAlert; practice: AnomalyPractice}) {
  const shown = alert.patients.length;
  return (
    <div className="health danger anomaly-alert" data-tour="anomaly-alert">
      <div className="small faint">Alert to the practice manager, {practice.name}</div>
      <p className="anomaly-message">{alert.message}</p>
      <p className="small muted">
        {alert.confirmed} of {alert.appointments} appointments in those blocks are confirmed. That is {alert.excess} more unconfirmed than on a normal day. Calling these patients now can still fill the slots.
      </p>
      <div className="table-box anomaly-patients" tabIndex={0} role="region" aria-label="Patients who have not confirmed">
        <table className="data">
          <caption className="sr-only">Patients at risk, by appointment time</caption>
          <thead><tr><th scope="col">Patient</th><th scope="col">Phone</th><th scope="col">Time</th><th scope="col">Provider</th></tr></thead>
          <tbody>
            {alert.patients.map((p, i) => (
              <tr key={`${p.name}-${p.scheduledAt}-${i}`}>
                <td>{p.name}</td><td className="nowrap">{p.phone}</td><td className="nowrap">{timeText(p.scheduledAt)}</td><td>{p.provider}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {(alert.truncated || shown < alert.unconfirmed) && (
        <p className="small faint">Showing the first {shown} of {alert.unconfirmed} patients.</p>
      )}
    </div>
  );
}

/** Minutes of the lane's track: from 07:30, when the scenario starts, to 10:00. */
const LANE_FROM_MIN = 7 * 60 + 30;
const LANE_TO_MIN = 10 * 60;

function lanePos(iso: string | null | undefined): number | null {
  const t = clockOf(iso);
  if (t == null) return null;
  const d = new Date(t);
  const m = d.getUTCHours() * 60 + d.getUTCMinutes();
  return Math.max(0, Math.min(100, ((m - LANE_FROM_MIN) / (LANE_TO_MIN - LANE_FROM_MIN)) * 100));
}

/**
 * ContrastLane puts the check beside a refresh once an hour: the same problem, found when the first
 * check that saw it ran, and when the next hourly refresh would have shown it, which is after the
 * blocks at risk have started.
 */
export function ContrastLane({report}: {report: AnomalyReport}) {
  const c = report.contrast;
  const live = c.liveFlaggedAt;
  const hourly = c.hourlyFlaggedAt;
  const marks = [
    {key: 'fail', at: report.failureBeganAt, label: 'failure', cls: 'mark-fail'},
    {key: 'live', at: live, label: 'live check', cls: 'mark-live'},
    {key: 'hourly', at: hourly, label: 'hourly refresh', cls: 'mark-hourly'},
  ];
  return (
    <div className="anomaly-contrast" data-tour="anomaly-contrast">
      <div className="panel-head"><h3>Live check or hourly refresh?</h3></div>
      {live ? (
        <>
          <p className="small">
            The live check first flagged it at <b>{timeText(live)}</b> on the scenario clock, from data as of {timeText(c.liveAsOf)}.
            {hourly && c.gapMinutes != null && (
              <> A report refreshed once an hour would first have shown it at <b>{timeText(hourly)}</b>, <b>{c.gapMinutes} minutes later</b>, when the slots at risk are already starting.</>
            )}
          </p>
          <div className="lane" role="img" aria-label={`Scenario time from 07:30 to 10:00. Failure at ${timeText(report.failureBeganAt)}, live check flags at ${timeText(live)}${hourly ? `, hourly refresh at ${timeText(hourly)}` : ''}.`}>
            <div className="lane-track">
              {marks.map((m) => {
                const pos = lanePos(m.at);
                return pos == null ? null : <i key={m.key} className={`lane-mark ${m.cls}`} style={{left: `${pos}%`}} title={`${m.label} ${timeText(m.at)}`}/>;
              })}
            </div>
            <div className="lane-axis small faint"><span>07:30</span><span>08:00</span><span>09:00</span><span>10:00</span></div>
          </div>
          <ul className="legend">
            {marks.filter((m) => m.at).map((m) => <li key={m.key}><span className={`swatch ${m.cls}`}/> {m.label} {timeText(m.at)}</li>)}
          </ul>
        </>
      ) : (
        <p className="small muted">
          Nothing is flagged yet. A report refreshed once an hour would next run at <b>{timeText(c.hourlyNextAt)}</b> on the scenario clock. When the live
          check flags something, this shows how much earlier it did than that refresh would have.
        </p>
      )}
      <p className="small faint">
        {report.freshness} Tableflow adds about three minutes between a change in MySQL and the Iceberg table, so the check is
        &quot;within about five minutes&quot;, not instant.
      </p>
    </div>
  );
}
