<script>
  import { onDestroy, onMount, tick } from 'svelte'
  import { OnSessionExpired } from './api.js'
  import { startNarration } from './narrate.js'
  import Dashboard from './Dashboard.svelte'
  import Monitor from './Monitor.svelte'
  import Reports from './Reports.svelte'
  import Resources from './Resources.svelte'
  import Logo from './Logo.svelte'
  import Notice from './Notice.svelte'

  export let summary
  export let aiReports = true

  // The rail's two pages: the Console is the demo itself, Resources is what it made in Confluent Cloud.
  let page = 'console'
  // Inside the Console, the two views of the content area.
  let view = 'simulator'

  // Both views and both pages stay mounted (the inactive one is just hidden), so the report
  // list keeps accumulating while the simulator is in front.
  async function showSimulator() {
    page = 'console'
    view = 'simulator'
    await tick()
  }
  async function showReports() {
    page = 'console'
    view = 'reports'
    await tick()
  }
  async function showResources() {
    page = 'resources'
    await tick()
  }

  let touring = false
  let narrateButton
  let tour = null

  function narrate() {
    touring = true
    tour = startNarration({ showSimulator, showReports, showResources }, { launcher: narrateButton, onEnd: () => (touring = false) })
  }

  // A signed link lasts a day, and the event stream ends with it.
  let sessionEnded = false
  let offExpired = () => {}
  onMount(() => {
    offExpired = OnSessionExpired(() => (sessionEnded = true))
  })
  onDestroy(() => {
    offExpired()
    tour?.stop()
  })
</script>

<div class="app">
  <header class="topbar">
    <h1 class="brand"><Logo />Launchpad <span class="sep">/</span> Automated API diagnosis</h1>
    <span class="spacer"></span>
    <button type="button" class="guide-launch" aria-pressed={touring} bind:this={narrateButton} on:click={narrate} data-tour="narrate">
      <svg class="icon" viewBox="0 0 16 16" width="16" height="16" aria-hidden="true" focusable="false">
        <circle cx="8" cy="8" r="6.5" /><path d="M6.2 6.3a1.9 1.9 0 1 1 2.7 1.7c-.6.3-.9.7-.9 1.3" /><path d="M8 11.7v.1" />
      </svg>
      Narrate
    </button>
  </header>

  {#if sessionEnded}
    <div class="banner" role="alert">
      <Notice tone="warn" title="Your session has ended.">The link that opened this demo has expired. Open the demo again from Launchpad.</Notice>
    </div>
  {/if}

  <div class="workspace">
    <nav class="rail" aria-label="Pages">
      <button
        type="button"
        class:active={page === 'console'}
        aria-current={page === 'console' ? 'page' : undefined}
        aria-controls="page-console"
        data-tour="rail-console"
        on:click={() => (page = 'console')}
      >
        <svg class="icon" viewBox="0 0 16 16" width="16" height="16" aria-hidden="true" focusable="false">
          <rect x="1.5" y="2.5" width="13" height="11" rx="2" /><path d="M4.6 6.4 6.7 8l-2.1 1.6" /><path d="M8.6 10h2.8" />
        </svg>
        <span>Console</span>
      </button>
      <button
        type="button"
        class:active={page === 'resources'}
        aria-current={page === 'resources' ? 'page' : undefined}
        aria-controls="page-resources"
        data-tour="rail-resources"
        on:click={() => (page = 'resources')}
      >
        <svg class="icon" viewBox="0 0 16 16" width="16" height="16" aria-hidden="true" focusable="false">
          <path d="M6.6 9.4 9.4 6.6" /><path d="M7 4.6l.9-.9a2.6 2.6 0 0 1 3.7 3.7l-.9.9" /><path d="M9 11.4l-.9.9a2.6 2.6 0 0 1-3.7-3.7l.9-.9" />
        </svg>
        <span>Resources</span>
      </button>
    </nav>

    <div class="main">
      <section id="page-console" class="main-page" hidden={page !== 'console'} aria-label="Console">
        <div class="view-tabs">
          <nav class="tabs" aria-label="Views">
            <button
              type="button"
              class="tab"
              aria-current={view === 'simulator' ? 'page' : undefined}
              aria-controls="view-simulator"
              data-tour="simulator-tab"
              on:click={() => (view = 'simulator')}>Simulator</button
            >
            <button
              type="button"
              class="tab"
              aria-current={view === 'reports' ? 'page' : undefined}
              aria-controls="view-reports"
              data-tour="reports-tab"
              on:click={() => (view = 'reports')}>AI reports</button
            >
          </nav>
        </div>
        <div class="content">
          <div id="view-simulator" class="split" hidden={view !== 'simulator'}>
            <div class="pane simulator">
              <Dashboard {summary} />
            </div>
            <div class="pane monitor">
              <Monitor />
            </div>
          </div>

          <div id="view-reports" class="reports-view" hidden={view !== 'reports'}>
            <Reports {aiReports} />
          </div>
        </div>
      </section>

      <section id="page-resources" class="main-page" hidden={page !== 'resources'} aria-label="Resources">
        <Resources />
      </section>
    </div>
  </div>
</div>

<style>
  .content {
    flex: 1;
    min-height: 0;
  }

  .split {
    display: flex;
    height: 100%;
  }

  .reports-view {
    height: 100%;
  }

  .pane {
    overflow-y: auto;
  }

  .simulator {
    flex: 1;
    min-width: 0;
  }

  .monitor {
    width: 17rem;
    flex-shrink: 0;
    background: var(--surface);
    border-left: 1px solid var(--border);
  }

  /* An author rule beats the browser's [hidden], and .split sets display. */
  .split[hidden],
  .reports-view[hidden] {
    display: none;
  }

  /* No room for the monitor beside the tiles: it goes below them, and the view scrolls. */
  @media (max-width: 48rem) {
    .split {
      flex-direction: column;
      overflow-y: auto;
    }

    .pane {
      flex: none;
      overflow: visible;
    }

    .monitor {
      width: auto;
      border-left: 0;
      border-top: 1px solid var(--border);
    }
  }
</style>
