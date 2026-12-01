export const n = (v, d = 0) => (v ?? 0).toLocaleString(undefined, { maximumFractionDigits: d, minimumFractionDigits: d })
export const bytes = (v) => {
  const u = ['B', 'KB', 'MB', 'GB', 'TB']
  let i = 0
  while (v >= 1024 && i < u.length - 1) {
    v /= 1024
    i++
  }
  return `${n(v, i ? 1 : 0)} ${u[i]}`
}
export const when = (s) => (s ? new Date(s * 1000).toLocaleTimeString() : 'no data yet')
// A time from the server (RFC 3339) as a local clock time with tenths of a second, so a read
// after a write can be told from one a moment later. Empty if it is not a time.
export const clock = (iso) => {
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit', second: '2-digit', fractionalSecondDigits: 1 })
}
// A duration in milliseconds: one decimal below 100 ms, none above.
export const ms = (v) => `${n(v, v < 100 ? 1 : 0)} ms`
