<script>
  // One usage figure over time, one point per new Confluent data point. The history is kept
  // in the browser (it starts when the page opens). Series colour is the shared token --s1.
  let { title, unit, points, format, token = '--s1' } = $props()

  const W = 640
  const H = 90
  const M = { l: 52, r: 8, t: 6, b: 18 }
  const RANGE = 3600

  function niceMax(v) {
    if (!(v > 0)) return 1
    const p = Math.pow(10, Math.floor(Math.log10(v)))
    for (const m of [1, 2, 5, 10]) if (v <= m * p) return m * p
    return 10 * p
  }

  const view = $derived.by(() => {
    const end = points.length ? points[points.length - 1].t : 0
    const start = end - RANGE
    const max = niceMax(Math.max(0, ...points.map((p) => p.v)))
    const x = (t) => M.l + ((t - start) / RANGE) * (W - M.l - M.r)
    const y = (v) => M.t + (1 - v / max) * (H - M.t - M.b)
    const d = points.map((p, i) => `${i ? 'L' : 'M'}${x(p.t).toFixed(1)} ${y(p.v).toFixed(1)}`).join('')
    const yticks = [0, 0.5, 1].map((f) => ({ y: y(max * f), label: format(max * f) }))
    const xticks = [0, 0.5, 1].map((f) => ({ x: x(start + RANGE * f), label: f === 1 ? 'now' : `-${Math.round(RANGE * (1 - f) / 60)}m` }))
    return { d, yticks, xticks }
  })
  const last = $derived(points.length ? points[points.length - 1].v : null)
</script>

<section class="panel chart compact" aria-label={`${title} over time, last hour`}>
  <div class="panel-head">
    <h3>{title}</h3>
    <ul class="legend">
      <li><span class="swatch" style={`background: var(${token})`}></span>{unit}{#if last !== null}<b class="mono">&nbsp;{format(last)}</b>{/if}</li>
    </ul>
  </div>
  <svg viewBox={`0 0 ${W} ${H}`} role="img" aria-label={`${title} chart`}>
    {#each view.yticks as t}
      <line class="gl" x1={M.l} x2={W - M.r} y1={t.y} y2={t.y} />
      <text class="axis" x={M.l - 6} y={t.y + 3} text-anchor="end">{t.label}</text>
    {/each}
    {#each view.xticks as t}
      <text class="axis" x={t.x} y={H - 4} text-anchor="middle">{t.label}</text>
    {/each}
    <path class="line" d={view.d} style={`stroke: var(${token})`} />
    {#if points.length === 0}
      <text class="axis" x={W / 2} y={H / 2} text-anchor="middle">Waiting for the first data point</text>
    {/if}
  </svg>
</section>

<style>
  .compact { padding: .5rem .7rem; }
  .compact :global(.panel-head) { margin-bottom: .2rem; }
  .compact :global(.legend) { margin: 0; }
</style>
