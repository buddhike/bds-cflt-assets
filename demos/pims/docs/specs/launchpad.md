# PIMS as a Launchpad demo

PIMS also runs as a [Launchpad](../../../launchpad/README.md) demo. Launchpad
runs `tf/`, which creates the Confluent Cloud resources and deploys PIMS into
ECS behind a load balancer. It is the only way to run PIMS.

## What runs where

```
Browser ─HTTPS─► CloudFront ─VPC origin─► internal ALB :80 ──► ECS task (Fargate, awsvpc, one network namespace)
                         ├── pims-server   :8080  simulator + web UI + API   (Go, ghcr.io/…/pims-server)
                         ├── mysql         :3306  MySQL 8.4, binlog on        (public.ecr.aws/docker/library/mysql)
                         ├── connect       :8083  Kafka Connect + Debezium    (ghcr.io/…/pims-connect)
                         └── duckdb        :8081  DuckDB CLI + agent          (ghcr.io/…/pims-duckdb)
                       Debezium ─► Confluent Cloud Kafka ─► Tableflow (Iceberg)
```

* The four containers share a network namespace and reach each other on
  `127.0.0.1`. The load balancer reaches only port 8080.
* `pims-server` is one Go binary with the React build embedded.
* The same binary, started as `pims-server duckdb-agent`, is the DuckDB
  container's entry point.
* MySQL lives on the task's ephemeral storage. The demo's data is lost if the
  task is replaced.
* Debezium state is keyed by the **task id** (the "MySQL generation"). A
  replaced task snapshots again under a new connector name. It does not resume
  offsets that no longer exist.
* Beside the task, Terraform makes one DynamoDB table, `<name>-state`, that records
  whether a simulation runs (see [Simulation state](#simulation-state)), and a task
  role that can reach that table and nothing else (see
  [The task role](#the-task-role)).

## Setup, in order

Terraform (run by Launchpad):

1. Confluent Cloud: environment, cluster, service account, API keys, compacted
   topics. Network, load balancer, secrets, cluster, task definition.
2. ECS service. Terraform waits until the load balancer sees `/healthz`.

Terraform does not enable Tableflow:

* A topic needs a schema first.
* Debezium registers a schema only when it sends the topic's first record. That
  is the app's doing.
* The app therefore enables Tableflow itself.

At start-up, `pims-server` runs the setup steps. There is no Docker and no
Terraform step.

1. Wait for MySQL, Connect and the DuckDB agent.
2. Install the schema. This is the moment the simulator becomes available, so it is
   also where a simulation state left running by an earlier task is reset to stopped.
3. Register the Debezium connector.
4. Seed: write **one patient, one appointment and one visit**, and no more. See
   [The one-shot seed](#the-one-shot-seed).
5. Wait for the `<topic>-value` subjects in Schema Registry.
6. Enable Tableflow on each topic through the Confluent Cloud API
   (`POST /tableflow/v1/tableflow-topics`). Topics become Iceberg tables in
   managed storage. The call signs in with the Tableflow API key that Terraform
   made.
7. Start the Tableflow metrics monitor.
8. Let the DuckDB page attach the Tableflow catalog.

**Nothing starts a simulation.** Not setup, not the start of the task, not a
restart. Only a person pressing Start on the Simulate page does, and the page says
that events reach MySQL within a second and the Iceberg tables a few minutes later.

### The one-shot seed

A topic's schema is registered when Debezium sends the topic's first record, and
Tableflow cannot be enabled on a topic that has none. The `visits` topic gets a
record from nothing but a visit. So setup writes the three records, and the practice the
patient belongs to, and stops:

* The records come from the simulator's own generator (`sim.Simulator.Seed`), so
  they look like the simulator's. The patient is `M000000001`, the appointment is
  booked for that patient on a free slot, and the visit is a walk-in.
* It is **not a simulation**. It never claims or releases the simulation state, it
  counts nothing in the simulator's counters, and it leaves the simulator stopped.
* It is safe to repeat. A table that already has a row, which `Load` reports, is left
  alone, so a retried setup adds nothing. The console can register a patient before
  the seed runs; then the seed adds the appointment and the visit only.
* Each write has the time limit of one simulated event (5 seconds), and the load 30, so a MySQL
  that stops answering ends the step with an error and does not hang it, and the generator is
  free again. A write that loses a race to someone else's (a console booking the same slot, or
  taking the same MRN) is tried again, up to five times, as the simulator treats a lost race.
* The seed is not [Initialise](design.md#initialise), which loads the history when a person asks.
  Setup never calls it.
* While it runs, a start is refused for the moment it takes (the generator has one
  writer at a time), and a seed that finds the simulator running skips itself: the
  simulator writes to every table.

What was tested: the seed against a fake store, and 25 random seeds against an empty
copy of the schema (its keys and checks) on MariaDB 11. What was **not**: that
Debezium registers all four schemas from those four rows, and that Tableflow then
enables, which need a real MySQL 8.4, Connect and Confluent Cloud. That is
exactly what the older run-the-simulator-until-schemas step relied on too, with more
rows.

Step 6 details:

* A topic that already has Tableflow is left alone.
* A refusal is retried for a while. A schema registered a moment ago can still
  be unknown to Tableflow.

## Shutdown

Terraform owns the topics. The app switched Tableflow on, so the app switches
it off. Before `terraform destroy`, Launchpad calls the demo's shutdown hook
(`launchpad_shutdown`, see Launchpad's design doc):

```
POST https://<cloudfront domain>/shutdown
Authorization: Bearer <shutdown token>
```

Authentication:

* The token is the demo's own `random_password.shutdown_token`, in the secret as
  `SHUTDOWN_TOKEN` and given to the server as `PIMS_SHUTDOWN_TOKEN`. It is **not**
  the access token: the access token can be in a link people share, and a link must
  not be able to tear the demo down. It is in no URL.
* The cookie does not work here, and neither does the token in the address.

An instance deployed before this change used the access token as the bearer. It
keeps working:

* Launchpad reads `launchpad_shutdown` from the state it stored, after `init`, and
  sends what the state says. The old state names the access token, and the old
  container, which is what is running until an update, accepts it.
* An update replaces both together. The output has `depends_on` the ECS service, so
  the state changes to the shutdown token only once the task that accepts it is up.
  If an update fails before the task is replaced, the old output and the old task
  still agree, and the demo can still be torn down.
* After the update the container accepts only the shutdown token, and so does the
  state. The access token no longer opens `/shutdown`.
* **An edge case.** Both hook outputs `depends_on` the ECS service. If a first launch, or an
  update, fails before the service completes, they are **not written** to the state: Launchpad
  has no `launchpad_shutdown` (or `launchpad_control`) for it. A later teardown then skips the
  shutdown call and runs `terraform destroy`, which cannot delete a topic that still has
  Tableflow on. The remedy is to retry the teardown after disabling Tableflow by hand, or to
  retry the update until it completes. The alternative, writing the outputs before the service
  is up, trades this for a token the running task does not yet accept; this one was chosen.

On shutdown, the app:

1. Stops its setup, the simulator and the monitor.
2. Disables Tableflow on each topic
   (`DELETE /tableflow/v1/tableflow-topics/<topic>`). This leaves the Kafka
   topic alone. A topic without Tableflow counts as done.

Answers to the call:

| Answer | Meaning |
|---|---|
| `200` | Tableflow is off. Launchpad destroys |
| `500` with `{"error": "..."}` | The app tried and failed, or its setup would not stop. Launchpad does not destroy, and shows the message |
| `401` | Wrong token |

Behaviour:

* The answer is `500` and not `502` on purpose. CloudFront and the load
  balancer answer 502, 503 and 504 when the app is not there. Launchpad
  destroys the demo anyway then.
* The call can be repeated, so a failed teardown can be retried.
* The call answers within 50 seconds, inside the 60 that CloudFront waits for
  an origin.
* After a shutdown the app does not start the demo again. The process is
  expected to be destroyed next.

## Contract between Terraform and `pims-server`

Environment of `pims-server`. Secrets come from Secrets Manager. The table lists each variable, whether it is a secret and its meaning:

| Variable | Secret | Meaning |
|---|---|---|
| `PIMS_ACCESS_TOKEN` | yes | The key of the session cookie. In the legacy mode it is also the token in the link. See [Access](#access) |
| `PIMS_ACCESS_PUBLIC_KEY` | | The public key that verifies signed links: the base64 of a DER P-256 key, from `launchpad_access_public_key`. **Empty is the legacy mode.** Set, only signed links open the demo, and a value that does not parse stops the server starting |
| `PIMS_LAUNCHPAD_AUD` | | `<demo id>/<instance id>`: the audience a signed link must name. Required when the key is set |
| `PIMS_SHUTDOWN_TOKEN` | yes | The bearer token of `POST /shutdown`. Not the access token |
| `PIMS_CONTROL_TOKEN` | yes | The bearer token of `POST /control`. Not the access or shutdown token |
| `PIMS_STATE_TABLE` | | The name of this instance's DynamoDB state table |
| `PIMS_AWS_REGION` | | |
| `PIMS_CC_API_KEY`, `PIMS_CC_API_SECRET` | yes | The launching user's Cloud API key, for the Metrics API |
| `PIMS_ORGANIZATION_ID`, `PIMS_ENVIRONMENT_ID`, `PIMS_KAFKA_CLUSTER_ID` | | |
| `PIMS_SCHEMA_REGISTRY_CLUSTER_ID` | | The `lsrc-` id of the environment's Schema Registry, for the Resources page |
| `PIMS_KAFKA_BOOTSTRAP` | | `host:port` |
| `PIMS_KAFKA_API_KEY`, `PIMS_KAFKA_API_SECRET` | secret | |
| `PIMS_SCHEMA_REGISTRY_URL`, `PIMS_SCHEMA_REGISTRY_API_KEY`, `PIMS_SCHEMA_REGISTRY_API_SECRET` | secret | |
| `PIMS_TABLEFLOW_API_KEY`, `PIMS_TABLEFLOW_API_SECRET`, `PIMS_TABLEFLOW_CATALOG_ENDPOINT` | secret | |
| `PIMS_TOPICS` | | comma separated |
| `PIMS_MYSQL_ROOT_PASSWORD`, `PIMS_MYSQL_APP_PASSWORD`, `PIMS_MYSQL_DEBEZIUM_PASSWORD` | yes | |
| `PIMS_AGENT_TOKEN` | yes | Shared with the DuckDB container |
| `PIMS_LISTEN`, `PIMS_MYSQL_ADDR`, `PIMS_CONNECT_URL`, `PIMS_DUCKDB_AGENT_URL` | | Default to `:8080`, `127.0.0.1:3306`, `http://127.0.0.1:8083`, `http://127.0.0.1:8081` |

`internal/server/contract_test.go` checks that `tf/ecs.tf` gives every variable the
server requires, gives the two signed-link variables, and gives nothing the server
does not read. The four tokens (access, shutdown, control and the DuckDB agent's) must be different, and the
server refuses to start if two are equal. Its problems are listed in a fixed order.

Terraform's interface (variables Launchpad passes, outputs it reads):

| | |
|---|---|
| `launchpad_demo_id`, `launchpad_instance_id` | The audience of the links. `launchpad_instance_id` defaults to `default` |
| `launchpad_access_public_key` | Default `""`, and nothing else is defaulted: empty means the legacy mode |
| `launchpad_url` | The bare `https://<domain>/` with a key set, `https://<domain>/?access=<access token>` without |
| `launchpad_shutdown` | `{url, token}` with the shutdown token. Sensitive |
| `launchpad_control` | `{url, token}` with the control token. Sensitive. `url` is `https` |

## Simulation state

Whether a simulation runs is kept in a DynamoDB table of this instance, made by
`tf/state.tf`:

* The name is `<launchpad_demo_id>-<suffix>-state`, with the same suffix as the other
  resources, so two instances never share it.
* `PAY_PER_REQUEST`, partition key `id` (a string), one item (`id = simulation`) with
  `running` (a boolean) and `updated`, and the `init_*` attributes of the
  [Initialise claim](#the-initialise-claim). No deletion protection and no point-in-time
  recovery, so `terraform destroy` removes it. Launchpad's tags come from the
  provider's `default_tags`.

How it is used (`internal/simstate`, `Pipeline.StartSimulation`):

* **A start claims first.** It is a conditional `UpdateItem`: `running` absent or
  `false` becomes `true`. Only the winner starts the engine. If the engine fails to
  start, the claim is released.
* **A loser is told, and changes nothing.** `POST /api/simulation/start` answers `200`
  with `{"started": false, "running": true}`, and the rate it carried is not applied.
  The winner's answer is `{"started": true, "running": true}`. A second start is no
  longer a `409`. (A `409` remains for a start that meets the one-shot seed, which holds
  the generator for a moment.)
* **A stop writes `running=false`**, after the engine has stopped, so the cost stops
  first. The Stop button and the control hook use the same call.
* **Fail closed.** If DynamoDB cannot be reached, the start fails with `503` and a
  fixed sentence the page shows ("the simulator was not started: the simulation state table could
  not be reached"). A stop whose record cannot be written still stops the engine, and says so
  ("the simulator stopped, but the stop could not be recorded in the state table").
* **No AWS text reaches a client or the log panel.** An AWS error names the role, the account and
  the table. `simstate.Dynamo` logs the cause, with the call it belongs to, through
  `logging.ProcessOnly` (the process log, which only the account's owner reads) and returns
  `simstate.ErrUnavailable`; the pipeline turns every store failure into one of two fixed
  sentences. A test makes the store answer with a real AccessDenied and checks that no answer and
  no log-panel line has `arn:`, the account, the role or the table name.
* **A stop does not wait behind a start.** See [Control hook](#control-hook): it cancels the
  start's claim and the engine's load, and goes on after a second.
* **A claim whose answer was lost is recovered.** If the claim commits and the reply is lost,
  the start fails and the table says running with no engine here. The next start finds exactly
  that (claim lost, no engine running), resets the record and claims again. Tested with a store
  that commits and then fails.
* **Restored as stopped.** When setup attaches the simulator, a stored
  `running=true` is reset to `false` (and logged): the task is new, and a billed
  cluster never resumes a load nobody asked for.
* **A stale record does not block.** If the table says `running` and no engine runs in
  this task (the engine stopped itself after repeated database errors), a start resets
  the record and claims it again.

### The Initialise claim

The Initialise step (see [design.md](design.md#initialise)) keeps its claim in the same item, in
attributes that begin `init_`. It adds no table, no call and no permission.

| Attribute | Holds |
|---|---|
| `init_status` | `loading`, `stopped` or `done`. Absent, or empty (a claim a stop gave back before its load began), means not initialised. |
| `init_gen` | The ECS task id whose MySQL holds the history. Another task's record counts as none. |
| `init_run` | The name of the load that owns the claim, new at each press. Every write is conditional on it. A record without it (written before the field) is owned by the empty name. |
| `init_start` | The simulator's start date, fixed at the first claim. |
| `init_seed` | The generator's seed, fixed with it. |
| `init_months`, `init_rows`, `init_elapsed_ms` | The checkpoint: months written, rows written, time spent. |

* **Claim first.** `SetInit` is a conditional `UpdateItem`, on `init_status` absent or empty (`attribute_not_exists(#s) OR #s = :none`), or on the
  status, generation and run the press read. Of two presses one wins, and a load that was superseded
  cannot overwrite the one that follows.
* **Same calls.** It uses `GetItem` (strongly consistent) and `UpdateItem`, which the role has. The
  contract test that keeps the role and the calls the same still holds.
* **No AWS text.** A failure is `simstate.ErrUnavailable`, and the pipeline answers with
  `ErrInitStateUnavailable` (`503`, "the history was not loaded: the simulation state table could not
  be reached"). A failed load says `InitFailedMessage`. `errortext_test.go` covers the press.
* **Not set by Launchpad.** There is no hook that starts it and no token for it. The stop path (the
  Stop button and the control hook's `SetSimulatorState Stopped`) ends a load, as it ends a simulation.
* **Not a simulation.** It never touches `running`.

### The scenario claim

The "Normal day?" scenario (see [design.md](design.md#normal-day)) keeps its claim in the same item,
in attributes that begin `scn_`. It adds no table, no call and no permission: the same `GetItem` and
`UpdateItem`, so the role and the contract test are unchanged.

| Attribute | Holds |
|---|---|
| `scn_status` | `running` or `stopped`. Absent means never run. |
| `scn_gen` | The ECS task id whose MySQL holds the scenario's rows. Another task's record counts as none. |
| `scn_run` | The name of the run that owns the claim, new at each start. Every write is conditional on it. |
| `scn_day` | The Tuesday played, kept when it ends, so the next run plays the following one. |
| `scn_fail`, `scn_speed`, `scn_started_ms` | The failure toggle, the clock's speed, and the wall time the clock started at 07:30. |

* **Claim first.** `SetScenario` is a conditional `UpdateItem` on `scn_status` absent, or on the status,
  generation and run that were read: of two presses one wins and the loser is told (`409`). A record that
  says `running` with no run in this process is stale (the task ended, or a reply was lost) and is taken
  over, as the simulator's is.
* **Stopped everywhere.** The Stop button and the control hook's `SetSimulatorState Stopped` end the
  scenario as they end a simulation or a load, and record `stopped`. If that cannot be recorded they say
  so (`500` from the hook). `POST /shutdown` and `Close` stop it too.
* **Not set by Launchpad.** No hook starts it. It never touches `running` or `init_*`.
* **No AWS text.** As for the others: `simstate.ErrUnavailable`, then `ErrScenarioStateUnavailable` (`503`,
  "the scenario was not started: the simulation state table could not be reached").
* **No new setting.** It needs no environment variable, output or permission; `contract_test.go` is
  unchanged. The check's queries run in the DuckDB container as any query of the DuckDB page does.

The state is one task's: the service allows one task at a time (`desired_count = 1`,
`deployment_maximum_percent = 100`). A second task, which the service never makes, would
see the table's claim and not its engine.

## The task role

The task has a role, `aws_iam_role.task`, with one inline policy: `dynamodb:GetItem` and
`dynamodb:UpdateItem` on **the state table's ARN only**, and only for the one item the server
uses, through the condition `ForAllValues:StringEquals` on `dynamodb:LeadingKeys` with the key
`simulation` (`local.state_item_key` in `tf/state.tf`, `simstate.ItemID` in the code). No other
action, no other resource, no other item. The server calls only those two, so `PutItem`, which
the standard for demos lists, is not granted (the standard allows a subset); a contract test
(`TestTheTaskRoleAllowsExactlyWhatTheStateStoreCallsOnItsOneItem`) keeps the role, the calls
and the key in step, so adding a call without the permission, or a key that drifts, fails a
test and not a launch. The ECS execution role is unchanged.

This replaces "the app has no AWS permissions". What it exposes, plainly:

* ECS gives a task's role to **every container in the task**, and serves the credentials to
  each at the task metadata address (`169.254.170.2`, at the path in
  `AWS_CONTAINER_CREDENTIALS_RELATIVE_URI`). The DuckDB container runs **the operator's SQL**.
* **That SQL is expected to be able to read the role's credentials.** Each step was read in the
  code and the links checked on the pinned DuckDB (1.5.2); only the metadata address itself, which
  exists only on ECS, was not reached:
  * `getenv('AWS_CONTAINER_CREDENTIALS_RELATIVE_URI')` returns the path (tried), and
    `read_text('/proc/self/environ')` returns the whole environment (tried). So does
    `/proc/1/environ`, the agent's, which the same user can read (from the code and the Dockerfile:
    the agent is the entry point, so PID 1).
  * `read_text('http://169.254.170.2' || that path)`, through `httpfs`, which the session loads,
    fetches the credentials.
* The agent strips only `PIMS_AGENT_TOKEN` from the environment it gives DuckDB
  (`withoutAgentToken`). **That hides nothing**: the agent is PID 1 of the container, and
  `/proc/1/environ` holds its whole environment, token included.
* The same session already puts the **Tableflow API key and secret** where SQL can use them (it
  creates the Iceberg secret with `CLIENT_SECRET`), and the agent token is readable as above. The role adds a third secret to that set, and the narrowest one: with it
  one can read and update the one item of the state table, which holds a `running` flag and the Initialise claim. A
  stolen credential cannot touch another item, another table or another service.
* **Approved members, not only the owner, can now open the demo and run that SQL.** A person
  Launchpad lets in with a signed link has the same query window as its owner.
* The same is true of MySQL and Connect for the credentials endpoint, but they run no
  operator-supplied code.

Cheap hardening was looked at on the pinned DuckDB and **not done**, since it changes DuckDB's
configuration: `enable_external_access=false` blocks `getenv`,
the local files and every HTTP read, which the Iceberg queries need; `disabled_filesystems` of
`LocalFileSystem` blocks `/proc` and keeps HTTP, but not `getenv`, and stops DuckDB spilling to its
temp directory. The real fix is a DuckDB container that has no task role, which is a separate ECS
task, or no task role at all.

Nothing here lets the app create or delete a resource (`ErrManaged`).

## Control hook

`POST https://<domain>/control` is how Launchpad gives the running demo a command. It is
the control hook of Launchpad's design (`launchpad_control`):

```
POST /control
Authorization: Bearer <control token>
{"code": "SetSimulatorState", "body": "Stopped"}
```

* The route is outside the cookie gate, like `/shutdown`, and takes only the bearer
  token, compared in constant time. The control token is `random_password.control_token`
  (`CONTROL_TOKEN` in the secret, `PIMS_CONTROL_TOKEN` in the server). It is not the access
  token, the shutdown token or any other, and it is in no URL.
* The whole request is read through a **16 KiB** limit, and more is `413`, before anything is
  decoded. The `body` field may hold at most **4096 bytes** (not characters): more is
  `400 invalid_body`, for any command. The code must match `^[A-Za-z][A-Za-z0-9]{0,63}$`. Fields
  the server does not know are ignored, so a newer Launchpad can add one. Anything after the
  object, a closing brace included, is `400 invalid_request`.
* **A command answers within 9 seconds**, inside the 10 that Launchpad waits. A command that has
  not finished by then is answered `500 {"error": "the command did not finish in time"}`, never
  `502`, `503` or `504`, which Launchpad reads as "the demo did not answer". Commands are
  idempotent, so one that finishes after the answer was given does no harm.
* A stop is not held up by a start in progress. A start can take 5 seconds to claim and 30 to
  read the database, so the stop abandons the start's claim and cancels the engine (which cancels
  a load in progress), waits for the start at most 1 second, and goes on. A start that was
  cancelled gives its claim back and answers `409`. The hook reports `applied` for it: a start in
  flight is something stopped.
* No answer carries AWS text. A failure is one of this server's own sentences, and the cause goes
  to the process log (`CloudWatch`), not the log panel.
* Commands are a table (`commands` in `internal/server/control.go`): a new code is one entry.

| Answer | When |
|---|---|
| `200 {"status": "applied", "message": "…"}` | The simulation, the history load or the scenario was stopped |
| `200 {"status": "noop", "message": "…"}` | None was running, or setup has not got as far as a simulator. A second stop is a `noop` |
| `400 invalid_body` | The body is not `Stopped` (in particular `Started`, which is never done: starting is a person's choice), or is over 4096 bytes |
| `400 invalid_request` | Not JSON `{code, body}`, or a code that does not match the pattern |
| `401` | Wrong or missing token |
| `413 too_large` | The request is over 16 KiB |
| `501 unknown_command` | The code is not in the table |
| `500 {"error": "…"}` | It tried and failed, for example the table could not be written (the engine has stopped), or it did not finish in 9 seconds. The text is fixed. Never `502`, `503` or `504` |

`SetSimulatorState` with `Stopped` is idempotent, and goes through the same path as the
Stop button: the engine stops, then `running=false` is written. A history load, if one runs, is
stopped too and recorded `stopped`, so Initialise can resume it; `applied` says something was stopped.

## Resources

`GET /api/resources` (behind the cookie gate) lists the demo's Confluent Cloud objects,
each with a link into the console, for the **Resources** page:

```json
[{"group": "Confluent Cloud", "name": "Kafka cluster lkc-…", "kind": "kafka-cluster",
  "url": "https://confluent.cloud/…", "description": "…", "verified": false}]
```

They are built in one file, `internal/server/consolelinks.go`, from ids the server was
given: the environment, the Kafka cluster, the Schema Registry cluster and the topics. An id that
goes into an address must match `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$` (`PathEscape("..")` is
`..`, so escaping is not enough); a link built from one that does not is left out, with a warning
that names the kind of id and not its value. The page renders a link only for an address that
starts with `https://confluent.cloud/`. The
UI lists them by group, opens each in a new tab (`rel="noopener noreferrer"`, the
external-link icon last), and shows an **Unverified** pill beside each link whose
`verified` is false, with a note at the top of the page.

### Console links

Confluent does not document its console's addresses, and nothing in this repository
confirms one. Every pattern below is therefore **unverified**. Before the Resources page
ships, open each against a live console and see that it lands where it says. Then flip its
flag in `consolelinks.go` (`environmentVerified`, `clusterVerified`, `topicVerified`),
update `TestNoConsolePatternIsVerifiedYet`, and write the date here. A pattern that does
not work is replaced by the nearest page that does (environment, then cluster).

| Resource | Pattern (`confluent.cloud` is the host) | Opens | Confirmed | Date |
|---|---|---|---|---|
| Environment | `/environments/<env>/clusters` | the environment's cluster list | no | |
| Kafka cluster | `/environments/<env>/clusters/<lkc>` | the cluster | no | |
| Topic | `/environments/<env>/clusters/<lkc>/topics/<topic>/overview` | the topic | no | |
| Tableflow, per topic | the topic pattern above | the topic page. **No direct Tableflow link is known**; the row says so | no | |
| Schema Registry | the environment pattern above | the environment page. **No direct Schema Registry link is known**; the row says so and shows the `lsrc-` id | no | |

The Tableflow and Schema Registry rows use the nearest page above and say so. The `lsrc-`
id is passed to the server (`PIMS_SCHEMA_REGISTRY_CLUSTER_ID`) so the row names it, and so a
confirmed pattern can use it without a Terraform change.

## UI

* **Rail.** Console, Resources, Initialise, DuckDB and Simulate are the pages, in that order;
  Metrics, Logs and Data flow are the drawers. Console and Resources stay first, as in every
  Launchpad demo.
* **Initialise** is the page where an administrator presses the one-time load of the history
  (see [design.md](design.md#initialise)) before publishing the demo in Launchpad. It starts
  only on that press. The demo cannot tell an administrator from a member, so it does not hide the
  button: the claim makes a second press harmless, and Launchpad's hiding of an unpublished
  instance is what keeps members out until then. The tour does not mention it: a member sees an
  instance that is already initialised.
* **Narrate** is a button in the top bar. It starts a guided tour (`frontend/src/tour.ts`,
  on `libs/guide`) only when pressed, never by itself. The tour waits for setup, asks the
  person to register a patient and book an appointment for that patient (the app
  announces `patient-created`, `patient-found` and `appointment-created` events), explains
  the simulator and that a second Start is ignored without starting one, shows the Data
  flow and Metrics drawers, puts a ready-made query for that patient in the DuckDB editor,
  says that Tableflow lags writes by minutes and to run again, and ends on Resources.
* The tour's targets are `data-tour="…"` attributes. The editor takes its SQL from a
  `pims:set-query` window event (`{sql}`, with the `{patients}` placeholders), because there
  is no API to set it.

## Access

The UI can run SQL in a session that holds the Tableflow credentials, so it is
not open.

Transport:

* Everything people and Launchpad send to the demo goes over HTTPS.
* A CloudFront distribution answers on its own `*.cloudfront.net` name and
  certificate, so the demo needs no domain.
* CloudFront redirects HTTP to HTTPS, caches nothing, and passes everything on
  to the app.
* CloudFront reaches the application load balancer through a VPC origin. The
  load balancer is internal and has no address on the internet. It lets in
  only the security group CloudFront puts in the VPC.
* The one plain-HTTP hop, from CloudFront to the load balancer, stays inside
  the VPC.
* Nothing can reach the task but the load balancer.

The link, in two modes. The key `launchpad_access_public_key` decides which, and an
empty key is the behaviour PIMS had before links expired, exactly:

| | Key is `""` (legacy) | Key is set (signed) |
|---|---|---|
| Who sets it | Nobody: an older Launchpad, or none | Launchpad, from its `AccessSigningKey` |
| `launchpad_url` | `https://<domain>/?access=<access token>` | `https://<domain>/`, with no token |
| `?access=` accepts | the raw access token | a signed link only. **The raw token is refused** |
| Cookie value | a hash of the token, for 7 days | `<exp>.<mac>`, with `Max-Age = exp - now` |

Signed mode (`internal/server/accesslink.go`, the design's "Access links"):

* A link is `https://<domain>/?access=v1.<payload>.<signature>`. The payload is JSON
  `{"aud","exp"}`, the signature is ECDSA P-256 over SHA-256 of the payload's bytes, both
  base64url without padding.
* The gate checks, in order: at most 512 bytes and three parts with `v1`; strict base64url
  (padding refused); the signature over the payload **as sent** (it never re-encodes the
  JSON); then `aud` is a string and equals `PIMS_LAUNCHPAD_AUD`; `exp` is an integer and in
  the future; and `exp - now` is at most 24 hours and 5 minutes. Any failure is `401`.
* A token with a `\r` or `\n` in it is refused before it is decoded: Go's base64 decoder skips
  both, so it would give one token a second spelling.
* The lifetime cap is compared in whole seconds (`exp - now > 86400 + 300`, after checking that
  `exp` is in the future), so no `exp`, even one near the top of the integer range, can overflow it.
* On success it sets the cookie `<exp>.<hex HMAC-SHA256(access token, "session:" + exp)>`
  and redirects to the same address without `access`. A link can be used again until it
  expires.
* **The link is looked at first.** On a `GET` with `?access=`, a valid link is redirected away
  with a fresh cookie even if the browser already has a good cookie, so a live link never stays in
  the address bar or the history. A link that is not valid beside a good cookie is ignored and
  the cookie serves the request. (In the legacy mode the cookie still comes first, as it always
  did.)
* The cookie is checked on **every request**: `exp` must be in the future **and no more than 24
  hours and 5 minutes away**, and the MAC must match, compared in constant time. The cap matters
  because the access token is the cookie's key: someone who still holds an old legacy link has the
  token, and could compute a cookie for any `exp` they chose. The access token is the key and is in
  no URL.
* **The access token is made again when an instance moves between the modes.** The public key is
  a keeper of `random_password.access_token`, but only when it is set, so legacy to signed (and
  back) replaces the token and kills the old link's token, while a legacy instance's ordinary
  update keeps the token it has. Checked with the real `random` provider: giving a password that
  already exists `keepers = { signed = ... }` in every mode would have shown "forces replacement"
  for every existing instance on its first update, even while it stayed legacy.
* The event stream (`/api/events`) ends at the cookie's `exp`. The browser's reconnect is
  then refused with `401`.
* A key that is set but does not parse stops the server starting. It never falls back to the
  raw token.
* There is no key rotation: the public key is part of the running configuration. A new
  Launchpad key means updating this instance.
* The golden vector of the design is in `accesslink_test.go`, with its accept and refuse
  table.

Legacy mode:

* Terraform makes a random access token. `launchpad_url` is
  `https://<domain>.cloudfront.net/?access=<token>`.
* The server sets a `Secure`, `HttpOnly` cookie from the token. It knows the
  viewer used HTTPS from the `CloudFront-Forwarded-Proto` header.
* The server then redirects to a URL without the token.

In both modes:

* Anything else gets 401, with three exceptions: `/healthz`, which is for the load
  balancer, and `POST /shutdown` and `POST /control`, which want their own bearer tokens.
* There is no IP allow list. CloudFront would need a WAF web ACL in
  `us-east-1` for that.

## Images

`.github/workflows/pims-images.yml` builds three images and publishes them to
the GitHub Container Registry. Each is tagged with the commit SHA and `latest`.

* `ghcr.io/<owner>/pims-server`
* `ghcr.io/<owner>/pims-connect`
* `ghcr.io/<owner>/pims-duckdb`

Packages start private. Do one of these:

* Make them public once (Package settings → Change visibility).
* Give Terraform `registry_credentials_secret_arn`.
