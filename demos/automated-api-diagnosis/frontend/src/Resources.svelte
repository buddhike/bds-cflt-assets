<script>
  import { onMount } from 'svelte'
  import { GetResources } from './api.js'
  import Notice from './Notice.svelte'

  let resources = []
  let error = ''
  let loaded = false

  onMount(async () => {
    try {
      resources = await GetResources()
    } catch (err) {
      error = String(err)
    }
    loaded = true
  })

  const KINDS = {
    environment: 'Environment',
    cluster: 'Kafka cluster',
    topic: 'Topic',
    'schema-subject': 'Schema subject',
    'flink-compute-pool': 'Flink compute pool',
    'flink-statement': 'Flink statement',
    'flink-connection': 'Flink connection',
    'flink-artifact': 'Flink artifact',
  }
  const kindLabel = (kind) => KINDS[kind] ?? kind

  // The server builds every link and sends only the console's own address. A link to anywhere
  // else is not drawn, whatever the response says.
  const consoleURL = (url) => (typeof url === 'string' && url.startsWith('https://confluent.cloud/') ? url : '')

  // The groups, in the order the server lists them.
  $: groups = resources.reduce((acc, r) => {
    let g = acc.find((x) => x.name === r.group)
    if (!g) acc.push((g = { name: r.group, items: [] }))
    g.items.push(r)
    return acc
  }, [])
  $: anyUnverified = resources.some((r) => !r.verified)
</script>

<div class="main-page-scroll">
  <main>
    <div class="page-head">
      <div>
        <h2>Resources</h2>
        <p class="muted">What this demo created in Confluent Cloud, each with a link into the console. Links open in a new tab.</p>
      </div>
    </div>

    {#if error}
      <Notice tone="danger" alert>{error}</Notice>
    {:else if !loaded}
      <p class="muted">Loading…</p>
    {:else}
      {#if anyUnverified}
        <div class="note">
          <Notice tone="warn" title="Some links are not verified.">
            Confluent does not document the addresses of its console, and these have not been opened against a live console yet. A link may land on a nearby page instead of the thing itself. Each one says where it lands.
          </Notice>
        </div>
      {/if}

      <div class="groups">
        {#each groups as g (g.name)}
          <section class="panel" data-tour={g.name === 'Flink' ? 'resources-flink' : undefined}>
            <div class="panel-head"><h3>{g.name}</h3></div>
            <ul>
              {#each g.items as r (r.kind + r.name)}
                <li>
                  <div class="what">
                    <div class="title">
                      <span class="name mono">{r.name}</span>
                      <span class="kind small muted">{kindLabel(r.kind)}</span>
                      {#if !r.verified}<span class="pill warn">Link not verified</span>{/if}
                    </div>
                    <p class="small muted">{r.description}</p>
                  </div>
                  {#if consoleURL(r.url)}
                    <a class="button sm" href={consoleURL(r.url)} target="_blank" rel="noopener noreferrer" aria-label="Open in Confluent Cloud: {r.name} (opens in a new tab)">
                      Open in Confluent Cloud
                      <svg class="icon" viewBox="0 0 16 16" width="14" height="14" aria-hidden="true" focusable="false">
                        <path d="M9.5 2.5h4v4" /><path d="M13.5 2.5 7.5 8.5" /><path d="M12 9.5v3a1 1 0 0 1-1 1H3.5a1 1 0 0 1-1-1V5a1 1 0 0 1 1-1h3" />
                      </svg>
                    </a>
                  {/if}
                </li>
              {/each}
            </ul>
          </section>
        {/each}
      </div>
    {/if}
  </main>
</div>

<style>
  main {
    max-width: 56rem;
    margin: 0 auto;
    padding: 1rem 1.25rem 2rem;
  }

  .note {
    margin-bottom: 1rem;
  }

  .groups {
    display: grid;
    gap: 1rem;
  }

  ul {
    list-style: none;
    margin: 0;
    padding: 0;
  }

  li {
    display: flex;
    flex-wrap: wrap;
    align-items: flex-start;
    justify-content: space-between;
    gap: 0.4rem 1rem;
    padding: 0.6rem 0;
    border-top: 1px solid var(--border);
  }

  li:first-child {
    padding-top: 0;
    border-top: 0;
  }

  li:last-child {
    padding-bottom: 0;
  }

  .what {
    flex: 1 1 20rem;
    min-width: 0;
  }

  .title {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.25rem 0.6rem;
  }

  .name {
    font-weight: 600;
    overflow-wrap: anywhere;
  }

  p {
    margin: 0.2rem 0 0;
  }

  li > a {
    flex: none;
  }
</style>
