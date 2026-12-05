# PIMS
> Patient Information Management System

## Overview

PIMS is a self-contained demonstration of analytics on operational data. It
shows two things:

* A MySQL database behind a patient information system, replicated as it
  changes into Iceberg tables with Confluent Cloud Tableflow.
* How fresh those tables are while that happens.

PIMS runs only as a Launchpad demo, in an ECS task that Launchpad deploys. See
[launchpad.md](launchpad.md) for what runs where and how it is set up. This
document describes the pipeline, the simulator and the UI.

The operator brings almost nothing:

- **No source system.** PIMS runs its own MySQL database and fills it with a
  simulated clinic, so there is no data to load and nothing to connect to.
- **No infrastructure to prepare.** Launchpad provisions Confluent Cloud and
  the ECS task with Terraform. The server (Go, with the React UI embedded)
  then installs the schema, configures CDC and turns Tableflow on, in the
  right order, by itself. Setup is idempotent. After a failure or a restart it
  resumes where things are.
- **No tools to install.** Everything runs in the ECS task, and the operator
  uses a browser.
- **No storage to arrange.** Tableflow uses Confluent managed storage. The
  operator needs no object store, bucket or cloud account beyond Confluent
  Cloud.
- **No dashboards to build.** Freshness charts and a DuckDB page are part of the
  app.

### What the operator provides

The operator gives Launchpad these inputs when launching the demo:

| Input | Used for |
|---|---|
| Confluent Cloud API key and secret | Provisioning, and reading the Metrics API |
| AWS region | Where the Kafka cluster and Tableflow storage are created |

Tearing the demo down in Launchpad removes everything:

1. PIMS disables Tableflow.
2. Terraform destroys the Confluent Cloud resources and the ECS task.

### Architecture

```mermaid
flowchart LR
    subgraph Local[ECS task containers]
        MySQL[(MySQL)]
        DBZ[Debezium connector<br/>on Kafka Connect]
        DuckDB[DuckDB]
    end
    subgraph CC[Confluent Cloud]
        Topics[Kafka topics<br/>practices, patients, visits, appointments<br/>cleanup.policy=compact]
        TF[Tableflow]
        Iceberg[(Iceberg tables<br/>managed storage)]
        Metrics[Metrics API]
    end
    App[PIMS server<br/>setup, simulator, monitor]

    Terraform[Terraform, run by Launchpad] -- provisions --> CC
    App -- installs schema --> Local
    App -- enables Tableflow --> CC
    App -- simulates events --> MySQL
    MySQL -- binlog --> DBZ
    DBZ -- CDC records --> Topics
    Topics --> TF --> Iceberg
    DuckDB -- queries --> Iceberg
    TF -- freshness metrics --> Metrics
    App -- polls freshness metrics --> Metrics
    App -- runs SQL --> DuckDB
```

The data path is `MySQL → Debezium → Kafka topics → Tableflow → Iceberg`.

* Records are Avro with schemas in Schema Registry, keyed by each table's
  primary key.
* Topics are compacted and every table has a primary key. Tableflow's native
  Debezium support needs both.
* Tableflow keeps each table in upsert mode, one row per key. An update in
  MySQL changes a row in Iceberg and does not add a second one.
* There is no Flink or other unwrap step in between.

## Components

PIMS has three parts:

* Containers in the ECS task.
* Resources in Confluent Cloud.
* The server, which runs the simulation and the observability.

### Task containers

`mysql`, `connect` and `duckdb` run beside the server in one ECS task. They
reach each other on `127.0.0.1`. Secrets reach the containers through ECS
secrets, never a file in an image.

The containers:

| Service | What it is | Role |
|---|---|---|
| `mysql` | MySQL 8.4, row-based binlog with full row images and GTIDs, server time zone UTC | The system of record. Holds the `practices`, `patients`, `visits` and `appointments` tables, installed by PIMS once the service is healthy. |
| `connect` | Confluent Kafka Connect with the Debezium MySQL plugin | Runs the Debezium connector that reads the binlog and produces to Confluent Cloud. Connect's own state topics and the connector's schema history live in Confluent Cloud. |
| `duckdb` | An idle container with the DuckDB CLI | Where the DuckDB page runs queries over the Iceberg tables. It is started next to the others and used on demand. |

Debezium state is scoped to a MySQL "generation". Recreating the MySQL volume
gives a new connector name and schema-history topic. Offsets from an earlier
database are never reused.

### Confluent Cloud

Terraform, run by Launchpad, provisions everything in one environment
dedicated to the demo, except Tableflow, which the server enables. The
resources:

| Resource | Notes |
|---|---|
| Environment | Named `pims-<suffix>`. Stream Governance Essentials, which provides Schema Registry |
| Kafka cluster | Named `pims-<suffix>`. Standard, single zone, on AWS in the chosen region |
| Topics | `practices`, `patients`, `visits` and `appointments`, with `cleanup.policy=compact` |
| Service account | Named `pims-<suffix>-<environment id>`. Holds an environment-scoped `EnvironmentAdmin` role and nothing wider |
| API keys | One each for Kafka, Schema Registry and Tableflow, owned by the service account |
| Tableflow | Enabled on each topic as an Iceberg table in managed storage |

`<suffix>` is six random hex characters.

* Environment and service account names are unique within a Confluent Cloud
  organisation. The suffix lets several operators run the demo in one account
  without colliding.
* Everything else the demo creates lives inside the operator's own environment
  and needs no suffix.

Tableflow is enabled apart from Terraform:

* It cannot be enabled on a topic that has no schema.
* Debezium registers a topic's schema only when it produces the topic's first
  record.
* Only a visit writes to the `visits` topic, and nothing but the simulator makes
  visits.
* Setup therefore starts CDC and writes one record to each table (a patient, an
  appointment and a visit, from the simulator's own generator, and the practice the
  patient belongs to: a one-shot seed, not a simulation), waits for the `<topic>-value` subjects to appear, and only then enables
  Tableflow through the Confluent Cloud API.

The Metrics API is not provisioned. It is a Confluent Cloud service that the
app reads, using the operator's own Cloud API key.

### The PIMS server

The server is the control plane. It also hosts the two long-running behaviours.

- **Setup** runs these steps in order, reporting each to the UI:
  1. Check the configuration and read the Confluent Cloud resources Terraform made.
  2. Wait for MySQL, Kafka Connect and DuckDB.
  3. Install the MySQL schema.
  4. Start the Debezium connector.
  5. Seed: write one patient, one appointment and one visit.
  6. Wait for the topic schemas.
  7. Enable Tableflow.
  8. Start the Tableflow metrics monitor.
- **Simulator** writes the clinic's events to MySQL. See [Simulation](#simulation).
- **Initialise** loads five years of history into MySQL, once, when a person presses it. See [Initialise](#initialise).
- **Console** lets the operator write patients and appointments by hand. See [Console](#console).
- **Monitor** polls Tableflow's freshness metrics. See [Observability](#observability).
- **Secrets** are handled narrowly:
  - Confluent Cloud credentials reach the server only through the task's
    environment, from Secrets Manager.
  - Connector configs reference secrets as `${env:…}`. They are never posted
    to, or returned by, the Connect REST API.
  - Credential values redact themselves when logged or serialised.

### The interface

The UI has a rail on the left. The rail holds pages and drawers.

| Item | Kind | Shows |
|---|---|---|
| Console | Page | The patient and appointment flows. See [Console](#console). |
| Resources | Page | The Confluent Cloud objects the demo made, each with a link into the console. See [Launchpad](launchpad.md#resources). |
| Initialise | Page | The step that loads the history: not initialised, loading with progress, stopped or done. See [Initialise](#initialise). |
| DuckDB | Page | The query carousel, the query editor and the table helper. See [Querying the Tableflow tables](#querying-the-tableflow-tables). |
| Simulate | Page | Start and stop, the rate, the counts and the events by kind. |
| Metrics | Drawer | Tableflow's freshness charts. |
| Logs | Drawer | The activity log. |
| Data flow | Drawer | The write path, animated while the simulator runs. |

Rules:

- The console is the page the UI opens on.
- Exactly one page shows. A page that is not showing stays mounted, so a form, a query and its result survive a page change.
- A drawer opens beside the page and stays open across page changes. Each drawer remembers its width.
- A green dot on **Simulate** shows the simulator running, from any page. A pulsing dot on **Initialise** shows the history loading.
- **Simulate** says that nothing runs until Start is pressed, and how long it takes for events to reach MySQL (a second) and the Iceberg tables (a few minutes).
- **Narrate**, in the top bar, starts a guided tour (see [Launchpad](launchpad.md#ui)). It starts only when pressed.

## Simulation

The simulator plays a busy outpatient clinic: patients register, book,
cancel, turn up, miss appointments, walk in and are discharged. It produces a
steady, believable stream of inserts and updates across all four tables. That
gives Tableflow something to replicate at all times.

### Operator control

* **Nothing starts the simulator but a person.** Setup, the start of the task and a
  restart leave it off. Setup writes one record to each table (the seed), which touches no
  simulation state and leaves the counters at zero.
* The operator can change the rate while it runs, between 0.2 and 200 events
  per second.
* The operator starts and stops it, and sets the rate, on the **Simulate** page.
* One simulation runs at a time. A start is a conditional write in the instance's DynamoDB
  table (`running` absent or false becomes true). A start that loses, from another tab or
  person, is answered `200` with `started: false`, and its rate is not applied. If the table
  cannot be reached the start fails. See [Launchpad](launchpad.md#simulation-state).
* Launchpad can stop a running simulation through the control hook, by the same path as the
  Stop button. It never starts one. The same stop ends a history load (see [Initialise](#initialise)).
* Each event is one write against MySQL, or one transaction when it touches two
  tables.

### Events

Each tick the simulator chooses one event. Weights depend on the state of the
clinic:

* Work that has become due is handled promptly.
* Registrations dominate while there are few patients (fewer than 25).

The events:

| Event | Table writes | When it is possible |
|---|---|---|
| Register patient | insert `patients` (and its `practices` row, the first time) | Always |
| Update patient contact | update `patients` | A patient exists |
| Book appointment | insert `appointments`, `PENDING`, with a type | A patient exists |
| Check in | insert `visits`, update appointment to `CHECKED_IN` | An appointment is due |
| Walk in | insert `visits` (`WALK_IN`, or `EMERGENCY` one time in five) | A patient exists and the clinic is open |
| Complete visit | update `visits`, update appointment to `COMPLETED` | A visit has run its course |
| No-show | update appointment to `NO_SHOW` | An appointment is over 30 minutes late |
| Cancel appointment | update appointment to `CANCELLED` and its confirmation to `CANCELLED_BY_PATIENT` | A future appointment exists |
| Send reminder (`send_reminder`) | set `reminder_sent_at` | A `SCHEDULED` appointment starts within 48 hours and has had no reminder |
| Confirm (`confirm_appointment`) | set `confirmation_status` to `CONFIRMED` and `confirmed_at` | A reminded, `PENDING` appointment whose patient is going to answer yes and has had time to |

An appointment moves through `SCHEDULED`, then `CHECKED_IN`, then `COMPLETED`.
It can end early as `CANCELLED` or `NO_SHOW`. Check-in and completion change the
visit and its appointment in a single database transaction. The two stay
consistent in MySQL and arrive together in the change stream.

Reminders and confirmations are a second, smaller lifecycle on the same row, which moves
`confirmation_status` from `PENDING` to `CONFIRMED`, or to `CANCELLED_BY_PATIENT` with the
cancellation, and `NO_SHOW` leaves it as it was:

* The reminder goes out as soon as an appointment is within 48 hours, and
  `reminder_sent_at` is the clinic clock at that moment.
* Whether a patient answers yes is fixed by a hash of the run's seed and the appointment id
  (80 in 100 say yes), not by a draw, so a run that resumes decides the same. Those who say
  yes do so between 5% and 90% of the way through the shorter of six hours and the time left
  before the appointment, so a booking for later the same day often goes unanswered. About
  78 in 100 reminded appointments are confirmed overall. The others stay `PENDING`.
* `confirmed_at` is the clinic clock, and always after `reminder_sent_at` and before
  `scheduled_at`.
* Reminders and confirmations are never stamped with the wall clock.

```mermaid
stateDiagram-v2
    [*] --> SCHEDULED: book
    SCHEDULED --> CHECKED_IN: check in
    SCHEDULED --> CANCELLED: cancel
    SCHEDULED --> NO_SHOW: 30 min late
    CHECKED_IN --> COMPLETED: complete visit
    COMPLETED --> [*]
    CANCELLED --> [*]
    NO_SHOW --> [*]
```

Rows are updated as well as inserted, so the topics carry several records per
key. The Iceberg tables keep the latest one. This is what Tableflow's upsert
mode exists for.

### The clinic clock

Business times come from a simulated clinic clock, not the wall clock.

* The clock advances two minutes for each event.
* The clinic is open 08:00 to 17:00 UTC on weekdays. Nights and weekends are
  skipped.
* At typical rates a simulated day passes in a few minutes. Booked
  appointments soon fall due and the whole lifecycle plays out within a demo.

Appointments:

* Booked up to two weeks ahead, favouring the next few days as real clinics do. An
  `URGENT` one is booked for today or tomorrow.
* Of one of five types, with a mix that depends on the department: follow-ups are the
  commonest, then telehealth, annual, new-patient and urgent. Immunisation is never urgent or
  by video and orthopaedics is never by video.
* At the practice of the patient, with one of that practice's providers.
* On 15-minute slots that finish before closing time.

Timestamps are kept apart on purpose:

* `scheduled_at`, `check_in_at`, `reminder_sent_at` and `confirmed_at` are clinic time.
* Every table's `created_at` and `updated_at` are `DATETIME(3)`, set by MySQL
  in UTC when the row is written.

### Realism and domain rules

Data comes from a seeded generator, so a run is reproducible.

* Patients get names, dates of birth, contact details and sequential medical
  record numbers.
* Eight practices (`practices`, ids 1 to 8, in Portland, Chicago, Boston, Denver, Phoenix,
  Atlanta, San Francisco and Minneapolis) have sixty providers between them, across general
  practice, paediatrics, cardiology, dermatology, orthopaedics and immunisation. The roster
  is code, with fixed ids and names, so every run and every task agrees on it. The first
  practice keeps the nine providers the demo has always had, in their old order. Each
  provider has department-specific reasons and durations, and a name unique across the group,
  because the schema's `(provider, scheduled_at)` key does not know about practices.
* A new patient registers at a practice, in proportion to its number of providers, and goes
  there for appointments and walk-ins. A practice row is written the first time a row refers
  to it (the console does it too), never changed, and the clinic clock is shared by all of them:
  `timezone` says where a practice is and nothing converts to it.
* A separate emergency provider sees emergency walk-ins.
* Completed visits record an ICD-10 diagnosis code.

The simulator keeps its own in-memory model of the clinic. It enforces these
rules before it writes anything:

- A patient has at most one appointment on a given day.
- A provider is never double booked, and a longer appointment holds every slot
  it covers.
- Appointments start and finish inside clinic hours, on a business day.
- A visit for an appointment starts only when the appointment is due, and a
  patient is in at most one visit at a time.
- A no-show is an appointment that is over 30 minutes late.

The unique keys in the MySQL schema repeat the first two rules as a backstop.
If a write still collides, the simulator:

1. Counts a conflict.
2. Drops the stale appointment from its model.
3. Carries on.

### Resuming and failing

On start, the simulator reads the database to rebuild its model:

* Patients and the practice of each, and the practices already written.
* Booked slots, with each appointment's type, reminder and confirmation.
* Appointments awaiting check-in.
* Open visits.
* The highest medical record number.

The clock starts at the later of now and the latest business time already
recorded. It never runs backwards across restarts. A restarted server carries
on from the data that is there.

If the database keeps failing, for example because MySQL was stopped, the
simulator stops after 20 consecutive errors instead of spinning.

### Installing the schema

`schema.Install` runs `CREATE TABLE IF NOT EXISTS` for each table on every start, so it
creates what is missing and never alters a table. That is enough on Launchpad, where
MySQL's data lives and dies with its ECS task: every task, including the one an update
starts, begins with an empty database, so the new columns and the `practices` table
arrive with the new schema and no migration exists. A database left over from an older
version (a long-lived local MySQL) is refused, with an error that names the missing
column, and must be recreated. The Terraform for `practices` adds a topic and replaces
nothing.

## Initialise

Initialise gives the demo a past. It writes five years of clinic history to MySQL, so that a
page can compare today with the clinic's own normal. Debezium and Tableflow carry the rows like any
other. The code is `internal/history` (the generator) and `internal/pipeline/init.go` (the claim and
the load).

Scope:

* In scope: one load per demo, resumable, stoppable, with progress in the UI.
* Out of scope: a Launchpad hook (Launchpad has none), a new token, a Flink job, updates or
  deletes. The history is inserts only.

### Who starts it

* **Nothing starts it but a person.** Setup, the start of a task, a restart and opening the page
  leave it off. An administrator presses **Initialise** once, after setup, and then publishes the
  demo in Launchpad. Launchpad hides an unpublished instance from members.
* It is **not a simulation**. It does not claim or release the simulation state, counts nothing in
  the simulator's stats and starts no simulator. Setup's seed is not it either.
* It needs setup done: the connector registered and Tableflow enabled. Before that `POST /api/init` answers
  `409`.
* It never runs beside the simulator. A press while the simulator runs is refused (`409`), and so is
  a Start during the load. The simulator numbers medical records from the highest there is.

### What is written

| Item | Value |
|---|---|
| Practices | The eight of the roster (`sim.Practices`), written first through `sim.EnsurePractice`. |
| Providers | The sixty of the roster. The demo practice's are there from day one; the others join over the years. Each works four or five days, has about three weeks of leave a year and takes the odd sick day. |
| Patients | 25,000, of whom 8,000 are registered before the first day. Registrations ramp up over the years. About 0.4% a month leave. |
| Age and sex | About 19% under 18, 33% aged 18 to 39, 31% aged 40 to 64 and 17% aged 65 or more. F 51%, M 48%, X 1%. Older patients come more often. |
| Appointments | About 660,000. All have an outcome: `COMPLETED` (about 90%), `CANCELLED` (about 6%) or `NO_SHOW` (about 5%). |
| Visits | About 610,000: one per completed appointment, plus walk-ins and emergencies (more in winter). |
| Span | Five years, ending the day before the simulator's start date. |
| Total | About 1.29 million rows. |

The scale is constants in `internal/history/config.go` (`Years`, `TotalPatients`, `InitialPatients`,
`BaseFill`, `WalkInsPerDay` and the rest). Volume follows `BaseFill`, the share of provider slots booked.

Shape of the data, which tests check:

| Pattern | How it shows |
|---|---|
| Weekdays | Closed at weekends and on US public holidays. Monday is busiest, Friday quietest. |
| Hours | A lunch dip at 12:00. Busy mornings, with a Monday and Tuesday peak from 09:00 to 12:00. Friday afternoon about half of Monday's. |
| Seasons | A lull in July and August. A thin week at the new year. A winter respiratory surge: more walk-ins, urgent appointments and respiratory diagnoses from December to February. |
| Trend | Demand rises about 4% a year, and providers join. |
| Types | `FOLLOW_UP` is commonest, then `ANNUAL`, `TELEHEALTH`, `URGENT` and `NEW_PATIENT`. A patient registered during the history has a `NEW_PATIENT` first appointment. |
| Outcomes | No-shows and cancellations rise through the day, and are higher for new patients. A confirmed patient rarely misses. |
| Reminders | Two a day apart in time. The first is 09:00 UTC, two days before. `URGENT` appointments and about 4% of the others get none. A *same-day batch* then goes out at the practice's batch time (`sim.SameDayBatch`: 08:00 for the demo practice, 07:30, 08:00 or 08:30 for the others) to the appointments that start at least an hour after it and were not confirmed before the day, and `reminder_sent_at` becomes the batch's time, the latest reminder sent. |
| Confirmations | About 77% of appointments not cancelled are `CONFIRMED`, with each practice within a few points of that. About 40% of those who confirm do so before the day, within hours of the first reminder (`sim.PreDayShare`: the demo practice's is exactly 31 points of the 78; the others vary by practice and a little by hour). The rest answer the same-day batch, within about ten minutes of it. An appointment too early for the batch (08:00, or 09:00 at a practice whose batch is 08:30) is answered before the day only. `confirmed_at` is therefore never after the practice's batch time plus an hour, and always before the appointment. |
| Bad days | Five. Two storms (every practice: fewer, many cancellations, low confirmation) and three reminder outages (one practice: the same-day batch never goes, so nobody is reminded again and nobody confirms on the day: the rate stays at the share answered before the day). One outage is on a Tuesday of the demo practice. A robust median ignores them. |

The **demo practice** is Riverside Family Practice, id `1` (`history.DemoPracticeID`). Its Tuesday
mornings are the stable baseline the "normal day" page measures against:

* The 09:00 and 09:30 blocks are full: about 14 appointments each, all of 15 minutes, none `URGENT`.
* Of the appointments in a block that the patient did not cancel, the nearest whole number to 78%
  are `CONFIRMED`. A block is never more than half an appointment off 78%.
* A test asserts the median and mean within two points of 78%, no ordinary block more than eight
  points away, and a standard deviation under 3.5 points, over about 250 Tuesdays.
* Of a block, the nearest whole number to 31% are confirmed before the day starts (the reminder of two
  days before) and the others who confirm do so after the 08:00 batch, within about ten minutes. At
  07:30 and at 08:00 a block is at 31%, and by about 08:10 to 08:20 at 78%. The page's check compares
  today's rate *as of* a time with the baseline's rate as of the same time, so it never sees a normal
  morning's wait for the batch as a failure. On the demo Tuesday that is an outage the batch never
  goes and the block stays at 31%.
* A *confirmation rate* means `CONFIRMED` divided by appointments whose `confirmation_status` is not
  `CANCELLED_BY_PATIENT`. Queries on the baseline must use the same denominator.

### Rules the rows keep

The generator keeps the simulator's domain rules, and tests check each:

* One appointment per patient per day, and no provider double booked, with a 30-minute appointment
  holding both its slots.
* Appointments on 15-minute slots inside 08:00 to 17:00 UTC on a business day.
* A visit only for a completed appointment, one visit per appointment, never before its due time.
  A walk-in's patient has nothing else that day.
* A patient is registered at a practice, books at it and is seen at it.
* No row is dated after the last day of the history. Every business time is the simulator's clock,
  never `now()`.
* No unique key is hit: each row has its own id and the keys of `schema.sql` hold.

### Ids, start date and determinism

* The same seed and start date always give the same rows with the same ids, which is what makes a
  resume safe. That holds for one build of the generator: **a database loaded by an older build
  (before the same-day batch changed when `confirmed_at` is) must be initialised again**, because a
  resume would write the months that are left in the new shape beside the old ones. A fresh Launchpad
  task starts empty, so nothing is lost by it, and nothing in the demo upgrades a loaded database. The seed is the simulator's (set when setup attaches the database), and the start
  date is fixed at the first claim.
* The start date is the day the simulator would start now (UTC). If a row is already in
  `appointments` or `visits` (the seed's), the history ends the day before the earliest such row, so
  it never meets one. The history starts five years before that.
* Ids start above 1,000,000 (`PatientIDBase`, `AppointmentIDBase`, `VisitIDBase`), and medical record
  numbers are `M` and nine digits from 1,000,001, above the seed's and the console's. A simulator that
  finds a number in the history's range (below 2,000,000, `sim.HistoryMRNEnd`) numbers from 2,000,000, so
  it can never take one a half-loaded history still has to write.
* Rows are `INSERT IGNORE` on their id, 1,000 to a statement, a month at a time: patients, then
  appointments, then visits. A month written twice adds nothing.
* The console stays usable during the load, and its rows take auto-increment ids. Before the first
  row, and again on a resume, the loader runs `ALTER TABLE ... AUTO_INCREMENT` on `patients`,
  `appointments` and `visits`, so the next generated id comes after the last one the history uses. Without
  it a console booking could take the id of a row still to be written, and `INSERT IGNORE` would drop
  that row without a word. The statement writes no row. MySQL 8.x sets the counter to the number asked
  for, or to `MAX(id)+1` if that is higher (it compares with the rows, not the live counter); that is
  safe here because the history's ids sit above everything else. Each batch has 30 seconds and each
  `ALTER` 10 (and `lock_wait_timeout`, as it waits for a metadata lock). It is DDL, so Debezium
  records it in the schema history topic. It needs the `ALTER` privilege, which the `pims` user has on its
  own database. Verified on MariaDB, not on MySQL 8.4 with Debezium.

### The claim, and resuming

The claim lives in the instance's DynamoDB item, in attributes of its own (`init_status`,
`init_gen`, `init_run`, `init_start`, `init_seed`, `init_months`, `init_rows`, `init_elapsed_ms`). It uses the
`GetItem` and `UpdateItem` the task role already has. The role is not widened.

| `init_status` | Meaning | A press |
|---|---|---|
| absent | Not initialised. | Claims it with a conditional write, then loads. |
| `loading` | A load began. | `409` if one runs here. If none does (a restart cut it off), resumes. |
| `stopped` | A load ended early: a stop, an error, or `Close`. | Resumes from `init_months`. |
| `done` | The history is written. | `409 already initialised`. Final. |

* **Claim first.** A press reads the record and writes `loading` conditionally on what it read, before
  anything is written. Of several presses one wins. The others get `409` (`the history is already loading`,
  or `already initialised: the history is loaded`).
* **The generation scopes the claim.** `init_gen` is the ECS task id, as Debezium's generation is.
  MySQL's data dies with its task, so a record of an earlier task counts as none, and a new task can
  initialise.
* **The run owns the claim.** Every press that starts a load gives it a new name (`init_run`), and every
  write the load makes (checkpoints, the final record) is conditional on it, so a load that was
  superseded cannot overwrite a newer one's claim. The process keeps a load installed until its final
  write is made, and a panic in the load ends it as a failure.
* **No simulation beside an unfinished history.** While the claim is usable here and not `done`
  (`loading`, `stopped` or failed), a simulation start answers `409` ("finish the history first"). Press
  Initialise to carry on; after `done` the simulator starts.
* **The end is counted.** `INSERT IGNORE` hides a clash, so when the last month is written the loader
  counts each table's rows in the history's id range against the plan. A shortfall fails the load (the
  fixed message; the counts go to the process log) and resets the claim to month 0, so another press
  rewrites everything, which is a no-op for the rows that are there. A shortfall that is deterministic (a
  clash with a row that was already there, which `INSERT IGNORE` keeps dropping) therefore rewrites the
  whole history on **every** press and fails the same way each time, and the simulator stays blocked
  (`ErrInitUnfinished`) until a load succeeds; the failure text says to restart the demo's task, which
  starts with an empty database. Each count has the statement limit a batch has.
* **A stop that races the first press leaves no claim.** If a stop cancels a press after its claim was
  written and before its load began, nothing was written: a press that started fresh gives the claim
  back to none (the zero record, `init_status` empty), where a press that resumed puts it back to
  `stopped` with its months. A `stopped` record with no months would refuse the simulator for a history
  that does not exist.
* **Checkpoints.** After each month is written the record gets `init_months`, `init_rows` and the elapsed
  time. A resume generates the finished months again without writing them (it takes about a second),
  and writes from the next. At most the month in flight is written twice, and `INSERT IGNORE` makes that
  harmless.
* **A stopped load can be resumed.** An unfinished record (`loading` with no load here, or `stopped`) is
  resumable by pressing Initialise again. A failure is `stopped` too.
* **Stopping.** The Stop button (Simulate or Initialise pages), the control hook and `Close` all call
  `Service.StopSimulation`, which cancels the load between two statements and records `stopped`.
* **Fail closed.** If DynamoDB cannot be reached the press answers `503` with a fixed sentence, and
  nothing is written.

### The page

`frontend/src/components/AnomalyPanel.tsx`, the last page of the rail (after Simulate; Console and Resources stay first).

* **It only reads.** Opening or reloading it shows `scenario` and `anomaly` from `/api/state` and the `scenario` and
  `anomaly:result` events, and starts nothing. Only Start Tuesday starts a run; a `409` "already running" shows the live
  run with a note that the press was not applied. Every viewer sees the same run.
* **Controls.** Start Tuesday with the toggle "The reminder service fails at 08:00" (on by default; after the start the toggle
  is the run's, changed with `/api/scenario/fail` until `locked`), Stop, and Start disabled with the server's `reason` when
  it is not `available`. Check now (while a run plays) and Show the query, which puts the report's `sql` in the DuckDB page's
  editor with `pims:set-query` and opens it. A busy `409` or a `502` is told in a sentence and the loop carries on.
* **Clock.** The scenario clock is carried on between events from when each `scenario` event arrived, at `speed`, never past 17:00.
* **What it shows.** For the demo practice (id 1): a bar for each half hour from the first to three hours past the as-of time,
  today's as-of rate against the baseline tick, flagged blocks in the danger colour and in words; the alert card (`alert.message`
  and the patient table, with a note when the list is cut) in an `aria-live` region; and the contrast lane, with the live check's
  first flag, the hourly refresh's and the gap, and the note on Tableflow's lag. Idle, waiting, error and finished runs say
  what is happening and what comes next.

### API and events

| Route or event | Behaviour |
|---|---|
| `POST /api/init` | Behind the access gate and `X-PIMS: 1`. `202` with the state when a load starts. `409` when already loaded, loading, not ready, or the simulator runs. `503` when the claim cannot be recorded. |
| `GET /api/state` | Has `init`: `status` (`not_started`, `loading`, `stopped`, `failed`, `done`), `ready`, `phase`, `rows`, `total`, `month`, `months`, `elapsedMs`, `from`, `to`, `message`. |
| `init:progress` | SSE, at most every 400 ms, with the whole state: `rows` of `total`, `phase` (`planning`, then `loading`). |
| `init:done` | SSE, the final state. |
| `init:failed` | SSE for a load that stopped or failed. `message` is a fixed sentence. The cause goes to the process log only. |

### Load time

* **Writing to MySQL, measured.** `go run ./cmd/historytrial -fresh` loads the history into a local
  MariaDB 11.8 with `binlog_format=ROW` and `sync_binlog=1`: 1,293,810 rows in 12.7 s, about 100,000 rows/s.
  That is MariaDB on a laptop-class disk, not the 2 vCPU ECS task. Expect the same order, a minute or
  two.
* **Debezium and Tableflow, estimated, not measured.** They cannot be run without Confluent Cloud.
  Debezium's MySQL connector reads the binlog on one task. At 2,000 to 10,000 events a second, which is
  the usual range for Avro to a remote broker, 1.29 million rows take 2 to 11 minutes. The task has
  2 vCPUs shared with MySQL, DuckDB and the app, so the slow end is likelier. Tableflow adds about
  three minutes of commit lag. The estimate is 5 to 20 minutes end to end, under the 30 minutes
  taken as the limit, so the volume was kept. The first deployed load should be timed and this
  section corrected.
* The UI shows the elapsed time of the MySQL load, and says that Debezium and Tableflow take longer.

## Normal day

The "Normal day?" page shows how a change in the data is
found *as it happens*, from the practice's own history. A **scenario** plays one Tuesday of the clinic
group on a clock of its own, and a **check** compares that Tuesday's confirmation rate with the same
weekday's history, every few seconds, by one SQL query over the Iceberg tables.

### The scenario

* **A person's action, one for the instance.** `POST /api/scenario/start` (`{"fail": bool, "speed": number}`,
  access gate and `X-PIMS`) is the only thing that starts it. Setup, a restart, a task start, opening or
  reloading the page and the control hook never do. There is one scenario per PIMS instance, not one per
  viewer: the state and the latest check reach every browser through `GET /api/state` (`scenario`,
  `anomaly`) and SSE.
* **A simulation, so the simulator's rules.** It starts only when the history is loaded (`init_status =
  done` for this task's database, read from the store: `409` "initialise the history first" otherwise),
  and never beside the simulator or the history load: both are decided under `simMu`, as the simulator's
  start and Initialise are, so a start during either is `409`, and a simulator start or an Initialise
  during the scenario is `409` too (`ErrScenarioActive`).
* **Claimed first, once.** The claim is a conditional write in the existing state item, in `scn_`
  attributes (`scn_status`, `scn_gen`, `scn_run`, `scn_day`, `scn_fail`, `scn_speed`, `scn_started_ms`,
  [launchpad.md](launchpad.md#the-scenario-claim)): of many presses one wins, and the rest get `409`
  "already running" and join that run. Another press's `fail` and `speed` are not applied.
* **Stopped by the one stop.** The Stop button (`/api/simulation/stop`, or `/api/scenario/stop`, which is
  the same call), Launchpad's control hook (`SetSimulatorState Stopped`), `POST /shutdown` and `Close`
  stop it for everyone and record it. A scenario never outlives its server.
* **The day.** The first Tuesday on or after the simulator's start date (`init_start`), and the following
  Tuesday for each later run (the record keeps the last day played). The clock starts at 07:30 UTC *after* the
  day's appointments are written, and runs at `speed` scenario minutes per wall minute (default 6, between 1
  and 30). It is not the simulator's pace (two minutes an event): Tableflow adds about three minutes of
  *wall* time to every row, so a clock that ran at several minutes a second would be hours ahead of
  what the tables show. At 6, 07:30 to 08:00 takes five minutes. The day ends by itself at 17:00.
  Every time written is the scenario's clock, never the wall clock.
* **What it books** (deterministic from the simulator's seed, the day and the database; it plans with the
  simulator's model, so one appointment per patient per day and no provider double booked, on patients
  and providers of the practice): the demo practice gets 132 appointments of 15 minutes, 14 in each of the
  09:00 and 09:30 blocks, fewer through the rest of the day; each other practice gets about 40, in the
  eight half hours from 09:00 to 13:00. Every one was reminded two days before. The shape is
  `sim/shape.go`'s, the generator's: of the demo practice's 14, 4 (31%) answered before the day and 11 (79%)
  will have confirmed once the 08:00 batch is answered, the rest never; the other practices use their own
  batch time and share. A block at a practice whose batch cannot reach it (08:00, 08:30 for the demo
  practice) is answered before the day only.
* **What it plays.** At each practice's batch time every appointment in the batch that is still pending
  gets its same-day reminder (`ResendReminder`: `reminder_sent_at` becomes the batch's time, on the
  scenario's clock), and those who will confirm do so one to eight minutes later (a few, up to 45).
  The history draws each patient's answer at random from that distribution; the scenario takes the same
  one (`sim.AnswerDelay`, constants in `sim/shape.go`) at evenly spread quantiles, and spreads the
  reminders' times over the two minutes the same way, because a single day, unlike the median of 26, is
  noisy: with random draws about one demo day in a hundred had seven patients all answering after
  08:06 and was flagged on a normal morning. The practices' rates are `sim.ConfirmedRate`, shared with
  the history's ordinary practices (about 78% confirmed overall).
  Those are the only events after 07:30; there are no visits. The toggle **reminder service fails at
  08:00** drops the demo practice's batch (its reminders and so its confirmations), and only the demo
  practice's. It is chosen before the start (`fail`), and `POST /api/scenario/fail` changes it for
  everyone until the scenario clock reaches 08:00 (`409` after). With it off the day goes as the history's
  does.
* **A start that fails still uses its Tuesday.** One that fails or is stopped while it books keeps its day in
  the claim, so the next press plays the following Tuesday; the rows it had written stay, and, being a
  Tuesday of the clinic's own, sit among the prior 26 same-weekday days that make the baseline of every
  later scenario Tuesday. A few half-booked days among 26 do not move a median.
* **Database errors.** A write that conflicts (a console edit moved the appointment) is counted and
  skipped; twenty failures in a row end the scenario as `failed` with a fixed sentence, and the cause goes
  to the process log only.

### The check

* **`POST /api/anomaly/check`** (gate and `X-PIMS`) and **one server-side loop** while a scenario is
  live. The loop checks every `AnomalyEvery` (20 s) *after the previous check ended*, one query at a time
  (`Pipeline.Query`'s `ErrQueryBusy` still guards the DuckDB page's own queries). A press returns the
  cached result if it is under 5 s old, and joins a check already running, so any number of viewers make
  one query. The loop skips a check that meets a query of the DuckDB page (`ErrQueryBusy`); a press in
  that moment is `409`. Each result is pushed as `anomaly:result` and kept for `GET /api/state`. Browsers
  never poll the query. A press with no scenario is `409`.
* **Failures are short-lived and shared.** A check that failed is handed to a press for 10 s
  (`anomalyBackoff`) without another scan, so presses against tables that do not answer do not each run a
  full scan, and the loop, which waits `AnomalyEvery` anyway, asks again afterwards. A press that joined a
  check whose own context was cancelled (the scenario ended, the server is stopping) asks again for itself;
  a context's text ("context canceled") never reaches a client: a cancelled check is `409`
  (`ErrCheckCancelled`, "the check was stopped before it finished"), one that ran out of its 3 minutes is a
  failed check (`502`). A loop check skipped for the DuckDB page's query is logged at debug level.
  **An abandoned DuckDB query keeps running in the container until its own limit** (5 minutes): the
  host cannot stop it (see "Querying the Tableflow tables"), so a check that timed out, or that a
  cancelled context walked away from, still occupies DuckDB until then, and the next check may be slow
  or find the DuckDB page's query slot free while the container is busy.
* **As-of time.** The check reads the clinic as of the scenario clock *less Tableflow's lag* (3 minutes
  of wall time, `pipeline.TableflowLag`, so 18 scenario minutes at speed 6), because that is how much of
  the day the Iceberg tables hold. It is passed to the SQL as a literal, with the day: the SQL never calls
  `now()` or `current_date`. For the first four minutes after the start the answer is `waiting` without a
  query: the day's appointments are written in a burst, and a Tableflow commit that took half of it
  would show patients as unreminded. After the warm-up the check is also `waiting` while the tables hold
  under 90% of the appointments the scenario booked (`scenarioCommitShare`; a Tableflow commit that has
  delivered part of the day), with how many have come in the message, and takes no first flag from it.
* **The query** (`anomaly.SQL`, one statement, `{appointments}`, `{patients}` and `{practices}` for the
  tables as `renderSql` fills them in): per practice and half hour block of today, the appointments not
  `CANCELLED_BY_PATIENT` and those `CONFIRMED` with `confirmed_at <= as-of`, against the **median over
  the prior 26 same-weekday days** of the same block's rate *as of the same time of day* (days whose
  block held at least `MinBlock` = 6 appointments; a baseline needs at least 5 such days). A block is
  *watched* if it starts after the as-of time and less than 90 minutes after it (earlier ones cannot be
  saved, later ones are not yet a worry), and *flagged* if it is watched, holds at least 6 appointments,
  has a baseline, and its rate is below **0.6 of the baseline** (a row `CONFIRMED` with no `confirmed_at`
  is not confirmed as of any time: it is counted and listed, not dropped by a NULL). Then the patients of flagged blocks not
  confirmed as of that time: name, phone, scheduled time, provider. Timestamps are cast to `TIMESTAMP`
  (Tableflow picks `TIMESTAMP` or `TIMESTAMPTZ`), it returns the blocks (with no baseline and no flag) on
  thin data, and an empty day gives no rows (`waiting`). It ran against DuckDB 1.5.2 with both types
  (`internal/anomaly`'s tests, which need a DuckDB CLI, `PIMS_TEST_DUCKDB`). The scan of the Iceberg
  tables on a real Tableflow was **not timed**: the check's time limit is 3 minutes, and the loop waits
  `AnomalyEvery` after a check that took long.
* **Comparing at one time of day** is what makes the check honest: at 08:05 a normal morning has not
  yet been answered either, so only a morning whose batch never went falls below 0.6 of it. The first flag on
  the demo day comes at about 08:05 as-of (08:23 on the clock, at speed 6, with the lag). The tests run the
  scenario's own day through the SQL over the generator's history (six seeds, both timestamp types): with the
  failure the first flag is as of 08:00 to 08:10, on the 9:00 and 9:30 blocks of the demo practice alone;
  without it nothing flags at any time from 07:30 to 13:00.
* **The report** (`anomaly.Report`, JSON):

| Field | Meaning |
|---|---|
| `status` | `ok`, `waiting` (no rows of today yet, or inside the warm-up), `error` (`message` is a fixed sentence, the cause is in the process log) |
| `checkedAt`, `clock`, `asOf`, `lagMinutes`, `freshness`, `day` | Wall time of the check; the scenario clock then; the clock the data is read as of; the difference; a sentence on Tableflow's lag; the Tuesday |
| `threshold`, `minBlock`, `baselineWeeks`, `horizonMinutes` | The rules |
| `practices[]` | Every practice with appointments today, by id: `id`, `name`, `appointments`, `confirmed`, `rate`, `baseline` (over its watched blocks, the baseline weighted by appointments), `flagged`, `blocks[]` (`start`, `appointments`, `confirmed`, `rate`, `baseline`, `baselineDays`, `upcoming`, `watched`, `flagged`), `alert` |
| `practices[].alert` | For a flagged practice: `rate`, `baseline` (over the flagged blocks), `blocks[]`, `appointments`, `confirmed`, `unconfirmed`, `excess` (more unconfirmed than a normal day), `message`, `patients[]` (`name`, `phone`, `scheduledAt`, `provider`; at most 200, `truncated`) |
| `flagged` | How many practices are flagged |
| `failureBeganAt`, `sinceFailureMinutes` | Scenario knowledge, not the check's: when the failure began (08:00) and how many scenario minutes ago. Absent without a failure or before 08:00 |
| `contrast` | `liveFlaggedAt` and `liveAsOf` (the scenario clock at the first check that flagged, and the time its data was as of), `hourlyNextAt` (the next whole hour), `hourlyFlaggedAt` (the first whole hour at or after `liveAsOf`: the refresh once an hour that would first have seen it) and `gapMinutes` (`hourlyFlaggedAt` less `liveFlaggedAt`). Null until a flag |
| `sql`, `elapsedMs` | The SQL with `{table}` placeholders, for the DuckDB page; how long the query took |

  The demo day gives "Confirmation rate 32% vs 78% normal; 19 patients at risk for the 9:00 and 9:30
  blocks" (`alert.message`): 28 appointments, 9 confirmed before the day, 19 not. 13 is the *excess*
  over a normal day's 6.
* **No AWS text.** A query that fails gives the report `error` and `ErrCheckFailed` (`502`, "the check
  could not run: the tables did not answer, and it will try again"); DuckDB's own text goes to the
  process log (it can name the catalog). `errortext_test.go` covers the scenario routes with a state
  table that refuses.

### API and events

| Route or event | Behaviour |
|---|---|
| `POST /api/scenario/start` | `{"fail": bool, "speed": number?}`. `200` with the state of the run it started. `409` already running, history not loaded, simulator or load running, too few free appointments at the demo practice. `503` when the claim could not be recorded or the database did not answer. |
| `POST /api/scenario/fail` | `{"fail": bool}`. `200` with the state. `409` with no scenario, or after 08:00 on its clock. |
| `POST /api/scenario/stop` | The same call as `POST /api/simulation/stop`. |
| `POST /api/anomaly/check` | `200` with the report; `409` with no scenario, while the DuckDB page's query runs, or when the check was stopped; `502` when the tables did not answer (the same answer for 10 s). |
| `GET /api/state` | Has `scenario` (`status` `idle`, `running`, `stopped`, `finished` or `failed`; `available`, `reason`, `day`, `clock`, `speed`, `fail`, `locked`, `failAt`, `startedAt`, `serverTime`, counts, `checkEverySeconds`, `message`) and `anomaly` (the latest report, or null). |
| `scenario` | SSE, with the whole state, on every change and once a second while it runs. A page can carry `clock` on from `serverTime` at `speed`. |
| `anomaly:result` | SSE, a whole report, from the loop and from every press. |

## Console

The console writes to the clinic's database by hand. Each change goes to the
tables the simulator writes to, so it reaches Debezium and Tableflow the same
way. The operator can then find it on the DuckDB page.

Scope: registering and editing patients, and booking, changing and cancelling
appointments. Out of scope: visits, deleting anything, and limiting how fast a
signed-in operator can write.

A patient the console registers belongs to practice 1 (`sim.DefaultPracticeID`), whatever
provider they later book. An appointment the console books takes the practice of its
provider, not of its patient, and changing the provider moves it. A booking is a `FOLLOW_UP` and
`PENDING`. A cancellation sets `status` to `CANCELLED` and `confirmation_status` to
`CANCELLED_BY_PATIENT`, the same two columns the simulator's cancellation writes. A query
on the confirmation rate leaves out `CANCELLED_BY_PATIENT`, so a console cancellation that
kept `PENDING` would count as an unanswered reminder and pull the rate down. Changing an
appointment's start or provider sets it back to `PENDING` and clears `reminder_sent_at` and
`confirmed_at`, because an answer belongs to the time and the provider it was given for.

All patient data is made up. The console says so, and the fake phone numbers
are from 555-0100 to 555-0199, which are reserved for fiction. Everything saved
is copied to Kafka and Tableflow, and the console cannot delete it.

### Flows

The console is the page the UI opens on. It works once setup has
installed the schema. The MRN box in each flow offers the MRN last registered or
looked up.

| Tab | Steps |
|---|---|
| New patient | Click **New patient**. The form opens and fills itself in with made-up details, typed field by field in about 3 s. Change anything, then click **Create patient**. The patient id and MRN show. |
| Edit patient | Find the patient by MRN. Change the details. **Save changes** is enabled once a field differs. |
| New appointment | Find the patient by MRN. Click **New appointment**. The form fills itself in with a provider and a slot the rules allow. Click **Book appointment**. The appointment id shows. |
| Update appointment | Find the patient by MRN. Select one of their appointments, latest first, at most 50. Edit it, or click **Cancel appointment** and confirm. |

People who ask their system for less motion get the filled-in form at once.

### Rules

The server checks each rule before it writes. The schema's unique keys are only
the backstop.

| Rule | Detail |
|---|---|
| MRN | `MC` and nine digits: the next after the highest console MRN, found through the key on `mrn`. The simulator's are `M` and nine digits, so the two never collide. The MRN never changes. |
| Patient fields | First name, last name, date of birth (1900 to today) and sex (`F`, `M`, `X`) are required. The other fields are optional and stored as `NULL` when blank. Lengths are the columns'. Text is valid UTF-8 with no control characters. Email looks like `name@example.com`. |
| One appointment per patient per day | Checked first. `uq_appointments_patient_day` is the backstop. |
| No double-booked provider | No overlap with a scheduled, checked-in or completed appointment. A cancelled or no-show appointment frees the time but keeps its exact start through `uq_appointments_provider_slot`, so that start is refused with a message that says why. |
| Clinic hours | Weekdays 08:00 to 17:00 UTC, in 15-minute slots, ending by 17:00. Length is 15, 30, 45 or 60 minutes. The provider comes from the roster, and the department follows from it. |
| Booking window | Not in the past and at most 2 years ahead. Checked when the time changes, so an old appointment can still have its reason edited or be cancelled. |
| What can change | Only a `SCHEDULED` appointment. After check-in the appointment follows the visit, which the simulator owns. The one status change is cancelling. A cancellation sets the status and `confirmation_status` (`CANCELLED_BY_PATIENT`), as the simulator's does. |

Appointment times travel as `YYYY-MM-DDTHH:MM` on the clinic clock (UTC).

### API

Every route needs the access cookie. `POST` and `PUT` also need the `X-PIMS`
header. A body is one JSON object, and a `PUT` replaces the whole record, so an
unknown field is refused, not skipped.

| Route | Does |
|---|---|
| `GET /api/console/fake/patient` | Makes up a patient. Saves nothing. |
| `POST /api/console/patients` | Registers a patient. Answers 201 with the id and MRN. |
| `GET /api/console/patients/{mrn}` | Finds a patient. |
| `PUT /api/console/patients/{mrn}` | Replaces the patient's details. |
| `GET /api/console/patients/{mrn}/appointments` | Lists their appointments, latest first. |
| `GET /api/console/patients/{mrn}/fake-appointment` | Makes up a booking that passes the rules. Saves nothing. |
| `POST /api/console/patients/{mrn}/appointments` | Books an appointment. Answers 201. |
| `PUT /api/console/appointments/{id}` | Changes an appointment, or cancels it with `"status": "CANCELLED"`. |

The providers the console books with are in `GET /api/state`, as `providers`.

| Status | Meaning |
|---|---|
| 400 | The request breaks a rule on its own, has a field the console does not know, has a field of the wrong type, or has more than one JSON value. The body says which. |
| 413 | The body is over 1 MiB. |
| 404 | No patient or appointment has that MRN or id. |
| 409 | The records stop it, or setup has not installed the schema. |
| 503 | The demo is shutting down, or the database is busy: a timeout, a lock wait or a deadlock. Try again. |
| 500 | The database failed. The body says only to see the activity log. |

### With the simulator

The two write to the same rows. This is what each does about it.

| Case | Behaviour |
|---|---|
| Check-in while the console edits | The console reads the row with `FOR UPDATE`. A check-in in between waits, and the console then sees the new status and refuses. |
| Provider changed under a running simulator | The simulator's check-in also guards on provider and department. A stale copy gets a conflict and is dropped. |
| Time changed under a running simulator | Not seen. The simulator may still check the patient in, or mark them a no-show, at the old time. |
| Appointments the console books | A running simulator does not load them. One started later does. |
| Overlap | The console serialises its own bookings, and a waiting request gives up when its own deadline ends. The simulator does not take that lock, so the two could overlap with different starts. |
| Patient details | The last write wins. Neither checks `updated_at`. |

### Activity log

The console logs what happened, not who it happened to.

- Lines: `Registered a patient`, `Updated a patient`, `Booked an appointment`, `Updated an appointment`.
- Attributes: MRN and ids only. Never names, phone numbers, addresses or reasons.
- A database failure logs at `ERROR` with the failed step, the MySQL error number and a fixed name for it. The driver's message is dropped, since it can quote what was typed.
- A timeout, lock wait or deadlock logs at `WARN`. A request the client abandoned logs nothing.
- A person's mistake, such as a refused field or a double booking, logs nothing. The UI counts warnings and errors.

## Observability

PIMS gives the operator two views of the pipeline:

* The **freshness charts** show how far behind the Iceberg tables are, using
  Tableflow's own metrics.
* The **DuckDB** page shows what is in them.

Alongside these:

* The **Logs** panel records every step and poll.
* The setup steps show progress.
* The **Data flow** diagram animates while the simulator runs.

### Freshness

PIMS does not measure latency itself. Tableflow reports two gauges per table
to the Confluent Cloud Metrics API, and PIMS charts them.

The metrics:

| Metric | What it is |
|---|---|
| `io.confluent.tableflow/event_freshness_latency_milliseconds` | The age of the newest record Tableflow has written to the table: from the record's timestamp to when Tableflow wrote it. It includes everything before Tableflow (the MySQL write, Debezium capture and Kafka). |
| `io.confluent.tableflow/processing_freshness_latency_milliseconds` | Tableflow's own processing time: from picking a record up to writing it to the table. |

The difference between the two is roughly the time spent before Tableflow. Read
it to tell whether a delay is in the CDC path or in Tableflow.

#### How PIMS polls

Once Tableflow is enabled, a monitor sends two queries every 60 seconds to
`POST https://api.telemetry.confluent.cloud/v2/metrics/cloud/query`.

* One query per metric.
* Filtered to the demo's Kafka cluster (`resource.kafka.id`) and grouped by
  `metric.topic`.
* Each asks for the last 5 hours at one-minute granularity (`PT1M`). That is
  the longest window the API allows at that granularity.
* A poll returns up to 360 values per table per metric.

Behaviour:

- The result replaces the previous one, so the charts always show the last 5
  hours. PIMS keeps nothing older. Going further back would need a coarser
  granularity or PIMS storing its own history.
- A poll that fails keeps the last good reading on screen and shows the error
  above it. It is not retried within the minute. The next poll reads the whole
  window again, so nothing is lost.
- Each poll logs a `Queried Tableflow freshness metrics` line with:
  - How many samples came back for each metric.
  - The time of the newest sample.
  - Any topics in the answer that PIMS does not chart (`other_topics`).

  If a chart stays empty, that line tells apart two cases: "the API returned
  nothing for this window" and "it returned rows PIMS could not match to a
  table".

#### Credentials

* The query uses the operator's Cloud API key, over HTTPS. It is passed to the
  monitor in memory and never logged.
* The Metrics API rejects keys scoped to a Kafka cluster. A `401` or `403` is
  shown in the panel with a hint.
* PIMS creates no extra key for this.
* The demo's service account has no Metrics API access on purpose. The role
  that grants it is organisation-scoped and would widen the account beyond the
  demo environment.

#### Reading the charts

- Both metrics are in **Preview** and can change before general availability.
- Tableflow updates the gauges when it commits to a table. Each table's value
  moves in steps and repeats between commits.
- Each point is the highest value Tableflow reported for that table in that
  minute.
- The Metrics API makes data available about three minutes after it is
  produced.
- The first values can take several minutes to appear after Tableflow is
  enabled. Until then the charts say they are waiting.
- The charts do not read the Iceberg tables. The DuckDB page does.

### Querying the Tableflow tables

The **DuckDB** page runs the operator's own DuckDB SQL in the `duckdb`
container. The operator can inspect the replicated data and compare it with
MySQL.

* Once Tableflow is enabled, PIMS attaches its Iceberg REST catalog as
  `tableflow`.
* The tables are `tableflow."<kafka cluster id>".practices`, `.patients`,
  `.appointments` and `.visits`.
* The page shows the exact names. A carousel above the editor offers ready-made
  queries. See [Ready-made queries](#ready-made-queries).
* `DESCRIBE` shows a table's columns.

A **Tables** helper beside the editor:

* Lists each MySQL table's columns with their types, keys and allowed values.
* Inserts names into the query at the cursor.
* Describes the MySQL tables, so `DESCRIBE` is the way to see the Iceberg
  tables' own types.

#### Ready-made queries

The carousel lets an operator show what the tables can do without writing SQL.
It holds 50 queries, in `frontend/src/sampleQueries.ts`.

| Category | Count | Shows |
|---|---|---|
| Projections | 11 | Choosing columns and rows: `DESCRIBE`, filters, `LIKE`, sampling. |
| Aggregates | 12 | `GROUP BY`, `FILTER`, `PIVOT`, row counts and table freshness. |
| Joins | 12 | Inner, left and anti joins, three tables at once, an inline lookup table. |
| Statistics | 10 | `SUMMARIZE`, percentiles, correlation, standard deviation, outliers, text bar charts. |
| Trends | 5 | Window functions, `QUALIFY`, and rows changing per minute. |

How it behaves:

- Each query has a plain-English description, a category and its position.
- The arrow buttons and the left and right keys step through the queries. The
  carousel wraps round at either end.
- Choosing a query puts its SQL in the editor and replaces what was there. It
  does not run it.
- The editor shows each query with the tables' full names, so it runs as it is.
- The keys step only while the DuckDB page shows. They leave the editor, the
  results and the drawers alone, because arrow keys move a caret or scroll there.
  Click outside the editor to hand the keys back.
- A query's text is plain DuckDB SQL. An operator can edit it before running it.
- A query reads each table it names, so on a slow network a join costs more than
  a one-table query. `DESCRIBE` reads only metadata. See the notes below.

Rules for writing a query:

- Business times (`scheduled_at`, `appointment_date`, `check_in_at`,
  `check_out_at`) are the simulator's clock, which runs ahead of the wall clock.
  Never compare them with `now()` or `current_date`.
- `created_at` and `updated_at` are MySQL's wall clock, so `now()` is safe with them.
- Ages use `current_date`. The simulator draws birth dates against its own
  clock, so an age can be off by however far that clock has run ahead.
- Tableflow chooses the Iceberg column types. Use only functions that accept both
  `TIMESTAMP` and `TIMESTAMPTZ`.
- Return rows on thin data. Rank or limit rather than filter on a threshold that
  may match nothing.
- Keep a query under 12 lines, so the editor shows all of it.
- Run all 50 again when `schema.sql` or the DuckDB version changes.

#### Running a query

- Each run is a fresh DuckDB session. The catalog is attached again, which takes
  a couple of seconds. Nothing a run creates is there for the next one.
- Several statements can run at once. The result of the last one that returned
  rows is shown. The run stops at the first error.
- A result shows its first 1,000 rows and says how many there were in all.
  Output over 8 MiB is refused.
- A run is cut off after 5 minutes, inside the container too. A runaway query
  does not keep using it.
- DuckDB may use 2 GB of memory and spills to disk beyond that.
- One query runs at a time.
- **Reading a Tableflow table is slow on a high-latency network.** DuckDB reads
  every manifest of a table before any data, even under a `LIMIT`. Each file is
  a separate request to S3. A table with about 130 manifests and 390 data files
  took 3 minutes over a 320 ms link. It takes a few seconds on a fast one.
  `DESCRIBE` reads only the table's metadata and takes seconds.
- Only SQL is accepted. A line starting with `.` is rejected. The DuckDB shell
  takes it as one of its own commands.
- The session has the demo's Tableflow API key loaded to read the catalog, so
  the SQL is trusted input from the operator. Do not run SQL you do not trust.
- The Tableflow credentials come from setup. Queries are refused until setup's
  services step is done.
