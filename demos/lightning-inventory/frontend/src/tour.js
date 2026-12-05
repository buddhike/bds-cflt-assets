// The Narrate tour: what the demo shows, and how to run it, step by step. It is built on libs/guide
// (./guide, a copy that libs/design/sync.sh keeps), which draws a ring on a target and a card with
// the words. This file is only the storyline.
//
//   inventory events -> Kafka topic -> Confluent Lightning Table -> sub-second SQL queries
//
// A step that asks the person to do something waits for an event that App.svelte,
// InventoryPanel.svelte or the like emits when the action succeeds (emitGuideEvent). Every step can
// be skipped, and a target that is not on the screen is not an error: the card shows with no ring.
//
// The targets are data-tour attributes, which the components own, so a change of layout does not
// break the tour.
import { tick } from 'svelte'
import { emitGuideEvent } from './guide'

const target = (name) => `[data-tour="${name}"]`

// How long a step may wait for the table or a load before it gives up and shows without its ring.
const MINUTES = 60_000

/**
 * The steps. `ctx` is what the tour may ask of the page:
 *   openDrawer(name)  opens 'inventory', 'resources' or 'metrics', or closes all with ''
 *   tableActive()     whether the Lightning Table is Active
 *   catalogueLoaded() whether the catalogue is loaded
 */
export function buildSteps(ctx) {
  // Opens a drawer (or none) and lets the page draw it before the guide looks for its target.
  const show = (name) => async () => {
    ctx.openDrawer(name)
    await tick()
  }
  return [
    {
      id: 'welcome',
      title: 'Inventory events to sub-second queries',
      body:
        'A retailer streams inventory positions (a SKU, a location and a quantity) to a Kafka topic. A Confluent Cloud Lightning Table on that topic makes the positions queryable with SQL, and this demo measures how fast. Nothing here starts until you press a button: Initialise, or a Start button.',
    },
    {
      id: 'table',
      target: target('table-status'),
      title: 'The Lightning Table',
      body:
        'Terraform made the table while the demo launched. It shows Active when it can be queried, which can take a few more minutes. You can carry on with the tour while it is not: the steps that need it say so and wait.',
      before: show(''),
    },
    {
      id: 'size',
      target: target('catalogue-size'),
      title: 'Choose a small catalogue',
      body:
        'The catalogue is the set of positions the demo uses. The default is about 10 million, which takes about 7 minutes to load. For a quick tour use 100 SKUs at 5 locations (288 positions). The size is fixed once the catalogue starts to load or the events start, so choose it now.',
      hint: 'Type 100 SKUs and 5 locations, then press Apply. If the size is already fixed, skip this step.',
      advanceOn: { event: 'catalogue-size-applied' },
      before: show(''),
      waitFor: target('catalogue-size'),
    },
    {
      id: 'load',
      target: target('catalogue-load'),
      title: 'Initialise the demo',
      body:
        'Initialise writes every position of the catalogue to the topic, once. It runs only once for this demo, so a catalogue that is already loaded has no button. It works when the Lightning Table is Active, so this step waits for that, which can take a few minutes after launch.',
      hint: 'Press Initialise. If the catalogue is already loaded, skip this step.',
      advanceOn: { event: 'catalogue-load-started' },
      // The catalogue loads once and then has no button: a loaded one skips this step, so the tour
      // never waits for a button that is not there. The pause lets the step finish entering.
      before: () => {
        if (ctx.catalogueLoaded()) setTimeout(() => emitGuideEvent('catalogue-load-started'), 300)
      },
      waitFor: () => ctx.tableActive(),
      waitTimeoutMs: 10 * MINUTES,
    },
    {
      id: 'loading',
      target: target('catalogue-progress'),
      title: 'The load finishes',
      body:
        'The bar counts the 64 parts of the load. 288 positions take seconds, and the full catalogue about 7 minutes. If it is still loading, the tour waits here until it is done. Press Next to carry on without waiting.',
      waitFor: () => ctx.catalogueLoaded(),
      waitTimeoutMs: 15 * MINUTES,
    },
    {
      id: 'events',
      target: target('events'),
      title: 'Start the inventory events',
      body:
        'Each event is one position written to the topic with its latest quantity, keyed by SKU and location, so the table keeps the newest quantity of each. The default is 10 a second and the most is 200. If someone else has already started them, your Start is ignored and the page says so.',
      hint: 'Press Start under Inventory events.',
      advanceOn: { event: 'events-started' },
    },
    {
      id: 'queries',
      target: target('queries'),
      title: 'Start the queries',
      body:
        'The load generator asks the table three questions: all locations of one SKU, one SKU at 1 to 50 locations, and one position by its key. The rate is the total, shared by the scenarios. Needs the Lightning Table to be Active. If a second person presses Start while they run, that Start is ignored, and the rate they set is not applied.',
      hint: 'Press Start under Queries.',
      advanceOn: { event: 'queries-started' },
      waitFor: () => ctx.tableActive(),
      waitTimeoutMs: 10 * MINUTES,
    },
    {
      id: 'charts',
      target: target('charts'),
      title: 'Read the latency charts',
      body:
        'Each chart shows p50, p95 and p99 latency per second for one scenario, measured from sending a query to reading the whole answer. The points arrive a few seconds late, so give them 10 to 30 seconds.',
      before: show(''),
    },
    {
      id: 'console-select',
      target: target('console-select'),
      title: 'The inventory console',
      body:
        'The Console shows read-after-write for one position. Select picks a position the catalogue stocks. Sell and Stock need the catalogue loaded and the Lightning Table Active.',
      hint: 'Press Select.',
      advanceOn: { event: 'position-selected' },
      before: show('inventory'),
      waitFor: target('console-select'),
    },
    {
      id: 'console-sell',
      target: target('console-sell'),
      title: 'Sell one unit',
      body:
        'Sell reads the quantity from the table and writes it minus 1 to Kafka, then waits for Kafka to acknowledge. This step waits for the Lightning Table to be Active. If the catalogue is not loaded the position is not in the table and the console says so.',
      hint: 'Press Sell 1.',
      advanceOn: { event: 'position-adjusted', matches: (d) => d && d.action === 'sell' },
      waitFor: () => ctx.tableActive(),
      waitTimeoutMs: 10 * MINUTES,
    },
    {
      id: 'console-history',
      target: target('console-history'),
      placement: 'right',
      title: 'The history row',
      body:
        'The row says what the console read and what it wrote. The quantity above it is marked as changed. Press Query to read the table again: a read right after a write may still show the old quantity, and how long it takes to catch up is what the demo shows.',
    },
    {
      id: 'metrics',
      target: target('metrics-drawer'),
      placement: 'right',
      title: 'Metrics',
      body:
        'What Confluent itself reports for the table: compute, bytes scanned and storage. That is usage, not latency, and it arrives minutes late.',
      before: show('metrics'),
      waitFor: target('metrics-drawer'),
    },
    {
      id: 'resources',
      target: target('resources-drawer'),
      placement: 'right',
      title: 'Resources',
      body:
        'Links into the Confluent Cloud console for the environment, the cluster, the topic, its schema and the Lightning Table, each opening in a new tab. They have not been checked against a live console yet, and the drawer says so.',
      before: show('resources'),
      waitFor: target('resources-drawer'),
    },
    {
      id: 'done',
      title: 'That is the demo',
      body: 'Press Narrate to see this again. Stop the events and the queries when you are done: they keep running, and the cluster is billed, until you do.',
      before: show(''),
    },
  ]
}
