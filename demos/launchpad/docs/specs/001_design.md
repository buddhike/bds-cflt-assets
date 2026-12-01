# Launchpad design

Launchpad implements the original overview, which is no longer in the
repository. This document is the contract the segments of the build follow.

## Decisions that interpret the overview

Each row is one decision, with the reason for it.

| Topic | Decision | Why |
|---|---|---|
| Deployment tool | Terraform. The CloudFormation wording in the overview (lines 8-10) is superseded by lines 20-22. | The later lines are specific, and the PIMS demo is Terraform. |
| Where demos live | `DemosPath` stack parameter, default `demos`. A demo is a direct sub directory that has a `tf/` directory. | PIMS lives in `demos/pims`. Set `DemosPath=launchpad-demos` to follow the overview literally. |
| Instances of a demo | A demo has up to 5 deployments at once, called instances. Each has its own state item, Terraform state and run. See [Instances](#instances). | Terraform state is per instance, so deployments of one demo no longer share it. |
| Who signs in | One person, the owner (`SuperUserEmail`). The overview's registration and review list are not built. | The code goes to one phone number, so only its holder can sign in. |
| Sign in | The owner types their phone number. If it matches the number in a Secrets Manager secret, a one-time code is texted to it through SNS. The page is always told that a code was sent. | The recipient's DMARC policy, `p=reject`, dropped SES mail from a `confluent.io` address. This supersedes the overview's emailed OTP and `@confluent.io` registration. |
| Credentials store | KMS encrypted blob in DynamoDB. | The overview says DynamoDB for storage. KMS keeps the secret off the page and out of backups in plain text. |
| Language | Go, on the `provided.al2023` runtime (x86_64), as three programs: `api`, `runner` and `sitedeployer`. | The overview says the functions are written in Python. That was changed on request. One static binary per function starts fast, and the runner needs no interpreter next to Terraform. |
| Terraform compute | Lambda, container-less. The binary is downloaded to `/tmp`, checksum pinned. A new invocation resumes a run that hits the Lambda time limit and was interrupted. | The overview says Lambda for compute. Terraform is idempotent, so resuming is safe. |
| Updating a demo | A new `terraform apply` updates a running demo in place. It applies the commit now at the tip of `DemosRepoRef`. The demo is not torn down first. | Destroying and launching again loses whatever the demo holds outside its Terraform, and takes much longer. Terraform's own plan already works out what to change. |
| Front end hosting | S3 + CloudFront. `/api/*` goes to an HTTP API. | Serverless, one origin, so no CORS. |

## Architecture

```
Browser ── CloudFront ──┬── S3 (React build)
                        └── /api/* ── HTTP API ── Lambda api ──┬── DynamoDB (single table)
                                                               ├── SNS (OTP text) + Secrets Manager (the number)
                                                               ├── KMS (credentials)
                                                               └── async invoke ── Lambda runner
                                                                                     ├── GitHub (demo source, read only)
                                                                                     ├── S3 (terraform state)
                                                                                     └── terraform → the demo's resources
```

Tags:

* Everything Launchpad creates carries `launchpad:managed=true`.
* Everything a demo creates carries `launchpad:managed=true` and
  `launchpad:demo=<id>`.

## Code

Launchpad is one Go module in `backend/`. A program in `cmd/` only reads its
environment and hands events to a package in `internal/`.

The programs:

| Program | Package | Does |
|---|---|---|
| `cmd/api` | `api` | HTTP API behind API Gateway: routing, sessions, JSON |
| `cmd/runner` | `runner` | Applies or destroys one demo, in slices of at most one invocation |
| `cmd/sitedeployer` | `site` | The `SiteContent` custom resource: copies the React build to the site bucket and empties the bucket on delete |

The rest of `internal/` is what the programs share:

* `auth`, `sms`, `users`, `credentials`, `catalog`, `runs`, `github`, `source`,
  `terraform`, `db`, `metrics` and `config`.
* `demoif`: the demo interface check.
* `services`: the AWS clients and settings, each behind a small interface so
  tests can replace it.

`db` takes conditions and updates as Go values, not expression strings:

* The values are `db.Equal`, `db.OneOf` and the `Add` of a `db.Update`.
* `db.Dynamo` turns them into DynamoDB expressions.
* `db.Memory` evaluates them directly. Logic that depends on conditional writes
  (one run at a time, the 5 guesses of a code) is therefore tested without a
  database.
* The tests of `db`, and every other package's tests, also run against a real
  DynamoDB when `LAUNCHPAD_DYNAMODB_ENDPOINT` names one, for example DynamoDB
  Local. That keeps `db.Memory` honest.

## DynamoDB (single table `pk`/`sk`)

The table holds these items:

| pk | sk | Attributes |
|---|---|---|
| `USER#<email>` | `PROFILE` | `role` (`admin`), `createdAt`. Only the owner has one |
| `USER#<email>` | `CREDS` | `ciphertext` (KMS), `apiKeyHint` (last 4), `updatedAt` |
| `OTP#owner` | `OTP` | `salt`, `hash`, `attempts`, `sentAt`, `hourStart`, `hourCount`, `ttl` |
| `SESSION#<sha256 token>` | `SESSION` | `email`, `ttl` |
| `CATALOG` | `DEMO#<id>` | `name`, `description`, `path`, `ref`, `version`, `latest`, `needsConfluent` |
| `CATALOG` | `META` | `refreshedAt`, `ref` |
| `DEMO#<id>` | `STATE` | The `default` instance of the demo. `status`, `runId`, `ref`, `version`, `prevRef`, `prevVersion`, `prevPath`, `prevNeedsConfluent`, `launchedBy`, `credsOwner`, `url`, `error`, `logTail`, `resumes`, `updatedAt`, `label`, `createdAt` |
| `DEMO#<id>` | `STATE#<instance>` | Any other instance of the demo. The same attributes |

* Time to live (`ttl`) is enabled on the table, so OTPs and sessions expire.
* Deletion is lazy, so a read of an expired item must still check `ttl`.
* The key schema and the index are unchanged by instances. Only the sort key of
  an extra instance is new, so no item is rewritten.
* `Query(pk=DEMO#<id>, sk begins_with STATE)` returns every instance of a demo.
  The instance is read from the sort key and is not an attribute. Launchpad keeps
  only the keys `STATE` and `STATE#<instance>`, and lists instances oldest first
  by `createdAt`. An item with no `createdAt` sorts first.
* `label` and `createdAt` are absent on items written before instances existed.
  A reader treats a missing `label` as empty and a missing `createdAt` as 0.

## Sign in

### `POST /api/auth/start {phone}`

The page asks for the owner's phone number.

1. Normalise the number: drop spaces, dashes, dots and brackets.
2. Require E.164, or answer `400 invalid_number`. This check looks only at the
   input.
3. Read the number from the secret `SIGN_IN_SECRET`. It is E.164, as a plain
   string or a one-entry JSON object.
4. Compare the two in constant time.
5. Only on a match, make a 6 digit OTP. Publish it to the secret's number with
   SNS, as a transactional message.

**The answer is always `202 {sent: true}`**, so it cannot be used to find the
number. These cases all end the same way:

* a wrong number
* a limit (30 s between sends, 10 per hour)
* a secret that is not set up
* a failed send
* a crash

The reason is logged and counted in `SignInNotSent{reason}`. The number is never
logged.

### `POST /api/auth/verify {otp}`

* The OTP is valid for 10 minutes and 5 guesses.
* It is stored as `HMAC-SHA256(salt, otp)` and compared in constant time.
* On success, the API creates the owner's profile if it is missing (`admin`).
  It then creates a session for `SuperUserEmail`.

### The session

* The session is an opaque 32 byte token in an `HttpOnly; Secure;
  SameSite=Strict` cookie.
* Only the token's hash is stored.
* Mutating calls also require the `X-Launchpad: 1` header.

## HTTP API

The routes, and who may call each:

| Method and path | Who | Does |
|---|---|---|
| `POST /api/auth/start`, `/api/auth/verify`, `/api/auth/logout` | anyone | sign in |
| `GET /api/me` | session | the user, and whether credentials are saved |
| `GET/PUT/DELETE /api/credentials` | session | Confluent Cloud key. `GET` never returns the secret |
| `GET /api/demos` | session | catalog merged with each demo's state |
| `POST /api/demos/refresh` | admin | re-read the repository now |
| `GET /api/demos/{id}` | session | one demo with its log tail |
| `POST /api/demos/{id}/launch` | session | start `terraform apply` of the `default` instance |
| `POST /api/demos/{id}/update` | launcher or admin | re-read the repository, then start `terraform apply` of the new commit on the running `default` instance |
| `POST /api/demos/{id}/teardown` | launcher or admin | start `terraform destroy` of the `default` instance |
| `POST /api/demos/{id}/instances` | session | launch a new instance. The optional body `{"label": "..."}` names it |
| `GET /api/demos/{id}/instances/{instance}` | session | one demo, with that instance's log tail |
| `POST /api/demos/{id}/instances/{instance}/launch` | session | retry a failed launch of that instance |
| `POST /api/demos/{id}/instances/{instance}/update` | launcher or admin | as `update`, for that instance |
| `POST /api/demos/{id}/instances/{instance}/teardown` | launcher or admin | as `teardown`, for that instance |

The routes without an instance act on `default`. They keep a page that was
opened before instances existed working.

A call that names an instance that is not deployed answers `404`, including an
instance id that Launchpad could not have made. The one exception is `launch` of
`default`, which creates it. `GET /api/demos/{id}` names no instance and answers
`200` with a `null` `state` when `default` is not deployed.

`POST /api/demos/{id}/instances` answers `400 invalid_label` for a label that is
not text, is over 40 characters or has a control character or a format character
(such as a zero width space or a right to left override). It answers `409
too_many_instances` when the demo has 5.

Each demo in `GET /api/demos`, `GET /api/demos/{id}` and the answers of the
routes above has:

* `instances`: the state of every instance, oldest first, without log tails
* `state`: the state of the instance the route names, with its log tail. A route
  that names none gets `default`. In `GET /api/demos` it has no log tail. It is
  `null` if `default` is not deployed

Each state carries its `instance` and `label`. Besides the stored fields, it
carries two flags:

* `canUpdate`: the user may update the demo, as for teardown.
* `updateAvailable`: the demo is `running` or `update_failed`, follows the
  interface, and its `version` is behind the catalog's. The page uses it to offer
  an update.

## Demo lifecycle

An instance is deployed at most once at a time. Its deployment is its `STATE`
item, `DEMO#<id>` / `STATE` or `DEMO#<id>` / `STATE#<instance>`. The `status`
attribute says where the instance is in the lifecycle. Each instance has its own
lifecycle, and the rest of this section is about one instance:

```mermaid
stateDiagram-v2
    [*] --> NotDeployed
    NotDeployed: not deployed (no STATE item)
    NotDeployed --> launching: launch
    launching --> running: apply succeeded
    launching --> launch_failed: apply failed
    launch_failed --> launching: retry launch
    running --> updating: update
    updating --> running: apply succeeded
    updating --> update_failed: apply failed
    update_failed --> updating: retry update
    updating --> updating: resume (time limit, up to 8 times)
    launching --> launching: resume (time limit, up to 8 times)
    running --> tearing_down: teardown
    launch_failed --> tearing_down: teardown
    update_failed --> tearing_down: teardown
    teardown_failed --> tearing_down: retry teardown
    tearing_down --> teardown_failed: destroy failed
    tearing_down --> tearing_down: resume (time limit, up to 8 times)
    tearing_down --> NotDeployed: destroy succeeded (STATE deleted)
```

The statuses, what each means and what the user can do:

| Status | Meaning | What the user can do |
|---|---|---|
| absent | Nothing is deployed. The demo is in the catalog only | Launch |
| `launching` | A runner is applying Terraform | Wait. The page shows the log tail |
| `running` | Applied. `url` holds `launchpad_url` | Open it, update it to a newer version, or tear down |
| `launch_failed` | The apply failed or could not start. `error` says why | Retry the launch, or tear down what was partly created |
| `updating` | A runner is applying a newer commit to a demo that was running. `url` still holds the old address | Wait. The page shows the log tail |
| `update_failed` | The apply of the newer commit failed or could not start. `error` says why. The demo is partly updated and may not work | Retry the update, or tear down |
| `tearing_down` | A runner is destroying | Wait |
| `teardown_failed` | The destroy failed. Resources may remain | Retry the teardown |

### Instances

A demo can have several deployments at once. Each is an **instance**.

| Term | Meaning |
|---|---|
| Instance id | Matches `^[a-z0-9][a-z0-9-]{0,14}$`. Launchpad generates it: 6 random lower-case hex characters |
| `default` | The instance of every deployment made before instances existed. It is never generated |
| Label | Optional text of at most 40 characters, set when the instance is created. It tells instances apart on the page |
| Limit | At most 5 instances of a demo (`runs.MaxInstances`), failed ones included |

What each instance owns:

| Resource | `default` | Any other instance |
|---|---|---|
| State item | `DEMO#<id>` / `STATE` | `DEMO#<id>` / `STATE#<instance>` |
| Terraform state in S3 | `demos/<id>/terraform.tfstate` | `demos/<id>/instances/<instance>/terraform.tfstate` |
| `launchpad_instance_id` variable | `default` | `<instance>` |
| `launchpad:instance` tag | not set | `<instance>` |

Rules:

* `default` keeps the keys it always had. A demo launched before instances
  existed is found, updated and destroyed as before.
* Every transition below applies to one instance. Its conditional writes are on
  that instance's item, so instances run in parallel and none blocks another.
* Only `POST /api/demos/{id}/instances` creates an instance with a generated id.
  `POST /api/demos/{id}/launch` creates `default` if it is absent. No other id can
  be created by naming it.
* The limit counts every instance of the demo, whatever its status.
  * A launch counts them before it writes, and refuses a demo that is full.
  * Launches at the same moment each see room, so a launch counts again after it
    writes. If the demo is then over the limit, the launch deletes its own item
    before any runner starts and answers `409 too_many_instances`.
  * A demo therefore does not keep more than 5. Two launches that race for the last
    place can both withdraw, and the person launches again.
  * If the item cannot be deleted because the table fails at that moment, it ends
    `launch_failed` with an error, and no runner starts. The demo is then over the
    limit. Until a tear down brings it back, no instance of it can be retried or
    launched (`409 too_many_instances`), and any instance can be torn down.
* Each click of **Launch another** is a new instance. Two clicks start two
  deployments, up to the limit.
* The `launchpad:instance` tag is not set on `default`. Adding it would change
  the tags of every demo that is already running on its next update.
* A Launchpad from before instances cannot see a `STATE#<instance>` item. After a
  rollback, the other instances keep running and cannot be updated or torn down
  until the newer version is deployed again.

### Launch

1. `POST /api/demos/{id}/launch` reads the demo from the cached catalog. It
   refuses:
   * a demo that does not follow the interface (`invalid_demo`)
   * a user with no saved key, for a demo that needs Confluent Cloud
     (`credentials_required`)
   * a new instance when the demo already has 5 (`409 too_many_instances`)

   `POST /api/demos/{id}/instances` does the same with a new instance id, and
   `POST /api/demos/{id}/instances/{instance}/launch` retries a failed one.
2. It writes the instance's `STATE` item with `status=launching`, a fresh
   `runId`, and `ref` and `path` copied from the catalog entry. The write
   succeeds only if the item is absent or `launch_failed`. Otherwise the answer
   is `409 not_launchable`.
   * Only `default` may be absent. Any other instance must exist and be
     `launch_failed`.
   * `label` and `createdAt` are set when the instance is created. A retry
     keeps both.
3. It starts the runner asynchronously. If the runner cannot start, the item
   goes straight to `launch_failed` and the answer is `502 runner_unavailable`.
4. The runner applies the demo (see [Runner](#runner)). It ends the run with
   `running` and the `launchpad_url`, or with `launch_failed` and an error.

### Retry a failed launch

A retry is a new launch, not a continuation.

* It starts again from step 1, with a new `runId`, `resumes` back at 0 and the
  error cleared.
* Terraform state is kept in S3, so the apply carries on from what the failed
  run created.

Each catalog entry also carries `latest`:

* `latest` says whether the entry's `ref` was the tip of `main` when the
  repository was last read.
* The demo list shows the short `ref` and this flag, so it can be up to
  `CacheSeconds` out of date.
* When `DemosRepoRef` is not `main`, a refresh makes one more call to resolve
  `main`. If that fails, `latest` is false and the refresh still succeeds.

A retry runs the commit `ref` of the **cached** catalog entry, not the tip of
`DemosRepoRef`.

* The cache is re-read when a demo listing finds it older than 10 minutes
  (`CacheSeconds`), or when an admin calls `POST /api/demos/refresh`.
* The launch call itself never refreshes it.
* To run a fix just pushed to GitHub, refresh the catalog and then retry.
* The `ref` is fixed for the whole run, including its resumed slices. One run
  never changes version part way through.

### Update

A demo is updated when anything in its directory has changed in the repository
after it was launched.

The repository is shared by every demo. Its commit `ref` changes with every push
and says nothing about one demo. Each catalog entry therefore also has a
`version`:

* `version` is Git's id of the demo's directory at that `ref`. It comes from the
  tree listing the refresh already reads.
* It changes when, and only when, something at or below the directory does.
* The `STATE` item keeps the `ref` and `version` that were applied.
* When the catalog entry's `version` differs from the state's, the page says an
  update is available.
* A state or catalog entry without a `version`, from before versions were kept,
  is compared by `ref` instead.
* A deployed demo stays on the version it was launched or last updated at until
  somebody asks for an update.

Steps of an update:

1. `POST /api/demos/{id}/update`, or the same under `/instances/{instance}`,
   needs the person who launched the instance, or the admin, as teardown does
   (otherwise `403`). It answers `404` when the instance is not deployed. It
   answers `409 not_updatable` unless the instance is `running` or
   `update_failed`.
2. It first re-reads the repository, as `POST /api/demos/refresh` does. A commit
   pushed a moment ago is found without waiting for `CacheSeconds`.
   * If the repository cannot be read, the answer is GitHub's own failure (`502`,
     with its message) and the demo is untouched.
   * The launch call does not re-read the repository. It still uses the cached
     catalog.
3. It refuses these cases:
   * A demo that is no longer in the repository: `409 demo_removed`. Tear it
     down.
   * A demo that no longer follows the interface: `invalid_demo`.
   * A `running` demo whose `version` is already the new one: `409 up_to_date`.
     A click that has nothing to apply does not start a run.

   An `update_failed` demo can always be retried, even at the same `ref`.
4. A demo that needs Confluent Cloud, at the old commit or the new one, is
   applied with the key of the person who launched it, and with no one else's.
   * An update creates and changes things. Another person's key would be pointed
     at resources in an account that is not theirs.
   * If the launcher has no saved key, the answer is `409 credentials_required`.
     The launcher saves one and tries again.
   * A teardown only deletes. It also accepts the key of whoever asks, so that a
     demo can always be removed.
   * A `credsOwner` already recorded is not enough, because the key may have been
     deleted since.
   * An admin who updates another person's demo therefore spends that person's
     saved key, as a teardown does.
5. It sets `status=updating` with a fresh `runId`. It copies `ref`, `version` and
   `path` from the new catalog entry.
   * `needsConfluent` becomes true if the old code or the new code needs a key,
     and stays true after that.
   * `launchedBy` and `url` are left as they are.
   * `error` and the log are cleared.
   * The write succeeds only from `running` or `update_failed`. Otherwise the
     answer is `409 not_updatable`.
6. The runner applies the new commit (see [Runner](#runner)). The outcome is one
   of:
   * `running`, with the `launchpad_url` the demo now prints. The old address
     stays if the demo prints none.
   * `update_failed`, with an error. A failed update keeps the old `url`, since
     the demo is probably still there.

   The shutdown hook is **not** called: it is for destroying.

#### Failure before Terraform applies anything

The request also stores the code the demo was at: `prevRef`, `prevVersion`,
`prevPath` and `prevNeedsConfluent`.

An update can fail **before** Terraform applies anything because:

* the runner could not start
* the commit does not download
* the commit does not follow the interface
* `terraform init` fails

In that case the state goes back to the previous code.

* Nothing was changed, so the demo is still what it was.
* The commit that broke the update does not become the code a teardown tries to
  use.
* `update_failed` with the old `ref`, and a newer `ref` in the catalog, says an
  update is available.

A failure after the apply has begun, in this slice or an earlier one, leaves the
new `ref`. Terraform may have changed some of it.

#### Retry a failed update

* A retry is a new update. It uses the commit at the tip of `DemosRepoRef` at
  that time, which may be newer than the one that failed.
* As with a retry of a failed launch, Terraform state is in S3 and the apply
  carries on from there.
* A teardown after an update that failed while applying destroys with the `ref`
  of that update, the last code that was applied, in whole or in part.
* A broken commit that fails only once Terraform has begun (a plan error, for
  example) can therefore stop a teardown too. Push a fix and update, then tear
  down.

#### Accepted as they are

Two things are accepted, because Launchpad has one signed-in owner:

* The request names no commit. It applies whatever is at the tip of
  `DemosRepoRef` when it is handled. The branch's own review rule controls that,
  as for a launch.
* Any launcher's update forces the repository to be re-read, as an admin's
  refresh does, at a cost of a few GitHub calls.

#### Safe updates

Terraform decides what an update does, so a demo author makes the change safe.
A change to a resource that cannot be changed in place makes Terraform destroy
and create it. Check `terraform plan` for such changes before merging a change
to a demo that people have running.

### Teardown

1. `POST /api/demos/{id}/teardown`, or the same under `/instances/{instance}`,
   needs the person who launched the instance, or the admin. It is allowed from
   `running`, `launch_failed`, `update_failed` and `teardown_failed`. Otherwise the answer is `409 not_tearable`.
2. It sets `status=tearing_down` with a fresh `runId`.
   * The `ref` is **not** changed, so the destroy uses the code that was last
     applied.
   * A demo that needs Confluent Cloud is destroyed with the key of the person
     who launched it, or else the key of the person tearing it down.
3. Before it destroys anything, the runner asks a demo that wants it to shut
   itself down (see [Shutdown hook](#shutdown-hook)).
4. On success, the runner deletes the instance's `STATE` item, and the instance
   is gone. On failure, the status is `teardown_failed`.

### State machine

Transitions are conditional writes, so two clicks cannot start two runs:

* launch: from absent or `launch_failed` to `launching`
* update: from `running` or `update_failed` to `updating`
* teardown: from `running`, `launch_failed`, `update_failed` or
  `teardown_failed` to `tearing_down`
* the runner moves `launching` to `running` or `launch_failed`, `updating` to
  `running` or `update_failed`, and `tearing_down` to absent or `teardown_failed`

`runId` is a fresh id per request. A runner whose `runId` no longer matches the
item exits, so a stale invocation never changes a newer run.

## Runner

Steps of a run:

1. Load the instance's `STATE` item and check `runId`. The event names the demo
   and the instance. An event with no instance is for `default`.
2. Download Terraform (once per container) and verify its SHA-256.
3. Download the demo source at the `ref` recorded when the run was requested. That
   `ref` is the commit SHA of `DemosRepoRef` at that time, so teardown uses the
   code that was applied. A launch, a retry and an update each record a new one.
4. Check the interface below, write the backend file, run `terraform init`.
5. Run Terraform:
   * For a teardown that is not a resumed slice, first call the demo's shutdown
     hook if it has one.
   * Then run `apply -auto-approve` or `destroy -auto-approve`, with a deadline.
   * At the deadline, Terraform gets SIGINT and 90 s to stop.
   * If it has not finished, the runner re-invokes itself with `resumes + 1`, up
     to 8 times.
6. After an interrupted run, the state lock may be stale. The runner clears it
   with `force-unlock`. This is safe because the `runId` proves no other run of
   this instance is active.
7. On success, read `launchpad_url` with `terraform output`.

Secrets reach Terraform only as process environment (`TF_VAR_*`, and
`CONFLUENT_CLOUD_API_KEY`/`_SECRET`). The log tail is scrubbed of them.

## Demo interface

A demo directory has `tf/`. It may also have `demo.json` with `name`,
`description` and `tags`.

* The tags name the Confluent Cloud products the demo shows.
* The dashboard lists them on the demo's card.
* At most 8 tags are kept, 40 characters each.
* Anything that is not a list of strings is ignored.

Launchpad passes these variables, as `TF_VAR_*`:

| Variable | Type | Required | Value |
|---|---|---|---|
| `aws_region` | string | yes | the region Launchpad is deployed in |
| `launchpad_tags` | map(string) | yes | apply to every resource that takes tags, for example as provider `default_tags` |
| `launchpad_demo_id` | string | no | the directory name |
| `launchpad_instance_id` | string | no | the instance id: `default` or 6 hex characters. See [Instances](#instances) |
| `launchpad_ref` | string | no | the commit SHA the demo was downloaded at (the `ref` of the run). A demo that publishes an image per commit can use it as the image tag, so an update deploys the images of the commit it applies |
| `confluent_cloud_api_key`, `confluent_cloud_api_secret` | string, sensitive | no | the launching user's saved key. A demo that declares them needs one |

Outputs and backend:

* The demo must declare the output `launchpad_url`: a string, the URL the user
  opens, empty if there is none.
* The demo may declare `launchpad_shutdown` (see
  [Shutdown hook](#shutdown-hook)).
* The demo must not declare a `backend`. Launchpad supplies an S3 backend, at
  `demos/<id>/terraform.tfstate` for `default` and at
  `demos/<id>/instances/<instance>/terraform.tfstate` for any other instance.

Instances of one demo run side by side in one AWS account and one Confluent
Cloud organisation. A demo therefore:

* names every resource so that two instances never collide. The existing demos
  use `<launchpad_demo_id>-<random_id>`, and the `random_id` is made in the
  instance's own Terraform state, so each instance gets its own
* sets no fixed name that is unique per account or organisation, such as an S3
  bucket, an IAM role or a Confluent Cloud environment
* may use `launchpad_instance_id` instead, for example in a label

### Shutdown hook

A demo can have things outside its Terraform that must be undone before Terraform
can delete what it made. For example, PIMS switches Tableflow on for the topics
that Terraform owns, and Terraform cannot delete a topic that has it.

Such a demo declares the optional output `launchpad_shutdown`, a sensitive JSON
string:

```json
{"url": "https://<demo>/shutdown", "token": "<secret>"}
```

Before `terraform destroy`, the runner:

1. Reads the output, after `init`, from the state in S3.
2. Sends `POST <url>` with `Authorization: Bearer <token>`.

Constraints on the request:

* The `url` must be `https`. The token travels with the request, so a demo whose
  output says otherwise is not called.
* The request has no redirects and 65 seconds.

What the runner does with each answer:

| The demo answers | The runner |
|---|---|
| any 2xx | destroys |
| 502, 503, 504, or no answer at all, three tries 5 seconds apart | destroys. Nobody is behind the gateway, and a demo that is gone must still be destroyable |
| anything else, such as a 500 with `{"error": "..."}` | does not destroy. The run ends `teardown_failed` with the demo's message, and the person retries the teardown |
| an unusable output | logs why and destroys |

Rules for the demo:

* To say "I tried and failed", answer with a status other than 502, 503 and 504.
* The call must be safe to repeat.
* A teardown resumed in a later slice does not ask again.
* The token is hidden in the run's log and in the error.

### Changes

Each change to the contract, and whether it is compatible with demos that are
already deployed:

| Date | Change | Compatible |
|---|---|---|
| 2026-12-01 | New optional variable `launchpad_instance_id`. New tag `launchpad:instance` on instances other than `default`. New state key `demos/<id>/instances/<instance>/terraform.tfstate` for those | Yes. A demo that does not declare the variable ignores it. `default` keeps its state key and its tags, so a running demo is updated and destroyed as before |

## Observability

Both Lambdas emit CloudWatch Embedded Metric Format lines in the `Launchpad`
namespace. The metrics are:

* `SignInStarted`, `SignInFailed`, `UserRegistered`
* `DemoLaunchRequested`, `DemoLaunchSucceeded`, `DemoLaunchFailed`
* `DemoUpdateRequested`, `DemoUpdateSucceeded`, `DemoUpdateFailed`
* `DemoTeardownRequested`
* `TerraformSeconds`

The CloudFormation template creates one dashboard with those metrics. It also
shows Lambda, HTTP API, DynamoDB, SNS text message and CloudFront health.

## Build order

The build proceeds in this order:

1. Backend foundations: config, table access, metrics, tests.
2. Auth and users.
3. Credentials.
4. Catalog and demo source.
5. Runs and the runner.
6. API handler.
7. CloudFormation template and deploy script.
8. React front end.
9. PIMS Launchpad demo (see `demos/pims/docs/specs/launchpad.md`).
