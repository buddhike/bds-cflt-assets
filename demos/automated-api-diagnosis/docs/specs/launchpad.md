# Automated API diagnosis as a Launchpad demo

The demo is a [Launchpad](../../../launchpad/README.md) demo.

* Launchpad runs `tf/`.
* `tf/` creates the Confluent Cloud and Flink resources.
* `tf/` deploys the app into ECS behind CloudFront.
* The demo began as a Wails desktop app. It was removed once Launchpad could launch the web UI.

## What runs where

```
Browser ─HTTPS─► CloudFront ─VPC origin─► internal ALB :80 ──► ECS task (Fargate): app :8080
Launchpad ─HTTPS─►    (POST /control)                           simulator + monitor + web UI + API  (Go, ghcr.io/…/automated-api-diagnosis)
                                                                  │ produce        ▲ consume   │ claim, release
                                                                  ▼                │           ▼ (the task role: this one table)
                                                                                   │      DynamoDB: <name>-state
 Confluent Cloud   gateway-logs ──► Flink: detect_anomalies ──► api_unhealthy_events ──► (Service health)
                                                  │
                                                  └──► api_anomalies ──► Flink: EmitAfterGap ──► AI agent ──► Bedrock
                                                                                                   │
                                                          api_anomaly_ai_reports ──► (AI reports tab)
```

* The app is one Go binary with the Svelte build embedded. It holds:
  * the simulator, which produces Avro gateway logs to `gateway-logs`;
  * two readers that follow `api_unhealthy_events` and `api_anomaly_ai_reports` from their tails.
* The app's state lives in memory, except one fact:
  * the API settings;
  * the last 500 monitor events and 200 reports, so a tab opened later catches up.
  * The Flink job emits rows for every 10-second window, so the last 500 hold each API's latest state.
  * A replaced task starts from the defaults.
  * Whether a simulation is running is in a DynamoDB table of the instance. See
    [Simulation state](#simulation-state).
* **Known limit.** The readers start at the tail of their topics. The backlog is not stored.
  * If the task is replaced, or a reader is down for a while, the monitor shows an API as healthy.
    This lasts until its next window arrives, at most ten seconds later.
  * The AI reports tab loses the reports it has not seen.
    A report is written once per API and status per five minutes, so a missed one is not repeated at once.

## Setup, in order

Terraform does all of it, run by Launchpad. There is nothing for the app to set up.

1. **Confluent Cloud.** Create:
   * the environment (with Schema Registry) and the cluster;
   * the service account and its role bindings;
   * the Kafka, Schema Registry and Flink API keys.
2. **Schema and topic.** Wait 30 seconds for the keys to take effect. Then create:
   * the `gateway-logs-value` Avro schema;
   * the topic.

   The schema comes first so Flink never sees the topic without one.
3. **Flink.** Create a compute pool. Then run these statements in order (SQL in `tf/flink/`):
   * `alter_watermark`: the logs' own `timestamp` is the event time.
   * `create_unhealthy_events`.
   * `create_anomaly_reports`.
   * `detect_anomalies`: the long-running `INSERT` that scores each API's unhealthy rate per
     10-second window with `ML_DETECT_ANOMALIES_ROBUST`. It starts from the first record,
     because the detector needs 30 windows (five minutes) of history.
   * `create_anomalies`: makes the `api_anomalies` table from it.

   Then create the agent (`tf/ai.tf`, see below):
   * the IAM user and key;
   * the Bedrock connection;
   * the `EmitAfterGap` artifact and function;
   * the model and the agent;
   * `ai_reports`, a second long-running `INSERT`.
4. **AWS.** Create the network, load balancer, CloudFront, secret, the state table, the task role,
   the task definition and the service.
   * The service waits for the two tables, so the app's readers always have a topic.
   * The task definition names the Flink statements, the connection and the artifact for the
     Resources page (`APIDIAG_RESOURCE_NAMES`), so Terraform makes the service after the whole
     Flink chain and not beside it. A launch takes that much longer.
   * Terraform waits until the load balancer sees `/healthz`.

**No simulation starts by itself**: not at launch, not when the task starts, not after a restart.
Someone presses Start. The detector then needs about five minutes of traffic (30 ten-second
windows) for a baseline before it can call anything an anomaly, and the page says so: start the
simulation, wait about five minutes, then break an API. (`APIDIAG_AUTOSTART` is gone. A leftover
one in an old task definition is ignored.)

## The AI agent

`tf/ai.tf` deploys an agent that runs on Amazon Bedrock.

* Model: `openai.gpt-oss-120b-1:0`.
* Region: `ap-southeast-2`.
* Variables: `bedrock_model_id`, `bedrock_region`.

Prerequisites:

* The AWS account has model access enabled in the Bedrock console.
* The runner's role (`DemoDeployPolicyArn`) can create an IAM user and its key.
  These are the only IAM this demo makes beyond the ECS execution role.

Parts of the agent:

* **Credential.** Terraform creates an IAM user and an access key for it.
  * The user's only permission is `bedrock:InvokeModel` on that one model.
  * The key goes from `aws_iam_access_key` into `confluent_flink_connection` (type `BEDROCK`).
    Both are sensitive, so Terraform does not print the key in its output.
  * The runner must not set `TF_LOG`, whose debug levels can log requests.
  * The key is not in the repository, not an output, not in a Flink statement, not in the task.
  * The key is in Terraform's state in Launchpad's bucket, like the demo's other secrets.
  * Destroy deletes the user and key.
* **Flow.**
  * `create_anomalies.sql` copies the anomalous rows of `api_unhealthy_events` into
    `api_anomalies`. It skips the `RECOVERED` rows.
  * `ai_reports.sql` passes them through `EmitAfterGap`. The function lets through the first
    row per API and HTTP status, then none for five minutes (wall clock). A sustained failure
    gets one report.
  * Each row goes to `AI_RUN_AGENT('anomaly_investigation_agent', ...)`.
  * The answer is written to `api_anomaly_ai_reports`. Its columns are fixed in
    `tf/flink/create_anomaly_reports.sql` and all `NOT NULL`.
  * The model, agent and prompt are in `tf/flink/ai_model.sql.tftpl` and `ai_agent.sql`.
  * The agent is told to make up its findings: it has no tools and sees nothing of the
    infrastructure.
* **`EmitAfterGap`** is a Java process table function. It is a Maven project in
  `udf/emit-after-gap/` (Flink 2.3, Java 11, with unit tests).
  * Its jar is not in the repository, because the runner has no Java toolchain.
  * A GitHub workflow builds it on a push. It publishes the jar as the release
    `emit-after-gap-<hash>`, where the hash is of the function's source (`tf/modules/udf-release`).
  * Terraform computes the same tag from the source it was launched with.
  * Terraform downloads the jar from that release (`data "http"`, written to disk by
    `local_file`), uploads it as a Confluent artifact and registers it with `CREATE FUNCTION`.
  * Nothing committed names a jar, and an old commit still finds its own.
  * The workflow never replaces a release. It checks that an existing one still holds what the
    source builds.
  * The release exists a minute or two after a change to the function is pushed.
    A launch before then fails with a message saying so.
  * Terraform registers the function once, so a new jar reaches a running demo only after
    teardown and a new launch.
  * Launching needs GitHub to be reachable from the runner. `terraform destroy` does not:
    the download is only checked when the jar is written.
* The first report appears after three things happen: the detector has its five-minute
  baseline, an API is broken, and the model answers.

## Shutdown

Nothing needs undoing before `terraform destroy`.

* Terraform owns everything the demo makes, and the app creates nothing.
* So there is no `launchpad_shutdown` output. The only hook is the
  [control hook](#control-hook), which acts on a demo that keeps running.
* Terraform deletes the Flink statements before the compute pool.
* Terraform deletes the service before the cluster.
* The state table and the task role are Terraform's too, with no deletion protection, so
  `terraform destroy` removes them with the demo.

## Contract between Terraform and the app

Secrets come from Secrets Manager. `internal/server/contract_test.go` checks that Terraform
sets exactly what the server reads.

Environment variables of the app:

| Variable | Secret | Meaning |
|---|---|---|
| `APIDIAG_ACCESS_TOKEN` | yes | Opens the UI. In signed mode it is only the key of the session cookie. See [Access](#access) |
| `APIDIAG_CONTROL_TOKEN` | yes | The bearer token of `POST /control`. Its own `random_password`, never the access token. See [Control hook](#control-hook) |
| `APIDIAG_ACCESS_PUBLIC_KEY` | | The base64 DER P-256 public key that verifies signed links. Empty (an older Launchpad) keeps the link that carries the access token. Set means signed links only. A key that does not parse stops the task. Not a secret |
| `APIDIAG_LAUNCHPAD_AUD` | | The audience of a signed link, `<demo id>/<instance id>`. Required when the key is set |
| `APIDIAG_STATE_TABLE` | | The DynamoDB table of [Simulation state](#simulation-state). Required |
| `APIDIAG_AWS_REGION`, `APIDIAG_DEMO_NAME`, `APIDIAG_ENVIRONMENT_ID`, `APIDIAG_KAFKA_CLUSTER_ID` | | Shown in the page header, and used for the [Resources](#resources) links. The region is also the table's |
| `APIDIAG_KAFKA_BOOTSTRAP` | | `host:port` |
| `APIDIAG_KAFKA_API_KEY`, `APIDIAG_KAFKA_API_SECRET` | yes | |
| `APIDIAG_SCHEMA_REGISTRY_URL`, `APIDIAG_SCHEMA_REGISTRY_API_KEY`, `APIDIAG_SCHEMA_REGISTRY_API_SECRET` | key and secret | |
| `APIDIAG_TOPIC` | | The simulator's topic. Default `gateway-logs` |
| `APIDIAG_AI_REPORTS` | | `true` when the agent is deployed, which `ai.tf` always does. Default `false`. Without it the Resources page leaves out the AI agent's objects |
| `APIDIAG_FLINK_COMPUTE_POOL_ID` | | The Flink compute pool's id (`lfcp-…`), from the resource. Optional: the Resources page leaves the pool out without it |
| `APIDIAG_RESOURCE_NAMES` | | A JSON object from `local.resource_names` in `tf/ecs.tf`: the names of the Flink statements, the Bedrock connection and the `EmitAfterGap` artifact, **read from the Terraform resources**, so the server never rebuilds a name from the pattern Terraform uses. Optional: a missing name leaves its row out. A value that is not a JSON object of names is ignored, with a warning in the log: the page is cosmetic, and must not take down a task that holds a billed demo and the control hook. (A signing key that does not parse does stop the task) |
| `APIDIAG_LISTEN` | | Default `:8080` |

`contract_test.go` also keeps the keys of `APIDIAG_RESOURCE_NAMES` the same in Go and in
`tf/ecs.tf`, and this table the same as what `config.go` reads.

## Access

The UI controls a simulator that writes to a billed cluster, so it is not open.

Everything goes over HTTPS:

* A CloudFront distribution answers on its own `*.cloudfront.net` name and certificate.
  The demo needs no domain.
* CloudFront redirects HTTP to HTTPS, caches nothing, and passes everything on to the app.
* CloudFront reaches the load balancer through a VPC origin.
  So the load balancer is internal, with no address on the internet.
* The one plain HTTP hop stays inside the VPC.
* Nothing can reach the task but the load balancer.

The access token is made by Terraform. Which link opens the app depends on
`launchpad_access_public_key`, which a Launchpad that signs links passes and an older one does not:

| | Key is empty (legacy) | Key is set (signed) |
|---|---|---|
| `launchpad_url` | `https://<domain>.cloudfront.net/?access=<token>` | `https://<domain>.cloudfront.net/`, with no token |
| `?access=` is accepted for | the raw access token | a signed link only. The raw token is refused |
| Session cookie | a hash of the token, for 7 days | `<exp>.<mac>`, until the link's `exp` |

* **Legacy** is what the demo always did. The server sets a `Secure`, `HttpOnly` cookie from the
  token, knowing the viewer used HTTPS from `CloudFront-Forwarded-Proto`, and redirects to a URL
  without the token.
* **Signed.** `internal/server/accesslink.go` verifies `v1.<payload>.<signature>` as the spec
  gives it (`demos/launchpad/docs/specs/001_design.md`, "Access links"):
  * at most 512 bytes, three parts, base64url without padding, a signature that verifies over the
    payload bytes as sent, and only then the payload: `aud` is `<demo id>/<instance id>`, `exp` is
    an integer in the future and at most 24 hours and 5 minutes away;
  * the cookie is `<exp>.<hex HMAC-SHA256(access token, "session:" + exp)>`, with `Max-Age` of
    `exp - now`. It is checked on **every** request, so a session stops working at `exp`;
  * the event stream (`/api/events`) ends at `exp` too. It first sends `session:expired`, and the
    page says the link has run out;
  * a valid signed link is taken even when the visitor has a live cookie, so a newer link gives a
    newer expiry and does not stay in the address bar;
  * the access token is the cookie's key and is in no URL. It is **not** the control token.
  * `internal/server/accesslink_test.go` holds the golden vector of the spec, copied exactly,
    with its whole accept and refuse table. Launchpad's signer and every demo's verifier use it.
* Anything else gets 401, except `/healthz`, which is for the load balancer, and `POST /control`,
  which takes its own bearer token (below).
* Requests that change something also need the `X-APIDIAG` header.
* The UI cannot ask the simulator for more than 100 events a second per API.
* **A cookie is capped like a link.** The cookie's MAC is made with the access token, so whoever knows
  the token can make a cookie for any `exp`. The gate therefore also requires `exp - now <= 86400 +
  300` seconds, as for a link, and a cookie for a far-future `exp` opens nothing.
* **The access token changes when the mode does.** `random_password.access_token` has
  `keepers = var.launchpad_access_public_key != "" ? { signed = "true" } : null`. When an instance
  moves from the legacy link to signed links (or back) Terraform makes the token again, so the token
  in the old URL stops being good, even as the key of a cookie. That makes true what the spec says: a
  legacy link ends when an update to a demo that opts in succeeds. A legacy instance has **no**
  keepers on purpose: adding keepers to a password that already exists replaces it ("forces
  replacement", null to a map), so an ordinary update of a legacy demo keeps its token and changes
  nothing. Only a change of mode rotates it, and then the new `launchpad_url` (or the new signed
  link) is the one to open. The key is also checked at plan time (`validation` on
  `launchpad_access_public_key`: empty, or the standard base64 of a DER key), so a malformed key fails
  the plan and does not start a task that cannot start.
* **No key rotation.** The public key is part of the running task's configuration. A new Launchpad
  signing key means this instance refuses links until it is updated.

## Simulation state

Nothing starts by itself, and what is running is recorded in a DynamoDB table of the instance, so
two people pressing Start agree, and the answer survives a replaced task.

* **The table** (`tf/state.tf`): `<name>-state`, so it carries the instance's suffix. On demand,
  hash key `id`, one item (`id = simulation`) with `running` and `updatedAt`. No deletion
  protection and no point-in-time recovery: `terraform destroy` removes it with the demo.
* **The task role** (`aws_iam_role.task` in `tf/ecs.tf`): `dynamodb:UpdateItem` on that table's ARN,
  in an inline policy, and no other action or resource. It is `UpdateItem` alone because that is the
  only call the server makes (`simstate.API` has no other method). The policy also has the condition
  `ForAllValues:StringEquals` on `dynamodb:LeadingKeys` with the value `simulation`, the key of the one
  item (`simstate.ItemID`), so the credential can touch that item and nothing else in the table.
  `contract_test.go` keeps the policy, the key and the code the same. The execution role is
  unchanged. This replaces "the app has no AWS permissions". The runner's role
  (`DemoDeployPolicyArn`) must be allowed to make a DynamoDB table and the role.
* **A start** (`internal/simstate`, `Service.StartSimulation`) claims first, with a conditional
  write that sets `running` from absent or false to true:
  * the winner applies its settings and starts the engine, and the answer is
    `200 {"started":true,"running":true}`;
  * a loser, because this task's simulation is running (or someone else made the claim between a
    release and a second claim, below), gets `200 {"started":false,"running":true}`. **Its settings
    are not applied.** Before this change a second Start applied the caller's settings to every
    API. Edits to a running simulation go through `POST /api/apis/update`, as before;
  * an invalid edit is refused (`400`) before the table is touched;
  * if the engine cannot be started after the claim, the claim is released;
  * if DynamoDB cannot be reached, the start fails closed with `503` and a message the page shows.
    The message does not carry AWS's error, which names the account's resources.
* **A stop** stops the engine first, whatever the table says, because the cluster is billed. Then it
  writes `running=false`. If that write fails the answer is `503`, the claim is kept as this task's,
  and the next stop retries the write. A start in between finds the leftover and reclaims it, below.
* **A claim whose answer was lost, or a release that failed,** leaves the table at `running=true`
  with no engine. This task is the only one that can hold the claim, so a claim the table says is
  held while the task runs nothing is its own leftover. A start that finds it **releases it and
  claims once more, and logs a warning**. Only if that second claim is lost too, because someone
  else made it in between, is the start a loser. On any error from the table a claim is given back
  at once, and if that fails too the task keeps it as a maybe: a stop, or Launchpad's stop, releases
  it and answers `applied`. Before this a lost reply made every later start a loser, and every stop
  a noop, until the task restarted. (A per-process owner id with
  `ReturnValuesOnConditionCheckFailure` would let the table say the claim is this task's own. It is
  not used: the release and the second claim have the same effect with no new attribute.)
* **A new task** resets a stored `running=true` to false before anything can start. The
  simulation is restored as stopped, so a billed cluster never resumes a load nobody asked for.
  If the table cannot be reached at that moment, the first start resets it before it claims.
* **Closing** records `running=false` too, best effort.
* The settings of the APIs are **not** stored. They change on every slider tick, and persisting
  them would put a DynamoDB write in the path of each change, or a background writer with failure
  handling of its own, for a state a restarted task is meant to lose anyway: it comes back stopped,
  with the defaults. A running simulation's tuning is not overwritten, which is what the claim is
  for. The Flink detector's baseline lives in Kafka, so a restart does not lose it.
* The page follows the same `simulator:state` event as before: a start, a stop from another tab and
  Launchpad's stop all reach every open tab.

## Control hook

Launchpad can send a command to a running demo (`demos/launchpad/docs/specs/001_design.md`,
"Control hook"). The output `launchpad_control` is sensitive JSON, `{"url":
"https://<domain>/control", "token": "<control token>"}`. This demo has no shutdown hook, so this is
its only hook.

`POST /control` is outside the cookie gate and takes only `Authorization: Bearer <token>`, which it
compares in constant time. The token is `random_password.control_token`, in the secret and in no
URL. The access token does not open it, and it does not open the UI.

| Request | Answer |
|---|---|
| No bearer, or a wrong one | `401` |
| A request of more than 16 KiB (16384 bytes), refused before it is decoded | `413 request_too_large` |
| Not one JSON object (anything after it is refused), or a `code` that is not `^[A-Za-z][A-Za-z0-9]{0,63}$` | `400 malformed_request`. A field the demo does not know is ignored |
| A `body` of more than 4096 bytes, as decoded (what escapes cost does not count) | `400 invalid_body` |
| A `code` the demo does not know | `501 unknown_command` |
| `SetSimulatorState` with a body other than `Stopped`, in particular `Started` | `400 invalid_body`. Starting is the user's action |
| `SetSimulatorState` with `Stopped` | `200 {"status":"applied"\|"noop","message":…}` |
| The engine stopped but the table could not be updated | `500 {"error":…}`, never 502 to 504, which mean "nobody answered" |
| Any other failure | `500` with the fixed sentence "The command failed." |

* The text of a `500` is one fixed sentence for each error `control.go` knows. It never carries the error's
  own text, which for an SDK error names the account's resources: that goes to the log.
* Each call logs one line, with the code and what came of it (`applied`, `noop`, `refused` with a reason, `failed`, or
  `unauthorized` for a 401). The token and the body are never logged.

* The commands are one table in `internal/server/control.go`, so a new code is one entry.
* `SetSimulatorState`/`Stopped` calls `Service.StopSimulation`, the path of the Stop button: the
  engine stops, the table says so, and every open tab hears `simulator:state`. It is idempotent: a
  second one is `noop`.

## Resources

The **Resources** page of the rail lists what the demo created in Confluent Cloud, grouped, each
with a link into the console. `GET /api/resources` (behind the gate) returns
`[{group, name, kind, url, description, verified}]`. `internal/server/consolelinks.go` builds all of
it, from ids the server was given: the environment and cluster ids, the topic names, the compute
pool's id and the names in `APIDIAG_RESOURCE_NAMES`. The browser supplies none of it, and every id
is escaped into its path segment. An id must also match `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`
(escaping alone leaves `..` as it is): a link whose id does not is left out, with one warning in the
log, and everything that needs the environment goes with a bad environment id.

Groups: Confluent Cloud (environment, cluster), Topics (`gateway-logs`, its schema subject,
`api_unhealthy_events`, `api_anomalies`, and `api_anomaly_ai_reports` with the agent), Flink (the
compute pool and the statements) and, only when `APIDIAG_AI_REPORTS` is on, AI agent (the Bedrock
connection, the `EmitAfterGap` artifact and the agent's statements). What the server was not told is
left out.

**None of these addresses is documented by Confluent, and none has been opened against a live
console.** Every link therefore says `verified: false`, and the page shows "Link not verified" beside
it and a note above. A kind whose own page is not known links to the nearest page that is, and its
`description` says so. Nothing is invented silently. Before this ships, someone opens each pattern
once, fixes the ones that fail, and records the date here. Then set `Verified` on that pattern in
`consolelinks.go` and the row to `yes` and the date. `contract_test.go` fails if this table and the
patterns in `consolelinks.go` part.

| Kind | Pattern | Used for | Confirmed | Verified on |
|---|---|---|---|---|
| environment | `https://confluent.cloud/environments/<env>/clusters` | the environment. Lands on its list of clusters | no | not yet |
| cluster | `https://confluent.cloud/environments/<env>/clusters/<lkc>` | the Kafka cluster | no | not yet |
| topic | `https://confluent.cloud/environments/<env>/clusters/<lkc>/topics/<topic>/overview` | the five topics. Also the schema subject, whose own page is not known: it lands on the topic, and its Schema tab | no | not yet |
| flink | `https://confluent.cloud/environments/<env>/flink` | the compute pool, every statement, the Bedrock connection and the artifact. Their own pages are not known: it lands on the environment's Flink page | no | not yet |

## Layout

The UI follows the demo standards of Launchpad (`002_visual_design.md`):

* The top bar has the brand (`Launchpad / Automated API diagnosis`) and **Narrate**.
* A left `.rail` has **Console** and **Resources**.
* **Console** is the landing page as it was: the tiles of the simulator, and **Service health** at
  the right. Its two views, **Simulator** and **AI reports**, are a tab strip (`.tabs`, `.tab`) at
  the top of the content area, not in the top bar. Both stay mounted and are hidden when not shown,
  so reports keep accumulating while the simulator is in front.
* At 48rem and below the monitor goes under the tiles, and the list of reports above a report.
* A signed link that has run out shows a banner. Everything else the page says about the simulation
  is on the Simulator view: nothing is running until Start, how long the detector's baseline takes
  (about five minutes, 30 ten-second windows), that a Start that lost changed nothing, and that a
  stop came from elsewhere.
* **Narrate** starts a guided tour (`frontend/src/narrate.js`, on `libs/guide`) on a click and
  never by itself. Its steps point at `data-tour="…"` attributes: what the demo shows, start the
  simulator (a second user's Start is ignored, and the tour does not force one), the five-minute
  baseline, raising the 500s of one API (the tour waits for the `api-changed` event the Simulator
  emits once the change reached the running simulator), Service health turning to Anomaly, the AI
  reports (it opens a report, which emits `report-opened`) and Resources. A step whose target is not
  there shows its card with no ring.

## Image

* `.github/workflows/automated-api-diagnosis-image.yml` builds the image on every push.
* It publishes the image to the GitHub Container Registry as
  `ghcr.io/<owner>/automated-api-diagnosis`, tagged with the commit SHA and `latest`.
* Launchpad passes the commit it downloaded as `launchpad_ref`, which is the image tag.
  So an update runs the image of that commit.
  A `latest` that never changes would leave the task definition as it was.
* The package starts private. Do one of these:
  * Make it public once (Package settings → Change visibility).
  * Give Terraform `registry_credentials_secret_arn`.

## Regions

Flink must be available in the region Launchpad runs in. Check with
`confluent flink region list --cloud AWS`.
