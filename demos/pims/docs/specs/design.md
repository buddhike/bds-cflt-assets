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
- **No dashboards to build.** Freshness charts and a SQL window are part of the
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
        Topics[Kafka topics<br/>patients, visits, appointments<br/>cleanup.policy=compact]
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
| `mysql` | MySQL 8.4, row-based binlog with full row images and GTIDs, server time zone UTC | The system of record. Holds the `patients`, `visits` and `appointments` tables, installed by PIMS once the service is healthy. |
| `connect` | Confluent Kafka Connect with the Debezium MySQL plugin | Runs the Debezium connector that reads the binlog and produces to Confluent Cloud. Connect's own state topics and the connector's schema history live in Confluent Cloud. |
| `duckdb` | An idle container with the DuckDB CLI | Where the SQL window runs queries over the Iceberg tables. It is started next to the others and used on demand. |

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
| Topics | `patients`, `visits` and `appointments`, with `cleanup.policy=compact` |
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
* Setup therefore starts CDC and the simulator, waits for the `<topic>-value`
  subjects to appear, and only then enables Tableflow through the Confluent
  Cloud API.

The Metrics API is not provisioned. It is a Confluent Cloud service that the
app reads, using the operator's own Cloud API key.

### The PIMS server

The server is the control plane. It also hosts the two long-running behaviours.

- **Setup** runs these steps in order, reporting each to the UI:
  1. Check the configuration and read the Confluent Cloud resources Terraform made.
  2. Wait for MySQL, Kafka Connect and DuckDB.
  3. Install the MySQL schema.
  4. Start the Debezium connector.
  5. Start the simulator.
  6. Wait for the topic schemas.
  7. Enable Tableflow.
  8. Start the Tableflow metrics monitor.
- **Simulator** writes the clinic's events to MySQL. See [Simulation](#simulation).
- **Monitor** polls Tableflow's freshness metrics. See [Observability](#observability).
- **Secrets** are handled narrowly:
  - Confluent Cloud credentials reach the server only through the task's
    environment, from Secrets Manager.
  - Connector configs reference secrets as `${env:…}`. They are never posted
    to, or returned by, the Connect REST API.
  - Credential values redact themselves when logged or serialised.

## Simulation

The simulator plays a busy outpatient clinic: patients register, book,
cancel, turn up, miss appointments, walk in and are discharged. It produces a
steady, believable stream of inserts and updates across all three tables. That
gives Tableflow something to replicate at all times.

### Operator control

* The simulator starts during setup at 2 events per second.
* The operator can change the rate while it runs, between 0.2 and 200 events
  per second.
* The operator can stop and start it.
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
| Register patient | insert `patients` | Always |
| Update patient contact | update `patients` | A patient exists |
| Book appointment | insert `appointments` | A patient exists |
| Check in | insert `visits`, update appointment to `CHECKED_IN` | An appointment is due |
| Walk in | insert `visits` (`WALK_IN`, or `EMERGENCY` one time in five) | A patient exists and the clinic is open |
| Complete visit | update `visits`, update appointment to `COMPLETED` | A visit has run its course |
| No-show | update appointment to `NO_SHOW` | An appointment is over 30 minutes late |
| Cancel appointment | update appointment to `CANCELLED` | A future appointment exists |

An appointment moves through `SCHEDULED`, then `CHECKED_IN`, then `COMPLETED`.
It can end early as `CANCELLED` or `NO_SHOW`. Check-in and completion change the
visit and its appointment in a single database transaction. The two stay
consistent in MySQL and arrive together in the change stream.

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

* Booked up to two weeks ahead, favouring the next few days as real clinics do.
* On 15-minute slots that finish before closing time.

Timestamps are kept apart on purpose:

* `scheduled_at` and `check_in_at` are clinic time.
* Every table's `created_at` and `updated_at` are `DATETIME(3)`, set by MySQL
  in UTC when the row is written.

### Realism and domain rules

Data comes from a seeded generator, so a run is reproducible.

* Patients get names, dates of birth, contact details and sequential medical
  record numbers.
* Nine providers take appointments, across general practice, paediatrics,
  cardiology, dermatology, orthopaedics and immunisation. Each has
  department-specific reasons and durations.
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

* Patients.
* Booked slots.
* Appointments awaiting check-in.
* Open visits.
* The highest medical record number.

The clock starts at the later of now and the latest business time already
recorded. It never runs backwards across restarts. A restarted server carries
on from the data that is there.

If the database keeps failing, for example because MySQL was stopped, the
simulator stops after 20 consecutive errors instead of spinning.

## Observability

PIMS gives the operator two views of the pipeline:

* The **freshness charts** show how far behind the Iceberg tables are, using
  Tableflow's own metrics.
* The **SQL window** shows what is in them.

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
- The charts do not read the Iceberg tables. The SQL window does.

### Querying the Tableflow tables

The **SQL** window runs the operator's own DuckDB SQL in the `duckdb`
container. The operator can inspect the replicated data and compare it with
MySQL.

* Once Tableflow is enabled, PIMS attaches its Iceberg REST catalog as
  `tableflow`.
* The tables are `tableflow."<kafka cluster id>".patients`, `.appointments`
  and `.visits`.
* The window shows the exact names and starts the operator off with a query for
  one of them.
* `DESCRIBE` shows a table's columns.

A **Tables** helper beside the editor:

* Lists each MySQL table's columns with their types, keys and allowed values.
* Inserts names into the query at the cursor.
* Describes the MySQL tables, so `DESCRIBE` is the way to see the Iceberg
  tables' own types.

How it behaves:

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
