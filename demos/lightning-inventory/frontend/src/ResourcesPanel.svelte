<script>
  // The Resources drawer: what the demo made in Confluent Cloud, as links into the console. The
  // server builds the list (internal/server/consolelinks.go); this only shows it. Confluent does not
  // document the console's page addresses, so a link that has not been opened against a live console
  // says so, and the whole drawer says so once.
  import Notice from './Notice.svelte'

  let { resources = null, error = '' } = $props()

  const kinds = {
    environment: 'Environment',
    kafka_cluster: 'Kafka cluster',
    topic: 'Topic',
    schema_subject: 'Schema subject',
    lightning_table: 'Lightning Table',
  }
  // Only a link into the console is a link: whatever else the server said is shown as text.
  const isConsole = (u) => typeof u === 'string' && u.startsWith('https://confluent.cloud/')

  // Grouped, in the order the server sent them.
  const groups = $derived.by(() => {
    const out = []
    for (const r of resources ?? []) {
      let g = out.find((x) => x.name === r.group)
      if (!g) out.push((g = { name: r.group, items: [] }))
      g.items.push(r)
    }
    return out
  })
  const unchecked = $derived((resources ?? []).some((r) => !r.verified))
</script>

<div class="head">
  <h2>Resources</h2>
  <span class="tag">Confluent Cloud console</span>
</div>
{#if error}<Notice tone="warn" title="Resources.">{error}</Notice>{/if}
{#if resources === null && !error}<p class="muted">Loading…</p>{/if}
{#if resources !== null && resources.length === 0}<p class="muted">The links are not available: this task does not know the environment or the cluster.</p>{/if}
{#if unchecked}
  <Notice tone="warn" title="Links not checked yet.">
    Confluent does not document the console's page addresses, and none of these has been opened against a live console. If a link lands on the wrong page, open the environment and look from there.
  </Notice>
{/if}
{#each groups as g (g.name)}
  <section class="group" aria-label={g.name}>
    <h3>{g.name}</h3>
    <ul class="resources">
      {#each g.items as r (r.kind)}
        <li>
          <span class="top">
            {#if isConsole(r.url)}
              <a href={r.url} target="_blank" rel="noopener noreferrer">{r.name}<svg class="icon" viewBox="0 0 16 16" width="14" height="14" aria-hidden="true" focusable="false"><path d="M9 3h4v4M13 3 7.5 8.5M6.5 4H3.5v8.5H12V9.5" /></svg><span class="sr-only"> (opens in a new tab)</span></a>
            {:else}
              <span class="name">{r.name}</span>
            {/if}
            <span class="tag">{kinds[r.kind] ?? r.kind}</span>
          </span>
          <span class="desc">{r.description}</span>
          {#if !r.verified}<span class="hint">Link not checked yet.</span>{/if}
        </li>
      {/each}
    </ul>
  </section>
{/each}

<style>
  .head { display: flex; flex-wrap: wrap; align-items: center; gap: .4rem .9rem; }
  .head h2 { margin: 0 auto 0 0; font-size: var(--fs-h3); }
  .group { display: grid; gap: .25rem; }
  .group h3 { margin: 0; font-size: var(--fs-small); font-weight: 600; color: var(--text-2); text-transform: uppercase; letter-spacing: .06em; }
  .resources { list-style: none; margin: 0; padding: 0; border: 1px solid var(--border); border-radius: var(--r-md); background: var(--bg); }
  .resources li { display: grid; gap: .15rem; padding: .5rem .7rem; }
  .resources li + li { border-top: 1px solid var(--border); }
  .top { display: flex; flex-wrap: wrap; align-items: center; gap: .25rem .6rem; }
  .top a, .name { font-weight: 600; display: inline-flex; align-items: center; gap: .35rem; overflow-wrap: anywhere; }
  .top .tag { margin-left: auto; }
  .desc { color: var(--text-2); font-size: var(--fs-small); }
  .hint { font-size: var(--fs-small); color: var(--text-2); }
</style>
