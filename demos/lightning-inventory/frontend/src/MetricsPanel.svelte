<script>
  import Notice from './Notice.svelte'
  import UsageChart from './UsageChart.svelte'
  import { n, bytes, when } from './format.js'

  let { usage } = $props()
</script>

<div class="head">
  <h2>Reported by Confluent</h2>
  <span class="tag">Metrics API, last hour</span>
</div>
{#if usage.error}<Notice tone="warn">Not available: {usage.error}</Notice>{/if}
<div class="kpis">
  <div class="kpi"><span class="kpi-label">Compute</span><span class="kpi-value">{n(usage.ccu_minutes, 1)}</span><span class="kpi-sub">CCU minutes</span></div>
  <div class="kpi"><span class="kpi-label">Scanned by queries</span><span class="kpi-value">{bytes(usage.scanned_bytes)}</span><span class="kpi-sub">bytes scanned</span></div>
  <div class="kpi"><span class="kpi-label">Table size</span><span class="kpi-value">{bytes(usage.storage_bytes)}</span><span class="kpi-sub">storage</span></div>
</div>
<UsageChart title="Compute per minute" unit="CCU minutes in each minute" points={usage.ccu_series ?? []} format={(v) => n(v, v < 10 ? 2 : 1)} />
<UsageChart title="Scanned per minute" unit="scanned in each minute" points={usage.scanned_series ?? []} format={bytes} token="--s2" />
<UsageChart title="Table size per minute" unit="table size at each minute" points={usage.storage_series ?? []} format={bytes} token="--s3" />
<span class="hint">Usage, not latency. Each point is one minute, not a running total: the compute chart follows the workload. Latest data point: {when(usage.as_of)}. Confluent publishes these minutes late.</span>

<style>
  .head { display: flex; flex-wrap: wrap; align-items: center; gap: .4rem .9rem; }
  .head h2 { margin: 0 auto 0 0; font-size: var(--fs-h3); }
  .kpi-label { font-size: var(--fs-small); color: var(--text-2); }
</style>
