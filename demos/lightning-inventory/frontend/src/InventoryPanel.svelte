<script>
  // The inventory console: read-after-write of one position. Select picks a position, Query
  // reads its quantity from the Lightning Table, and (next to Query) Sell and Stock write to
  // Kafka. Every number shown is what the server answered to that one action: the quantity is
  // never updated by anything but a Query.
  import { tick } from 'svelte'
  import { SelectPosition, QueryPosition, ApiError } from './api.js'
  import Notice from './Notice.svelte'
  import { n, clock, ms } from './format.js'

  // A non-empty disabledReason means the table is not active, so Query is off.
  let { disabledReason = '' } = $props()

  let position = $state(null) // {sku, location_id}, as Select answered
  let query = $state(null) // the last Query answer of this position
  let pending = $state('') // the request in flight: '' | 'select' | 'query'
  let problem = $state(null) // {action, status, text} of the last request that did not succeed

  const busy = $derived(pending !== '')
  const pendingText = { select: 'Selecting…', query: 'Querying…' }
  const labels = { select: 'Select', query: 'Query' }
  // The controls, to give focus back when a request ends: all of them are disabled while it
  // runs, and a disabled button loses the keyboard.
  const els = {}

  const found = $derived(query !== null && query.found === true && query.quantity !== null)
  const canQuery = $derived(position !== null && disabledReason === '' && !busy)

  const sentence = (s) => s.charAt(0).toUpperCase() + s.slice(1)
  // The server asks for patience in its own words: keep the reason, drop the repeated lead-in.
  const calm = (s) => sentence(s.replace(/;?\s*wait a moment\.?$/i, '') || s)

  function fail(action, err) {
    if (err instanceof ApiError) {
      problem = { action, status: err.status, text: String(err) }
    } else {
      problem = { action, status: 0, text: 'Could not reach the server.' }
    }
  }

  // One request at a time: the buttons are disabled meanwhile, and this guards the rest.
  async function run(name, call) {
    if (busy) return undefined
    pending = name
    problem = null
    try {
      return await call()
    } catch (err) {
      fail(name, err)
      return undefined
    } finally {
      pending = ''
      await tick()
      const a = document.activeElement
      if (!a || a === document.body || a.disabled) els[name]?.focus()
    }
  }

  async function select() {
    const p = await run('select', SelectPosition)
    if (!p) return
    position = { sku: p.sku, location_id: p.location_id }
    query = null
  }

  async function doQuery() {
    if (!canQuery) return
    const r = await run('query', () => QueryPosition(position))
    if (r) query = r
  }
</script>

<div class="head">
  <h2>Inventory console</h2>
  {#if pending}<span class="pill busy">{pendingText[pending]}</span>{:else}<span class="tag">Read after write</span>{/if}
</div>

<div role="group" aria-label="Selected position" aria-live="polite">
  <dl class="position">
    <div class="kpi">
      <dt class="kpi-label">SKU</dt>
      <dd class="value" class:empty={!position}>{position ? position.sku : '—'}</dd>
    </div>
    <div class="kpi">
      <dt class="kpi-label">Location ID</dt>
      <dd class="value" class:empty={!position}>{position ? position.location_id : '—'}</dd>
    </div>
  </dl>
</div>

<div class="row" role="group" aria-label="Position actions">
  <button bind:this={els.select} disabled={busy} onclick={select}>Select</button>
  <button bind:this={els.query} class="primary" disabled={!canQuery} aria-describedby="inv-reason" onclick={doQuery}>Query</button>
</div>
<span class="hint" id="inv-reason">{#if !position}Click Select to pick a position. {/if}{#if disabledReason}{disabledReason}{/if}</span>

{#if problem}
  {#if problem.status === 429}
    <Notice tone="warn" title="Wait a moment.">{calm(problem.text)}</Notice>
  {:else}
    <Notice tone="danger" alert title={`${labels[problem.action]} ${[400, 404, 409].includes(problem.status) ? 'refused.' : 'failed.'}`}>{sentence(problem.text)}</Notice>
  {/if}
{/if}

<div class="kpi" aria-live="polite" aria-busy={pending === 'query'}>
  <span class="kpi-label">Quantity in the table</span>
  {#if !query}
    <span class="kpi-value faint">—</span>
    <span class="kpi-sub">Not queried yet.</span>
  {:else if found}
    <span class="kpi-value">{n(query.quantity)}</span>
    <span class="kpi-sub">Queried at {clock(query.queried_at)}, in {ms(query.latency_ms)}.</span>
  {:else}
    <span class="kpi-value">Not found</span>
    <span class="kpi-sub">No position in the table for this key. Load the catalogue first.</span>
    <span class="kpi-sub">Queried at {clock(query.queried_at)}, in {ms(query.latency_ms)}.</span>
  {/if}
</div>

<style>
  .head { display: flex; flex-wrap: wrap; align-items: center; gap: .4rem .9rem; }
  .head h2 { margin: 0 auto 0 0; font-size: var(--fs-h3); }
  .kpi-label { font-size: var(--fs-small); color: var(--text-2); }
  .position { margin: 0; display: grid; gap: .6rem; grid-template-columns: repeat(auto-fit, minmax(min(100%, 10rem), 1fr)); }
  .position dt, .position dd { margin: 0; }
  .value { font: 500 1.4rem/1.25 var(--mono); letter-spacing: 0; overflow-wrap: anywhere; }
  .value.empty { color: var(--text-3); }
  .hint { font-size: var(--fs-small); color: var(--text-2); }
</style>
