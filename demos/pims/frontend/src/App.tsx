import {useCallback, useEffect, useRef, useState} from 'react';
import {AnomalyReport, api, AppState, errorText, LatencyResult, LogEntry, ScenarioState, Step} from './api';
import {AnomalyPanel} from './components/AnomalyPanel';
import {ConsoleFlow, ConsolePanel} from './components/console/ConsolePanel';
import {InitPanel} from './components/InitPanel';
import {Icon} from './components/Icon';
import {Page} from './components/Page';
import {QueryPanel} from './components/QueryPanel';
import {ResourcesPanel} from './components/ResourcesPanel';
import {SimulatePanel} from './components/SimulatePanel';
import {PageId, SidePanel, SideSection} from './components/SidePanel';
import {StatusBar} from './components/StatusBar';
import {Logo} from './components/Logo';
import {Notice} from './components/Notice';
import {events} from './api';
import {GuideHandle, startGuide} from './guide';
import {pimsTour} from './tour';

const MAX_LOGS = 500;
const NO_LATENCY: LatencyResult = {event: null, processing: null};

export default function App() {
  const [state, setState] = useState<AppState | null>(null);
  const [logs, setLogs] = useState<LogEntry[]>([]);
  const [latency, setLatency] = useState<LatencyResult>(NO_LATENCY);
  const [actionError, setActionError] = useState('');
  // The console is where the operator lands.
  const [page, setPage] = useState<PageId>('console');
  const [side, setSide] = useState<SideSection | null>(null);
  // The console's tab is owned here so the Narrate tour can open one the way a click does.
  const [consoleFlow, setConsoleFlow] = useState<ConsoleFlow>('new-patient');
  const [touring, setTouring] = useState(false);
  const tour = useRef<GuideHandle | null>(null);
  const narrateButton = useRef<HTMLButtonElement>(null);
  // The tour asks whether setup is done from outside React's render, so it reads the latest answer here.
  const setupDone = useRef(false);

  const keepNewest = useCallback((anomaly: AnomalyReport) => setState((s) => {
    if (!s) return s;
    const old = s.anomaly;
    return old && Date.parse(old.checkedAt) > Date.parse(anomaly.checkedAt) ? s : {...s, anomaly};
  }), []);

  const refresh = useCallback(async () => {
    const s = await api.getState();
    setState(s);
    setLogs(s.logs ?? []);
    setLatency(s.latency ?? NO_LATENCY);
  }, []);

  useEffect(() => {
    refresh();
    const offs = [
      events.onLog((e) => setLogs((l) => [...l.slice(-(MAX_LOGS - 1)), e])),
      events.onStep((step: Step) => setState((s) => s && {...s, steps: s.steps.map((x) => (x.id === step.id ? step : x))})),
      events.onSim((sim) => setState((s) => s && {...s, sim})),
      // Each init event is the whole state of the step, so it replaces the last one.
      events.onInit((init) => setState((s) => s && {...s, init})),
      // Each event is the whole current reading, so it replaces the last one.
      events.onLatency(setLatency),
      events.onSetupDone((r) => { setActionError(r.error); refresh(); }),
      // Events sent while the browser was disconnected are gone: start from the server's state again.
      events.onScenario((scenario) => setState((s) => s && {...s, scenario})),
      // A check pressed in another tab and the loop's own arrive in any order: keep the newest.
      events.onAnomaly(keepNewest),
      events.onReconnect(refresh),
    ];
    return () => offs.forEach((off) => off());
  }, [refresh, keepNewest]);

  useEffect(() => {
    setupDone.current = !!state && !state.busy && state.steps.length > 0 && state.steps.every((s) => s.status === 'done');
  }, [state]);
  // Leaving the page ends a tour that is running, without marking it seen.
  useEffect(() => () => tour.current?.stop(), []);

  // Narrate starts the tour, and ends it if one is running. It never starts by itself.
  function narrate() {
    if (tour.current?.active) {
      tour.current.stop();
      setTouring(false);
      return;
    }
    setTouring(true);
    tour.current = startGuide(
      pimsTour({page: setPage, flow: setConsoleFlow, side: setSide, ready: () => setupDone.current}),
      {key: 'pims.narrate', launcher: narrateButton.current, onEnd: () => setTouring(false)},
    );
  }

  async function run(fn: () => Promise<void>) {
    setActionError('');
    try {
      await fn();
      await refresh();
    } catch (err) {
      setActionError(errorText(err));
    }
  }

  if (!state) return <main><div className="gate"><p className="muted">Loading…</p></div></main>;

  const busy = state.busy;
  const schemaReady = state.steps.find((s) => s.id === 'schema')?.status === 'done' || state.sim.running || state.sim.events > 0;
  // Queries run in the DuckDB container, which setup starts.
  const queryReady = state.steps.find((s) => s.id === 'services')?.status === 'done';
  const setupFailed = state.steps.some((s) => s.status === 'failed');
  const errorCount = logs.filter((l) => l.level.toUpperCase() === 'ERROR').length;
  const warnCount = logs.filter((l) => l.level.toUpperCase() === 'WARN').length;

  return (
    <div className="app">
      <header className="topbar">
        <h1
          className="brand"
          title="Patient Information Management System: streaming live MySQL changes into queryable Iceberg tables with Debezium CDC and Confluent Cloud Tableflow, and showing how fresh they are"
        >
          <Logo/>
          Launchpad <span className="sep">/</span> PIMS
        </h1>
        {busy && <span className="pill busy">Setting up…</span>}
        <span className="spacer"/>
        <button ref={narrateButton} className="guide-launch" aria-pressed={touring} onClick={narrate}>
          <Icon name="help"/> Narrate
        </button>
        <div className="who">
          {!busy && setupFailed && <button className="primary sm" onClick={() => run(api.setup)}>Retry setup</button>}
        </div>
      </header>

      {(actionError || state.lastError) && <div className="banner"><Notice tone="danger" alert>{actionError || state.lastError}</Notice></div>}

      <div className="workspace">
        <SidePanel
          page={page}
          onPage={setPage}
          section={side}
          onSelect={setSide}
          logs={logs}
          latency={latency}
          simRunning={state.sim.running}
          scenarioRunning={!!state.scenario?.running}
          initLoading={state.init?.status === 'loading'}
          errorCount={errorCount}
          warnCount={warnCount}
        />
        <main className="main">
          <Page id="console" current={page} card>
            <ConsolePanel ready={schemaReady} providers={state.providers ?? []} flow={consoleFlow} onFlow={setConsoleFlow}/>
          </Page>
          <Page id="resources" current={page} card>
            <ResourcesPanel/>
          </Page>
          <Page id="initialise" current={page} card>
            <InitPanel init={state.init} simRunning={state.sim.running}/>
          </Page>
          <Page id="duckdb" current={page}>
            <QueryPanel info={state.query ?? {}} ready={queryReady} active={page === 'duckdb'}/>
          </Page>
          <Page id="simulate" current={page} card>
            <SimulatePanel sim={state.sim} limits={state.limits} ready={schemaReady}/>
          </Page>
          <Page id="anomaly" current={page} card>
            <AnomalyPanel
              scenario={state.scenario}
              report={state.anomaly}
              onScenario={(scenario: ScenarioState) => setState((s) => s && {...s, scenario})}
              onReport={keepNewest}
              onShowQuery={() => setPage('duckdb')}
              onRefresh={() => { refresh().catch(() => undefined); }}
            />
          </Page>
        </main>
      </div>

      <StatusBar
        steps={state.steps}
        busy={busy}
        region={state.awsRegion}
        errorCount={errorCount}
        warnCount={warnCount}
        onOpenLogs={() => setSide('logs')}
      />
    </div>
  );
}
