<script>
  import { onMount } from 'svelte'
  import { GetState, GetLatency, GetResources, ChangeEvents, ChangeQueries, ChangeCatalogueSize, LoadCatalogue } from './api.js'
  import { startGuide, emitGuideEvent } from './guide'
  import { buildSteps } from './tour.js'
  import Logo from './Logo.svelte'
  import Notice from './Notice.svelte'
  import LoadPanel from './LoadPanel.svelte'
  import CataloguePanel from './CataloguePanel.svelte'
  import Chart from './Chart.svelte'
  import MetricsPanel from './MetricsPanel.svelte'
  import InventoryPanel from './InventoryPanel.svelte'
  import ResourcesPanel from './ResourcesPanel.svelte'
  import { n } from './format.js'

  let state = $state(null)
  let latency = $state(null)
  let latencyNow = $state(0)
  let latencyError = $state('')
  let error = $state('')
  let busy = $state(false)
  let minutes = $state(5)
  // What the last start did when it was ignored (someone else's start stands): shown, not an error.
  let info = $state('')
  // The links into the Confluent Cloud console, read once (the server builds the list).
  let resources = $state(null)
  let resourcesError = $state('')
  // One drawer at a time ('' | 'inventory' | 'resources' | 'metrics'), so the charts keep their room.
  // The guided tour opens the right one through the same state.
  let drawer = $state('')
  const toggleDrawer = (name) => (drawer = drawer === name ? '' : name)
  let narrateButton = $state(null)
  let tour = null
  let touring = $state(false)

  async function refresh() {
    try {
      state = await GetState()
      error = ''
    } catch (err) {
      error = String(err)
    }
  }
  async function refreshLatency() {
    try {
      const r = await GetLatency(minutes)
      latency = r.series
      latencyNow = r.now
      latencyError = ''
    } catch (err) {
      latencyError = String(err)
    }
  }
  async function loadResources() {
    try {
      resources = await GetResources()
      resourcesError = ''
    } catch (err) {
      resourcesError = String(err)
    }
  }
  onMount(() => {
    refresh()
    refreshLatency()
    loadResources()
    const a = setInterval(refresh, 1000)
    const b = setInterval(refreshLatency, 3000)
    return () => {
      clearInterval(a)
      clearInterval(b)
      tour?.stop()
    }
  })

  // Runs a change. Resolves to what the server answered (truthy), or false when it failed, in which
  // case the error is shown.
  async function act(fn) {
    busy = true
    info = ''
    try {
      const r = await fn()
      if (r && r.demo) state = r
      error = ''
      return r ?? true
    } catch (err) {
      error = String(err)
      return false
    } finally {
      busy = false
    }
  }

  // A start that lost to someone else's is a 200 with started false: nothing it asked for was
  // applied, and the page says so instead of pretending.
  const ignoredNote = (what, r) =>
    `${what} already running, started by someone else. The rate you set was not applied.${r.started ? ' The rest of what you asked for was started.' : ''}`
  async function changeEvents(c) {
    const r = await act(() => ChangeEvents(c))
    if (!r || c.running !== true) return
    if (r.ignored?.length) info = ignoredNote('The inventory events were', r)
    if (r.running) emitGuideEvent('events-started')
  }
  async function changeQueries(c) {
    const r = await act(() => ChangeQueries(c))
    if (!r) return
    const starts = c.running === true || Object.values(c.scenarios ?? {}).some(Boolean)
    if (!starts) return
    if (r.ignored?.length) {
      const names = r.ignored.map((sc) => scenarioNames[sc] ?? sc)
      info = ignoredNote(names.length === 1 ? `${names[0]} was` : `${names.join(', ')} were`, r)
    }
    if (r.running) emitGuideEvent('queries-started')
  }
  async function changeSize(z) {
    if (await act(() => ChangeCatalogueSize(z))) emitGuideEvent('catalogue-size-applied')
  }
  async function loadCatalogue() {
    if (await act(LoadCatalogue)) emitGuideEvent('catalogue-load-started')
  }

  // Narrate: the guided tour, started by a click and never by itself.
  function narrate() {
    tour?.stop()
    touring = true
    tour = startGuide(
      buildSteps({
        openDrawer: (name) => (drawer = name),
        tableActive: () => active,
        catalogueLoaded: () => cat?.status === 'loaded',
      }),
      { key: 'lightning-inventory.tour', launcher: narrateButton, onEnd: () => (touring = false) },
    )
  }

  const phase = $derived(state?.table.phase ?? '')
  const tablePill = $derived(
    phase === 'ACTIVE'
      ? { tone: 'ok', text: 'Active' }
      : phase === 'FAILED'
        ? { tone: 'danger', text: 'Failed' }
        : phase === 'UNAVAILABLE'
          ? { tone: 'warn', text: 'Unavailable' }
          : phase === 'DELETING'
            ? { tone: 'busy', text: 'Deleting…' }
            : { tone: 'busy', text: phase ? 'Setting up…' : 'Not there yet' },
  )
  const active = $derived(phase === 'ACTIVE')
  const cat = $derived(state?.catalogue)
  const queriesBlock = $derived(active ? '' : 'Needs the Lightning Table to be active.')
  const consoleBlock = $derived(active ? '' : 'Query, Sell and Stock need the Lightning Table to be active.')
  const scenarioNames = { by_sku: 'By SKU', by_locations: 'By locations', by_key: 'By key' }
</script>

<div class="shell">
  <header class="topbar">
    <h1 class="brand"><Logo />Launchpad <span class="sep">/</span> Lightning inventory</h1>
    <span class="spacer"></span>
    {#if state}
      <span class="pill {tablePill.tone}" data-tour="table-status" title="Lightning Table status">Table: {tablePill.text}</span>
      <button class="guide-launch" bind:this={narrateButton} aria-pressed={touring} onclick={narrate}>
        <svg class="icon" viewBox="0 0 16 16" width="16" height="16" aria-hidden="true" focusable="false"><circle cx="8" cy="8" r="6.5" /><path d="M6.2 6.3a1.9 1.9 0 1 1 2.7 1.7c-.6.3-.9.7-.9 1.4M8 11.6v.1" /></svg>
        Narrate
      </button>
    {/if}
  </header>

  {#if !state}
    <main>
      {#if error}<div class="gate"><Notice tone="danger" alert>{error}</Notice></div>{:else}<div class="gate"><p class="muted">Loading…</p></div>{/if}
    </main>
  {:else}
    <div class="workbench">
      <nav class="rail" aria-label="Panels" data-tour="rail">
        <button aria-label="Inventory console" aria-expanded={drawer === 'inventory'} aria-controls="inventory-drawer" class:active={drawer === 'inventory'} onclick={() => toggleDrawer('inventory')}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M3 7.5 12 3l9 4.5-9 4.5z" /><path d="M3 7.5v9L12 21l9-4.5v-9" /><path d="M12 12v9" /></svg>
          <span>Console</span>
        </button>
        <button aria-expanded={drawer === 'resources'} aria-controls="resources-drawer" class:active={drawer === 'resources'} onclick={() => toggleDrawer('resources')}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M14 4h6v6" /><path d="M20 4 10.5 13.5" /><path d="M18 14v4.5a1.5 1.5 0 0 1-1.5 1.5h-11A1.5 1.5 0 0 1 4 18.5v-11A1.5 1.5 0 0 1 5.5 6H10" /></svg>
          <span>Resources</span>
        </button>
        <button aria-expanded={drawer === 'metrics'} aria-controls="metrics-drawer" class:active={drawer === 'metrics'} onclick={() => toggleDrawer('metrics')}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M4 20V4" /><path d="M4 20h16" /><path d="M8 15l4-5 3 3 5-7" /></svg>
          <span>Metrics</span>
        </button>
      </nav>
      <aside id="inventory-drawer" class="drawer" aria-label="Inventory console" data-tour="console-drawer" hidden={drawer !== 'inventory'}>
        <InventoryPanel disabledReason={consoleBlock} />
      </aside>
      <aside id="resources-drawer" class="drawer" aria-label="Resources" data-tour="resources-drawer" hidden={drawer !== 'resources'}>
        <ResourcesPanel {resources} error={resourcesError} />
      </aside>
      <aside id="metrics-drawer" class="drawer" aria-label="Metrics" data-tour="metrics-drawer" hidden={drawer !== 'metrics'}>
        <MetricsPanel usage={state.usage} />
      </aside>
      <aside class="controls" aria-label="Controls">
        {#if error}<Notice tone="danger" alert>{error}</Notice>{/if}
        {#if info}<div role="status"><Notice tone="info" title="Start ignored.">{info}</Notice></div>{/if}
        <p class="muted">
          Nothing runs until you press a button: Initialise once to load the catalogue, then a Start button for each load. The Lightning Table is made while the demo launches and can take a few more minutes to be Active. Loading 288 positions takes seconds, and the full catalogue about 7 minutes.
        </p>
        {#if state.table.error}<Notice tone="warn" title="Lightning Table.">{state.table.error}</Notice>{/if}
        {#if phase === 'FAILED'}<Notice tone="danger" title="The Lightning Table failed.">{state.table.message || 'No reason was given.'}</Notice>{/if}

        <CataloguePanel {cat} topic={state.topic} {active} {busy} onsize={changeSize} onload={loadCatalogue} />

        <LoadPanel title="Inventory events" unit="Events" tour="events" load={state.events} bounds={state.events_bounds} {busy} onchange={changeEvents}>
          <div class="kpis">
            <div class="kpi"><span class="kpi-label">Sent</span><span class="kpi-value">{n(state.events.per_sec, 1)}</span><span class="kpi-sub">events per second</span></div>
            <div class="kpi"><span class="kpi-label">Errors</span><span class="kpi-value">{n(state.events.errors_per_sec, 1)}</span><span class="kpi-sub" class:danger={state.events.errors_per_sec > 0}>per second</span></div>
            <div class="kpi"><span class="kpi-label">Producer tasks</span><span class="kpi-value">{state.events.workers}</span><span class="kpi-sub">rate split between them</span></div>
          </div>
        </LoadPanel>

        <LoadPanel title="Queries" unit="Queries" tour="queries" load={state.queries} bounds={state.queries_bounds} {busy} disabledReason={queriesBlock} onchange={changeQueries}>
          <div class="kpis">
            <div class="kpi"><span class="kpi-label">Answered</span><span class="kpi-value">{n(state.queries.per_sec, 1)}</span><span class="kpi-sub">queries per second</span></div>
            <div class="kpi"><span class="kpi-label">Errors and drops</span><span class="kpi-value">{n(state.queries.errors_per_sec, 1)}</span><span class="kpi-sub" class:danger={state.queries.errors_per_sec > 0}>per second</span></div>
            <div class="kpi"><span class="kpi-label">Query tasks</span><span class="kpi-value">{state.queries.workers}</span><span class="kpi-sub">rate split between them</span></div>
          </div>
          <div class="table-box">
            <table class="data">
              <thead><tr><th>Scenario</th><th></th><th class="r">Per second</th><th class="r">Avg rows</th><th class="r">Errors</th></tr></thead>
              <tbody>
                {#each Object.keys(scenarioNames) as sc}
                  <tr>
                    <td>{scenarioNames[sc]}</td>
                    <td>
                      <button
                        class="sm"
                        class:danger={state.queries.by_scenario[sc]?.running}
                        disabled={busy || (!state.queries.by_scenario[sc]?.running && !active)}
                        onclick={() => changeQueries({ scenarios: { [sc]: !state.queries.by_scenario[sc]?.running } })}
                      >{state.queries.by_scenario[sc]?.running ? 'Stop' : 'Start'}</button>
                    </td>
                    <td class="r">{n(state.queries.by_scenario[sc]?.ok_per_sec, 1)}</td>
                    <td class="r">{n(state.queries.by_scenario[sc]?.avg_rows, 1)}</td>
                    <td class="r">{n((state.queries.by_scenario[sc]?.errors_per_sec ?? 0) + (state.queries.by_scenario[sc]?.dropped_per_sec ?? 0), 1)}</td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
          <span class="hint">The rate is the total, shared equally by the scenarios that run. Start and stop each scenario on its row, or all of them with the button above. A few percent ask for SKUs that do not exist.</span>
        </LoadPanel>
      </aside>

      <main class="charts" data-tour="charts">
        <div class="panel-head">
          <h2>Query latency</h2>
          <div class="row" role="group" aria-label="Chart range">
            {#each [5, 15, 60] as m}
              <button class="sm" class:primary={minutes === m} aria-pressed={minutes === m} onclick={() => { minutes = m; refreshLatency() }}>{m === 60 ? '1 hour' : `${m} min`}</button>
            {/each}
          </div>
        </div>
        <p class="muted">
          Measured by the query tasks, from sending the request to reading the whole answer. Percentiles per second, computed by CloudWatch over all query tasks together. Samples appear a few seconds late.
        </p>
        {#if state.sample_queries}
          <div class="samples" aria-label="Sample queries the load generator runs">
            {#each Object.keys(scenarioNames) as sc}
              <div class="sample">
                <span class="hint">{scenarioNames[sc]}</span>
                <pre class="mono"><code>{state.sample_queries[sc]}</code></pre>
              </div>
            {/each}
            <span class="hint">Example values. A by-locations query lists 1 to 50 locations, in <code>IN</code> lists of at most 19 joined with <code>OR</code>.</span>
          </div>
        {/if}
        {#if latencyError}<Notice tone="warn" title="Charts.">{latencyError}</Notice>{/if}
        <Chart title="By SKU: all locations of one SKU" series={latency?.by_sku} windowMinutes={minutes} now={latencyNow} />
        <Chart title="By locations: one SKU at 1 to 50 locations" series={latency?.by_locations} windowMinutes={minutes} now={latencyNow} />
        <Chart title="By key: one SKU at one location (primary key look-up)" series={latency?.by_key} windowMinutes={minutes} now={latencyNow} />
      </main>
    </div>
    <footer class="statusbar">
      <span>Region {state.region}</span>
      <span>Topic {state.topic}</span>
      <span>6 partitions, key is SKU and location</span>
    </footer>
  {/if}
</div>

<style>
  .shell { display: flex; flex-direction: column; height: 100%; }
  .shell > .topbar { flex: none; position: static; }
  .workbench { flex: 1; min-height: 0; display: flex; }
  .drawer[hidden] { display: none; }
  .drawer { width: 26rem; max-width: 45vw; flex: none; overflow-y: auto; padding: .8rem; display: grid; gap: .6rem; align-content: start; background: var(--surface); border-right: 1px solid var(--border); }
  .controls { width: 26rem; flex: none; overflow-y: auto; padding: .8rem; display: grid; gap: .8rem; align-content: start; border-right: 1px solid var(--border); }
  .charts { flex: 1; min-width: 0; overflow-y: auto; padding: .6rem .8rem; display: grid; gap: .5rem; align-content: start; }
  .charts > p { margin: 0; }
  .samples { display: grid; gap: .25rem; }
  .sample pre { margin: .1rem 0 0; padding: .35rem .5rem; overflow-x: auto; white-space: pre; background: var(--code-bg); color: var(--code-text); border-radius: var(--r-sm); font-size: 11.5px; }
  .shell > .statusbar { flex: none; }
  @media (max-width: 60rem) {
    .workbench { flex-direction: column; overflow-y: auto; }
    .rail { flex-direction: row; width: auto; border-right: 0; }
    .drawer[hidden] { display: none; }
  .drawer { width: auto; max-width: none; overflow: visible; }
    .controls { width: auto; border-right: 0; overflow: visible; }
    .charts { overflow: visible; }
  }
</style>
