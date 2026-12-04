<script>
  // The inventory console: read-after-write of one position.
  //   Select  picks a position the catalogue stocks.
  //   Query   reads its quantity from the Lightning Table.
  //   Sell / Stock  write the quantity minus or plus 1 to Kafka.
  // The quantity shown changes on a Query and on nothing else: a write is shown apart, as what
  // Kafka acknowledged, and marks the quantity as out of date until the next Query. Nothing here
  // says or implies that the table already has a written value.
  import { tick } from 'svelte'
  import { SelectPosition, QueryPosition, AdjustPosition, ApiError } from './api.js'
  import { emitGuideEvent } from './guide'
  import Notice from './Notice.svelte'
  import { n, clock, ms } from './format.js'

  // A non-empty disabledReason means the table is not active: Query, Sell and Stock are off.
  let { disabledReason = '' } = $props()

  let position = $state(null) // {sku, location_id}, as Select answered
  let query = $state(null) // the last Query answer of this position
  let write = $state(null) // the last Sell or Stock answer of this position
  // Whether the quantity shown may be out of date: '' (no write since the Query), 'changed' (a
  // write was acknowledged since) or 'maybe' (a write ended without an answer, so it may or may
  // not be in Kafka). Only a Query clears it.
  let changed = $state('')
  // A write ended without an answer since the last write we know of, so a Query cannot be
  // compared with that one: the unknown write may have landed after it.
  let unsure = $state(false)
  // What the user did to this position, newest first, kept in memory only. Select empties it: the
  // rows are one position's story.
  let history = $state([])
  let seq = 0
  const HISTORY = 8
  let pending = $state('') // the request in flight: '' | 'select' | 'query' | 'sell' | 'stock'
  let problem = $state(null) // {action, status, text} of the last request that did not succeed

  const busy = $derived(pending !== '')
  const writing = $derived(pending === 'sell' || pending === 'stock')
  const pendingText = { select: 'Selecting…', query: 'Querying…', sell: 'Writing to Kafka…', stock: 'Writing to Kafka…' }
  const labels = { select: 'Select', query: 'Query', sell: 'Sell', stock: 'Stock' }
  // The controls, to give focus back when a request ends: all of them are disabled while it
  // runs, and a disabled button loses the keyboard.
  const els = {}

  const found = $derived(query !== null && query.found === true && query.quantity !== null)
  const ready = $derived(position !== null && disabledReason === '' && !busy)

  // How a Query's quantity compares with the last write of this position: what the table
  // returned, not why. Skipped while a write is unsure.
  function compare(quantity) {
    if (write === null || unsure) return ''
    if (quantity === write.written_quantity) return 'written'
    if (quantity === write.previous_quantity) return 'previous'
    return 'other'
  }
  // Seconds from Kafka's acknowledgement to the table's answer: both times are the control
  // task's clock.
  function secondsAfterWrite(queriedAt) {
    if (write === null || unsure) return null
    const s = (Date.parse(queriedAt) - Date.parse(write.written_at)) / 1000
    return Number.isFinite(s) && s >= 0 ? s : null
  }
  const shortNote = { previous: 'before the write', written: 'as written', other: 'not read or written' }

  function record(row) {
    history = [{ id: ++seq, ...row }, ...history].slice(0, HISTORY)
  }

  const sentence = (s) => s.charAt(0).toUpperCase() + s.slice(1)
  // The server asks for patience in its own words: keep the reason, drop the repeated lead-in.
  const calm = (s) => sentence(s.replace(/;?\s*wait a moment\.?$/i, '') || s)

  function fail(action, err) {
    const status = err instanceof ApiError ? err.status : 0
    problem = { action, status, text: err instanceof ApiError ? String(err) : 'Could not reach the server.' }
    // A write that got no answer (the connection dropped, Kafka did not acknowledge, the table
    // or Kafka timed out) may be in the topic all the same.
    if ((action === 'sell' || action === 'stock') && [0, 502, 504].includes(status)) {
      unsure = true
      if (changed === '') changed = 'maybe'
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
    write = null
    changed = ''
    unsure = false
    history = []
    emitGuideEvent('position-selected')
  }

  async function doQuery() {
    if (!ready) return
    const r = await run('query', () => QueryPosition(position))
    if (!r) return
    const isFound = r.found === true && r.quantity !== null
    const relation = isFound ? compare(r.quantity) : ''
    query = { ...r, relation, after: isFound ? secondsAfterWrite(r.queried_at) : null }
    changed = ''
    record({
      time: clock(r.queried_at),
      action: 'Query',
      result: isFound ? n(r.quantity) : 'Not found',
      note: shortNote[relation] ?? '',
      took: ms(r.latency_ms),
    })
  }

  async function adjust(action) {
    if (!ready) return
    const r = await run(action, () => AdjustPosition({ ...position, action }))
    if (!r) return
    write = r
    changed = 'changed'
    unsure = false
    record({
      time: clock(r.written_at),
      action: actionLabel(r.action),
      result: `read ${n(r.previous_quantity)}, wrote ${n(r.written_quantity)}`,
      note: '',
      took: `${ms(r.ack_ms)} to ack`,
    })
    emitGuideEvent('position-adjusted', { action: r.action })
  }

  const actionLabel = (a) => labels[a] ?? 'Write'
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
  <button bind:this={els.select} data-tour="console-select" disabled={busy} onclick={select}>Select</button>
  <button bind:this={els.query} class="primary" disabled={!ready} aria-describedby="inv-reason" onclick={doQuery}>Query</button>
  <button bind:this={els.sell} data-tour="console-sell" disabled={!ready} aria-describedby="inv-reason" aria-label="Sell 1 unit" onclick={() => adjust('sell')}>Sell 1</button>
  <button bind:this={els.stock} disabled={!ready} aria-describedby="inv-reason" aria-label="Stock 1 unit" onclick={() => adjust('stock')}>Stock 1</button>
</div>
<span class="hint" id="inv-reason">{#if !position}Click Select to pick a position.{/if}{#if !position && disabledReason}{' '}{/if}{#if disabledReason}{disabledReason}{/if}</span>

{#if problem}
  {#if problem.status === 429}
    <Notice tone="warn" title="Wait a moment.">{calm(problem.text)}</Notice>
  {:else}
    <Notice tone="danger" alert title={`${labels[problem.action]} ${[400, 404, 409].includes(problem.status) ? 'refused.' : 'failed.'}`}>{sentence(problem.text)}</Notice>
  {/if}
{/if}

<div class="kpi" aria-live="polite" aria-busy={pending === 'query'}>
  <div class="kpi-head">
    <span class="kpi-label">Quantity in the table</span>
    {#if query && changed === 'changed'}
      <span class="pill warn">Changed since this query</span>
    {:else if query && changed === 'maybe'}
      <span class="pill warn">May have changed since this query</span>
    {/if}
  </div>
  {#if !query}
    <span class="kpi-value faint">—</span>
    <span class="kpi-sub">Not queried yet.</span>
  {:else if found}
    <span class="kpi-value" class:stale={changed !== ''}>{n(query.quantity)}</span>
    <span class="kpi-sub">Queried at {clock(query.queried_at)}, in {ms(query.latency_ms)}.</span>
    {#if changed === 'changed' && write}
      <span class="kpi-sub">{actionLabel(write.action)} wrote {n(write.written_quantity)} after this query. Query again to read the table.</span>
    {:else if changed === 'maybe'}
      <span class="kpi-sub">A write did not finish, so it may or may not be in Kafka. Query again to read the table.</span>
    {:else if query.relation === 'previous'}
      <span class="kpi-sub">Still the quantity read before the write ({n(write.previous_quantity)}){query.after === null ? '' : `, ${n(query.after, 1)} s after Kafka acknowledged it`}.</span>
    {:else if query.relation === 'written'}
      <span class="kpi-sub">Matches the write ({n(write.written_quantity)}){query.after === null ? '' : `, ${n(query.after, 1)} s after Kafka acknowledged it`}.</span>
    {:else if query.relation === 'other'}
      <span class="kpi-sub">Not the quantity read ({n(write.previous_quantity)}) or written ({n(write.written_quantity)}). Another write may have changed it.</span>
    {/if}
  {:else}
    <span class="kpi-value">Not found</span>
    <span class="kpi-sub">No position in the table for this key. Load the catalogue first.</span>
    <span class="kpi-sub">Queried at {clock(query.queried_at)}, in {ms(query.latency_ms)}.</span>
  {/if}
</div>

<div class="kpi" aria-live="polite" aria-busy={writing}>
  <span class="kpi-label">Last write to Kafka</span>
  {#if writing}
    <span class="kpi-sub">Writing. The first write after the control task starts takes longer: it connects to Kafka.</span>
  {/if}
  {#if !write}
    <span class="kpi-value faint">—</span>
    <span class="kpi-sub">No write yet.</span>
  {:else}
    <span class="line">{actionLabel(write.action)}: read {n(write.previous_quantity)}, wrote {n(write.written_quantity)}.</span>
    <span class="kpi-sub">Kafka acknowledged in {ms(write.ack_ms)} (partition {write.partition}, offset {write.offset}) at {clock(write.written_at)}.</span>
    <span class="kpi-sub">{write.note}</span>
    {#if write.ack_ms >= 1000}
      <span class="kpi-sub">The first write after the control task starts includes the connection to Kafka, so it takes longer.</span>
    {/if}
  {/if}
</div>

<div class="history" data-tour="console-history">
  <span class="kpi-label" id="inv-history-label">Last {HISTORY} actions on this position, newest first</span>
  {#if history.length}
    <div class="table-box">
      <table class="data" aria-labelledby="inv-history-label">
        <thead><tr><th scope="col">Time</th><th scope="col">Action</th><th scope="col">Result</th><th scope="col" class="r">Latency</th></tr></thead>
        <tbody>
          {#each history as h (h.id)}
            <tr>
              <td class="when">{h.time}</td>
              <td>{h.action}</td>
              <td>{h.result}{#if h.note}{' '}<span class="note">({h.note})</span>{/if}</td>
              <td class="r">{h.took}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {:else}
    <span class="hint">Nothing yet.</span>
  {/if}
</div>

<style>
  .head { display: flex; flex-wrap: wrap; align-items: center; gap: .4rem .9rem; }
  .head h2 { margin: 0 auto 0 0; font-size: var(--fs-h3); }
  .kpi-head { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: .25rem .6rem; }
  .kpi-label { font-size: var(--fs-small); color: var(--text-2); }
  .kpi-sub { color: var(--text-2); }
  .kpi-value.stale { color: var(--text-2); }
  .position { margin: 0; display: grid; gap: .6rem; grid-template-columns: repeat(auto-fit, minmax(min(100%, 11.5rem), 1fr)); }
  .position dt, .position dd { margin: 0; }
  .value { font: 500 1.4rem/1.25 var(--mono); letter-spacing: 0; overflow-wrap: anywhere; }
  .value.empty { color: var(--text-3); }
  .line { font-weight: 600; font-variant-numeric: tabular-nums; }
  .hint { font-size: var(--fs-small); color: var(--text-2); }
  .history { display: grid; gap: .3rem; }
  .when { white-space: nowrap; font-variant-numeric: tabular-nums; }
  .note { color: var(--text-2); }
</style>
