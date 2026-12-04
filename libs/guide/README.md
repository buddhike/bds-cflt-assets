# guide

A guided tour for Launchpad and the demos it launches: a ring on the thing being explained,
a card with the words, Back and Next. No framework, no dependency, plain TypeScript.

The look is `.guide-*` in [`libs/design/graphite.css`](../design/graphite.css), and the rules
are in [`002_visual_design.md`](../../demos/launchpad/docs/specs/002_visual_design.md) ("Guided
tour"). A tour is flat on purpose: no dimmed page, so the person can still read and click.

## Using it

Each app has its own copy at `frontend/src/guide/` (an app's Docker build cannot read `libs/`).
**Edit here, never in an app**, then run `libs/design/sync.sh`. CI runs `sync.sh --check`. Only the
`.ts` sources are copied, not the tests or this file.

```ts
import {startGuide, hasSeen, emitGuideEvent} from './guide';   // React or Svelte; Vite needs no tsconfig

const steps = [
  {id: 'welcome', title: 'Welcome', body: 'A short tour of the console.'},
  {id: 'create', target: '#new-patient', title: 'Create a patient', body: 'Fill in the form.',
   hint: 'Press Save.', advanceOn: {event: 'patient-created'}},
  {id: 'list', before: () => navigate('/patients'), target: '.patient-list', waitFor: '.patient-list li',
   title: 'It is there', body: 'The new patient is in the list.'},
];

if (!hasSeen(key)) startGuide(steps, {key, launcher: narrateButton});   // the first visit
narrateButton.onclick = () => startGuide(steps, {key, launcher: narrateButton, onEnd});   // a replay
// In the app, where "Save" succeeds:
emitGuideEvent('patient-created', {mrn});
```

## API

| | |
|---|---|
| `startGuide(steps, {key, onEnd?, launcher?})` | Starts a tour and returns `{stop(), next(), back(), active}`. Starting while one runs ends the first silently. |
| `hasSeen(key)`, `markSeen(key)`, `clearSeen(key)` | Whether a person has seen a tour. `localStorage` under `guide.seen.<key>`, in a try/catch. A blocked store only means the tour shows again next visit. |
| `emitGuideEvent(name, detail?)` | Dispatches `CustomEvent('guide', {detail: {name, detail}})` on `window`. A step with `advanceOn.event === name` moves on. Harmless when no tour runs. |

`key` names the tour in storage: make it specific to the person, for example
`launchpad.<hash of the user>`, and never put a person's address in it (a storage key is easy
to read). Finishing, skipping or closing (Esc, ×) marks it seen and calls
`onEnd('done' | 'skipped' | 'closed')`. `stop()` is for the app (unmounting, restarting): it ends
the tour with no `onEnd` and does not mark it seen, so React StrictMode cannot use up a first visit.

A step: `{id, target?, title, body, placement?, before?, waitFor?, waitTimeoutMs?, advanceOn?, hint?, skippable?}`
(the types are in `types.ts`).

* `target`: a selector, or a function returning the element. Missing or hidden: the card shows
  with no ring. A bad selector or a throwing function is the same, never an error.
* `before`: runs when the step is entered, before the target is looked for. This is where a step
  navigates. It may be async. If it throws, the step still shows.
* `waitFor`: a selector (exists and is visible) or a function. The card says it is waiting. After
  `waitTimeoutMs` (default 15 s) the step shows with no ring and a note.
* `advanceOn`: the step asks the person to do something. Next is disabled until the app emits the
  event (and `matches(detail)`, if given, is true). The tour then moves on after a short pause.
  **Skip this step** is always offered unless the step sets `skippable: false`, and Skip tour and
  Esc always work. `hint` is the instruction ("Do this now: …"), and the ring pulses (when motion
  is allowed).
* `body` and `title` are plain text. They are never parsed as HTML.

`handle.next()` moves on even when a step waits for an event. The app decides.

## Behaviour worth knowing

* Non-modal: no focus trap, no backdrop. The card is a `region` labelled "Guided tour". Each step
  is announced through a visually hidden `role="status"` line. Focus returns to `launcher` (or what
  had focus) when the person ends the tour.
* Keys: ← and → move, Esc closes. They are ignored while typing in an input, a select, a text area,
  an editable region, a slider, a tab list and the like, with any modifier key, when held down, and
  when something else already handled them.
* The ring follows the target (resize, scroll, DOM changes) and the page scrolls to it first,
  smoothly unless the person prefers reduced motion. The card goes on the preferred side if it fits,
  otherwise the opposite, and on a narrow screen (up to 30rem) it docks to the top or bottom edge.
* It runs under `script-src 'self'`: no `eval`, no inline script, no `innerHTML`. It sets styles
  through `element.style`.
* Only one tour at a time.

## Files

| File | |
|---|---|
| `types.ts` | `GuideStep`, `GuideOptions`, `GuideHandle` |
| `logic.ts` | The step machine, where the card goes, which keys count. Pure, so it is tested |
| `storage.ts`, `events.ts` | Seen flags; `emitGuideEvent` |
| `tour.ts` | The DOM: builds the ring and card, tracks the target, runs the machine |
| `index.ts` | The public exports |
| `*.test.ts`, `tsconfig.json` | Tests and typecheck. Not copied into apps |

## Checks

```sh
node --test libs/guide/        # the pure logic, the seen flags, the event (Node 22.18 or later runs .ts as it is)
demos/launchpad/frontend/node_modules/.bin/tsc -p libs/guide/tsconfig.json   # strict, as Launchpad's tsconfig
libs/design/sync.sh --check    # every app's copy matches
```

The tests cover the machine, the geometry and the keys. They do not drive a browser: `tour.ts`
is checked by the typecheck, by each app's build, and by hand.
