# Lightning inventory as a Launchpad demo

Status: **built, not yet run in the cloud.**

* Terraform owns the Lightning Table and everything else. There is no shutdown hook (owner's decision, 2026-11-27).
* It follows Launchpad's [standards for every demo](../../../launchpad/docs/specs/001_design.md#standards-for-every-demo): signed access links that expire, a control hook that stops the simulations, one start (a second Start is ignored), nothing starts by itself, a left rail with **Console** and **Resources**, and a **Narrate** tour. Each is described below ("Access", "Control hook", "Which loads run", "Resources and console links", "The rail, Narrate and what the page says").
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

A fourth part is not a load: the **inventory console** shows read-after-write for one position. The user selects a position, queries it, sells or stocks one unit (a write to Kafka), and queries again to watch the table catch up. See "Inventory console".

## Verified facts about Lightning Tables

Facts verified from Confluent's documentation pages under `https://docs.confluent.io/cloud/current/`, read 2026-11-27, and from AWS docs. The table gives each fact and its source.

| Fact | Source |
|---|---|
| A Lightning Table materialises a topic for low-latency SQL queries. It is updated within 100 ms of data arriving in the topic. Enabling it takes several minutes. | `lightning-tables/overview.html`, `lightning-tables/manage.html` |
| Available on Basic, Standard, Enterprise and Dedicated clusters, **AWS only**, in some regions. Per the region tables (`clusters/regions.html`): us-east-1, us-east-2, us-west-2, ap-northeast-1, ap-northeast-2, ap-southeast-2, ap-south-1, ap-southeast-1, eu-central-1, eu-west-1, eu-west-2. `tf/` rejects any other `aws_region` in a precondition. | `lightning-tables/limitations.html`, `clusters/regions.html` |
| The topic needs a registered schema (Avro, Protobuf or JSON Schema). | `lightning-tables/limitations.html` |
| **Modes**: append (default) or **upsert**, chosen automatically from the topic's `cleanup.policy`. With `compact` the table keeps the latest record per Kafka record key, which is the primary key. The key may be raw bytes or schema-based. Last write wins: a later record with the same key replaces the earlier one. A record with a null value deletes the key, and a later record adds it back. | `lightning-tables/limitations.html` |
| **Enable (REST)** (documented; the app does **not** call it, Terraform does it): `POST https://api.confluent.cloud/rtce/v1/rtce-topics`. Auth: HTTP Basic with a Cloud or Global API key. Body: `{"spec":{"cloud":"AWS","region":..,"topic_name":..,"environment":{"id":..},"kafka_cluster":{"id":..},"description":..}}`. Answers **202** (being created) or **409** if it is already there. `topic_name` must match `^[a-zA-Z][a-zA-Z0-9_]*$` (no hyphen). | `lightning-tables/manage.html`, API reference `ccloud/create-rtce-v-1-rtce-topic/` |
| **Read**: the app reads the **list**, `GET /rtce/v1/rtce-topics?environment=<env>&spec.kafka_cluster=<lkc>`. It picks its topic from `data[]` by `spec.topic_name`. Answer: 200 with `data[].status.phase` in PENDING, PROVISIONING, ACTIVE, DELETING, FAILED, UNAVAILABLE (and `status.error_message`). A topic that is not in the list has no table. The by-name `GET /rtce/v1/rtce-topics/{topic_name}` is documented, and answered 403 for the status account's key on a live account while the list worked. A table is queryable only when ACTIVE. Paging: a `metadata.next` URL is followed (same host only, at most 10 pages). That field is the usual Confluent list shape, not verified for this API. | live account (list), API reference `ccloud/list-rtce-v-1-rtce-topics/`, `lightning-tables/manage.html` |
| **Disable (REST)** (documented; not called by the app): `DELETE /rtce/v1/rtce-topics/{topic_name}?environment=<env>&spec.kafka_cluster=<lkc>`. Answers **204** (being deleted), or 404 when there is none. | API reference `ccloud/delete-rtce-v-1-rtce-topic/` |
| **Terraform enables and disables the table**: `resource "confluent_rtce_topic"`. Arguments: `cloud` ("AWS"), `region`, `topic_name`, `description`, `environment { id }`, `kafka_cluster { id }`, plus a `timeouts { create, delete }` block. All arguments are required in provider 2.96.0, where `description` is required although the manage page calls it optional (schema of the provider binary). It exports `api_version`, `kind`, `resource_name`. It has no `credentials` block: it uses the provider's own Cloud API key. To disable, remove the resource and apply. The provider docs mark it General Availability. | `lightning-tables/manage.html` ("Terraform" under enable and disable), provider docs `docs/resources/confluent_rtce_topic.md`, `terraform providers schema` of 2.96.0 |
| **Who may manage a table** (enable, disable, edit the description): `OrganizationAdmin`, `EnvironmentAdmin`, `CloudClusterAdmin`, or `ResourceOwner` on the topic. The page says: "A Cloud API key or Global API key for Terraform access." Here Terraform runs with the launching user's Cloud API key (Launchpad's `confluent_cloud_api_key`). | `lightning-tables/access-control.html`, `lightning-tables/manage.html` (Prerequisites) |
| **Who may query**: `OrganizationAdmin`, `EnvironmentAdmin`, `CloudClusterAdmin` or `DeveloperRead` (cluster or topic scope). For MCP the table lists DeveloperRead on the cluster or the topic as "Query data". The OAuth path names DeveloperRead on the Kafka cluster and on the Schema Registry cluster. | `lightning-tables/access-control.html` |
| **Query (REST)**: `POST https://sql.<region>.aws.confluent.cloud/query/v1`. Auth: HTTP Basic with a **Global API key**. Body: `{"catalog_name":"<env id>","database_name":"<lkc id>","query":"<SQL>","options":{"max_result_rows":N,"result_format":"JSON"}}`. The table is named by the topic name (backticks when it has non-alphanumerics). **200** returns the result inline (shape in the next row). **202** means the server decided the result is large or slow: poll it (`/query/v1/jobs/.../status`) and download it from a presigned URL. The client cannot choose which. 404 = table not available yet. 429 = rate limit. | `lightning-tables/query/api.html` |
| **Query response shape** (JSON result format, the one the demo asks for): `{"api_version":"query/v1","kind":"Statement","result":{"result_format":"JSON","schema":{"columns":[{"name":"ORDER_ID","type":{"type":"VARCHAR","nullable":false,"length":2147483647}}, ...]},"data":[["ORD-4521","completed","128.50"]]}}`. `result.schema.columns[].name` names the columns, in the order of the values of each row. `result.data` is an array of rows, each an array of string-encoded values (under JSON "column values are strings"; `ROW`, `ARRAY` and `MAP` are nested arrays). `options.max_result_rows` limits the rows, and with no limit all rows return. The page's key look-up example is `SELECT * FROM orders_topic WHERE ORDER_ID = 'ORD-4521'`, a key with a schema, not raw bytes. | `lightning-tables/query/api.html` ("Query request", "Query response"; the page is dated Nov 16, 2026), read 2026-12-01 |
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
9. **How a raw-bytes key appears in `SELECT *`**, and whether `WHERE key = x'<hex>'` is accepted.
   * The `by_key` SQL is the owner's example, not a documented one. The documented key example filters on a column of a schema-based key.
   * The console reads `quantity` by its name in `result.schema.columns`, never by place, so the key column's presence or order does not matter.
   * An answer with no `quantity` column in its schema, or a value that is not a whole number, gives no quantity. It is a 502 that says the answer is not the documented shape. The control task's log has what was wrong.
10. **How soon the table shows a write.** The overview says the table is updated within 100 ms of data arriving in the topic. That is not a figure for a query after an acknowledgement.
    * The console states no delay. Its response says only that Kafka acknowledged the write, and that the table may still return the previous quantity.
    * The user's repeated **Query** clicks measure it.
11. **Whether `DeveloperWrite` on the topic is enough for the console's Kafka key** to produce with the default idempotent producer, as for the producers (checklist item 9).
12. **Whether a 200 for zero rows has `data` (an empty array) or leaves it out.** The docs show `data` only with rows.
    * `Lookup` reads both an empty `data` and a missing one as "no such row" (`found` false). It does not require `data`.
    * So a 200 that left `data` out cannot be told from a table with no such row. A row that is present must have the documented shape, or the look-up is an error.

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
  * The app's only side effects are records in the topic (deleted with it), CloudWatch metric data (a namespace, not a resource, so nothing to delete), log lines (in a log group Terraform owns), one item in the catalogue's DynamoDB table (a table Terraform owns, removed with the demo) and in-memory state.
  * It creates no Confluent, AWS or other resource.
  * Teardown therefore needs no human and no call to the app. It works when the app is already gone.

## What runs where

```
Browser ─HTTPS─► CloudFront ─VPC origin─► internal ALB :80 ─► ECS service "control" (1 task, :8080)
                                                              UI, control API, access gate
                                                              reads the table's status, CloudWatch + Metrics API (read-only)
                                                              console: looks one position up, writes one record (own account's keys)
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

* Control is its own service, not part of a worker. It also serves the inventory console (see that section): a look-up of one position in the table and one record to the topic per click, inside the request. Scaling workers therefore never restarts the UI, and one place holds the rates.
* It holds the rates, the loads and the workers' heartbeats in memory. A replaced task starts from the defaults: loads stopped, default rates. Which loads run is also in DynamoDB, so that a second Start is ignored (see "Which loads run"); a replaced task resets it to stopped.
* It keeps the catalogue's size and the catalogue load's progress in DynamoDB (see "Catalogue size and its saved state"). A replaced task takes them back.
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
* **Catalogue**: up to 1,000,000 SKUs (`SKU-0000000`..`SKU-0999999`) and 2,000 locations (`LOC-0000`..`LOC-1999`).
  * The operator may choose a smaller size before loading (see "Catalogue size and its saved state"). The default and the maximum are the full size.
  * Dense would be 2 billion pairs, which is neither loadable nor useful.
  * So each SKU is **stocked at 1..min(2n-1, locations) locations (mean `locations_per_sku`, default 10, so about 10 million pairs at the full size)**, chosen by a fixed hash.
  * With few locations a SKU has fewer positions than the density says. At 5 locations a SKU is stocked at 1 to 5 of them.
  * **Deviation from the brief ("pre-generate and bake into the image")**: a deterministic function (`internal/catalog`) generates the catalogue. It is not stored.
  * Benefits of the function:
    * It is the same on every task.
    * It costs 0 bytes in the image (a stored pair list would be about 20 MB at 2 bytes per location, plus an index).
    * It needs no load step at start.
    * Any worker can answer "which locations does SKU N stock" without a lookup.
  * A test pins its first values so a change is noticed. Another compares the full-size catalogue with the formula it had before sizes existed.
* **Loading** (the **Initialise** button, allowed when the table is ACTIVE, and only once):
  * Initialise is the demo's step before an admin publishes the instance in Launchpad. It is a person's click and never starts by itself. Launchpad has no init hook, so the demo owns the step.
  * `StartSeed` refuses with 409 when a load has ever started, running or finished. It reads `active` in the saved catalogue item, so a restart does not forget it, and `saveMu` makes concurrent clicks yield one load.
  * The records (about 10 million at the full size) are produced once, in 64 shards that control leases to producer tasks.
  * A catalogue with fewer than 64 SKUs has empty shards. Each loads at once, sends nothing and is reported done.
  * The rate is fixed server-side at 25,000 records/s in total (bound 50,000), so about 7 minutes.
  * This is the one place the producer exceeds 200 events/s. The 200 events/s bound applies to the live stream the operator sets. The load is fixed in code, one-shot, and the browser cannot change it.
  * There is no way to load again. Launch the demo again for another catalogue.
* **Live events**: each picks a random catalogue pair and a new quantity (0..500).
* **Queries** draw from the catalogue, so a key exists once the catalogue is loaded.
  * A fixed fraction uses a SKU that is not in the catalogue (the numbers from the catalogue's SKU count up, `SKU-1000000` and above at the full size), to measure misses.
  * The fraction is `LIGHTNING_MISS_RATIO`: default 0.02, at most 0.2. It is a Terraform variable, not the browser's.

### Interpretation of the second scenario

* The brief says "a given set of locations (1 or more)", up to 2000. The demo caps a query at 50 locations, to keep the queries short; an earlier run saw many by_locations queries time out.
* Read literally (every SKU at those locations), one location holds about 5,000 rows and all 2000 locations of the catalogue the whole 10-million-row table. The API would return that only as an asynchronous download.
* So `by_locations` is **one SKU at a set of 1..50 locations** (size uniform): `WHERE sku = '…' AND (location_id IN (…) OR location_id IN (…))`, with at most 19 values in a list (see item 3 of "Not documented").
* This reads as an inventory check ("how much of this item do these stores have").
* If the owner wants the literal reading, change `internal/lightning/queries.go`. Expect 202 responses, which the client counts as errors (it does not poll them).

## Inventory console (read-after-write)

The console shows what a streaming-fed table does after a write. It works on one position at a time, from the browser, in four steps:

| Step | What happens |
|---|---|
| **Select** | The server picks a random position the catalogue stocks (a SKU, then one of its locations). |
| **Query** | The server looks the position up in the table by primary key (`by_key` SQL) and returns the quantity and the client-side latency. |
| **Sell** | The server reads the quantity from the table, produces one record with quantity minus 1, and waits for Kafka's acknowledgement. |
| **Stock** | The same with quantity plus 1. |

The user clicks **Query** again after **Sell** or **Stock** to see the table reflect the write. That gap is the demo.

```mermaid
sequenceDiagram
    participant B as Browser
    participant C as Control task
    participant T as Lightning Table
    participant K as Kafka topic
    B->>C: POST /api/inventory/adjust (sku, location_id, action)
    C->>C: position in the catalogue? (400 if not)
    C->>T: by_key look-up (console Global key)
    T-->>C: quantity (previous)
    C->>K: produce quantity -1 or +1 (acks all)
    K-->>C: ack (partition, offset)
    C-->>B: previous, written, ack_ms, partition, offset
    Note over B,T: the table may still return the previous quantity
    B->>C: POST /api/inventory/query
    C->>T: by_key look-up
    T-->>C: quantity (new, once the table has caught up)
    C-->>B: found, quantity, latency_ms
```

### Who decides

The server holds the authority, never the browser.

* The browser sends a `sku` and a `location_id` (Query), and the word `sell` or `stock` (Adjust). It never sends a quantity, a delta, a topic, a table or an endpoint.
* Strict JSON refuses any other field and any trailing data.
* The server checks the pair with `catalog.Stocks` before it builds any SQL or record. A pair the catalogue does not stock is refused with 400. The check is pure, so it needs no shared state.
* The SQL is `lightning.KeyQuery`: it carries only the hex of the key `catalog.Key(sku, location)`, so no text from the request is in it.
* The record is built by the code the producers use (`Codec.Record`): key `catalog.Key`, Avro value in the Confluent wire format with the schema id Terraform registered.

### API

All three are `POST`, behind the access cookie and the `X-LIGHTNING` header, with `Content-Type: application/json`. Errors are `{"error": "<message>"}`.

| Endpoint | Request | Response |
|---|---|---|
| `/api/inventory/select` | none (a body is ignored) | `{"sku", "location_id"}` |
| `/api/inventory/query` | `{"sku", "location_id"}` | `{"sku", "location_id", "found", "quantity", "latency_ms", "queried_at"}` |
| `/api/inventory/adjust` | `{"sku", "location_id", "action"}` | `{"sku", "location_id", "action", "previous_quantity", "written_quantity", "ack_ms", "partition", "offset", "written_at", "note"}` |

Fields of the responses:

| Field | Meaning |
|---|---|
| `found` | `false` when the table has no row for the position. `quantity` is then `null`, not 0. |
| `latency_ms` | Client-side: the request sent to the answer read, as the load generator measures it. |
| `queried_at`, `written_at` | UTC, RFC 3339. `written_at` is when the acknowledgement reached the control task. |
| `previous_quantity` | What the table said just before the write. It may itself lag an earlier write. |
| `written_quantity` | What was produced to the topic. |
| `ack_ms` | Time from handing the record to the Kafka client to its acknowledgement. The first write after the task starts also connects. |
| `partition`, `offset` | Where Kafka wrote the record (from the produce result). |
| `note` | States that Kafka acknowledged the write and that the table may still return the previous quantity. |

An adjust response says what Kafka did. **It does not claim the table shows the write.** A read right after a write may return the old quantity. Two clicks inside that gap both read the old quantity, so the second writes the same value as the first. The responses show it (same `previous_quantity`).

### Refusals

| Status | When |
|---|---|
| 400 | Body not the exact JSON shape, unknown field, trailing data, a pair the catalogue does not stock, or an action other than `sell` or `stock`. Nothing is looked up or written. |
| 401, 403 | No access cookie, or no `X-LIGHTNING: 1` header. |
| 404 | Adjust: the position is not in the table. The message says to load the catalogue first. |
| 409 | The table is not ACTIVE, or the query endpoint answered 404 (table not available yet). Or an adjustment the rules refuse (below). |
| 429 | Always with `Retry-After: 1`. The text says which. Over the server's rate. Or another adjustment was still running when the wait for its turn ended. Or the turn came with too little time left to start ("too little time left to start"; nothing read or written). Or the time ran out after the read and before the write was sent ("nothing was written"; Kafka was never contacted). Or the table answered 429. |
| 500 | The record could not be built (a fault in the code). Nothing was written, and the text says so. |
| 502 | The table refused the query (the text gives its HTTP status), answered 202 (not followed), answered something that is not the documented shape, or could not be reached. Or Kafka did not acknowledge the write. |
| 503 | The console is off: one of its settings is present and wrong (see "Known limits"). |
| 504 | The table or Kafka did not answer in 10 s. For a write that was sent, the record may or may not have been written. A write that was never sent is the 429 above, not this. |

The text of an error is a fixed message for the kind of failure, plus the HTTP status when the table refused. **What the other side said is not in the response**: Confluent's detail, a network error with its addresses, a Kafka client error with its brokers. It goes to the control task's log, on one line of at most 300 characters. The messages for 502 point there. Each line the console logs for a failure says which position it was for:

* Always `sku`, `location` and `operation` (`query` or `adjust`).
* An adjust's lines also carry `action`, and a failed write the quantity read (`previous`) and the quantity it would write (`quantity`). A query's lines carry no `action`.
* The writer's late lines (see below) carry `sku`, `location` and `quantity` only. They come from `worker.Writer`, which knows nothing of the request.

Upstream text in these lines is cut to one line of at most 300 characters, the writer's late failure line included.

Rules of Sell and Stock, after the table is read:

| Quantity read | Sell | Stock |
|---|---|---|
| Not in the table | 404 | 404 |
| Outside 0 to 500 | 409 | 409 |
| 0 | 409 (no negative stock) | writes 1 |
| 1 to 499 | writes quantity - 1 | writes quantity + 1 |
| 500 (`catalog.MaxQuantity`) | writes 499 | 409 (the shelf is full) |

* **Choice on the upper bound:** Stock stops at `catalog.MaxQuantity` (500). That is the largest quantity the simulator and the catalogue load write, so a position never leaves the range 0 to 500. It also keeps the value far from the `int` limit of the Avro schema.
* `worker.Writer` refuses a quantity outside 0 to 500 as well, before it sends anything.

### Bounds (server code, never the browser)

| Bound | Value |
|---|---|
| Sell and Stock together | 5 per second, burst 5 (token bucket), then 429 |
| Query and Select together | 20 per second, burst 20, then 429 |
| One console request | 10 s, the wait for another adjustment included |
| Body the console reads | 4 KiB (a longer one is refused with 400) |
| Adjustments at once | 1 (see below) |

* Adjustments run **one at a time** in the control task, so two adjustments never interleave their read-modify-write cycles. A request waits for its turn inside its 10 s. This is all the lock does. It does not make a result right:
  * The table lags. Two clicks inside the lag both read the old quantity and write the same one. That is the demo, and the responses show it.
  * Other writers (the live events and the catalogue load) can write the same key between an adjustment's read and its write, and the adjustment then overwrites theirs.
  * An earlier adjustment that timed out may still be in flight and land after the next adjustment's read. The turn is released when the response is returned, not when the producer's goroutine ends, and a later write supersedes the earlier one.
  * The server keeps no record of what it last wrote, so a write the table has not shown yet is not known to the next read.
* There is exactly one control task (`desired_count = 1`, never two at once), so one task serialises them all. Two control tasks would not serialise against each other. The catalogue check is stateless, so it would work with any number of them.
* A request that is still waiting for its turn when the browser leaves is dropped: it reads and writes nothing, and gets no answer. So is one whose browser had already left when the turn was free.
* A turn that comes with less than a tenth of the 10 s left (at most 1 s) is not started: it answers the busy 429 ("there was too little time left to start") before anything is read. A write cut off at the deadline gives the worst answer, "may or may not have been written".
* An adjustment that has its turn is finished or abandoned within the timeout even if the browser leaves, because its read and write belong together. The 10 s covers the wait for the turn and the work together.
* The Kafka client cannot cancel a produce request it has already written (the producer is idempotent, and allowing cancellation would risk duplicates). `worker.Writer` therefore stops waiting at the deadline and the client's own attempt goes on in a goroutine of its own, which ends when the client gives up. If that attempt ends late, the control task logs it: "A write was acknowledged after its request gave up" (with the partition and offset) or "A write failed after its request gave up" (with the error).
* A write that gets no acknowledgement in time returns 504 or 502 and says the record **may or may not** have been written. Query shows what the table has. The write is an absolute quantity, so a retry is harmless.
* The browser cannot raise any of these. The console works only while the table is ACTIVE.

### In the page

The panel is the **Console** item of the left rail. It opens a drawer, as **Metrics** does, and one drawer is open at a time. `frontend/src/InventoryPanel.svelte` holds the flow. `frontend/src/api.js` makes the three calls.

Which buttons work:

| Button | On when |
|---|---|
| Select | No request is running. |
| Query, Sell 1, Stock 1 | A position is selected, the table is ACTIVE and no request is running. The reason shows under the buttons. |

What the panel shows, and what it never claims:

| Shown | Rule |
|---|---|
| Selected SKU and location ID | Large, monospace, labelled. Select clears the quantity, the last write and the history. |
| Quantity in the table | Set by a Query only, with its time and latency. A write never changes it. `found: false` shows "Not found", not 0. |
| "Changed since this query" | After an acknowledged write, until the next Query. |
| "May have changed since this query" | After a write that ended without an answer (502, 504 or no connection). |
| Last write | "Sell: read 10, wrote 9", the acknowledgement time, the partition, the offset and the server's `note`. |
| A Query after a write | Says whether the table returned the quantity read before the write or the one written. It adds how long after Kafka's acknowledgement the table answered (the control task's clock). It states what the table returned, not why. |
| History | The last 8 results of the position, newest first, in memory only. Select empties it. A failed request adds no row. |
| Errors | A danger notice that keeps the last good values. A 429 is a warning, "Wait a moment". |

* After a write of unknown outcome, later Queries are not compared with an older write: the unknown write may have landed after it. The next acknowledged write ends that.
* The first write after the control task starts is slower. While a write runs the panel says so. A slow acknowledgement is shown as a number, never as an error.
* The server's error text is shown as written, with the first letter capitalised. A 400, 404 or 409 reads "refused", anything else "failed".
* The page keeps nothing in the browser (no `localStorage`) and renders server text as text only.
* When a request ends, focus returns to the button used, because all four buttons are off while it runs.

## The rail, Narrate and what the page says

**Left rail.** Console, Resources, Metrics, in that order (`App.svelte`). Each opens a drawer, and one drawer is open at a time. Console is the inventory console above. Resources is `ResourcesPanel.svelte`: the links of "Resources and console links", grouped, each an `<a target="_blank" rel="noopener noreferrer">` with the external icon last and `(opens in a new tab)` for a screen reader. A link that is not into `https://confluent.cloud/` is shown as text. A visible note says the links have not been checked, and so does each link. Metrics is Confluent's usage numbers.

**Nothing starts by itself, and the page says how long it takes.** The controls open with: nothing runs until a Start button is pressed, the Lightning Table is made during the launch and can take a few more minutes to be Active, loading 288 positions takes seconds and the full catalogue about 7 minutes. The queries, the load of the catalogue and the console's Query, Sell and Stock say they need the table to be Active.

**A start that lost.** The page reads `started` and `ignored` in the answer to a start. When the load was already running (someone else's start stands) it shows a status line, "Start ignored", and says its rate was not applied. It is not an error.

**Narrate.** A `.guide-launch` button in the top bar (the `help` icon and the word, `aria-pressed` while it runs) starts a `libs/guide` tour on a click, and never by itself. `frontend/src/tour.js` holds the storyline, and the targets are `data-tour` attributes that the components own:

| Step | Target | Waits for |
|---|---|---|
| What the demo shows: inventory events, a Lightning Table, sub-second queries | none | |
| The Lightning Table | `table-status` (the pill) | |
| Choose a small catalogue (100 SKUs at 5 locations, as the README suggests) | `catalogue-size` | the event `catalogue-size-applied` (skippable) |
| Initialise the demo (loads the catalogue; skippable when it is already loaded, as the button is then gone) | `catalogue-load` | the table to be Active (said on the card, up to 10 minutes), then `catalogue-load-started` |
| The load finishes (seconds for 288 positions, minutes for the full one) | `catalogue-progress` | the catalogue to be loaded, up to 15 minutes. Next carries on without it |
| Start the inventory events | `events` | `events-started` |
| Start the queries (a second person's Start is ignored) | `queries` | the table to be Active, then `queries-started` |
| Read the latency charts (they lag a few seconds) | `charts` | |
| Console: Select | `console-select`, the Console drawer opened | `position-selected` |
| Console: Sell 1 | `console-sell` | the table to be Active, then `position-adjusted` with action `sell` |
| The history row | `console-history` | |
| Metrics drawer | `metrics-drawer` | |
| Resources drawer | `resources-drawer` | |
| Done | none | |

* Each step's `before` opens the right drawer through the same `drawer` state as the rail. A target that is not on the screen is not an error: the card shows with no ring.
* The events are emitted by the page when the action succeeded: `emitGuideEvent` from `App.svelte` (the sizes, the load, the two starts) and `InventoryPanel.svelte` (select, sell and stock).
* The `libs/guide` copy in `frontend/src/guide/` is written by `libs/design/sync.sh`. Never edit it.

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
   * The admin clicks **Initialise** once, to load the catalogue, and then publishes the instance in Launchpad.
   * Anyone who can open the demo then starts the events and the queries.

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
  * Control lost the Global key of the query account. It now holds the console account's own Kafka and Global keys (see "Confluent permissions").
  * The access token is held by control only and is used only by the access gate (the cookie's key, and in the legacy mode the link's token). It no longer authenticates a teardown call.
  * The worker token is unchanged (workers still poll control).
  * The control token is new, held by control only, and can stop the simulations and do nothing else.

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
| `LIGHTNING_CATALOGUE_TABLE` | x | | | The DynamoDB table that keeps the catalogue's size and the load's progress (`tf/catalogue.tf`). Workers are not given it: they hear the size in their plan |
| `LIGHTNING_CONTROL_URL` | | x | x | `http://<internal ALB>` |
| `LIGHTNING_ACCESS_PUBLIC_KEY` | opt | | | The public key that verifies Launchpad's signed access links (base64 of a DER `SubjectPublicKeyInfo`, ECDSA P-256), from `var.launchpad_access_public_key`. **Only the exact empty string is the legacy mode**: the link carries the raw access token. Anything else is signed mode, and only signed links open the demo: a value that is only white space is a key that cannot be used and stops the task. Not a secret. Control only. A key that is set and does not parse stops the task. See "Access" |
| `LIGHTNING_LAUNCHPAD_AUD` | opt | | | The audience a signed link must name: `<demo id>/<instance id>` from `var.launchpad_demo_id` and `var.launchpad_instance_id`. Required by `config.Load` only when the key is set. Control only |
| `LIGHTNING_ACCESS_TOKEN` (secret) | x | | | The key of the session cookie, and in the legacy mode the token in the link. Used for nothing else (there is no shutdown hook) |
| `LIGHTNING_WORKER_TOKEN` (secret) | x | x | x | `/internal/*` only. Not in any URL, never expires, refused through CloudFront |
| `LIGHTNING_CONTROL_TOKEN` (secret) | x | | | The bearer of Launchpad's control hook (`POST /control`). Its own password (`random_password.control_token`), in no URL. Control only. See "Control hook". The access, worker and control tokens must all differ, or the control task does not start |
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
| Catalogue size | 1..1,000,000 SKUs, 1..2,000 locations; 2 changes per second (burst 5) |
| Locations per query | 1..50 (`IN` lists of at most 19) |
| Queries in flight | 512 per task |
| Console: Sell and Stock | 5 per second (burst 5), one at a time |
| Console: Query and Select | 20 per second together (burst 20) |
| Console: request body | 4 KiB |
| Console: one request | 10 s |

The browser sets only the two rates, whether each load runs, and the catalogue's size (two integers, until it is fixed). For the console it sets a position and, for Sell and Stock, the word `sell` or `stock`.

## Access

As in the demo-builder skill, with the signed link of Launchpad's [Access links](../../../launchpad/docs/specs/001_design.md#access-links):

* A `Secure; HttpOnly` cookie, `SameSite=Lax` (the first visit is a cross-site redirect from Launchpad).
* 401 for everything but `/healthz`, `POST /control` (its own bearer) and `/internal/*` (the worker token).
* Header `X-LIGHTNING` on state changes. That includes `POST /api/catalogue/size` and the three `POST /api/inventory/*` endpoints.
* `/internal/*` with the worker token, and never via CloudFront.
* There is no `/shutdown`.

### Two modes, chosen by the key

| | `LIGHTNING_ACCESS_PUBLIC_KEY` empty (legacy) | Key set (signed) |
|---|---|---|
| `launchpad_url` | `https://<cloudfront>/?access=<access token>` | `https://<cloudfront>/`, no token |
| `?access=` opens the demo with | the raw access token | a signed link only. The raw token is refused (401) |
| Cookie | `lightning_access` = a hash of the access token, 7 days, as before | `lightning_access` = `<exp>.<hex HMAC-SHA256(access token, "session:"+exp)>`, `Max-Age = exp - now` |
| Checked | on every request | on every request: `exp` in the future, no further than 24 h 5 min away, and the MAC (constant time) |
| A response still being written at `exp` | not cut | cut: the request's context has `exp` as its deadline |
| A request with `?access=` and a valid cookie | the cookie is served, as before | **the link is verified first**: a valid one earns a fresh cookie and a redirect to the clean URL, so a live link never stays in the address bar or the history. An invalid one is not a reason to refuse a valid cookie |

* An older Launchpad passes no key, so the demo stays in the legacy mode. A newer Launchpad passes the key only to a demo that declares the variable.
* A key that is set and does not parse (or is not an ECDSA P-256 key) stops the control task at start (`newLinks` in `cmd/server`). It never falls back to the legacy mode, which would open the demo to the raw token. Only the exact empty string is the legacy mode: the key is kept as it was given, so white space is a bad key.
* `tf/variables.tf` refuses at plan time a key that is not empty or the standard base64 of a DER key (alphabet and padding), so a malformed key does not crash-loop the task.
* The control task does not start if the access, worker and control tokens are not three different values.
* **`keepers` on the access token.** `random_password.access_token` has `keepers = var.launchpad_access_public_key != "" ? { signed = "true" } : null`, so the token is **replaced when an instance moves between the legacy mode and signed links, in either direction**. In the legacy mode the token is in a link that never expires, and in the signed mode it keys the session cookie: without this, anyone who still held the old link could compute a cookie for any `exp`. The cookie check also refuses an `exp` further than 24 h 5 min away, so even a computed cookie is short. A legacy instance has no keepers (null), so an ordinary update of it replaces nothing and its access token and link stay as they are (adding keepers to an existing password forces a replacement, even from null to a map, which is why the legacy mode has none). Staying in one mode never replaces the token. After a switch Launchpad reads `launchpad_url` again from the apply, and a tab that was open has to be opened again from Launchpad.
* `internal/server/accesslink.go` is this demo's copy of the verifier. `accesslink_test.go` runs the spec's golden vector and its accept and refuse table exactly (valid, last second, at the cap, wrong audience, expired, too far out, altered signature, altered payload, wrong version, padding, raw token, cookie, expired cookie, altered cookie), and more: base64url is decoded strictly (unused bits refused), a carriage return or line feed anywhere in a token is refused before decoding (Go's decoder would skip it and give a second spelling of the token), the payload is read only after the signature, `exp` must be an integer, nothing may follow the JSON object, and the 24 h cap is compared in whole seconds (as a `Duration` an `exp` 18446744074 s away wraps to 0.29 s and the cap would pass).
* A tab whose cookie has expired gets 401 on its next call and the page says to open the demo from Launchpad again.
* The worker token and `/internal/*` are as before: non-expiring, not in a URL, refused through CloudFront.

### Control hook

`POST /control` is Launchpad's hook for a running demo. It is served by the **control task** (workers know nothing of it) and is for stopping a billed simulation without a teardown.

| | |
|---|---|
| Output | `launchpad_control`, sensitive, JSON `{"url": "https://<cloudfront>/control", "token": "<control token>"}` |
| Auth | `Authorization: Bearer <LIGHTNING_CONTROL_TOKEN>`, compared in constant time. Outside the cookie gate. The cookie, the access token and the worker token are not it. With no token configured the route answers 401 to everything |
| Body | The whole request is read through a limit of 16 KiB (`413 too_large` beyond it, never decoded). `{"code": "...", "body": "..."}`. The `body` field is at most 4096 bytes once decoded (`400 invalid_body` above that, for any code). Fields this demo does not know are **ignored**, so a newer Launchpad can add one, as the other demos do; data after the object is `400 invalid_request`. The code matches `^[A-Za-z][A-Za-z0-9]{0,63}$` |
| Reachable through CloudFront | Yes. CloudFront has one behaviour that allows POST and forwards the `Authorization` header, and the load balancer's listener forwards everything to the one target group. `/internal/*` is the one path the app refuses through CloudFront (it checks the headers), and `/control` does not. Nothing in `tf/` had to change; `contract_test.go` (`TestTheControlRouteIsReachableThroughCloudFront`) fails if a rule that could block it is added |

| Answer | When |
|---|---|
| `200 {"status": "applied", "message": "..."}` | A simulation was running and is now stopped |
| `200 {"status": "noop", "message": "..."}` | Nothing was running. Sending the command twice is safe |
| `400 invalid_body` | The body is not `Stopped` (`Started` included: starting is a person's action in the demo), or is longer than 4096 bytes |
| `400 invalid_request` | Malformed JSON, data after the object, a code that is not a code |
| `401` | No or wrong token |
| `413 too_large` | A request of more than 16 KiB |
| `501 unknown_command` | A code this demo does not have |
| `500 {"error": "..."}` | The command was tried and failed. The cause is in the log |

The command table (`commands` in `internal/server/control.go`) has one entry, so a new code is one entry:

| `code` | `body` | Does |
|---|---|---|
| `SetSimulatorState` | `Stopped` | Stops the live events and every query scenario, by the path of the Stop buttons: the engine first (the workers learn it from their next heartbeat), then `running=false` in the table. It does **not** stop a catalogue load: that is seeding the table, not simulating, and the message says it carries on |

* The stop does not need the table, and **its answer does not wait for it**: the engine is stopped and the hook answers, and the write of `running=false` is made in the background (`settleSoon`, only if no start is talking to the table, which settles what is owed before it claims), and by the loop of `Run` every second. A table that is slow, hanging or unreachable does not delay the answer (Launchpad gives the hook 10 s); the answer is `applied` all the same. `TestAStopDoesNotWaitForAHangingTable` uses a table that blocks until released.
* The token and the answers never hold the table's error text. Logs hold the code and the status, never the token.

### Resources and console links

`GET /api/resources` (behind the gate) answers a list of `{group, name, kind, url, description, verified}`, built by `internal/server/consolelinks.go` from the environment id, the cluster id and the topic the control task already has. No new variable was needed, because no pattern below uses the Schema Registry's id or the Lightning Table's.

Confluent does not document the paths of the console's pages. Every pattern below is one the owner is confident of and **none has been opened against a live console**, so every link is sent with `verified: false`, the page says so, and a kind with no pattern of its own links to the nearest page and says so in its `description`. Nothing is made up. To confirm a pattern, open it once against a live console, set its constant in `consolelinks.go` to `true`, change `confirmed` below to `yes` with the date, and update `TestNoConsoleLinkIsVerifiedUntilSomeoneOpensIt`.

| Kind | Pattern (after `https://confluent.cloud`) | Opens | confirmed |
|---|---|---|---|
| `environment` | `/environments/<env>/clusters` | The environment's clusters | no |
| `kafka_cluster` | `/environments/<env>/clusters/<lkc>` | The cluster | no |
| `topic` | `/environments/<env>/clusters/<lkc>/topics/<topic>/overview` | The topic's overview | no |
| `schema_subject` | none: uses the topic's pattern | The topic. The subject is `<topic>-value`. Confluent does not document a link to a subject | no (nearest page) |
| `lightning_table` | none: uses the topic's pattern | The topic. The table is named like the topic. Confluent does not document a link to a table | no (nearest page) |

* An id is one path segment, `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`. Anything else (a `..`, a slash, a query) makes no link at all and the list is empty.
* The UI lists them in the **Resources** drawer, grouped, each as an external link (`target="_blank"`, `rel="noopener noreferrer"`, the external icon last) with a note that the links have not been checked.

## Catalogue size and its saved state

The operator chooses how big the catalogue is before loading it. Control keeps that choice, and the load's progress, in DynamoDB.

Scope: this section covers the size, its lock and the saved state. It does not change the key, the schema or the load's rate.

### The size

| Item | Value |
|---|---|
| SKUs | 1..1,000,000 (default 1,000,000) |
| Locations (stores) | 1..2,000 (default 2,000) |
| Positions | Set by the size and the density. Shown in the UI once the size is applied: about 10 million at the full size, 288 at 100 SKUs and 5 locations (density 10) |
| Who bounds it | Control (`catalog.Size.Validate`). The browser sends two integers and nothing else |
| Endpoint | `POST /api/catalogue/size`, body `{"skus": n, "locations": n}`, both required. Same gate and strict JSON as the other changes. Answers with the state |
| Rate | 2 changes per second, burst 5 (`MaxSizeChangesPerSec`), then 429 with `Retry-After: 1`. The size already in force (200) and a fixed size (409) are answered first and are not counted |

* The full size makes the very keys it always made. A smaller size is **another population, not a subset**: a SKU's locations depend on the number of locations.
* The size reaches the workers in every plan (`skus`, `locations`). A worker that gets none (an older control) uses the full size.
* The console checks a position against the chosen size.
* The workers need no setting for it.
* The density (`LIGHTNING_LOCATIONS_PER_SKU`) is control's own, not the console's. With the console off, the positions count and the size choice still work.

### When the size is fixed

The table keeps every row it was given, and a new size would leave rows that no catalogue accounts for. So the size is fixed from the moment keys of it may be in the table.

```mermaid
stateDiagram-v2
    [*] --> Free: control starts, nothing saved
    Free --> Free: size chosen
    Free --> Fixed: catalogue load starts
    Free --> Fixed: live events started
    Fixed --> Fixed: same size asked again (no change)
```

| Action | Locks the size |
|---|---|
| Choose a size | No |
| Initialise (accepted) | Yes |
| Initialise (refused: table not active, no producer, or a load has already started) | No |
| Start the live events | Yes. Stopping them does not free it |
| Change only the events' rate, or run the queries | No. The queries only read |
| The console's Sell and Stock | No. They only write positions already in the table |

* A refused change answers 409 with the reason. The only way to another size is to launch the demo again.
* Asking for the size that is already in force is not a change, so it answers 200.

### What is saved

One item in the DynamoDB table `<name>-catalogue` (`tf/catalogue.tf`), key `id` = `catalogue`, written whole (`internal/catalogstore`).

| Attribute | Meaning |
|---|---|
| `skus`, `locations` | The size |
| `size_locked` | Whether it is fixed |
| `active`, `epoch` | A load was started, and its epoch (0 until then). `active` stays true after the load finishes: it is what makes Initialise once-only |
| `shards_done`, `loaded`, `errors`, `started` | The load's progress. `shards_done` is absent while empty |
| `version`, `updated` | Layout (1) and the time of the write |

* The table is on-demand, has no deletion protection and no backup. Terraform removes it with the demo.
* The workers never read it. Only control does.

### How it is kept

```mermaid
sequenceDiagram
    participant B as Browser
    participant C as Control
    participant D as DynamoDB
    B->>C: choose size, start load, start events
    C->>D: PutItem (the new state)
    D-->>C: ok
    C->>C: apply in memory
    C-->>B: state
    Note over C,D: a failed PutItem: nothing applied, 502
    C->>D: PutItem (load progress, at most once a second, only if changed)
```

* **Kept first, then applied.** A change that cannot be saved does not happen. The browser gets 502 with a fixed message. The cause is in the log, the first time and then once for every 60 failures in a row. A run of failures ends after a minute without one. Each write has its own 10 s deadline, because a write holds the lock every change waits behind.
* **Progress is flushed by a loop.** Heartbeats only mark it changed, so they never wait for DynamoDB. A failed flush is retried every second. While changed progress is not in the store the state shows `save_error`. A refused change does not set it: it was not made, and its answer said so.
* **Lost progress is harmless.** A flush lost at a stop is loaded again by the producers. A shard's records are the same every time.
* **One writer.** There is one control task, and the old one stops before the new one starts (`deployment_minimum_healthy_percent = 0`). Writes are unconditional.
* **Reads are strongly consistent.**

### Which loads run

A second item of the same table says which loads run, so that **a second Start is ignored**: the table, not each tab or task, decides who started a load.

| Item | Value |
|---|---|
| Key | `id` = `simulation` (the catalogue's is `catalogue`) |
| Attributes | `run_events`, `run_by_sku`, `run_by_locations`, `run_by_key` (booleans), `rev` (a number), `updated`. **All optional**: a missing item, a missing attribute and a damaged one all read as "not running" |
| Layout version | None. The item is never read through the catalogue's `decode`, which refuses any layout but its own and makes the control task exit, so nothing in it can crash the task. An item of the catalogue's layout is untouched by it, and an existing table with no `simulation` item loads as before |

```mermaid
sequenceDiagram
    participant B as Browser
    participant C as Control
    participant D as DynamoDB
    B->>C: Start (rate 150)
    C->>D: GetItem simulation, then PutItem if rev is unchanged
    alt it set running from absent or false to true (winner)
        C->>C: save the size if the events (fixSize), then start the engine and apply the rate
        C-->>B: started true, running true
    else it was already running (loser)
        C-->>B: started false, running true, ignored: ["events"]. Nothing else applied
    end
    B->>C: Stop
    C->>C: stop the engine
    C->>D: PutItem run_events false
```

* **A start is a claim first**, and only the winner starts the engine and sets the rate. A loser is answered `200` with `started: false` and `running: true` (and `ignored` naming what it asked for), and **its rate or settings are not applied**. Before this change the second caller's rate was applied.
* **Each query scenario is its own claim.** "Start all" while one scenario runs starts the others and ignores that one. The rate is the one of whoever starts the load from rest: starting one more scenario of a load that runs keeps the rate that is there, and a start that wins nothing sets none. A rate change that starts nothing (the Apply button) is applied as before.
* **Claim, then start.** If the engine then cannot start (the size cannot be saved), the claim is given back.
* **The claim is a conditional `PutItem`**, so the task role stays `GetItem` and `PutItem`. The item is read (strongly consistent), the flags are changed, and it is written back with the condition `rev = <the rev read>` (`attribute_not_exists(rev)` when there was none), and read again if that fails, up to 4 times. Attributes this version does not know are kept. One claim or release is bounded at 8 s as a whole.
* **If DynamoDB cannot be reached, a start fails** (`502`, "could not record that the load is running, so nothing was started; try again"). The cause is in the log, at most once a minute.
* **A stop changes the engine first**, under the state lock and without waiting for the table, and then writes `running=false` **in the background**: the answer of a Stop button or of the hook never waits for the table, nor for a start that is stuck in its claim. A write that fails, or that was not tried because a start held the table, is owed: it is retried every second (the loop of `Run`) and settled before any start claims, so a stop that was never written cannot make the next start look like a second one. The hook's stop of the events and every scenario happens under one lock, so neither waits for the other.
* **A claim whose answer was lost** (a timeout or a lost connection after the conditional write went through, or an SDK retry that fails the revision condition because its first attempt was committed, and then reads its own write and calls it lost) must not leave the table saying "running" while the engine is stopped, which would ignore every Start and make the hook answer `noop`. Two rules: (1) any error from a claim owes a release of everything it asked for, settled before the next claim, so the next Start recovers and a Stop puts the table right; (2) a claim that is lost for a load **this task's engine is not running** is its own stale write (there is one control task): it is released and claimed once more in the same request, with a warning in the log, and the start goes ahead. A load this task runs stays a lost claim, and its second start is ignored. Tests: `TestAClaimWhoseAnswerWasLostRecovers` (a fake that commits and then fails, or reads its own write) and, in `catalogstore`, `TestAClaimWhoseAnswerIsLostIsSettledByARelease`.
* **A request that stops some scenarios and starts others** applies the stops first and at once. If the start's claim then fails (the table cannot be reached), the stops stay applied and the request answers 502. That is intended: a stop is always safe, and a failed start never undoes it. A start that the table's phase refuses (not Active) is refused before anything of the request is applied.
* **A task resets the table at start.** A task that is given a table owes a release of every load when it starts, written within a second by the loop of `Run` or by the first start, whichever comes first. A billed cluster never resumes a load nobody asked for. This is not done in `Restore`, so the restore's worst case (49 s, the health check grace's arithmetic above) is unchanged.
* The catalogue load is **not** a simulation and is not in this item: a stop (the buttons' or the hook's) leaves it running.
* One control task at a time still holds. The conditional write does not rely on it, but nothing here makes two control tasks safe for the rest of the state.

### Restore

Control restores the state before it serves anything.

| Case | Result |
|---|---|
| Nothing saved | It saves the starting state (full size, not fixed, no load). That shows a missing permission at once |
| A record | The size, its lock and the load are taken as they were. The epoch is the saved one, so producers part-way through carry on |
| A record that is not valid (negative count, shard out of range, a load on a free size, another layout) | The restore fails at once (`ErrNotUsable`) and the task exits. The task does not guess, and reading the record again would not mend it |
| DynamoDB cannot be reached | Tried 4 times, 3 s apart. At worst that is 49 s. Then the task exits and ECS starts another |

The control service's health check grace is 120 s (`health_check_grace_period_seconds`, raised from 60). The restore, at worst 49 s, and then two good load balancer checks 15 s apart (30 s) must fit in it, or ECS stops a task that is slow but fine. `cmd/server/main_test.go` reads all three limits from `tf/` and fails if they stop fitting.

* **A record that is not usable needs a person.** ECS keeps restarting the control task. Delete the item with `id = catalogue` from the table to start over. Control then starts with the full size, not fixed, no load recorded. That is wrong if the catalogue was loaded: Initialise is offered again, and see the limit about a catalogue loaded before the state was saved.
* After a restore the shards that were saved done are not leased again.
* A shard a producer finished but control had not yet saved has no owner after a restore, so the first report of it is ignored. The shard is leased again. If its owner is the producer that finished it, that producer reports it again and it is counted once. If it goes to another producer, that one loads it again, which is harmless.
* Up to a second of progress, and what is reported during shutdown, is lost at a stop. The producers load those shards again.
* The restored epoch is kept, and a restored load that has started is never started again (Initialise is refused). Before epochs were saved, control counted them from its start time, because a restart lost them.

## AWS permissions of the tasks (a deliberate exception)

Launchpad's standard is a task role limited to one table of the demo, plus any action AWS cannot limit to a resource that the demo already uses and records as deliberate here. Two roles have permissions, and need exactly this:

| Task role | Permission | Why |
|---|---|---|
| query | `cloudwatch:PutMetricData` on `*` with condition `StringEquals cloudwatch:namespace = LightningInventory/<name>` | Publish the latency distribution. `PutMetricData` has no resource-level scoping; the namespace condition is the restriction |
| control | `cloudwatch:GetMetricData` on `*` | Read the charts. `GetMetricData` supports no resource or namespace condition |
| control | `dynamodb:GetItem`, `dynamodb:PutItem` on the ARN of the catalogue's table, in a policy of its own (`control_catalogue`) | Restore and keep the catalogue's state (item `catalogue`), and claim and release the loads (item `simulation`: a conditional `PutItem` guarded by a revision, so `UpdateItem` is not needed). No other action, no other table, no index |
| producer | none | |

The execution role (image pull, secrets) is separate and unchanged from the other demos.

The role that runs Terraform must be allowed to make and remove the table. Launchpad's default role (`AdministratorAccess`) is. A role narrowed with `DemoDeployPolicyArn` needs the AWS provider's table calls: create, describe, tag, update and delete a DynamoDB table.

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
| console | `DeveloperWrite` on the topic; `DeveloperRead` on the topic; `DeveloperRead` on Schema Registry subjects | Kafka (cluster-scoped), Global | control task only (the read-after-write panel: Query, Sell, Stock). Roles are on the account, so each key carries all of them |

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
* The query account reads every subject of the registry. So does the console account.
* **The control task, which people reach through the UI, holds keys that can write the topic** (the console account's).
  * Roles are bound to the account, not to a key, so each of the console's two keys carries all three roles of the account: `DeveloperWrite` and `DeveloperRead` on the topic, `DeveloperRead` on Schema Registry.
  * The Kafka key, used to write, can also read the topic.
  * The Global key, used to look up, belongs to an account that also holds `DeveloperWrite` on the topic. Whether a Global key can write to Kafka is not documented here, so treat it as able to.
  * The code writes one position the catalogue stocks, with a quantity of 0 to 500, at most 5 times per second.
  * A compromised control task could write other records to this topic. **That includes a record with a null value, which deletes that key's row from the compacted topic and from the Lightning Table** (Modes row of "Verified facts"). The producers' key could do the same.
  * The keys cannot create or delete topics, schemas or tables.
  * Both are in the control task's definition only, injected from Secrets Manager, and are the console account's alone.
  * One console account was chosen over a read account and a write account, so this stays.

## Launchpad contract

* Needs `aws_region`, `launchpad_tags`, both Confluent variables and `launchpad_url`.
* Also declares the optional `launchpad_demo_id`, `launchpad_instance_id` and `launchpad_access_public_key` (default `""`, so an older Launchpad that passes none leaves the legacy mode), and the optional sensitive output `launchpad_control` (see "Control hook").
* There is no `launchpad_shutdown`: Terraform owns everything.
* Image: `ghcr.io/<owner>/lightning-inventory`, tagged with `launchpad_ref`. The same image runs all three roles.
* Build: `.github/workflows/lightning-inventory-image.yml`.
* Tags in `demo.json`: `Apache Kafka`, `Lightning Tables` (both in the skill's tag vocabulary).
* `libs/design/sync.sh` lists this demo, and copies `libs/guide` into `frontend/src/guide/`.
* No request to `launchpad-dev` is open.

Launchpad's standards for every demo, and where this demo meets each:

| Standard | Here |
|---|---|
| Left rail with Console and Resources | `App.svelte`: **Console** (the inventory console drawer), **Resources**, then **Metrics**, one drawer at a time |
| Narrate | The `.guide-launch` button in the top bar, `frontend/src/tour.js` on `libs/guide`. Starts on a click only |
| No autostart | Nothing starts by itself, including Initialise: it is a person's click. The page says the table needs a few minutes to be Active, and that a load of the catalogue takes seconds to minutes |
| Initialise step | **Initialise** loads the catalogue once, before an admin publishes the instance. It is refused (409) after a load has started, and the state is in the catalogue item, so it survives a restart |
| Simulation state in a table | The `simulation` item of the catalogue's table ("Which loads run"). A demo that already has such a table may keep it as an item |
| One start | The claim, above. A loser gets `200 {started: false, running: true}` and none of its settings is applied |
| Restored as stopped | A task resets the table when it starts |
| Task role | `GetItem` and `PutItem` on the one table, and the two CloudWatch exceptions. No `UpdateItem`, so the IAM tests are unchanged |
| Separate tokens | Access, worker and control tokens are three passwords. There is no shutdown hook |

## Known limits

* The rates and the workers' heartbeats are in memory. Replacing the control task resets the rates and stops the live events and the queries (the table's `simulation` item is reset to stopped too). The catalogue's size and the catalogue load's progress are kept in DynamoDB, so the UI still knows the catalogue was loaded. The table keeps the data.
* A second Start is ignored only as far as the table says so. A stop whose write to DynamoDB failed is owed and retried every second, and a start settles it first. While DynamoDB cannot be reached nothing can be started, and a stop still stops the engine.
* A signed link works until its `exp`, however many times it is used: anyone who has it can open the demo until then. There is no key rotation: the public key is part of each running demo's configuration.
* A stop's answer never waits for DynamoDB: the engine is stopped and the answer is sent, and the table is told in the background. A start that is still talking to a slow DynamoDB (up to about 25 s: a release and a claim of up to 8 s each, then the 10 s save of the size) holds the table, so the write of a stop that came meanwhile is made by that start before its next claim, or by the loop within a second after it.
* A demo launched before the catalogue state was saved has no item. Its first start saves the full size, **not fixed**, with no load recorded. The UI then shows "Not loaded" for a catalogue that is in the table. Do not choose another size on such a demo. The server cannot tell it from a new one, because both have no item. No demo has been launched yet (first launch checklist), so none is in this state today.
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
* **Catalogue load epochs.** The one load (**Initialise**) has an epoch (control's counter, in the plan and in every producer report).
  * Control's counter starts at its start time in seconds when nothing is saved. The load's epoch is that plus one. Once a load has started, the saved epoch is restored, so a restarted control announces the same epoch and producers part-way through carry on.
  * A producer follows any different non-zero epoch (0 means no load).
  * A producer that sees a new epoch forgets the shards it finished and its error count. Only one load is started, so this matters for a producer that joins late or part-way through.
  * Control ignores a report that belongs to another epoch.
  * **Records** in the UI is the sum of the records of the shards control has accepted as done from their owner. Each shard is counted once, when it first becomes done.
  * A retried shard, a resent report (lost answer) or a shard handed to another task cannot count twice. The progress moves a shard at a time.
  * A shard's records are queued with a context that stays alive until the flush returns. A cancelled context fails the records still buffered in the Kafka client, so it is cancelled only to abandon a shard.
  * A producer stops producing for a shard the moment control's plan no longer lists it (not at the next 1 s lease check).
  * A producer keeps checking the lease during the flush (up to 30 s).
  * A flush that fails counts in the UI's error count.

* **Console.**
  * A missing console variable stops the control task at start, naming it (`config.Load`). A setting that is present and wrong (a Kafka bootstrap that is not `host:port`, say) does not: the control task logs an Error, "The inventory console is off", and runs with the console off. Its three endpoints answer 503, and the UI, the heartbeat and every load work. The console does not come back until the task restarts.
  * A read right after a write may return the old quantity: the lag is the demo, and no delay is stated (item 10 of "Not documented").
  * Adjustments are serialised inside one control task, and there is only one. That stops interleaved cycles only: a read inside the table's lag, a write by the live events or the catalogue load between a read and a write, or an earlier adjustment that timed out and lands late, still gives a result the user did not expect.
  * The console is refused until the table is ACTIVE, as the loads are.
  * It reads the table with a Global key whose behaviour on a Standard cluster is unverified (checklist item 3 for the query account, item 11 for the console's).
  * A control task replaced by an update has no console state to lose: the limits refill at start.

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

Adding the console to a running demo (an apply over it):

| Change | Effect |
|---|---|
| Console service account, three role bindings, two API keys | Created. Nothing the topic, the schema or the table depends on changes, so they are not replaced. This follows from the dependency chain: confirm it in `terraform plan` before applying. |
| Secret `<name>/config` | A new version with four more entries. |
| Control task definition | New environment and secrets (Kafka bootstrap, schema id, catalogue density, the console's keys). The control service is redeployed with it. |
| Effect of the replaced control task | The rates return to default and the live events and queries stop. The catalogue's size and the load's progress are restored from DynamoDB. The workers and the table keep their data. |
| Image | The tag follows the commit (`launchpad_ref`), so the new control image and its new variables arrive together. An old control image ignores the new variables. A new one needs them, or it exits at start naming each one. |

Adding signed links, the control hook, the claim and Resources to a running demo (an apply over it):

| Change | Effect |
|---|---|
| `random_password.control_token`, a new key `CONTROL_TOKEN` in the secret | Created. Nothing the topic or the table depends on changes, so the topic, the schema, the Lightning Table and the DynamoDB table are not replaced. That follows from the dependency chain and was not checked with a plan against a live state: confirm it in `terraform plan` before applying. (The `simulation` item is made by the app, not Terraform.) |
| New variables `launchpad_instance_id` and `launchpad_access_public_key` | Defaults `"default"` and `""`. With no key the demo is in the legacy mode and `launchpad_url` is what it was. A Launchpad that passes a key makes the link signed: the cookie of a tab open before the update stops working and the person opens the demo from Launchpad again |
| New output `launchpad_control` | Launchpad stores it on its next update of the instance. Until then the instance has no hook |
| Control task definition | Three new variables (`LIGHTNING_ACCESS_PUBLIC_KEY`, `LIGHTNING_LAUNCHPAD_AUD`, `LIGHTNING_CONTROL_TOKEN`). The control service is redeployed with it, which already resets the rates and stops the loads. A new control image needs the control token, or it exits at start naming it. An old control image ignores the new variables |
| Task role | Unchanged: `GetItem` and `PutItem` on the catalogue's table |
| Workers | Unchanged. They are not given the new variables, and a worker of an older image works with the new control |

Adding the catalogue size and its saved state to a running demo (an apply over it):

| Change | Effect |
|---|---|
| DynamoDB table `<name>-catalogue` and the `control_catalogue` policy | Created. Nothing the topic or the table depends on changes. Confirm in `terraform plan` |
| Control task definition | New variable `LIGHTNING_CATALOGUE_TABLE`. The control service is redeployed with it. A new control needs it, or it exits at start naming it |
| First start of the new control | Nothing is saved, so it saves the full size, not fixed. See the limit above for a catalogue that was already loaded |
| Control service | `health_check_grace_period_seconds` goes from 60 to 120. It changes in place |
| Workers | They follow the size in the plan. An older worker ignores it and uses the full size, so do not choose another size while old and new tasks run together |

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
11. **Console look-up.** The console's Global key (`DeveloperRead` on the topic and the subjects) authenticates to the query endpoint. `WHERE key = x'<hex>'` is accepted. The answer's schema has a `quantity` column and one row for a loaded position (item 9 of "Not documented"). A failure shows in the console's error as a kind (refused with its HTTP status, not the documented shape, unreachable). The control task's log has the detail.
12. **Console write.** The console's Kafka key (cluster-scoped; its account holds `DeveloperWrite` and `DeveloperRead` on the topic) can produce one record with acks from all replicas from the control task, and the response has a partition and an offset. The first write includes the connection, so its `ack_ms` is higher.
13. **Read-after-write.** Click Sell, then Query repeatedly. Note how long the table takes to show the new quantity. Nothing documents it (item 10 of "Not documented").
14. **Console refusals.** Sell at 0 and Stock at 500 answer 409. A position not yet loaded answers 404.
15. **Signed link.** Open the instance from Launchpad's Open action (a signed link): the demo answers 303, sets the cookie with `Max-Age` of about a day, and opens. The raw access token as `?access=` is refused. After `exp` the next call is 401.
16. **Control hook through CloudFront.** From Launchpad, **Stop simulations** with events and queries running answers "applied" and the loads stop (the workers' next heartbeat says so); pressed again it answers "noop". The `Authorization` header reaches the app through CloudFront.
17. **Second Start.** Start the events in one tab and press Start with another rate in a second tab: the second is ignored and the rate does not change.
18. **Console links.** Open each pattern in "Resources and console links" once against a live console. Set its constant to `true` and its `confirmed` to `yes` with the date, or replace it with the nearest page that works.
