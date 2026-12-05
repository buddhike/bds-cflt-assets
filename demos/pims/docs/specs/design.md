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
| DuckDB | Page | The query carousel, the query editor and the table helper. See [Querying the Tableflow tables](#querying-the-tableflow-tables). |
| Simulate | Page | Start and stop, the rate, the counts and the events by kind. |
| Metrics | Drawer | Tableflow's freshness charts. |
| Logs | Drawer | The activity log. |
| Data flow | Drawer | The write path, animated while the simulator runs. |

Rules:

- The console is the page the UI opens on.
- Exactly one page shows. A page that is not showing stays mounted, so a form, a query and its result survive a page change.
- A drawer opens beside the page and stays open across page changes. Each drawer remembers its width.
- A green dot on **Simulate** shows the simulator running, from any page.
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
  Stop button. It never starts one.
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

## Console

The console writes to the clinic's database by hand. Each change goes to the
tables the simulator writes to, so it reaches Debezium and Tableflow the same
way. The operator can then find it on the DuckDB page.

Scope: registering and editing patients, and booking, changing and cancelling
appointments. Out of scope: visits, deleting anything, and limiting how fast a
signed-in operator can write.

A patient the console registers belongs to the first practice. An appointment is at its
provider's practice, and changing the provider moves it. A booking is a `FOLLOW_UP` and
`PENDING`, and a cancellation writes the status and nothing else, so it leaves
`confirmation_status` alone (the simulator's own cancellation sets it).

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
| What can change | Only a `SCHEDULED` appointment. After check-in the appointment follows the visit, which the simulator owns. The one status change is cancelling. A cancellation writes the status and nothing else. |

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
