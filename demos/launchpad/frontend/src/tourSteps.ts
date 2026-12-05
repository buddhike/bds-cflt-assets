import type {GuideStep} from './guide';
import type {Role} from './api';

/**
 * The name of a person's tour in localStorage (`guide.seen.<this>`). It must not hold the address, because a
 * storage key is readable by anything that can read the browser's storage and says who used it. It is the
 * 32-bit FNV-1a hash of the lower-cased address in hex: short, stable, and one tour per person per browser.
 * It is a name, not a secret: two addresses that collide would only share a "seen" flag.
 */
export function tourKey(email: string): string {
  let hash = 0x811c9dc5;
  for (const byte of new TextEncoder().encode(email.trim().toLowerCase())) {
    hash = Math.imul(hash ^ byte, 0x01000193) >>> 0;
  }
  return `launchpad.${hash.toString(16).padStart(8, '0')}`;
}

/** The tour runs on the Demos page. A step that begins elsewhere takes the person there. */
function toDemos(): void {
  const page = window.location.hash.slice(1);
  if (page && page !== 'demos') window.location.hash = 'demos';
}

// What a step points at is a data-tour attribute the page puts on the element, so that a change of markup or of
// styling does not break the tour. The first element that has it is the one the ring goes to.
//
// The first visit has no instances, so the steps about instances have nothing to point at. They have no `waitFor`:
// a step whose target is missing shows its card with no ring, and each of them reads correctly that way.

/** The first visit's tour, and what Tour replays. It says only what the person's role can do. */
export function tourSteps(role: Role): GuideStep[] {
  const admin = role === 'admin';
  const steps: GuideStep[] = [
    {
      id: 'welcome',
      target: '[data-tour="brand"]',
      title: 'Welcome to Launchpad',
      body: admin
        ? 'Launchpad launches demos into this AWS account, keeps them up to date and tears them down. This short tour shows where things are. Skip it whenever you like: the Tour button brings it back.'
        : 'Launchpad runs demos in this AWS account, and you can open the ones that are running. This short tour shows where things are. Skip it whenever you like: the Tour button brings it back.',
    },
    {
      id: 'list',
      before: toDemos,
      target: '[data-tour="demo-row"]',
      waitFor: '[data-tour="demo-row"]',
      waitTimeoutMs: 6000,
      title: 'The demos',
      body: 'Every demo is one row: whether it is running, what it shows, the Confluent Cloud products it uses and the commit it was read at. A demo that has been launched has its instances listed beneath it.',
    },
  ];
  if (admin) {
    steps.push({
      id: 'launch',
      target: '[data-tour="launch"]',
      title: 'Launch a demo',
      body: 'The play button launches a demo, and lets you name the instance. Launch it again for a second instance. A demo that needs your Confluent Cloud key stays unavailable until you save the key.',
    });
  }
  steps.push({
    id: 'open',
    target: '[data-tour="open"]',
    title: 'Open a demo',
    body: admin
      ? 'Once a demo is running, its instance has an Open button. Open takes you to the demo in a new tab, with a link that works for 24 hours. Press it again for a fresh link.'
      : 'Once the admin has published a running demo, its instance has an Open button. Open takes you to the demo in a new tab, with a link that works for 24 hours. Press it again for a fresh link. Only the admin can launch, update or tear down a demo.',
  });
  if (admin) {
    steps.push(
      {
        id: 'actions',
        target: '[data-tour="instance-actions"]',
        title: 'Look after an instance',
        body: 'Beside Open: Publish shows a running instance to members, and Unpublish hides it again. Until you publish it, only you see it. Update moves the demo to the latest commit. Stop simulations stops every simulation it is running, and people can start them again in the demo. Show log shows what Terraform did. Tear down deletes everything the instance created, after you confirm. Some are unavailable until the demo is running.',
      },
      {
        id: 'tabs',
        target: '[data-tour="tabs"]',
        title: 'Approvals and your key',
        body: 'Approvals lists the people who asked for access. The number shows how many are waiting, and you approve or deny each one there. Confluent Cloud key is where you save the key that demos use to create Confluent Cloud resources.',
      },
    );
  }
  steps.push({
    id: 'tour',
    target: '[data-tour="tour"]',
    title: 'See this again',
    body: 'Press Tour whenever you want to go through this again.',
  });
  return steps;
}
