// The one place the UI talks to the Go control service: calls over HTTP. Components import
// from here and never call fetch themselves. The browser can set only whether each load
// runs and its rate, the catalogue's size (the server bounds all three) and, for the inventory
// console, one position and the word sell or stock.

/** A request the server refused or could not answer. Its text is the server's message. */
export class ApiError extends Error {
  constructor(message, status) {
    super(message)
    this.name = 'ApiError'
    /** The HTTP status, so a component can tell a rate limit (429) from a failure. */
    this.status = status
  }
  // Components show String(err), which must be the message itself.
  toString() {
    return this.message
  }
}

async function http(method, path, body) {
  const res = await fetch(path, {
    method,
    credentials: 'same-origin',
    headers: { 'X-LIGHTNING': '1', ...(body === undefined ? {} : { 'Content-Type': 'application/json' }) },
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  let data = null
  try {
    data = await res.json()
  } catch {
    // Reported by status below.
  }
  if (!res.ok) {
    throw new ApiError((data && data.error) || `The request failed (${res.status})`, res.status)
  }
  return data
}

/** Everything the page shows apart from the charts. */
export const GetState = () => http('GET', '/api/state')

/** The latency series of every scenario for the last 5, 15 or 60 minutes, at 1 s. */
export const GetLatency = (minutes) => http('GET', `/api/latency?minutes=${encodeURIComponent(minutes)}`)

/**
 * Starts or stops the live events, and/or sets their rate. Resolves to the new state plus what the
 * request did: `started` (this request started them), `running` (they run now) and `ignored` (what
 * the request asked to start that already ran). A start that loses to someone else's is a 200 with
 * started false and running true, and nothing it asked for, the rate included, was applied.
 */
export const ChangeEvents = (change) => http('POST', '/api/events', change)

/**
 * Starts or stops all the queries ({running}) or single scenarios ({scenarios: {by_sku: true}}),
 * and/or sets their total rate. Resolves to the new state plus `started`, `running` and `ignored`
 * (the scenario names whose start was ignored because they already run), as ChangeEvents does.
 */
export const ChangeQueries = (change) => http('POST', '/api/queries', change)

/**
 * Chooses how many SKUs and locations (stores) the catalogue has, before it is loaded. The server
 * bounds both and refuses a change once the catalogue has started to load or the events have run.
 * Resolves to the new state.
 */
export const ChangeCatalogueSize = ({ skus, locations }) => http('POST', '/api/catalogue/size', { skus, locations })

/** Loads the whole catalogue (at the size the server holds) into the topic. */
export const LoadCatalogue = () => http('POST', '/api/catalogue/load')

/** Picks a random position that the catalogue stocks. Resolves to {sku, location_id}. */
export const SelectPosition = () => http('POST', '/api/inventory/select')

/**
 * Reads one position's quantity from the Lightning Table, by primary key. Resolves to
 * {sku, location_id, found, quantity, latency_ms, queried_at}. When found is false the table has
 * no row for the position and quantity is null: that is not a quantity of 0.
 */
export const QueryPosition = ({ sku, location_id }) => http('POST', '/api/inventory/query', { sku, location_id })

/**
 * Sells ('sell') or stocks ('stock') one unit of a position: the server reads the quantity from
 * the table and writes it minus or plus 1 to Kafka. The browser sends only the action, never a
 * quantity. Resolves to {sku, location_id, action, previous_quantity, written_quantity, ack_ms,
 * partition, offset, written_at, note}: what Kafka acknowledged, which says nothing about whether
 * the table shows it yet.
 */
export const AdjustPosition = ({ sku, location_id, action }) => http('POST', '/api/inventory/adjust', { sku, location_id, action })

/**
 * What the demo made in Confluent Cloud, with a link into the console for each. Resolves to a list of
 * {group, name, kind, url, description, verified}. `verified` is true only for a link whose pattern
 * was opened against a live console.
 */
export const GetResources = () => http('GET', '/api/resources')
