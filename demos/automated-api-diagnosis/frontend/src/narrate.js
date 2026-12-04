// The Narrate tour: a guided walk through the demo, built on the shared guide module
// (libs/guide, copied into ./guide). It starts only when someone presses Narrate in the top bar.
//
// A step points at an element by its data-tour attribute, which the components put on the thing
// they show, so a rename of a class cannot break the tour. A step whose target is missing shows
// its card with no ring: the guide never throws for it.
import { startGuide } from './guide'

export const TOUR_KEY = 'automated-api-diagnosis.tour'

const at = (name) => `[data-tour="${name}"]`

// How long to wait for the things the demo itself takes minutes to produce.
const WAIT_FOR_ANOMALY_MS = 10 * 60 * 1000
const WAIT_FOR_REPORT_MS = 5 * 60 * 1000

/**
 * The steps. nav has showSimulator, showReports and showResources, each of which switches the
 * page or the view and resolves when the screen has drawn it.
 */
export function narrationSteps(nav) {
  return [
    {
      id: 'welcome',
      title: 'What this demo shows',
      body:
        'Ten simulated APIs write gateway logs to Confluent Cloud. Flink watches each API\'s error rate and flags the ones that turn anomalous. An AI agent then writes up each anomaly. This tour breaks one API on purpose and follows it to the end.',
      before: nav.showSimulator,
    },
    {
      id: 'start',
      target: at('start-simulation'),
      title: 'Start the simulator',
      body:
        'Nothing is sent until someone starts it. Press Start simulation when you are ready. If someone else has already started it, your Start is ignored: it does not overwrite their settings, and this page shows the settings that are running.',
      before: nav.showSimulator,
    },
    {
      id: 'baseline',
      target: at('baseline-note'),
      title: 'Wait for the baseline',
      body:
        'Flink learns each API\'s normal error rate from 30 ten-second windows, about 5 minutes of traffic. Until then it cannot call anything an anomaly. After you start, wait about 5 minutes before you break an API.',
      hint: 'About 5 minutes after Start.',
      before: nav.showSimulator,
    },
    {
      id: 'break',
      // The slider itself, not the whole tile: on a phone the card docks to an edge of the screen,
      // and a target that fills the screen would leave it nowhere to go but over the slider.
      target: at('first-api-500'),
      title: 'Break an API',
      body: 'Raise the share of 500 errors on one API. The change reaches the running simulator at once.',
      hint: 'Drag the 500s slider on this API to 50% or more. The simulation must be running.',
      advanceOn: { event: 'api-changed', matches: (d) => Number(d?.pct500) >= 50 },
      before: nav.showSimulator,
    },
    {
      id: 'anomaly',
      target: '[data-anomaly="true"]',
      title: 'Watch Service health',
      body:
        'Flink scores every API for every 10-second window. When the broken API leaves its normal range, its tile turns red and says Anomaly. That takes a minute or two, and longer if the baseline is still building. If nothing turns red after several minutes, carry on.',
      waitFor: '[data-anomaly="true"]',
      waitTimeoutMs: WAIT_FOR_ANOMALY_MS,
      before: nav.showSimulator,
    },
    {
      id: 'reports-tab',
      target: at('reports-tab'),
      title: 'AI reports',
      body:
        'Each anomaly goes to an AI agent that runs on Amazon Bedrock, called from Flink. It is asked once per API and status every five minutes, and its write-up lands here.',
      before: nav.showReports,
    },
    {
      id: 'report',
      target: at('report-item'),
      title: 'Open a report',
      body:
        'A report appears a minute or so after an anomaly. Open one to read the write-up. The agent has no tools and sees nothing of the infrastructure, so what it says is illustrative.',
      hint: 'Select a report in the list.',
      waitFor: at('report-item'),
      waitTimeoutMs: WAIT_FOR_REPORT_MS,
      advanceOn: { event: 'report-opened' },
      before: nav.showReports,
    },
    {
      id: 'resources',
      target: at('resources-flink'),
      title: 'Resources',
      body:
        'Everything this demo made in Confluent Cloud is listed here, with a link to the console. The Flink statements do the detection and run the agent. A link marked unverified may land on a nearby page.',
      waitFor: at('resources-flink'),
      before: nav.showResources,
    },
    {
      id: 'done',
      title: 'That is the demo',
      body:
        'Stop the simulation when you are done: it sends events to a cluster that is billed. Press Narrate to take the tour again.',
      before: nav.showSimulator,
    },
  ]
}

/** Starts the tour. options are the guide's own: launcher, onEnd. */
export function startNarration(nav, options = {}) {
  return startGuide(narrationSteps(nav), { key: TOUR_KEY, ...options })
}
