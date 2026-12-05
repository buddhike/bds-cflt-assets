# Visual design: Graphite

This is the visual design of Launchpad and of every demo it launches. Its purpose
is one user experience. A person who signs in to Launchpad, opens a demo, and
goes back should feel they never left the product. That means:

* the same colours, type, spacing, status language and controls
* the same top bar
* the same shape of demo: a rail with Console and Resources, and a Narrate tour

This document is the contract for the front end of `demos/launchpad` and of every
demo. [`libs/design/graphite.css`](../../../../libs/design/graphite.css)
implements it. When this document and that file disagree about a value, the file
wins, and this document should be corrected.

## Decision

Graphite was chosen from three candidates, compared on the same screens:

| | Chosen | Why |
|---|---|---|
| **Graphite** (IBM Plex, flat, bordered, dense) | yes | Fits the data-heavy demos best (tables, charts, SQL, logs). No shadows or gradients, so it is the cheapest to keep identical across React and Svelte. Closest to PIMS, the most complex front end. |
| Indigo (Inter, soft, rounded) | no | Closest to Launchpad as it was, but its shadows and gradients need restraint in dense screens. |
| Midnight (Geist, dark-first, cyan) | no | Most distinctive, but the most work, and light mode is its weaker theme. |

Consequence: Launchpad is the app that changes most. It was indigo, rounded and
shadowed. It becomes flat, square-cornered and denser.

## Principles

1. **One system, two densities.** Launchpad is comfortable. Demos are compact.
   Same tokens, same components.
2. **Colour carries one meaning each.** Green is running and healthy. The accent
   (blue) is interaction and work in progress. Amber is "this needs your
   attention". Red is failed. Nothing else uses those hues for decoration.
3. **Colour is never the only signal.** Every status has a word, and often a
   shape. A person who cannot tell green from red can still read the screen.
4. **Flat.** Hierarchy comes from a 1px border and a change of surface, not from
   shadows, gradients or glows.
5. **Tokens, not values.** An app never writes a colour, a font or a radius of
   its own. If a token is missing, add it here first.
6. **Accessible by construction.** WCAG 2.2 AA, checked by a script (see
   [Accessibility](#accessibility)).

## Using it

How an app adopts Graphite:

| | |
|---|---|
| Canonical file | `libs/design/graphite.css` |
| Each app's copy | `frontend/src/graphite.css`. A Docker build's context is the app's own directory, so an app cannot read `libs/`. |
| Guided tour | `libs/guide/*.ts`: plain TypeScript, no framework, no dependency. See [Guided tour](#guided-tour). |
| Each app's copy of it | `frontend/src/guide/*.ts`, written by the same `libs/design/sync.sh`. Only the sources are copied, not `*.test.ts`, `tsconfig.json` or the README. A file removed from `libs/guide` is removed from the apps. Vite builds the TypeScript into a plain-JavaScript Svelte app too, with no tsconfig, so all four apps import `./guide`. |
| Edit | Change the canonical file (`graphite.css` or a file of `libs/guide`), run `libs/design/sync.sh`, commit both. Never edit a copy. |
| Guard | CI runs `libs/design/sync.sh --check` (which fails on a copy that differs, is missing, or has no source) and `node libs/design/contrast.mjs` (`.github/workflows/design-check.yml`, also triggered by `libs/guide/**` and `demos/*/frontend/src/guide/**`). |
| Fonts | `npm i @fontsource-variable/ibm-plex-sans @fontsource/ibm-plex-mono`. The stylesheet's `@font-face` rules resolve them, so nothing loads from a CDN and a demo works offline. |
| Import | First thing in the app's entry file: `import './graphite.css'`. App styles come after and only add layout. |
| Density | Demos set `class="dense"` on `<body>`. Launchpad does not. |
| Theme | Follows the operating system. `data-theme="light"` or `"dark"` on `<html>` forces one, for screenshots and tests. There is no in-app toggle. |

The stylesheet styles bare elements (`button`, `input`, `table.data`, `h1` to
`h4`, `code`) with zero specificity. A class in the app always wins, so no
`!important` is needed.

## Colour

Hex values below are copies. Contrast figures are against `--surface` unless
stated.

### Surfaces and lines

Tokens for surfaces and lines:

| Token | Light | Dark | Use |
|---|---|---|---|
| `--bg` | `#f3f4f2` | `#121211` | The page |
| `--surface` | `#fcfcfb` | `#1a1a19` | Cards, panels, top bar, inputs |
| `--surface-2` | `#eceeea` | `#232321` | Inset areas, hover, table header, inline `code` |
| `--border` | `#dcdeda` | `#2e2e2b` | Dividers, card edges |
| `--border-strong` | `#c9ccc6` | `#403f3b` | Button edges, tag outlines, emphasised dividers |
| `--control-border` | `#7d8078` | `#76766f` | Input edges. At least 3:1, so a field is findable |
| `--grid` | `#e6e8e4` | `#262624` | Chart grid lines, meter tracks |

### Text

Tokens for text:

| Token | Light | Dark | Use |
|---|---|---|---|
| `--text` | `#11120f` | `#f0efec` | Primary |
| `--text-2` | `#4a4c46` | `#c3c2b7` | Secondary: descriptions, table headers |
| `--text-3` | `#5f625b` | `#96958c` | Muted: hints, timestamps, metadata. Still 4.5:1 |

### Accent

Tokens for the accent:

| Token | Light | Dark | Use |
|---|---|---|---|
| `--accent` | `#1b66c9` | `#5ca3f5` | Primary button fill, focus ring, active tab underline, chart series 1 |
| `--accent-hover` | `#1556ad` | `#7bb4f7` | Primary button hover |
| `--accent-text` | `#ffffff` | `#08111c` | Text and icons on `--accent` |
| `--accent-ink` | `#1556ad` | `#7bb4f7` | Accent used **as text**: links, "busy" status |

### Status

Tokens for status, and what each means:

| Token | Light | Dark | Means |
|---|---|---|---|
| `--ok` | `#086a31` | `#3ecf72` | Running, healthy, done |
| `--warn` | `#8a5a00` | `#f2c46b` | Needs attention: update available, missing key, degraded |
| `--danger` | `#b3261f` | `#f08080` | Failed, unhealthy, destructive |
| `--on-danger` | `#ffffff` | `#1c0707` | Text on a `--danger` fill |

"In progress" is the accent (`.pill.busy`), not amber. Amber means a person has
something to do.

### Data series

Use `--s1` to `--s5`, in this order, for charts and any categorical colouring:

| | Light | Dark |
|---|---|---|
| `--s1` blue | `#1b66c9` | `#5ca3f5` |
| `--s2` orange | `#d4551f` | `#ee7a4a` |
| `--s3` green | `#14906a` | `#2fc795` |
| `--s4` purple | `#8250c8` | `#b48df0` |
| `--s5` gold | `#b88400` | `#e5b93a` |

* Each is at least 3:1 on `--surface`.
* Use at most five series in one chart.
* Always add a legend or a direct label: colour alone does not name a series.

### Code and logs

The code tokens are `--code-bg`, `--code-text`, `--code-muted`, `--code-keyword`,
`--code-type`, `--code-builtin`, `--code-ident`, `--code-string`, `--code-number`,
`--code-warn` and `--code-error`.

* They follow the theme: a light panel in light mode, a dark one in dark mode.
* Every one is 4.5:1 on `--code-bg`.
* SQL editors, logs and any other code use only these.

## Typography

The fonts:

| | |
|---|---|
| Interface | **IBM Plex Sans** (variable, 100 to 700). Fallback: the system UI font |
| Code and live data | **IBM Plex Mono** (400, 500, 600) |
| Numbers that change | `font-variant-numeric: tabular-nums` (`.num`), so a figure does not jitter |

The type scale:

| Role | Token | Comfortable | Compact (`.dense`) | Weight | Use |
|---|---|---|---|---|---|
| Display | `--fs-display`, `.t-display` | 28px | 28px | 600 | Rare: empty states |
| h1 | `--fs-h1` | 22px | 22px | 600 | Page title, once per page |
| h2 | `--fs-h2` | 17px | 17px | 600 | Section heading |
| h3 | `--fs-h3` | 14px | 14px | 600 | Card and panel titles |
| Body | `--fs-body` | 14px | 13px | 400 | Default text, controls |
| Small | `--fs-small` | 12.5px | 12px | 400 | Metadata, hints, table cells |
| Label | `--fs-label`, `.label` | 11px | 11px | 600, uppercase, +0.08em | KPI labels, group headings |
| Mono | `--fs-mono`, `.mono` | 12.5px | 12.5px | 400 | Logs, SQL, ids, commits |

* Headings use a tracking of -0.012em. Body text uses none.
* Do not set `font-size` in `px` in app CSS. Use a token or an `em` relative to
  one.

## Shape and density

The radius tokens:

| Token | Value | Use |
|---|---|---|
| `--r-lg` | 8px | Cards, panels, the gate |
| `--r-md` | 6px | Buttons, notices, KPI tiles, code and log boxes |
| `--r-sm` | 5px | Inputs, small tiles, step rows |
| `--r-pill` | 4px | Status pills and tags (squared on purpose) |

There are no shadows, gradients or translucent surfaces. Overlays (a menu, a
tooltip) use `--surface` with `--border-strong` and nothing else.

The two densities:

| Density | `--ctl-h` | `--pad-card` | `--fs-body` | Used by |
|---|---|---|---|---|
| Comfortable (default) | 34px | 16px | 14px | Launchpad |
| Compact (`.dense`) | 28px | 12px | 13px | Demos |

Spacing is in multiples of 4px. Use `rem` or `em` for gaps and padding.

## Status language

One vocabulary serves every screen. A status is a `.pill` with a tone class and a
word. Demos use the same tones as Launchpad's lifecycle states, for the same
meanings:

| Meaning | Pill | Example words |
|---|---|---|
| Nothing yet | `.pill` (neutral) | Not deployed, Not available yet (a user), Admin only |
| In progress | `.pill.busy` (pulses) | Launching…, Updating…, Tearing down…, Setting up |
| Good | `.pill.ok` | Running, Live, Healthy, Done, Published |
| Needs attention | `.pill.warn` | Update available, Degraded, Needs your key |
| Failed | `.pill.danger` | Launch failed, Update failed, Tear down failed, Unhealthy |

An in-progress word ends in an ellipsis. A failed word says what failed.

## Components

Classes are defined in `graphite.css`. Use them as they are. Do not restyle them
per app.

The components, their classes and their rules:

| Component | Class or element | Rules |
|---|---|---|
| Button | `button`, `a.button` | One `.primary` per card or toolbar, or per instance row in a card that has them. `.danger` only inside a confirmation. `.quiet` for tertiary actions, `.link` for an inline action, `.sm` for dense toolbars. A toggle sets `aria-pressed`, which the stylesheet draws. `aria-disabled="true"` looks like `:disabled` and ignores hover, for a button that must stay focusable (see [Tooltips](#tooltips)) |
| Icon button | `button.icon-btn`, `a.button.icon-btn` | A square button with one 16px icon. See [Icon buttons](#icon-buttons) |
| Tooltip | `span.tip-wrap` around a button and `span.tip[role="tooltip"]` | See [Tooltips](#tooltips) |
| List | `ul.list > li.list-row` | A compact, Gmail-style list of things that have actions. See [Lists](#lists) |
| Guided tour | `.guide-root`, `.guide-ring`, `.guide-card`, `.guide-launch` | Built by `libs/guide`. See [Guided tour](#guided-tour) |
| Screen-reader text | `.sr-only` | Text that is only for assistive technology: a live region, a label with no room on screen |
| Stack | `.stack` | Vertical rhythm of 1rem between children: forms, gates, page sections. Prefer it to margins on the children |
| Field | `.field` with a `label`, an `input` and `.hint` | Label above the control. `.invalid` turns the hint into the error message |
| Status | `.pill` + `.ok` `.busy` `.warn` `.danger` | See [Status language](#status-language) |
| Tag | `ul.tags > li.tag` | The Confluent Cloud products a demo shows, in the order of `demo.json` |
| Notice | `.notice` + `.ok` `.warn` `.danger`, an icon, a bold lead-in | For anything a person must read. A left bar, never a full tint |
| Card | `.card` in `.cards` | `.card-head` has a `.tile`, an `h3` and a `.pill`. Buttons sit in `.actions` at the bottom |
| Instances | `ul.instances > li.instance` in a `.card` | For a card that lists its deployments. Each has a name, its own `.pill` and its own buttons, so it has its own `.primary`. The card's `.actions` button is `.primary` only while the demo has no instance. Launchpad's demo list does not use it: it has `.list-row.sub` rows |
| Panel | `.panel` with `.panel-head` | A titled region of a workbench |
| KPI | `.kpis > .kpi` | `.label`, `.kpi-value`, `.kpi-sub` (+ `.ok` `.warn` `.danger`) |
| Health tile | `.health` + `.warn` `.danger` | A named thing and two numbers, with a left bar in the status tone |
| Steps | `ol.steps > li.step` + `.done` `.run` `.fail` | A setup or progress list |
| Table | `table.data` in `.table-box` | Numbers right-aligned with `.r` |
| Chart | `.chart` around an SVG, `.legend`, `.swatch` | See [Data visualisation](#data-visualisation) |
| Code | `.code`, `.log` | Mono, from the code tokens |
| Status bar | `.statusbar` with `.dot`, `.meter` | The bottom edge of a workbench |
| Rail | `.rail` of `button`s, `aria-current="true"` on the open one | A vertical switcher for a workbench's panels. Every demo's rail has **Console** and **Resources** (see [A demo](#a-demo)). `.badge-count` (+ `.warn`) counts what needs attention |
| Spacer | `.spacer` | Pushes what follows it to the far end of a flex row |

### Inline confirmation

A destructive action is confirmed in place, not in a dialog. The button is
replaced by the question, a `.danger` button and a Cancel.

```
Delete everything this demo created?  [Tear down]  [Cancel]
```

In a list row the question takes the place of the row's actions, so the row does not
change height. An icon button that starts a destructive action opens this question; it
never acts at once.

### Icons

* Icons are inline SVG, 16px, `class="icon"` (1.5px stroke, round caps,
  `currentColor`). There is no icon font.
* A button with an icon and a word puts the icon first.
* The exception is "opens in a new tab", which puts the icon last.
* Each app keeps its own small set of glyphs, drawn in this style: 16 by 16 viewBox,
  no fill, no colour. Launchpad's `Icon.tsx` has `info`, `warn`, `error`, `check`,
  `external`, `play`, `stop`, `refresh`, `trash`, `terminal`, `key`, `user-check`, `x`,
  `plus`, `help`, `inbox` and `list`. A new glyph is added to the app that needs it.

### Icon buttons

```html
<button class="icon-btn quiet" aria-label="Update PIMS"><svg class="icon" …/></button>
```

* A square, as tall as any button (`--ctl-h`, so 34px, or 28px in `.dense`), with the
  glyph centred at 16px. `.sm` makes it `--ctl-h` minus 4px, so a compact one is still a
  24px target (WCAG 2.2).
* It takes `.quiet`, `.primary` and `.danger` like any button, `aria-pressed`, and
  `:disabled`. The focus ring is the shared one.
* **An icon-only button always has an `aria-label`**, and its label begins with the
  word a person would say ("Update", "Tear down"), not the icon's name. Put the same
  words in a [tooltip](#tooltips).
* `.quiet` is the usual one for a row of actions. `.primary` is for the one main action
  of a row, as for any button.

### Tooltips

```html
<span class="tip-wrap">
  <button class="icon-btn quiet" aria-label="Update PIMS" aria-describedby="tip-1">…</button>
  <span role="tooltip" id="tip-1" class="tip">Update to the latest version</span>
</span>
```

* A tooltip is for an icon-only button, and says the same as its `aria-label` or adds
  why. It is `--surface` with `--border-strong`, one short sentence, no shadow.
* It shows on hover and on keyboard focus (`:focus-visible`, so a mouse click does not
  leave one open), by CSS alone. It stays while the pointer is on the button or on the
  tooltip, and it is dismissed with Escape.
* **Escape is the wrapper's job**, because CSS cannot do it. While a tooltip is showing,
  the wrapper listens for Escape (in the capture phase, so a tour or a menu behind it
  stays open), sets `data-tip-dismissed` on `.tip-wrap`, and removes it when the pointer
  has left and focus has gone. Launchpad's `components/Tip.tsx` does this. A Svelte app
  writes the same few lines.
* Placement is above the button. `.tip.below`, `.tip.left` and `.tip.right` move it, and
  `.tip.start` and `.tip.end` align it to the left or right edge of the button instead of
  centring it. At 30rem and below `.left` and `.right` go above the button, because there
  is no room beside it.
* **It must not be cut off at 400px.** The width is at most 17rem and the viewport minus
  2rem. A tooltip that would cross the edge of the screen is moved back by the wrapper,
  which measures it when it opens and sets `--tip-shift` (px) on `.tip`. Use `.end` on
  the last button in a row at the right of the screen and `.start` on one at the left,
  and `.below` for a button in the top bar.
  Do not put a `.tip-wrap` in a box that scrolls or has `overflow: hidden` (`.table-box`,
  a scrolling panel): the box would clip it.
* **An unavailable action keeps its tooltip, so it says why.** Give the button
  `aria-disabled="true"`, not `disabled`. A disabled button cannot take focus, so a
  keyboard user would never reach the reason. The wrapper ignores the click. The
  stylesheet draws `aria-disabled` like `:disabled`. A link cannot be disabled: render
  a button instead.
* On a touch screen there is no hover: the tooltip shows on the tap that focuses the
  button. Do not leave a consequence to a tooltip. A destructive action confirms inline.
* Stacking: top bar 10, tooltip 20, guided tour 30.

### Lists

```html
<ul class="list">
  <li class="list-row">
    <span class="list-lead"><span class="pill ok">Running</span></span>
    <div class="list-main"><span class="list-title">PIMS</span><span class="list-desc">One line, cut with an ellipsis</span></div>
    <ul class="tags">…</ul>
    <span class="list-meta">a1b2c3d</span>
    <div class="list-actions"><span class="tip-wrap">…</span></div>
  </li>
  <li class="list-row sub">… an instance of the row above …</li>
</ul>
```

* One line per row: status, title, a muted description, tags, a short piece of metadata,
  and the actions at the right. The title and the description are cut with an ellipsis,
  and the whole text stays in the page for a screen reader.
* `.list-lead` is an optional fixed-width cell for the status `.pill`, so the titles
  line up. `.list-row.sub` is indented under the row above with an elbow. It is for an
  instance of a demo. A list is flat: there is no nesting beyond one level.
* A row is highlighted on hover and when anything in it has keyboard focus.
* Actions are always visible, never only on hover: touch and keyboard have no hover.
  Each is an [icon button](#icon-buttons) with a [tooltip](#tooltips), and the one main
  action of a row can be a `.primary` `.sm` button with a word.
* Density follows `--ctl-h` and `--pad-card`, so a row is 42px in Launchpad and 34px in a
  `.dense` page. Do not set `overflow` on `.list` or `.list-row`: it would clip the
  tooltips of the actions.
* At 48rem and below the tags are dropped. At 30rem and below the title sits above its
  description, and the actions wrap under the text.

### Guided tour

A tour walks a person through a screen: a ring on the thing being explained and a card
with the words. `libs/guide` builds it and `graphite.css` draws it. Its README has the
API.

* **Flat, with no dimmed backdrop.** An accent ring (`.guide-ring`, a 2px accent border
  that glides to each target) marks the target, and a bordered `--surface` card
  (`.guide-card`) explains it. There is no scrim and no spotlight cut-out, for the same
  reasons as everything else here: no translucent surfaces, and a dimmed page is harder
  to read and cannot be clicked, while a step may ask the person to click the target.
* The card has the step ("Step 3 of 9"), a progress bar, the title, plain text, a hint
  line, dots, and **Back**, **Next**, **Skip tour** and a close button. A step that
  waits for the person to do something shows **Do this now**, disables Next, makes the
  ring pulse, and **always offers Skip this step**. (A step can opt out with
  `skippable: false`, for a step whose result the next ones need. Skip tour, the close
  button and Esc still end the tour.)
* **The `guide` event convention.** An interactive step says which event it waits for
  (`advanceOn: {event: 'patient-created'}`). The app calls
  `emitGuideEvent('patient-created', detail)` from the handler where that action
  succeeds. It does nothing when no tour is running, so it stays in the app.
* **Seen once per person.** `hasSeen(key)` and `markSeen(key)` keep a flag in
  `localStorage` under `guide.seen.<key>`, inside a try/catch (a blocked store only
  means the tour shows again). The key names the tour and the person, but it must never
  contain the person's address (a storage key is easy to read): Launchpad uses `launchpad.`
  plus eight hex digits of a 32-bit FNV-1a hash of the lower-cased address. A tour starts by itself only the first time. After that a
  person starts it from the **Narrate** button, which is a `.guide-launch` button in the
  top bar with `aria-pressed` while it runs.
* **Keyboard.** ← and → move, Esc closes. They are ignored while typing in a field, with a
  modifier key, and when held. The card is a labelled region and does not trap focus. Each
  step is announced in a `role="status"` line, and focus returns to the Narrate button
  when the tour ends.
* **Motion.** The ring and card glide between steps and the ring pulses only on a step
  that waits for the person. The pulse is declared only where motion is allowed, and the
  global `prefers-reduced-motion` rule removes every transition and animation.
* **Narrow screens.** Up to 30rem the card is as wide as the screen less 2rem and docks to
  the top or the bottom, whichever hides less of the target.
* The ring stands 4px outside its target. The layer is `z-index: 30`, above the top bar
  (10) and tooltips (20), and it ignores the pointer except on the card.
* What a step points at must be stable: a selector or a `data-guide="…"` attribute the
  app puts on the element. A target that is missing is not an error: the step shows
  with no ring.

## Layout

### The shell

Every screen has the same top bar (`.topbar`), at least 3rem tall, on `--surface`
with a bottom border, in this order:

1. `.brand`: the Launchpad mark (`.logo`), then the name.
   * In a demo the name is `Launchpad / <demo name>`, with `/` as `.sep`.
   * A demo that can also run outside Launchpad (PIMS on the desktop) shows the
     prefix only when Launchpad launched it.
2. `.tabs` (Launchpad's sections, or a demo's views). The current one has
   `aria-current` and a 2px accent underline.
3. A status (`.pill`) when the demo has one.
4. In a demo, **Narrate**: the `.guide-launch` button that starts the tour (see
   [Guided tour](#guided-tour)), with the `help` icon and the word.
5. `.who` at the far right: the signed-in person, or the demo's main actions.

The Launchpad mark is shared. A demo does not draw its own logo in the interface.
The mark's colours come from `.logo` in the stylesheet, so it follows the theme:

```html
<svg class="logo" viewBox="0 0 32 32" aria-hidden="true">
  <rect width="32" height="32" rx="9"/>
  <path d="M10 19.5 16 12l6 7.5"/>
  <path d="M12.5 24h7" opacity=".65"/>
</svg>
```

### Launchpad

Launchpad uses comfortable density.

* `.page` is 64rem wide, centred.
* A page begins with `.page-head` (title, one sentence, the page's one action).
* Demos are a compact [`.list`](#lists), not cards: one row per demo with its
  status, name, one-line description, tags and ref, and a Launch action.
* A demo that is deployed shows its instances as `.list-row.sub` rows beneath it:
  name, who launched it, status, and the actions as icon buttons with tooltips (Open,
  Publish or Unpublish (eye and eye-off), Update, Show log, Stop simulations, Tear down, Retry).
  An "Admin only" or "Published" pill tells the admin who sees the instance. Launch opens an inline "name this
  instance" row under the demo. Tear down confirms inline in the row. A person who may
  only open a demo sees Open and nothing else, and sees published instances only. A demo with none
  reads "Not available yet".
* A status line that reports a result of an action (for example what Stop simulations
  did) is a `role="status"` line under the list, not a dialog.
* Other lists of things with actions (a person's access requests) use the same list.
* A first-visit tour, and a help button in the top bar that replays it, use
  [Guided tour](#guided-tour).
* Sign in and "credentials needed" use `.gate`.
* A demo's log opens on its own `.page.wide` and uses `.log`.

### A demo

A demo uses compact density.

* Fill the viewport and scroll inside panels, not the page: top bar, then the
  workbench, then `.statusbar`.
* A workbench is a `.rail` and a main area of `.kpis`, `.panel`s and tables.
* **Every demo has the same two rail items, in this order, first:**
  * **Console**: where the demo is used. A demo with more working panels (PIMS's data
    flow, metrics and DuckDB pages) adds its own rail items after these two.
  * **Resources**: the things the demo created, as links into Confluent Cloud, grouped
    (environment, cluster, topics, and so on). Each link opens in a new tab and puts
    the external-link icon last.
* **Every demo has a Narrate button** in the top bar and a tour of its own storyline.
* A monitor-style demo (API diagnosis) shows its single column of `.health` tiles in
  Console. The views it used to have in the top bar (Simulator, AI reports) become a
  tab strip (`.tabs` and `.tab`) at the top of the content area.

### Narrow screens

* Launchpad works at 400px: the gate becomes full height, cards stack, the top
  bar wraps, list rows put their actions under the text, tooltips stay on the screen
  and the tour card docks to an edge.
* Demos are desktop first, but nothing may force a horizontal page scroll.
* Only tables, code and charts scroll sideways, inside their own box.

## Data visualisation

* Series colours are `--s1` to `--s5`, in order, and never the status colours for
  a series that is not a status.
* Grid is `--grid`, axis text is `--text-3` at 11px with tabular figures, a target
  or threshold is a dashed `--text-3` line labelled at its end.
* Lines are 2px with round joins. Give every chart a title, a legend and an
  `aria-label` that says what it shows.
* Colour a number by status only with `.kpi-sub.ok|warn|danger`, and put words
  beside it.

## Accessibility

* Contrast: text 4.5:1, input borders, focus ring and series 3:1, code colours
  4.5:1, a status colour on a tint of itself 4.5:1. `node libs/design/contrast.mjs`
  checks all of it against the real stylesheet, in both themes. CI runs it. A
  token change that breaks a pair fails the build.
* Focus: every interactive element shows a 2px accent outline. Never remove it.
* Keyboard: everything a mouse can do, a keyboard can. Tabs and the rail are
  buttons or links, never `div`s.
* Motion: only `.pill.busy`, `.dot.busy` and the ring of a tour step that waits for
  the person (`.guide-ring.pulse`) pulse, and `prefers-reduced-motion` turns every
  animation and transition off. The ring and the tour card also glide between steps
  (a transition), so that turns off too.
* Meaning: a status always has a word. An icon-only button has an `aria-label` and a
  tooltip, and an unavailable one stays focusable (`aria-disabled`) so its tooltip says why.
* Tooltips are dismissed with Escape and stay while the pointer is on them (WCAG 1.4.13).
  A tour is not modal: no focus trap, its steps are announced in a `role="status"` line,
  and it can always be left (Esc, the close button, Skip tour).
* Target size: an icon button is at least 24px square.

## What an app may add

An app's own CSS adds layout (grids, the shape of its workbench) and the few
components only that app has (PIMS's data-flow diagram, a CodeMirror theme). The
app's CSS:

* uses only `var(--…)` for colour, font and radius, including inside SVG and any
  JavaScript that sets a colour (read the variable, do not copy the hex);
* does not redefine a shared class (`.card`, `.pill`, `.tab`…). If a shared
  component is wrong, fix it here;
* does not scope colours inside a component (a Svelte `<style>` block with a hex
  or `rgba()` is a defect).

## Review checklist for a demo

1. `graphite.css` is the canonical copy (`libs/design/sync.sh --check`).
2. `<body class="dense">`, and the page follows the OS theme in both.
3. The top bar has the shared mark, `Launchpad / <name>`, and its status.
4. No hex, `rgb()`, `rgba()` or `hsl()` in app CSS or components, except in the
   shared mark.
5. Every status uses a `.pill` with the right tone and a word.
6. Charts use `--s1`…, with a legend and an `aria-label`.
7. Looks right in light and dark, with the keyboard, and at 1280px wide.
8. The rail has **Console** and **Resources**, and the top bar has **Narrate**.
9. Every icon-only button has an `aria-label` and a tooltip, and an unavailable action
   uses `aria-disabled` with the reason in its tooltip.
10. A tooltip is dismissed with Escape and is not cut off at 400px.
11. A list is one line per row, with its actions always visible, and is right at 400px.
12. The tour: `frontend/src/guide/` is in sync (`libs/design/sync.sh --check`), every
    step has a target that exists or no target, an interactive step has a hint and a
    `guide` event the app really emits, and it works with the keyboard, in both themes,
    with reduced motion, and at 400px. There is no dimmed backdrop.

## Not decided

* **A way back.** `Launchpad` in a demo's top bar is not a link, because a demo
  does not know Launchpad's address. Launchpad could pass it as a variable.
* **An in-app theme switch.** There is none. The system follows the OS.

## Rollout

All three front ends are on Graphite. What changed in each:

| App | What changed |
|---|---|
| Launchpad | New stylesheet and IBM Plex in place of Inter. Underlined tabs, outlined status pills, flat cards. In-progress states use the accent instead of amber, and a card shows "Update available" as a pill |
| PIMS | Its tokens were renamed to these. It uses the shared top bar, steps, KPI tiles, status bar and notices, and its SQL editor draws on the code tokens |
| Automated API diagnosis | Had no design system (forced dark navy, Nunito, hard-coded rgba). Rebuilt from the shared cards, health tiles, pills and notices, with a light theme |

Shared components:

* The React apps carry copies of `Logo`, `Icon` and `Notice`. Launchpad also has `Tip`,
  the React wrapper for [Tooltips](#tooltips).
* The Svelte apps have `Logo.svelte` and `Notice.svelte`.
* They are small and carry no colour of their own, so a copy cannot drift in look.
* If a fourth app is added, copy the nearest set.
* `libs/guide` is not per framework: all four apps carry the same TypeScript copy.

Later additions to the shared sheet, which **touch all four apps** because each carries
a copy of `graphite.css`:

* `.icon-btn`, `.tip-wrap` and `.tip`, `.list`, `.list-row` and its parts, the `.guide-*`
  rules, `.guide-launch` and `.sr-only`, and `libs/guide` with its copies. No colour token
  was added, and `contrast.mjs` gained checks for the tour's ring and bars on `--surface-2`.
* One existing rule changed: a button with `aria-disabled="true"` now looks disabled
  and ignores hover. No app used `aria-disabled` on a button, so nothing looks different.
* The shape every demo is brought to (rail with Console and Resources, Narrate button,
  a tour) is the standard in [A demo](#a-demo). Each demo's own agent applies it.

Enforcement:

* `.claude/skills/demo-builder/SKILL.md` tells whoever builds a demo to follow this
  document.
* `.github/workflows/design-check.yml` keeps the copies (the stylesheet and `libs/guide`)
  and the contrast honest.
