# PIMS

Patient Information Management System: a demo of how a clinic's operational
database can be given a live analytical copy for business reporting, using
Debezium and Confluent Cloud Tableflow.

## Run it with Launchpad

PIMS runs in AWS as a [Launchpad](../launchpad/README.md) demo.

1. Launch it from Launchpad. Launchpad deploys `tf/` with your Confluent Cloud key.
2. Open the link Launchpad shows. The UI runs in the browser.

One ECS Fargate task runs four containers behind an Application Load Balancer:

| Container | Role |
|---|---|
| Go server | Simulator, UI and API in one binary |
| MySQL | The clinic's operational database |
| Kafka Connect | Runs Debezium |
| DuckDB | Runs the DuckDB page's queries, through a small agent |

[docs/specs/launchpad.md](docs/specs/launchpad.md) covers how the parts fit and the order Terraform and the server set things up in.

**Images**

- `.github/workflows/pims-images.yml` builds them and publishes `ghcr.io/<owner>/pims-server`, `pims-duckdb` and `pims-connect`.
- GitHub creates packages as private. Make each one public once, or give Terraform a registry secret (`registry_credentials_secret_arn`).
- Every push is tagged with its bare commit SHA (no `sha-` prefix) and its branch name. The default branch also gets `latest`.
- Launchpad passes the commit it downloaded the demo at (`launchpad_ref`). Terraform uses it as the image tag.
- A launch or an update therefore runs the images of exactly that commit.
- To launch an unmerged branch, point the stack's `DemosRef` at it.
- Set `image_tag` to use another tag.

**Access and storage**

- The link is HTTPS, on a `*.cloudfront.net` name. A current Launchpad signs it, and it stops working after 24 hours. An older Launchpad's link carries a random access token and does not expire. The `launchpad_access_public_key` variable decides which.
- CloudFront reaches an internal load balancer through a VPC origin. There is no IP allow list.
- MySQL's data is on the task's own storage, so it is lost if the task is replaced.
- Whether a simulation runs is kept in a DynamoDB table of the instance. The task has a role that can read and update that one item and nothing else.
- Launchpad can stop a running simulation without a teardown, through the control hook (`launchpad_control`).
- Tear the demo down from Launchpad, not from the UI.

**Check the Terraform before launching.** This uses mock providers and needs no account:

```sh
cd tf && terraform init -backend=false && terraform test
```

## Find your way around

The left rail has six pages and three drawers. **Narrate**, in the top bar, walks you through them.

| Item | Kind | What it does |
|---|---|---|
| **Console** | Page | Works the clinic's records by hand. It opens first. |
| **Resources** | Page | Lists what the demo made in Confluent Cloud, each with a link into the console. Links that have not been checked against a live console say **Unverified**. |
| **Initialise** | Page | Loads five years of clinic history into MySQL, once. An administrator presses it after setup and then publishes the demo in Launchpad. |
| **DuckDB** | Page | Runs SQL on the Tableflow tables. A carousel offers 50 ready-made queries. |
| **Simulate** | Page | Starts and stops the simulator, sets its rate and shows its counts. |
| **Normal day?** | Page | Plays one Tuesday on a faster clock and checks its confirmation rate against past Tuesdays. With the reminder service failing at 08:00 it flags the patients at risk, and shows how much later an hourly refresh would have. |
| **Metrics** | Drawer | Charts how fresh the Tableflow tables are. |
| **Logs** | Drawer | Lists every setup step and poll. |
| **Data flow** | Drawer | Draws the path of a change. It animates while the simulator runs. |

- A page fills the main area. One shows at a time, and a page you leave keeps what you typed.
- A drawer opens beside the page. It stays open when you change page.
- Nothing starts the simulator but you. Setup writes one patient, one appointment and one visit, so that every topic has a schema, and no more.
- Start it on **Simulate**. Events reach MySQL within a second, and the Iceberg tables a few minutes later. A green dot on the rail shows it running.
- If someone else starts it first, your Start is ignored.
- Nothing loads the history but you. Press **Initialise** once, after setup: it writes about 25,000 patients and 1.3 million appointments and visits to MySQL, ending the day before the simulator's clock starts. A second press is refused. If it stops, press it again and it carries on from the last month written.
- The load into MySQL takes about a minute or two. Debezium and Tableflow then carry the rows to the Iceberg tables, which takes longer. The page shows the elapsed time of the MySQL load.
- Initialise, the simulator and the **Normal day** scenario do not run together. The Stop button, and Launchpad's control hook, stop any of them.
- The **Normal day** scenario, on the **Normal day?** page, plays one Tuesday of the clinic group on a clock of its own, starting at 07:30, once the history is loaded. At 08:00 each practice's reminder batch goes out and patients confirm within minutes, unless you switch the demo practice's reminder service off. A check that runs on the server every 20 seconds compares the day's confirmation rate with the same weekday's history, as of the same time of day, over the Tableflow tables, and lists the patients at risk. The page shows the day's clock, the confirmation rate of each half hour against a normal Tuesday, the alert with the patients to call, and when an hourly refresh would have found the same problem. Nothing starts it but a person pressing Start Tuesday (opening the page only reads it), and there is one scenario for everyone who has the demo open. Tableflow adds about three minutes, so "within about five minutes" is the honest claim. A database loaded by an older build must be initialised again.
- **Narrate** is a guided tour. It waits for setup, asks you to register a patient and book an appointment for them, and ends with a DuckDB query for that patient. It starts only when you press it.

## Work the records by hand

The **Console** page writes to the clinic's MySQL by hand, next to the
simulator. Each change flows through Debezium to Tableflow, so you can find it
on the **DuckDB** page a few minutes later. It works once setup has installed the schema.

| Tab | What you do |
|---|---|
| New patient | Click **New patient**. The form fills itself in with made-up details. Click **Create patient**. The patient ID and MRN show. |
| Edit patient | Find the patient by MRN. Change their details. Click **Save changes**. |
| New appointment | Find the patient by MRN. Click **New appointment**. The form fills itself in. Click **Book appointment**. |
| Update appointment | Find the patient by MRN. Select an appointment. Change it, or cancel it. |

- Use made-up details only. Everything you save is copied to Kafka and Tableflow, and the console cannot delete it.
- Patients you register get an MRN that starts with `MC`. The simulator's start with `M`.
- The console follows the clinic's rules: one appointment per patient per day, no double-booked provider, weekday hours.
- Only a scheduled appointment can be changed. Once the patient checks in it follows their visit.
- The console covers patients and appointments. It does not cover visits or deleting.
- [docs/specs/design.md](docs/specs/design.md#console) has the rules, the API and how the console and simulator share rows.

## How the clinic works

PIMS models a busy outpatient clinic with General Practice, Paediatrics,
Cardiology, Dermatology, Orthopaedics and Immunisation departments, plus an
Emergency desk. All patient data is synthetic. A patient moves through the
clinic like this:

1. **Registration.** A new patient is registered at the front desk and is given
   a medical record number (MRN). They can later update their phone number and
   address.
2. **Booking.** The patient books an appointment with a provider in a
   department for a time slot. A patient can hold only one appointment per
   day, and a provider cannot be booked twice for the same slot.
3. **Check-in.** On the day, the patient arrives and checks in. This opens a
   visit linked to their appointment. If they never arrive, the appointment
   becomes a no-show. If they cancel beforehand, it is cancelled.
4. **Visit.** The patient is seen. When the visit finishes, staff record the
   check-out time and a diagnosis code (ICD-10). The visit is completed and so
   is its appointment.
5. **Walk-ins and emergencies.** A patient can also turn up without an
   appointment. They get a visit with no appointment behind it, typed as a
   walk-in, or as an emergency when seen by the Emergency desk.

### How MySQL tracks it

The clinic keeps its records in MySQL, in four tables, one for each thing it
has to remember:

| Table | One row is | How it changes |
|---|---|---|
| `practices` | A clinic in the group, with its city and time zone | Inserted once, from a fixed roster of eight, the first time something refers to it. Never changed. |
| `patients` | A registered person, identified by a unique MRN | Inserted at registration, at one practice (`practice_id`). Contact details are overwritten when the patient updates them. |
| `appointments` | A booked slot with a provider, department and time | Inserted as `SCHEDULED`, `PENDING` and of one type (`appointment_type`). A reminder time is recorded about two days ahead and the patient may then confirm (`CONFIRMED`, with `confirmed_at`). Its status moves to `CHECKED_IN` and `COMPLETED`, or to `CANCELLED` (`CANCELLED_BY_PATIENT`) or `NO_SHOW`. |
| `visits` | A patient actually attending the clinic | Inserted as `IN_PROGRESS` at check-in. Closed as `COMPLETED` with a check-out time and diagnosis code. `appointment_id` is `NULL` for walk-ins and emergencies. |

- Each table has a generated primary key, `id`.
- A row holds only the current state. When an appointment is cancelled or a
  patient moves house, the row is updated in place.
- Check-in and visit completion each update the visit and its appointment in
  one transaction, so the two never disagree.
- `created_at` and `updated_at` are set by MySQL in UTC. The times that matter
  to the business (`scheduled_at`, `check_in_at`, `check_out_at`) are recorded
  separately, from the clinic's own clock.
- The database enforces the clinic's rules as a backstop: one appointment per
  patient per day, no double-booked provider, and at most one visit per
  appointment.

### Entity relationship diagram

```mermaid
erDiagram
    practices ||--o{ patients : registers
    practices ||--o{ appointments : hosts
    practices ||--o{ visits : hosts
    patients ||--o{ appointments : books
    patients ||--o{ visits : attends
    appointments |o--o| visits : "results in"

    practices {
        bigint id PK "Fixed by the roster"
        varchar name UK
        varchar city
        varchar timezone "IANA name"
        date opened_at
        datetime created_at
        datetime updated_at
    }

    patients {
        bigint id PK
        bigint practice_id FK
        varchar mrn UK "Medical record number"
        varchar first_name
        varchar last_name
        date date_of_birth
        varchar sex "F, M or X"
        varchar phone
        varchar email
        varchar address_line
        varchar city
        varchar state
        varchar postcode
        datetime created_at
        datetime updated_at
    }

    appointments {
        bigint id PK
        bigint patient_id FK
        bigint practice_id FK
        varchar provider
        varchar department
        datetime scheduled_at
        date appointment_date
        smallint duration_minutes
        varchar reason
        varchar appointment_type "NEW_PATIENT, FOLLOW_UP, ANNUAL, URGENT or TELEHEALTH"
        varchar status "SCHEDULED, CHECKED_IN, COMPLETED, CANCELLED or NO_SHOW"
        datetime reminder_sent_at "NULL until a reminder is sent"
        varchar confirmation_status "PENDING, CONFIRMED or CANCELLED_BY_PATIENT"
        datetime confirmed_at "NULL until confirmed"
        datetime created_at
        datetime updated_at
    }

    visits {
        bigint id PK
        bigint patient_id FK
        bigint practice_id FK
        bigint appointment_id FK "NULL for walk-ins"
        varchar visit_type "SCHEDULED, WALK_IN or EMERGENCY"
        varchar provider
        varchar department
        varchar reason
        varchar status "IN_PROGRESS or COMPLETED"
        datetime check_in_at
        datetime check_out_at
        varchar diagnosis_code "ICD-10"
        datetime created_at
        datetime updated_at
    }
```

## Why the business needs an analytical state

The clinic's managers want reports on how the clinic is running, not only
records of what happened to each patient. For example:

- No-show and cancellation rates by department, provider and week.
- Provider utilisation: booked and completed minutes against capacity.
- Waiting time: when patients check in against when they were scheduled.
- Walk-in and emergency volume by hour of day and day of week.
- Visit duration by department, and the most common diagnosis codes.
- New registrations over time.

Answering these needs an **analytical state**: a separate copy of the clinic's
data, organised for reporting, that the reports run against. It has to be:

- **Isolated.** Reports never run on the operational database.
- **Current.** It follows the clinic within minutes, so a same-day report such
  as today's no-shows is still useful.
- **Complete and consistent.** It holds all four tables, so reports can join
  patients, appointments and visits.
- **Open.** Any SQL engine can read it, without depending on MySQL.
- **Low maintenance.** It is not fed by hand-written export jobs that someone
  has to schedule, monitor and backfill.

### Challenges of running analytics on the current database

Pointing reports at MySQL, or at a nightly copy of it, falls short:

| Challenge | Why it hurts here |
|---|---|
| **Competing workloads** | Booking, check-in and completion are short transactions that front-desk staff wait on. A report that scans `visits` and joins it to `appointments` and `patients` reads far more data on the same CPU, memory and disk, so a heavy report can slow the front desk. |
| **Built for transactions, not reports** | The indexes serve lookups, such as a patient's appointment for a day or appointments by status and time. Grouping by department, provider or month scans whole tables. Extra reporting indexes slow every write and still leave scans expensive. Row storage also reads whole rows, names and addresses included, to count them. |
| **Facts spread across tables** | Nearly every report needs `patients`, `appointments` and `visits` joined together, and those joins get costlier as the tables grow. |
| **Copies made in batches** | The usual workaround is a nightly export. It is hours stale, and someone has to schedule it, handle failures and backfill. A read replica removes the contention, but it is still MySQL with the same schema, so the slow scans stay and reports can run behind the live system. |
| **Sensitive data** | Analysts who query the operational database can reach patient identifiers and contact details when they only need aggregates, and a careless query can lock or load the live system. |
| **Growth** | Reporting wants years of history, but the operational database is sized for today's transactions. Keeping everything there makes it bigger and costlier to run. |

## Building the analytical state

The clinic application and its MySQL database stay as they are. PIMS adds a
change data capture pipeline: every committed change in MySQL is streamed to
Confluent Cloud, where Tableflow continuously turns it into Apache Iceberg
tables that SQL engines can query.

In the diagram, grey is what already exists and green is what is introduced.

```mermaid
flowchart LR
    subgraph Local["Runs in the ECS task"]
        App["Clinic application<br/>(simulated by PIMS)"]
        MySQL[("MySQL<br/>practices, patients, appointments, visits")]
        DBZ["Debezium<br/>on Kafka Connect"]
        DuckDB["DuckDB<br/>SQL queries"]
        Charts["Freshness charts"]
    end

    subgraph CC["Runs in Confluent Cloud"]
        Topics["Kafka topics<br/>one per table, compacted"]
        SR["Schema Registry<br/>Avro schemas"]
        TF["Tableflow"]
        Iceberg[("Iceberg tables<br/>managed storage")]
        Metrics["Metrics API"]
    end

    subgraph Legend["Legend"]
        direction LR
        L1["Existing"]:::existing
        L2["Introduced"]:::introduced
    end

    App -- "reads and writes" --> MySQL
    MySQL -- "binlog" --> DBZ
    DBZ -- "change events" --> Topics
    DBZ -. "registers schemas" .-> SR
    Topics --> TF
    SR -. "schemas" .-> TF
    TF -- "commits" --> Iceberg
    DuckDB -- "SQL through the Iceberg REST catalog" --> Iceberg
    TF -- "freshness metrics" --> Metrics
    Metrics -- "polled every minute" --> Charts

    classDef existing fill:#e5e7eb,stroke:#6b7280,stroke-width:2px,color:#111827
    classDef introduced fill:#bbf7d0,stroke:#15803d,stroke-width:2px,color:#052e16

    class App,MySQL existing
    class DBZ,DuckDB,Charts,Topics,SR,TF,Iceberg,Metrics introduced
```

| Component | What it adds |
|---|---|
| **Debezium** (on Kafka Connect) | Reads MySQL's binary log and emits one change event per committed row change. After an initial snapshot of the existing rows it does not query the tables, so the clinic's workload is not touched. |
| **Kafka topics** | One topic per table. They are compacted, so each keeps the latest record for every primary key. Tableflow needs this, and a primary key on every table, to read Debezium's output. |
| **Schema Registry** | Holds the Avro schema of each topic. Debezium registers it with a topic's first record, and Tableflow uses it to create the Iceberg table. |
| **Tableflow** | Materialises each topic as an Iceberg table and keeps it up to date, with no pipeline code to write or run. Its native Debezium support is in Early Access. |
| **Iceberg tables** | The analytical state itself: `practices`, `patients`, `appointments` and `visits` in an open, columnar table format, in Confluent-managed storage. |
| **DuckDB** | Runs the business's SQL on the Iceberg tables, on the PIMS DuckDB page, with the tables attached through Tableflow's Iceberg REST catalog. |
| **Metrics API and freshness charts** | Tableflow reports how fresh each table is. PIMS charts those metrics, so you can see how far the analytical state is behind the clinic. |

The only change on the existing side is that MySQL runs with row-based binary
logging and GTIDs on, and has a user with replication privileges for Debezium.
The clinic application is not changed.
