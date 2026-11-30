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
