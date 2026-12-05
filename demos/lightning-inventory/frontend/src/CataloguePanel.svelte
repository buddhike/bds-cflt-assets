<script>
  import { n } from './format.js'
  import Notice from './Notice.svelte'

  // The catalogue: how big it is and the Initialise step, which loads it once. The size is the only
  // numbers the browser sets here (the server bounds them, and fixes them once keys of the size may
  // be in the table); Initialise loads what the server holds, never what is typed. The button is
  // there only until a load has started, and the server refuses a second one.
  let { cat, topic, active, busy, onsize, onload } = $props()

  let skusDraft = $state(null)
  let locsDraft = $state(null)
  const skus = $derived(skusDraft ?? cat.skus)
  const locs = $derived(locsDraft ?? cat.locations)
  const whole = (v, b) => Number.isInteger(v) && v >= b.min && v <= b.max
  const skusOk = $derived(whole(skus, cat.skus_bounds))
  const locsOk = $derived(whole(locs, cat.locations_bounds))
  const dirty = $derived(skus !== cat.skus || locs !== cat.locations)
  const fixed = $derived(cat.size_locked)

  async function apply() {
    if (!skusOk || !locsOk || fixed) return
    await onsize({ skus, locations: locs })
    skusDraft = locsDraft = null
  }
</script>

<section class="panel" data-tour="catalogue">
  <div class="panel-head">
    <h2>Catalogue</h2>
    <span class="pill" class:ok={cat.status === 'loaded'} class:busy={cat.status === 'loading'}>
      {cat.status === 'loaded' ? 'Loaded' : cat.status === 'loading' ? 'Loading…' : 'Not initialised'}
    </span>
  </div>
  <div class="stack">
    {#if cat.save_error}<Notice tone="warn" title="Not saved.">{cat.save_error}</Notice>{/if}
    <p class="muted">
      {n(cat.skus)} SKUs at {n(cat.locations)} locations: {n(cat.positions)} positions, produced once to <code>{topic}</code>.
    </p>
    <div class="row" data-tour="catalogue-size">
      <div class="field" class:invalid={!skusOk}>
        <label for="catalogue-skus">SKUs</label>
        <input
          id="catalogue-skus"
          type="number"
          min={cat.skus_bounds.min}
          max={cat.skus_bounds.max}
          step="1"
          value={skus}
          disabled={fixed || busy}
          oninput={(e) => (skusDraft = e.currentTarget.valueAsNumber)}
          onkeydown={(e) => e.key === 'Enter' && apply()}
          style="width: 8.5rem"
        />
      </div>
      <div class="field" class:invalid={!locsOk}>
        <label for="catalogue-locations">Locations (stores)</label>
        <input
          id="catalogue-locations"
          type="number"
          min={cat.locations_bounds.min}
          max={cat.locations_bounds.max}
          step="1"
          value={locs}
          disabled={fixed || busy}
          oninput={(e) => (locsDraft = e.currentTarget.valueAsNumber)}
          onkeydown={(e) => e.key === 'Enter' && apply()}
          style="width: 8.5rem"
        />
      </div>
      {#if dirty && !fixed}<button class="sm" disabled={!skusOk || !locsOk || busy} onclick={apply}>Apply</button>{/if}
    </div>
    <span class="hint">
      {#if fixed}
        The size is fixed: the catalogue has started to load or the events have run, and the table keeps its rows. Launch the demo again for another size.
      {:else if !skusOk || !locsOk}
        Enter whole numbers: {n(cat.skus_bounds.min)} to {n(cat.skus_bounds.max)} SKUs and {n(cat.locations_bounds.min)} to {n(cat.locations_bounds.max)} locations.
      {:else}
        Up to {n(cat.skus_bounds.max)} SKUs at {n(cat.locations_bounds.max)} locations. The size can be chosen until the catalogue starts to load or the events start.
      {/if}
    </span>
    {#if cat.status !== 'not_loaded'}
      <div role="progressbar" data-tour="catalogue-progress" aria-label="Catalogue loaded" aria-valuemin="0" aria-valuemax={cat.shards_total} aria-valuenow={cat.shards_done} class="bar">
        <div class="fill" style={`width: ${(100 * cat.shards_done) / cat.shards_total}%`}></div>
      </div>
      <span class="hint">{cat.shards_done} of {cat.shards_total} parts, {n(cat.records)} records sent{cat.errors ? `, ${n(cat.errors)} errors` : ''}.</span>
    {/if}
    {#if cat.status === 'not_loaded'}
      <div class="row">
        <button class="primary" data-tour="catalogue-load" disabled={busy || !active || dirty} onclick={onload}>Initialise</button>
        {#if !active}
          <span class="hint">Needs the Lightning Table to be active.</span>
        {:else if dirty}
          <span class="hint">Apply the size first.</span>
        {:else}
          <span class="hint">Loads the catalogue once. It cannot be loaded again.</span>
        {/if}
      </div>
    {/if}
  </div>
</section>

<style>
  /* The load's progress bar. These rules were in App.svelte, whose scoped styles do not reach this
     component's elements, so the bar had no height and was invisible. */
  .bar { height: .5rem; border-radius: var(--r-pill); background: var(--surface-2); overflow: hidden; }
  .fill { height: 100%; background: var(--accent); transition: width .5s; }
</style>
