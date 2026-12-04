<script>
  import { onDestroy, onMount } from 'svelte'
  import {
    StartSimulation,
    StopSimulation,
    IsSimulationRunning,
    GetAPIs,
    GetAPIDefaults,
    UpdateAPIConfig,
    EventsOn,
    EventsOff,
    OnReconnect,
  } from './api.js'
  import { emitGuideEvent } from './guide'
  import ApiTile from './ApiTile.svelte'
  import Notice from './Notice.svelte'

  export let summary

  let simRunning = false
  let simError = ''
  // Something to read that is not an error: a start that changed nothing, or a stop from elsewhere.
  let simNote = ''
  // Set while this tab's own Start or Stop is under way, so its echo on the event stream is not
  // taken for someone else's.
  let changingHere = false
  let apis = []
  let defaultsByName = {}

  function clone(config) {
    return JSON.parse(JSON.stringify(config))
  }

  async function load() {
    try {
      const [current, defaults] = await Promise.all([GetAPIs(), GetAPIDefaults()])
      apis = current
      defaultsByName = Object.fromEntries(defaults.map((a) => [a.name, clone(a)]))
      simRunning = await IsSimulationRunning()
    } catch (err) {
      simError = String(err)
    }
  }

  let offReconnect = () => {}
  onMount(() => {
    load()
    // Events sent while the stream was down are gone, so ask for the state again.
    offReconnect = OnReconnect(load)
  })

  async function pushIfRunning(cfg) {
    if (!simRunning) return
    try {
      await UpdateAPIConfig(cfg)
      // The guided tour waits for the change that breaks an API to reach the simulator.
      emitGuideEvent('api-changed', { name: cfg.name, pct500: cfg.pct500, pct403: cfg.pct403, pct404: cfg.pct404 })
    } catch (err) {
      simError = String(err)
    }
  }

  async function resetAll() {
    apis = apis.map((api) => clone(defaultsByName[api.name] ?? api))
    for (const cfg of apis) {
      await pushIfRunning(cfg)
    }
  }

  async function resetOne(name) {
    const def = defaultsByName[name]
    if (!def) return
    const idx = apis.findIndex((a) => a.name === name)
    if (idx === -1) return
    const reset = clone(def)
    apis[idx] = reset
    await pushIfRunning(reset)
  }

  EventsOn('simulator:error', (payload) => {
    simError = `${payload.api}: ${payload.error}`
  })
  // Another tab started or stopped it, or Launchpad's Stop simulations did.
  EventsOn('simulator:state', async (payload) => {
    const wasRunning = simRunning
    simRunning = payload.running
    if (changingHere || payload.running === wasRunning) return
    if (payload.running) {
      simNote = 'Someone else started the simulation. The settings shown are the ones it runs.'
      try {
        apis = await GetAPIs()
      } catch (err) {
        simError = String(err)
      }
    } else {
      simNote = 'The simulation was stopped from somewhere else: another tab, or Launchpad.'
    }
  })

  onDestroy(() => {
    offReconnect()
    EventsOff('simulator:error', 'simulator:state')
  })

  async function toggleSimulation() {
    simError = ''
    simNote = ''
    changingHere = true
    try {
      if (simRunning) {
        await StopSimulation()
        simRunning = false
      } else {
        const res = await StartSimulation(apis)
        simRunning = res.running
        if (!res.started) {
          // Another start won. Nothing was applied, so what this page shows is out of date.
          simNote = 'A simulation is already running, so Start changed nothing and your settings were not applied. The settings shown are the ones it runs.'
          apis = await GetAPIs()
        }
      }
    } catch (err) {
      simError = String(err)
    } finally {
      changingHere = false
    }
  }

  async function handleConfigChange(event) {
    await pushIfRunning(event.detail)
  }
</script>

<main>
  <div class="page-head">
    <div>
      <h2>{summary.clusterName}</h2>
      <p class="subtitle mono faint">{summary.provider}/{summary.region} · topic {summary.topicName}</p>
    </div>
    <div class="row">
      <span class="pill" class:ok={simRunning} data-tour="sim-status">{simRunning ? 'Simulation running' : 'Simulation stopped'}</span>
      <button class:primary={!simRunning} on:click={toggleSimulation} data-tour="start-simulation">{simRunning ? 'Stop' : 'Start'} simulation</button>
      <button on:click={resetAll}>Reset all to defaults</button>
    </div>
  </div>

  {#if simError}
    <div class="notice-row"><Notice tone="danger" alert>{simError}</Notice></div>
  {/if}
  {#if simNote}
    <div class="notice-row" role="status"><Notice tone="warn">{simNote}</Notice></div>
  {/if}
  <!-- Nothing starts by itself, and the detector cannot call anything an anomaly before it has a baseline. -->
  <div class="notice-row" data-tour="baseline-note">
    <Notice tone="info" title={simRunning ? 'Running.' : 'Nothing is running.'}>
      {#if simRunning}
        Flink learns each API's normal error rate from 30 ten-second windows, about 5 minutes of traffic. Wait about 5 minutes from the start before you break an API, or it has nothing to compare with.
      {:else}
        Start the simulation, then wait about 5 minutes for the detector's baseline (30 ten-second windows) before you break an API. Nothing starts by itself.
      {/if}
    </Notice>
  </div>
  <div class="cards">
    {#each apis as api, i (api.name)}
      <ApiTile
        tour={i === 0 ? 'first-api' : ''}
        config={api}
        otherNames={apis.map((a) => a.name).filter((n) => n !== api.name)}
        on:change={handleConfigChange}
        on:reset={() => resetOne(api.name)}
      />
    {/each}
  </div>
</main>

<style>
  main {
    max-width: 1400px;
    margin: 0 auto;
    padding: 1rem 1.25rem 2rem;
  }

  .subtitle {
    margin: 0.2rem 0 0;
  }

  .notice-row {
    margin-bottom: 1rem;
  }

  .cards {
    grid-template-columns: repeat(auto-fill, minmax(15rem, 1fr));
  }
</style>
