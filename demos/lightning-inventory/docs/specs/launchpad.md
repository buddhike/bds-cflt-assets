# Lightning inventory as a Launchpad demo

Status: **built, not yet run in the cloud.**

* Terraform owns the Lightning Table and everything else. There is no shutdown hook (owner's decision, 2026-11-27).
* Everything below about Confluent Cloud Lightning Tables was read from Confluent's documentation on 2026-11-27 (sources in "Verified facts").
* What the documentation does not say is listed under "Not documented". The demo does not assume an answer to it.

The demo is a [Launchpad](../../../launchpad/README.md) demo. Launchpad runs `tf/`, which creates the Confluent Cloud resources and deploys the app into ECS behind CloudFront.

## Purpose and scenario

Demonstrate the query capabilities and performance of Confluent Cloud Lightning Tables.

A retailer streams real-time inventory positions to a Kafka topic. A record has `sku`, `location_id` and `quantity` (the latest quantity at that location).

The API they build on the Lightning Table answers two questions. The demo measures each:

1. **By SKU** (`by_sku`): the inventory of all locations for one `sku`.
2. **By locations** (`by_locations`): the inventory of one SKU at a given set of 1 to 50 `location_id`s. See "Interpretation of the second scenario".
3. **By key** (`by_key`): a primary key look-up, the one position (`quantity`) of one `sku` at one `location_id`. At most one row.

## Verified facts about Lightning Tables

Facts verified from Confluent's documentation pages under `https://docs.confluent.io/cloud/current/`, read 2026-11-27, and from AWS docs. The table gives each fact and its source.

| Fact | Source |
|---|---|
| A Lightning Table materialises a topic for low-latency SQL queries. It is updated within 100 ms of data arriving in the topic. Enabling it takes several minutes. | `lightning-tables/overview.html`, `lightning-tables/manage.html` |
| Available on Basic, Standard, Enterprise and Dedicated clusters, **AWS only**, in some regions. Per the region tables (`clusters/regions.html`): us-east-1, us-east-2, us-west-2, ap-northeast-1, ap-northeast-2, ap-southeast-2, ap-south-1, ap-southeast-1, eu-central-1, eu-west-1, eu-west-2. `tf/` rejects any other `aws_region` in a precondition. | `lightning-tables/limitations.html`, `clusters/regions.html` |
| The topic needs a registered schema (Avro, Protobuf or JSON Schema). | `lightning-tables/limitations.html` |
| **Modes**: append (default) or **upsert**, chosen automatically from the topic's `cleanup.policy`. With `compact` the table keeps the latest record per Kafka record key, which is the primary key. The key may be raw bytes or schema-based. A record with a null value deletes the key. | `lightning-tables/limitations.html` |
| **Enable (REST)** (documented; the app does **not** call it, Terraform does it): `POST https://api.confluent.cloud/rtce/v1/rtce-topics`. Auth: HTTP Basic with a Cloud or Global API key. Body: `{"spec":{"cloud":"AWS","region":..,"topic_name":..,"environment":{"id":..},"kafka_cluster":{"id":..},"description":..}}`. Answers **202** (being created) or **409** if it is already there. `topic_name` must match `^[a-zA-Z][a-zA-Z0-9_]*$` (no hyphen). | `lightning-tables/manage.html`, API reference `ccloud/create-rtce-v-1-rtce-topic/` |
| **Read**: the app reads the **list**, `GET /rtce/v1/rtce-topics?environment=<env>&spec.kafka_cluster=<lkc>`. It picks its topic from `data[]` by `spec.topic_name`. Answer: 200 with `data[].status.phase` in PENDING, PROVISIONING, ACTIVE, DELETING, FAILED, UNAVAILABLE (and `status.error_message`). A topic that is not in the list has no table. The by-name `GET /rtce/v1/rtce-topics/{topic_name}` is documented, and answered 403 for the status account's key on a live account while the list worked. A table is queryable only when ACTIVE. Paging: a `metadata.next` URL is followed (same host only, at most 10 pages). That field is the usual Confluent list shape, not verified for this API. | live account (list), API reference `ccloud/list-rtce-v-1-rtce-topics/`, `lightning-tables/manage.html` |
| **Disable (REST)** (documented; not called by the app): `DELETE /rtce/v1/rtce-topics/{topic_name}?environment=<env>&spec.kafka_cluster=<lkc>`. Answers **204** (being deleted), or 404 when there is none. | API reference `ccloud/delete-rtce-v-1-rtce-topic/` |
| **Terraform enables and disables the table**: `resource "confluent_rtce_topic"`. Arguments: `cloud` ("AWS"), `region`, `topic_name`, `description`, `environment { id }`, `kafka_cluster { id }`, plus a `timeouts { create, delete }` block. All arguments are required in provider 2.96.0, where `description` is required although the manage page calls it optional (schema of the provider binary). It exports `api_version`, `kind`, `resource_name`. It has no `credentials` block: it uses the provider's own Cloud API key. To disable, remove the resource and apply. The provider docs mark it General Availability. | `lightning-tables/manage.html` ("Terraform" under enable and disable), provider docs `docs/resources/confluent_rtce_topic.md`, `terraform providers schema` of 2.96.0 |
| **Who may manage a table** (enable, disable, edit the description): `OrganizationAdmin`, `EnvironmentAdmin`, `CloudClusterAdmin`, or `ResourceOwner` on the topic. The page says: "A Cloud API key or Global API key for Terraform access." Here Terraform runs with the launching user's Cloud API key (Launchpad's `confluent_cloud_api_key`). | `lightning-tables/access-control.html`, `lightning-tables/manage.html` (Prerequisites) |
| **Who may query**: `OrganizationAdmin`, `EnvironmentAdmin`, `CloudClusterAdmin` or `DeveloperRead` (cluster or topic scope). For MCP the table lists DeveloperRead on the cluster or the topic as "Query data". The OAuth path names DeveloperRead on the Kafka cluster and on the Schema Registry cluster. | `lightning-tables/access-control.html` |
| **Query (REST)**: `POST https://sql.<region>.aws.confluent.cloud/query/v1`. Auth: HTTP Basic with a **Global API key**. Body: `{"catalog_name":"<env id>","database_name":"<lkc id>","query":"<SQL>","options":{"max_result_rows":N,"result_format":"JSON"}}`. The table is named by the topic name (backticks when it has non-alphanumerics). **200** returns the result inline (`result.data` is an array of rows of strings). **202** means the server decided the result is large or slow: poll it (`/query/v1/jobs/.../status`) and download it from a presigned URL. The client cannot choose which. 404 = table not available yet. 429 = rate limit. | `lightning-tables/query/api.html` |
| **SQL** supported: key lookups, `=`, `!=`, comparisons, `IN`, `NOT IN`, `IS NULL`, `LIKE`, `BETWEEN`, `AND`/`OR`, column selection, `ORDER BY`, `LIMIT`. Not supported: aggregates, `GROUP BY`, joins, subqueries. | `lightning-tables/query/sql-reference.html` |
| **Auth for queries**: a Global API key owned by a principal with `DeveloperRead` on the topic and on the Schema Registry cluster. The page says a Global API key works on all supported cluster types "including Basic and Standard". The general Global API key page says Global keys do not support Basic and Standard Kafka clusters. That statement concerns the Kafka data plane. This demo uses the Kafka key, not the Global key, for Kafka. | `lightning-tables/access-control.html`, `security/.../api-keys/overview.html` |
| **Global API key from Terraform**: `confluent_api_key` with `managed_resource { id = "global", api_version = "global/v1", kind = "Global" }`. A service account owns it (two per account at most). | provider docs `docs/resources/confluent_api_key.md`, CHANGELOG |
| **Rate limit**: queries share a limit with the Real-Time Context Engine MCP tools. Over it, the endpoint answers 429. The value is not published. Job-status requests are exempt. No row limit through the API; a result has a maximum size. | `lightning-tables/query/api.html` |
| **Confluent-published metrics** exist, through the Metrics API: `POST https://api.telemetry.confluent.cloud/v2/metrics/cloud/query`. Auth: Cloud API key of a service account with `MetricsViewer`, bindable at organisation, environment or cluster scope. Metrics: `io.confluent.rtce/compute_utilization/ccu_minutes` and `.../dp_scanned_bytes` (counters), and `io.confluent.rtce/storage_utilization/storage_bytes` (gauge). They are per cluster, groupable by `metric.topic`. They report **usage (compute, bytes scanned, storage), not query latency.** | `lightning-tables/monitor.html`, `security/access-control/rbac/predefined-rbac-roles.html` |
| **CloudWatch**: `PutMetricData` takes `Values` and `Counts` (up to 150 values per metric per call) and supports percentile statistics on them. `StorageResolution = 1` makes a high-resolution metric, readable with a period of 1, 5, 10, 30 or a multiple of 60 s, **retained at sub-minute periods for 3 hours**. A request carries at most 1000 metrics and 1 MB. `GetMetricData` takes up to 500 queries and 100,800 data points. | AWS docs: `API_PutMetricData`, `API_GetMetricData`, "Metrics concepts" |

### Not documented (no assumption is made)

1. **How a key schema's fields appear as columns**, and whether `WHERE sku = ...` on a key field or a value field uses an index or scans.
   * The docs list "key lookups" without saying how a composite or raw key is addressed.
   * The demo therefore keeps `sku`, `location_id` and `quantity` as ordinary **value** columns, and uses a **raw string key** (`<sku>|<location_id>`). Queries filter on the value columns.
   * Whether the by-SKU query is index-accelerated is exactly what the latency graph will show.
   * If Confluent documents a way to address a composite key (or a secondary index), change the query text in `internal/lightning/queries.go`, the one place for it.
2. **Whether enabling a table backfills records already in the topic.** The UI therefore only allows loading the catalogue when the table is ACTIVE.
3. **The numeric rate limit**, the **maximum SQL length** and the size of an `IN` list.
   * **Found against a live table: an `IN` list of about 500 locations, and 28 lists of 20 joined with `OR`, were both refused with 400 `QE_UNSUPPORTED_SUBQUERY` ("Subquery expressions are not supported").**
   * **Found by the owner: Calcite rewrites an `IN` list of 20 values into a subquery. A list of 19 is not rewritten, and longer sets work as lists of at most 19 joined with `OR`. So `by_locations` splits its locations into `IN` lists of at most 19 joined with `OR` (`inListMax` in `queries.go`).**
   * Errors are counted per scenario, so a limit shows as an error rate.
4. How long enabling and deleting take (documented only as "several minutes").
5. **Whether the provider waits for the table to be ACTIVE** before `terraform apply` returns.
   * The resource has create and delete timeouts, which suggests it waits, but nothing says so.
   * The control task reads the phase and the UI gates the loads on ACTIVE either way.
6. **Which role reads a table's status** (the list `GET /rtce/v1/rtce-topics`; the by-name read is refused). The documents list the roles that manage and that query, not that view.
   * **Found against a live account: `CloudClusterAdmin` on the cluster, with the list call.**
   * `DeveloperRead` on the topic and on every topic of the cluster answered 403 (with a Cloud key, then a Global key).
   * The control task reads it with a **Global** key of a separate `status` service account that has `CloudClusterAdmin` on the cluster.
   * If the read answers 403, the UI shows the error and never opens the gate.
   * See the first-launch checklist.
7. **Whether the topic can be deleted the moment the table's delete returns.** Terraform destroys the table first (the workers wait on it, it waits on the topic), then a `time_sleep` of 60 s, then the topic.
8. Cost: only "usage-based billing" (compute, scanned bytes, storage). Scanned bytes grow with query rate and with how many rows a query scans.

## Decision on who enables the table

**Terraform enables it** (`confluent_rtce_topic`). The owner decided this on 2026-11-27. It supersedes the earlier decision that the app enables the table and a `launchpad_shutdown` hook disables it. Consequences:

* `terraform destroy` removes the table in order, and `terraform plan` shows it.
* Per the demo-builder skill (section 5), a demo whose Terraform owns everything has **no hook**: no `launchpad_shutdown` output, no `POST /shutdown`.
* The app never writes to Confluent's control plane.
  * The control task only **reads** the table's status (`GET`).
  * It shows the phase and gates the loads on ACTIVE, because Terraform may return before ACTIVE (not documented).
* The table is created with the provider's own credentials (the launching user's Cloud API key).
  * The app has no call that enables, disables or edits a table.
  * It holds no administrator role but the status account's `CloudClusterAdmin`.
  * That role is one of those that may manage a table, so the status key could do it. Only the code refrains.
  * `contract_test.go` keeps the client GET-only (see "Confluent permissions").
* `contract_test.go` requires `confluent_rtce_topic` in `tf/`. It fails on a `launchpad_shutdown` output, a `/shutdown` route, or an Enable or Disable in `internal/lightning`.
* **Order.**
  * Create: schema, topic, table, then the worker services. They wait for the table (Terraform may or may not wait for ACTIVE).
  * Destroy, the exact reverse:
    1. Worker services stop (no load while the table goes).
    2. The table.
    3. A 60 s pause (`time_sleep.topic_settle`). A topic that still backs a table may refuse to be deleted, and nothing documents whether the table's delete has finished when the provider returns.
    4. The topic.
    5. The schema.
    6. The service accounts' keys and roles.
  * The control service has no dependency on the table. It stays up and shows DELETING.
* **Nothing the app creates blocks `terraform destroy`.**
  * The app's only side effects are records in the topic (deleted with it), CloudWatch metric data (a namespace, not a resource, so nothing to delete), log lines (in a log group Terraform owns) and in-memory state.
  * It creates no Confluent, AWS or other resource.
  * Teardown therefore needs no human and no call to the app. It works when the app is already gone.

## What runs where

```
Browser ─HTTPS─► CloudFront ─VPC origin─► internal ALB :80 ─► ECS service "control" (1 task, :8080)
                                                              UI, control API, access gate
                                                              reads the table's status, CloudWatch + Metrics API (read-only)
                                                                ▲  poll /internal/heartbeat (worker token, via the ALB)
                              ┌─────────────────────────────────┴───────────────┐
        ECS service "producer" (1..N tasks)                         ECS service "query" (1..N tasks)
        live events + catalogue seeding                             by_sku, by_locations and by_key load
        ── produce (Avro value, raw key) ─► topic                   ── POST /query/v1 ─► Lightning Table
                                                                    ── PutMetricData (1 s, Values/Counts) ─► CloudWatch
Confluent Cloud: environment, Standard cluster (AWS), topic `inventory_positions` (6 partitions, compact), Avro schema,
                 Lightning Table (confluent_rtce_topic, made and removed by Terraform)
```

One image, one binary. `LIGHTNING_ROLE` is `control`, `producer` or `query`.

### Control

* Control is its own service, not part of a worker. Scaling workers therefore never restarts the UI, and one place holds the rates.
* It holds state in memory. A replaced task starts from the defaults: loads stopped, default rates, catalogue not loaded.
* Workers reach control through the internal ALB (security group rule from the worker group only).
* The `/internal/` paths refuse a request that came through CloudFront.

### Workers poll the control

* Workers poll once a second: `POST /internal/heartbeat` with the worker token.
  * A worker sends its counters.
  * It gets back whether to run, and its **share** of the rate.
* Control counts the workers that polled in the last 5 s and tells each `total / workers`.
* A worker that vanishes is dropped from the count after 5 s. A new one joins the next second.
* So the total stays what the operator set while autoscaling adds or removes tasks.

**The cap and membership changes:**

* A worker that control cannot reach stops on its own after **3 s** (`StaleAfter`). A poll gives up after **1 s** (`PollTimeout`).
* Control last heard the worker at some moment T. The worker's last good poll is at most `PollTimeout` after T.
* So the worker stops by T + 4 s, strictly before control stops counting it (T + 5 s, `aliveFor`) and hands its share to the others.
* A cut-off worker never adds to the total (a test models this).
* In the other direction, for up to about **a second** after a task joins or leaves, the total can be above the set rate. The new task is counted at once. The others learn their smaller share at their next poll.
* The per-task bounds (200 events/s, 1000 queries/s, 512 in flight) hold at all times.
* A rate under 1 per second per task works (for example 1 event/s over 2 producers, 0.5 each). The pacer's credit allows one call more than a second of rate.
* The counts of a heartbeat that did not get through ride on the next one, for up to 30 s.
* **Rare double count:** control may receive a heartbeat whose reply times out on the worker's side. Control counts it, and the worker sends it again with the next one. Those counts (a second of events or queries in the UI's rates) appear twice.
* The CloudWatch latency data is not affected, because it does not go through the heartbeat.

### Scaling

* Each worker service has ECS service auto scaling on average CPU: target 60 %, min 1, max `producer_max_tasks` 4 and `query_max_tasks` 8.
* The rate is split between tasks as above.
* Max rates (200 events/s, 1000 queries/s) fit one task. Scaling is there for higher bounds and for slow responses (a query in flight for 300 ms at 1000/s means 300 requests in flight).
* The operator cannot set the task count from the UI: the app has no ECS permissions.
* Change `*_min_tasks` or the bounds in Terraform to pin a count.

## The data

* **Topic** `inventory_positions`:
  * Avro value. Terraform registers the schema **before** the topic.
  * **6 partitions**.
  * `cleanup.policy=compact`, so the table runs in upsert mode and keeps the latest quantity per key.
* **Key** is the string `<sku>|<location_id>`, for example `SKU-0000042|LOC-0007` (raw bytes, no schema).
  * One key per pair.
  * The producer's default murmur2 partitioner therefore always puts a pair in the same partition.
* **Value** schema `lightning.inventory.InventoryPosition`: `sku` string, `location_id` string, `quantity` int, all required.
  * Defined in `tf/inventory-value.avsc`, checked against the Go schema by `contract_test.go`.
  * Wire format: magic byte 0, the 4-byte schema id Terraform passes in `LIGHTNING_VALUE_SCHEMA_ID`, Avro binary.
* **Catalogue**: 1,000,000 SKUs (`SKU-0000000`..`SKU-0999999`) and 2,000 locations (`LOC-0000`..`LOC-1999`).
  * Dense would be 2 billion pairs, which is neither loadable nor useful.
  * So each SKU is **stocked at 1..(2n-1) locations (mean `locations_per_sku`, default 10, so about 10 million pairs)**, chosen by a fixed hash.
  * **Deviation from the brief ("pre-generate and bake into the image")**: a deterministic function (`internal/catalog`) generates the catalogue. It is not stored.
  * Benefits of the function:
    * It is the same on every task.
    * It costs 0 bytes in the image (a stored pair list would be about 20 MB at 2 bytes per location, plus an index).
    * It needs no load step at start.
    * Any worker can answer "which locations does SKU N stock" without a lookup.
  * A test pins its first values so a change is noticed.
* **Loading** (the "Load catalogue" button, allowed when the table is ACTIVE):
  * The 10 million records are produced once, in 64 shards that control leases to producer tasks.
  * The rate is fixed server-side at 25,000 records/s in total (bound 50,000), so about 7 minutes.
  * This is the one place the producer exceeds 200 events/s. The 200 events/s bound applies to the live stream the operator sets. The load is fixed in code, one-shot, and the browser cannot change it.
  * Reloading is harmless (upsert) but repeats the cost.
* **Live events**: each picks a random catalogue pair and a new quantity (0..500).
* **Queries** draw from the catalogue, so a key exists once the catalogue is loaded.
  * A fixed fraction uses a SKU that is not in the catalogue (`SKU-1000000` and above), to measure misses.
  * The fraction is `LIGHTNING_MISS_RATIO`: default 0.02, at most 0.2. It is a Terraform variable, not the browser's.

### Interpretation of the second scenario

* The brief says "a given set of locations (1 or more)", up to 2000. The demo caps a query at 50 locations, to keep the queries short; an earlier run saw many by_locations queries time out.
* Read literally (every SKU at those locations), one location holds about 5,000 rows and all 2000 locations of the catalogue the whole 10-million-row table. The API would return that only as an asynchronous download.
* So `by_locations` is **one SKU at a set of 1..50 locations** (size uniform): `WHERE sku = '…' AND (location_id IN (…) OR location_id IN (…))`, with at most 19 values in a list (see item 3 of "Not documented").
* This reads as an inventory check ("how much of this item do these stores have").
* If the owner wants the literal reading, change `internal/lightning/queries.go`. Expect 202 responses, which the client counts as errors (it does not poll them).

## Queries and what is measured

```sql
-- by_sku
SELECT sku, location_id, quantity FROM `inventory_positions` WHERE sku = 'SKU-0000042'
-- by_key (a position of the catalogue; a few percent use a SKU that does not exist)
SELECT * FROM `inventory_positions` WHERE key = x'534b552d303030303034327c4c4f432d30303037'
-- by_locations (k uniform in 1..50, distinct locations)
SELECT sku, location_id, quantity FROM `inventory_positions` WHERE sku = 'SKU-0000042' AND (location_id IN ('LOC-0007', … up to 19 values) OR location_id IN (…))
```

### Latency

* **Latency is client-side.** It runs from the moment the query worker starts the HTTP request to the moment the whole response body has been read. The task runs in the same AWS region as the cluster.
* Only HTTP 200 responses count as latency samples.
* These count as `Errors`: 429, other 4xx/5xx, network errors, and 202 (asynchronous result, not followed).
* A query the worker could not start because its in-flight cap (512 per task) was full counts as `Dropped`.
* Pacing is open-loop, so a slow table does not slow the load down.

### Published to CloudWatch

Each query task publishes every second:

| Item | Value |
|---|---|
| Namespace | `LightningInventory/<demo name>` (one per deployment) |
| Dimension | `Scenario` = `by_sku`, `by_locations` or `by_key` |
| `Latency` (Milliseconds) | `Values`/`Counts`, latencies rounded to a 5 % log scale (so at most 150 distinct values), `StorageResolution = 1` |
| `Errors`, `Dropped` (Count) | Published when non-zero |

* **Deviation from the brief**: it asked to capture p50, p95 and p99 as the metric.
* Publishing the latency *distribution* lets CloudWatch compute p50, p95 and p99 over the samples of **all tasks together** for each 1 s period.
* Averaging per-task percentiles cannot do this correctly once the service scales.
* The UI asks CloudWatch for `p50`, `p95`, `p99` and `SampleCount` at `Period = 1`.
* The 5 % rounding is the resolution of the percentiles.

### Charts and Confluent's metrics

* **The UI charts** come from `GetMetricData` through the control service. The browser never talks to AWS.
  * Ranges: last 5, 15 or 60 minutes at 1 s.
  * CloudWatch keeps 1 s data for 3 hours, and shows a sample a few seconds after it happened.
* **Confluent's own metrics** (compute CCU minutes, bytes scanned, storage bytes for this table):
  * Fetched from the Metrics API once a minute at 1-minute granularity.
  * Shown **separately** in a "Reported by Confluent" panel.
  * The tiles show the sum over the last hour. The charts plot each 1-minute value, not the sum, so they follow the workload instead of ramping up over an hour.
  * They are usage, not latency, and arrive minutes late.

## Setup, in order

1. Terraform creates the environment (with Schema Registry) and the Standard cluster.
   * Then six service accounts (provisioner, producer, query, status, control, console) with their role bindings.
   * Then their keys:
     * The provisioner's Kafka and Schema Registry keys (Terraform only).
     * The producers' Kafka key.
     * The query tasks' **Global** key.
     * The control task's **Global** key (status account, the table's status) and **Cloud** key (control account, the Metrics API).
     * The control task's console keys: a **Kafka** key and a **Global** key of the console account (the read-after-write panel).
   * A 30 s wait for the provisioner's keys to take effect.
2. The value schema, then the topic (6 partitions, compact), both with the provisioner's keys.
3. The role bindings scoped to the topic and the other keys, then a 30 s wait for those keys.
4. **The Lightning Table** (`confluent_rtce_topic`, create timeout 30 min).
5. AWS: network, load balancer, CloudFront, secrets, IAM, log group, ECS cluster.
   * The control service (waits for `/healthz`) can start as soon as the keys are usable.
   * The producer and query services wait for the table.
6. The control task polls the table's phase (every 5 s until ACTIVE, then every 30 s) and shows it.
   * The operator waits for ACTIVE (a few minutes, unless Terraform already waited).
   * The operator clicks **Load catalogue**, then starts the events and the queries.

## Teardown (no hook)

* Launchpad runs `terraform destroy`: the workers, the table, a 60 s pause, the topic and the rest, in the order above ("Decision on who enables the table").
* There is no `launchpad_shutdown` output, so Launchpad does not call the app.
* The control task handles SIGTERM (ECS's stop) by ending its status polling and giving in-flight requests 10 s to finish.
* Nothing needs undoing.

## Environment contract

* `contract_test.go` checks `tf/ecs.tf` against `internal/config` for each role.
* Secrets come from Secrets Manager (one secret `<name>/config`). Each role gets only its own.
* The provisioner's keys, which Terraform uses to create the topic and the schema, are not in it.
* What shrank with the hook gone:
  * Control lost the Global key.
  * The access token is held by control only and is used only by the access gate. It no longer authenticates a teardown call.
  * The worker token is unchanged (workers still poll control).

Variables per role (x = set, opt = optional):

| Variable | control | producer | query | Notes |
|---|:-:|:-:|:-:|---|
| `LIGHTNING_ROLE` | x | x | x | `control`, `producer`, `query` |
| `LIGHTNING_AWS_REGION` | x | x | x | Cluster and AWS region |
| `LIGHTNING_DEMO_NAME` | x | x | x | Resource name suffix, page header |
| `LIGHTNING_LISTEN` | opt | | | Default `:8080` |
| `LIGHTNING_ENVIRONMENT_ID`, `LIGHTNING_KAFKA_CLUSTER_ID` | x | | x | `catalog_name`, `database_name`; the table's scope |
| `LIGHTNING_TOPIC` | x | x | x | `inventory_positions` |
| `LIGHTNING_KAFKA_BOOTSTRAP` | x | x | | Control writes the console's single positions |
| `LIGHTNING_VALUE_SCHEMA_ID` | x | x | | Avro wire format; control encodes the console's writes with the schema Terraform registered |
| `LIGHTNING_LOCATIONS_PER_SKU` | x | x | x | Catalogue density; same value for all three. Control checks that a position is in the catalogue |
| `LIGHTNING_MISS_RATIO` | | | x | |
| `LIGHTNING_METRICS_NAMESPACE` | x | | x | CloudWatch namespace |
| `LIGHTNING_CONTROL_URL` | | x | x | `http://<internal ALB>` |
| `LIGHTNING_ACCESS_TOKEN` (secret) | x | | | Opens the UI. Used for nothing else (there is no hook) |
| `LIGHTNING_WORKER_TOKEN` (secret) | x | x | x | `/internal/*` only |
| `LIGHTNING_KAFKA_API_KEY`, `LIGHTNING_KAFKA_API_SECRET` (secret) | | x | | Kafka cluster key |
| `LIGHTNING_GLOBAL_API_KEY`, `LIGHTNING_GLOBAL_API_SECRET` (secret) | | | x | Queries. Global key of the query service account (`DeveloperRead`) |
| `LIGHTNING_STATUS_API_KEY`, `LIGHTNING_STATUS_API_SECRET` (secret) | x | | | The table's status. Global key of the status service account (`CloudClusterAdmin` on the cluster): the app only GETs |
| `LIGHTNING_CLOUD_API_KEY`, `LIGHTNING_CLOUD_API_SECRET` (secret) | x | | | Metrics API. Cloud key of the control service account (`MetricsViewer`): read-only |
| `LIGHTNING_CONSOLE_KAFKA_API_KEY`, `LIGHTNING_CONSOLE_KAFKA_API_SECRET` (secret) | x | | | The console's writes (Sell, Stock). Kafka cluster key of the console service account (`DeveloperWrite` on the topic) |
| `LIGHTNING_CONSOLE_GLOBAL_API_KEY`, `LIGHTNING_CONSOLE_GLOBAL_API_SECRET` (secret) | x | | | The console's look-ups (Query, and the read of Sell and Stock). Global key of the console service account (`DeveloperRead` on the topic and Schema Registry) |

Bounds that are code, not configuration (the cluster is billed):

| Bound | Value |
|---|---|
| Events | 1..200 per second (default 10) |
| Queries | 1..1000 per second (default 1) |
| Seed rate | 25,000 per second |
| Locations per query | 1..50 (`IN` lists of at most 19) |
| Queries in flight | 512 per task |

The browser sets only the two rates, and whether each load runs.

## Access

As in the demo-builder skill:

* The per-launch token in `launchpad_url` (sensitive).
* A `Secure; HttpOnly` cookie.
* 401 for everything but `/healthz`.
* Header `X-LIGHTNING` on state changes.
* `/internal/*` with the worker token, and never via CloudFront.
* There is no `/shutdown`.

JSON bodies:

* They refuse unknown fields and trailing data.
* Exception: `/internal/heartbeat` ignores unknown fields, so a worker of a newer version can run beside an older control during a rolling deploy. Its counts are bounded either way.

## AWS permissions of the tasks (a deliberate exception)

The skill says the app gets no AWS permissions unless it truly needs them. Two roles do, and need exactly this:

| Task role | Permission | Why |
|---|---|---|
| query | `cloudwatch:PutMetricData` on `*` with condition `StringEquals cloudwatch:namespace = LightningInventory/<name>` | Publish the latency distribution. `PutMetricData` has no resource-level scoping; the namespace condition is the restriction |
| control | `cloudwatch:GetMetricData` on `*` | Read the charts. `GetMetricData` supports no resource or namespace condition |
| producer | none | |

The execution role (image pull, secrets) is separate and unchanged from the other demos.

## Confluent permissions (six service accounts)

No task holds an administrator role except the status account's `CloudClusterAdmin` (see "Accepted risks"). Terraform's own provider credentials (the launching user's Cloud API key) create the table.

Service accounts, their roles and keys:

| Service account | Role bindings | Keys | Held by |
|---|---|---|---|
| provisioner | `EnvironmentAdmin` on the demo's environment | Kafka (cluster-scoped), Schema Registry | **Terraform only**: used to create the topic and the schema. Not in Secrets Manager, not in any task |
| producer | `DeveloperWrite` on the topic | Kafka (cluster-scoped) | producer tasks |
| query | `DeveloperRead` on the topic, `DeveloperRead` on Schema Registry subjects (the registry holds this demo's one schema) | Global | query tasks |
| status | `CloudClusterAdmin` on the cluster | Global | control task (the table's status) |
| control | `MetricsViewer` on the cluster | Cloud | control task (the Metrics API) |
| console | `DeveloperWrite` on the topic; `DeveloperRead` on the topic; `DeveloperRead` on Schema Registry subjects | Kafka (cluster-scoped), Global | control task only (the read-after-write panel: Query, Sell, Stock) |

`tf/tests` and `contract_test.go` check the split:

* A single `EnvironmentAdmin`, on the provisioner, and a single `CloudClusterAdmin`, on the status account.
* Each key owned by its role's account, and each account's keys reaching one role only (the chain from the environment variable to the owning account is checked).
* The console's three bindings are the producers' write role and the query tasks' two read roles, on the topic and Schema Registry only.
* The provisioner's keys referenced nowhere but Terraform.

### Accepted risks

* **Provisioner `EnvironmentAdmin` is broad.**
  * It could be narrowed to `CloudClusterAdmin` on the cluster plus `ResourceOwner` on the value subject. This has not been tried against a live account.
  * Keeping the broad role avoids a launch failing on an untested role. Only Terraform uses the account's keys.
  * Its keys are in Terraform state like every other key. The state lives in Launchpad's backend.
  * The account is confined to this demo's environment, which holds nothing else, and is deleted with it.
* **Status account holds `CloudClusterAdmin` on the cluster, an administrator role.**
  * Why: reading a table's status answered 403 with every narrower role tried (item 6 of "Not documented"). The owner decided this after testing against a live account.
  * Its key is a Global key, which the Lightning Tables pages accept for managing and querying tables.
  * Whether it can reach other management APIs is not documented, so treat it as an administrator's key.
  * The app only ever GETs the status. A holder of the key could also manage the table and query it.
  * The control task is the only task given the key (injected from Secrets Manager into control's task definition only).
  * The one shared secret and the shared execution role can still read it, as they can every other key.
  * It is a separate account so the control account's Cloud key keeps only `MetricsViewer`. The cluster holds only this demo's topic.
  * `ResourceOwner` on the topic, the narrowest documented management role, was suggested but is not known to work.
* The query account reads every subject of the registry.

## Launchpad contract

* Needs `aws_region`, `launchpad_tags`, both Confluent variables and `launchpad_url`.
* There is no `launchpad_shutdown`: Terraform owns everything.
* Image: `ghcr.io/<owner>/lightning-inventory`, tagged with `launchpad_ref`. The same image runs all three roles.
* Build: `.github/workflows/lightning-inventory-image.yml`.
* Tags in `demo.json`: `Apache Kafka`, `Lightning Tables` (both in the skill's tag vocabulary).
* `libs/design/sync.sh` lists this demo.
* No request to `launchpad-dev` is open.

## Known limits

* State is in memory. Replacing the control task resets the rates, stops the loads and forgets that the catalogue was loaded. The table keeps the data.
* The control task reads the table's status with a key whose role for that call is not documented (item 6 above).
  * If the read is refused, the UI shows the error and the loads stay blocked.
  * Backoff for the status read, in this order:

    | Outcome | Backoff |
    |---|---|
    | 401, 403 or other 4xx | From 10 s, doubling, to 60 s. Right after an apply a new key or role may not have taken effect yet. |
    | Other errors | To 5 minutes. |
    | 429 | Straight to 5 minutes. |

  * The usage numbers back off the same way (1 min, to 10 min; 5 min after a 429).
* A CloudWatch outage keeps the last 120 seconds per scenario for a retry and drops older ones. A publish that timed out after reaching CloudWatch is counted twice when retried.
* One CloudWatch read serves every open page for 5 s (`/api/latency`). A range with more than 20 result pages is cut at the oldest data and flagged (`truncated`).
* A failed CloudWatch read for the charts is remembered for 3 s, so a throttled CloudWatch is not asked again by every open page.
* The live events still buffered when a producer task is told to stop are flushed for up to 5 s, not dropped.
* A 202 (asynchronous) query result is counted as an error and not followed.
* CloudWatch percentiles are exact over the rounded 5 % latency buckets. A sample appears in CloudWatch a few seconds late.
* Scaling is CPU-driven and has a floor of one task per worker service.
* Not verified against a live Confluent Cloud: everything in "Not documented", the Global key on a Standard cluster, and the real table behaviour. They are the first things to check on a first launch (below).
* **Catalogue load epochs.** Each click of **Load catalogue** starts a load with a new epoch (control's counter, in the plan and in every producer report).
  * Control's counter starts at its start time in seconds, so a restarted control never announces an epoch an earlier one used.
  * A producer follows any different non-zero epoch (0 means no load).
  * A producer that sees a new epoch forgets the shards it finished and its error count. A second load really produces the records again, and nothing of the old load is reported under the new epoch.
  * Control ignores a report that belongs to another epoch.
  * **Records** in the UI is the sum of the records of the shards control has accepted as done from their owner. Each shard is counted once, when it first becomes done.
  * A retried shard, a resent report (lost answer) or a shard handed to another task cannot count twice. The progress moves a shard at a time.
  * A shard's records are queued with a context that stays alive until the flush returns. A cancelled context fails the records still buffered in the Kafka client, so it is cancelled only to abandon a shard.
  * A producer stops producing for a shard the moment control's plan no longer lists it (not at the next 1 s lease check).
  * A producer keeps checking the lease during the flush (up to 30 s).
  * A flush that fails counts in the UI's error count.

## Effect of an update on a running demo

An update is `terraform apply` over the live demo. **The table is in Terraform now, so `terraform plan` shows it.**

A change that replaces the topic also replaces the table:

* `partitions`: a different `partitions_count` replaces the topic and loses its data. The table depends on the topic, so it is recreated empty. It takes minutes to be ACTIVE again.
* Anything that renames the topic.

Other changes:

| Change | Effect |
|---|---|
| `cleanup.policy` | Changes in place. |
| Table `description`, `region` or `topic_name` | Read the plan. Whether the provider updates these in place or replaces the table is not documented. |
| `.avsc` (value schema) | A new schema version, registered before the topic. Make compatible changes only. |

Moving a running demo from the earlier design (app-enabled table) to this one:

* The table already exists, so the first apply fails with 409.
* Run `terraform import confluent_rtce_topic.inventory <env>/<lkc>/inventory_positions` first.
* No demo of the earlier design has been launched.

## First launch checklist (only possible in the cloud)

1. The provider creates the table (`confluent_rtce_topic`) with the launching user's Cloud key, and whether `apply` returns before the table is ACTIVE.
2. The status account's Global key can read the table's status (the list `GET /rtce/v1/rtce-topics`) with `CloudClusterAdmin` on the cluster. A 403 here blocks the gate.
   * Confirmed on a live account for the list call, which the app now makes.
   * The by-name read does not work.
   * `DeveloperRead` on the topic or the cluster's topics gave 403.
3. Global key (query service account, `DeveloperRead` on the topic and the subjects) authenticates to `sql.<region>.aws.confluent.cloud` for a Standard cluster (the two doc pages disagree).
4. The table reaches ACTIVE and answers `by_sku` (200, rows).
5. Whether the table has the loaded data (backfill question) and how the by-sku query behaves at 10 million rows.
6. A 50-location query (3 `IN` lists joined with `OR`) is accepted, and its latency.
7. Rate at which 429 starts.
8. Teardown: `terraform destroy` finishes with no human. The table goes, then (after the 60 s pause) the topic deletes without complaint.
9. The producers' key (`DeveloperWrite` on the topic only) can produce, with the cluster-scoped key.
10. CloudWatch shows `Latency` percentiles at 1 s for two tasks together.
