---
name: demo-builder
description: How to build a demo that Launchpad can launch and tear down in this repository. Use when creating a new demo under demos/, converting an existing app into a Launchpad demo, changing a demo's tf/ directory, access gate, shutdown hook, image workflow, or user interface and styling, or debugging a demo that fails to launch or destroy.
---

# Building a Launchpad demo

Launchpad (`demos/launchpad`) launches a demo into an AWS account with `terraform apply` and removes it with `terraform destroy`, from a Lambda. A demo is therefore **a Terraform root module plus whatever it deploys**. In this repository that is a Go web service in an ECS task behind CloudFront, with Confluent Cloud resources made by the `confluent` provider.

The authoritative contract is `demos/launchpad/docs/specs/001_design.md` ("Demo interface", "Shutdown hook") and `demos/launchpad/README.md` ("Adding a demo"). The design is `001_design.md`; the overview it implements is no longer in the repository. `demos/launchpad/backend/internal/demoif/demoif.go` is the check Launchpad actually runs, so when the docs and the code differ, the code wins.

Two finished demos are the reference. Copy their shape rather than inventing one:

| | `demos/automated-api-diagnosis` | `demos/pims` |
|---|---|---|
| Good model for | The simplest case: one container, nothing to undo on destroy | Several containers in one task, a shutdown hook |
| Design doc | `docs/specs/launchpad.md` | `docs/specs/launchpad.md` |
| Terraform | `tf/` (`confluent.tf`, `flink.tf`, `network.tf`, `cloudfront.tf`, `ecs.tf`, `secrets.tf`, `outputs.tf`, `variables.tf`, `versions.tf`, `tests/`) | same layout, plus `launchpad_shutdown` in `outputs.tf` |

## 1. Layout of a demo

```
demos/<id>/
  demo.json         {"name": "...", "description": "...", "tags": [...]}   (optional for Launchpad, but always write it, with tags)
  tf/               Terraform. Required
  cmd/server/ …     the app (Go module, UI embedded in the binary)
  frontend/         the UI. Follows the visual design (section 10): src/graphite.css is a copy of libs/design/graphite.css
  docker/Dockerfile the image
  docs/specs/launchpad.md   design: what runs where, setup order, shutdown, env contract, access
  CLAUDE.md, README.md
.github/workflows/<id>-image.yml   publishes the image (outside the demo dir)
```

* `<id>` is the directory name: `^[a-z0-9][a-z0-9-]{0,30}$`, so lower case, digits, hyphens, **31 characters at most**. It ends up in tags, state keys and AWS names.
* Launchpad only discovers a directory that has a `tf/` directory with `.tf` files.
* `demo.json` `name` ≤ 80 characters, `description` ≤ 500.
* `demo.json` `tags` is an array of strings that advertises the **Confluent Cloud products the demo demonstrates**, so a reader can see at a glance what it shows. Launchpad does not read it yet (it ignores unknown keys), so it costs nothing to add and is the one place the list lives. Rules:
  * Use only names from this vocabulary, spelled exactly like this, so that tags stay filterable: `Apache Kafka`, `Schema Registry`, `Apache Flink`, `Tableflow`, `Kafka Connect`, `Stream Governance`, `Stream Lineage`, `ksqlDB`, `Cluster Linking`, `Lightning Tables`. If the demo shows a Confluent Cloud product that is not listed, add the product's official name here in the same change.
  * Tag what the demo **uses and lets the viewer see working**, not everything Terraform happens to create. A Kafka cluster is there for every demo, but a service account, an API key or a role binding is plumbing and is never a tag. Check `tf/` (`confluent_flink_statement` → `Apache Flink`, `confluent_schema` → `Schema Registry`, a Tableflow API key or the app enabling Tableflow → `Tableflow`, `confluent_connector` → `Kafka Connect`) and the app's code and design doc.
  * Self-managed pieces inside the task (the Kafka Connect and Debezium containers in `pims`) are not Confluent Cloud products. Tag `Kafka Connect` only for a fully managed connector (`confluent_connector`).
  * List the most prominent product first, without duplicates, and keep the list short (normally 2 to 5). Current examples: `pims` is `["Apache Kafka", "Schema Registry", "Tableflow"]`, `automated-api-diagnosis` is `["Apache Kafka", "Schema Registry", "Apache Flink"]`.
  * When a change adds or removes a product from a demo, update its `tags` in the same commit.
* Launchpad downloads `demos/<id>/` from GitHub **at a commit**, so a demo does not exist for Launchpad until it is committed and pushed to the branch the stack reads (`DemosRef`, default `main`). The catalog is cached for 10 minutes; an admin's refresh re-reads it. A retry of a failed launch reuses the cached commit, so after pushing a fix, **refresh the catalog and then retry**. Teardown uses the commit that was last applied.

## 2. The Terraform interface (what Launchpad checks)

`demoif.Check` reads only the **top-level** `tf/*.tf` files (subdirectories such as `tf/flink/` are extracted and usable, but are not scanned). It fails the demo, with `invalid_demo`, if:

* `variable "aws_region"` or `variable "launchpad_tags"` is missing.
* `output "launchpad_url"` is missing.
* a `backend "..." {` block exists. Launchpad supplies an S3 backend, at `demos/<id>/terraform.tfstate` for the `default` instance and at `demos/<id>/instances/<instance>/terraform.tfstate` for any other.
* only one of `confluent_cloud_api_key` / `confluent_cloud_api_secret` is declared. Declare both or neither.

Launchpad passes these as `TF_VAR_*`:

| Variable | Notes |
|---|---|
| `aws_region` | Where Launchpad runs. Use it for the AWS provider **and** the Confluent cluster, and check Confluent features (for example Flink: `confluent flink region list --cloud AWS`) exist there |
| `launchpad_tags` | `map(string)`. Put it in the AWS provider's `default_tags` so everything is tagged `launchpad:managed=true` and `launchpad:demo=<id>`, and `launchpad:instance=<instance>` for an instance other than `default` |
| `launchpad_demo_id` | Optional. Give it a default equal to the directory name so `terraform validate` and tests work without Launchpad |
| `launchpad_instance_id` | Optional. `default`, or 6 hex characters: which instance of the demo this is. Give it the default `"default"` if you declare it. A demo does not need it, because the random suffix below already tells instances apart |
| `launchpad_ref` | Optional, default `""`. The commit SHA Launchpad downloaded the demo at. Use it as the image tag (`coalesce(var.image_tag, var.launchpad_ref, "latest")`): a `latest` tag never changes the task definition, so an update would not redeploy |
| `confluent_cloud_api_key`, `confluent_cloud_api_secret` | Optional, `sensitive`. Declaring **both** makes Launchpad require the user to have saved a key before launching, and it sets `CONFLUENT_CLOUD_API_KEY/SECRET` in the environment too. Teardown uses the launching user's key |

Outputs: `launchpad_url` (required string, empty allowed) and the optional `launchpad_shutdown` (section 5). Other outputs are free; the existing demos expose IDs and the log group for debugging.

Rules that follow from how the runner works:

* **Idempotent and repeatable.** A run is limited to 15 minutes per Lambda invocation, but Launchpad interrupts Terraform at the limit (SIGINT) and resumes it in a new invocation, up to 8 times. A slow `apply` is fine; a non-repeatable one is not. Never use `local-exec` that cannot be re-run.
* **No local tools.** The runner is a `provided.al2023` Lambda with Terraform downloaded to `/tmp` (the version Launchpad pins in `internal/terraform/terraform.go`; so keep `required_version = ">= 1.10.0"`, not an exact version). There is no Docker, shell tooling, `aws` CLI or Go toolchain for `local-exec` to rely on. Do everything with providers. Providers are downloaded on each run, so keep the set small (the demos use `aws`, `confluent`, `random`, and `time` where needed).
* **Everything must be destroyable.** `terraform destroy` runs with no human. No manual resources, and set deletion so nothing lingers: for example `recovery_window_in_days = 0` on Secrets Manager secrets, a VPC of the demo's own so nothing is left behind. Prefer no NAT gateway (cost): a public IP on the task, with the security group allowing only the load balancer in.
* **Resource names must not collide.** Confluent environment and service account names are unique per organisation, so build names from `"${var.launchpad_demo_id}-${random_id.suffix.hex}"`. A demo can run several times at once (instances), in one AWS account and one organisation, and each instance makes its own `random_id` in its own state, so the suffix keeps them apart. Give **every** resource that has an account-wide or organisation-wide name that suffix. Never set a fixed one, such as an S3 bucket name or an IAM role name.
* **Instances are separate deployments.** Each has its own VPC, load balancer, CloudFront distribution and, in most demos, Confluent Cloud environment, so the account's limits cap how many can run. Never keep anything in a place that two instances share, such as a fixed S3 object key.
* **Secrets never in the task definition.** Anyone who can describe the task reads it. Put them in one Secrets Manager secret and inject them with the task's `secrets` (`<arn>:<KEY>::`). Mark outputs that carry secrets `sensitive`. Launchpad scrubs known secrets from the log tail, but do not rely on it.
* **IAM.** The runner's role defaults to `AdministratorAccess`, but the operator may narrow it with `DemoDeployPolicyArn`. Create only what the demo needs and keep IAM to the ECS execution role (see `tf/ecs.tf`); the app itself should get no AWS permissions unless it truly needs them.
* **Confluent ordering gotchas** (all learned in the existing demos; see their `tf` comments): API keys take ~30 s to become valid (`time_sleep`); register a topic's Avro schema **before** creating the topic when Flink will read it; the service account needs `EnvironmentAdmin` and, for Flink, `FlinkAdmin` plus `CloudClusterAdmin` on the cluster; Flink statements must `depends_on` the tables they read; delete Flink statements before the compute pool and the service before the cluster.

## 3. Running the app: the proven pattern

Follow `demos/automated-api-diagnosis/tf` (single container) or `demos/pims/tf` (sidecars):

```
Browser ─HTTPS─► CloudFront ─VPC origin─► internal ALB :80 ─► ECS Fargate task (app :8080)
```

* **Image.** Build it in GitHub Actions and publish to `ghcr.io/<owner>/<id>` (copy `.github/workflows/automated-api-diagnosis-image.yml`: `linux/amd64` because Fargate runs `X86_64`, tags `sha`, branch, `latest`; **no path filter**, because Launchpad deploys the image tagged with the commit it downloaded, which is the head of the demos branch whatever it changed). Terraform takes `image_registry` and `image_tag` variables, and uses `launchpad_ref` as the tag when `image_tag` is null. GHCR packages start **private**: either make the package public once, or set `registry_credentials_secret_arn`. Workflow commits use the `repo:` prefix. Pin action versions by SHA as the existing workflows do.
* **HTTPS without a domain.** CloudFront on its own `*.cloudfront.net` certificate, no caching (`CachingDisabled`), the `AllViewerAndCloudFrontHeaders` origin request policy, `redirect-to-https`, `compress = false`. It reaches the **internal** ALB through `aws_cloudfront_vpc_origin`; the ALB admits only the `CloudFront-VPCOrigins-Service-SG` security group. Copy `cloudfront.tf` and `network.tf` almost verbatim. Launchpad calls the shutdown hook over HTTPS only, so this is not optional if the demo has a hook.
* **Long-lived streams.** CloudFront waits 60 s for an origin, and the ALB idle timeout is set to 120 s. A response that keeps sending is not idle, so for Server-Sent Events ping every ~15 s.
* **Health.** `GET /healthz` returns 200 with no authentication. The target group checks it, and `aws_ecs_service` uses `wait_for_steady_state = true`, so **Terraform waits until the app is healthy** and `launchpad_url` is only reported for a working demo. Add a deployment circuit breaker so a task that cannot start (such as a private image) fails the apply instead of waiting out the timeout.
* **One task.** `desired_count = 1`, `deployment_maximum_percent = 100`, `deployment_minimum_healthy_percent = 0`, if two copies would double traffic to a billed cluster.
* **Logs.** A CloudWatch log group (14 days) with `awslogs`; output its name.
* **Configuration contract.** The app reads its configuration from environment variables named `<PREFIX>_…` (secrets from Secrets Manager). Document them in a table in `docs/specs/launchpad.md` and **add a `contract_test.go`** that fails when the variables in `tf/ecs.tf` and the server's config disagree. Both demos have one. Redact secrets in the config's `String`/`LogValue`.
* **State is in memory.** A replaced task starts from defaults. If that matters, say so in the design doc as a known limit rather than adding storage.
* **Simulators start by themselves** (an `AUTOSTART` default of true) so the demo is meaningful when the user opens the link. A Flink anomaly detector with a five-minute baseline is the model: tell the user in the UI how long until something interesting happens.

## 4. Access: the UI is not open

A demo's UI usually controls something billed, so it is gated. Copy `internal/server/http.go` of either demo:

1. Terraform makes `random_password.access_token` (32 chars, `special = false`) and stores it in the secret.
2. `launchpad_url` = `https://<cloudfront domain>/?access=<token>`, marked `sensitive` (`terraform output -raw` still reads it).
3. The server accepts `?access=<token>` on a GET, sets a `Secure; HttpOnly` cookie derived from it (it knows the viewer used HTTPS from the `CloudFront-Forwarded-Proto` header) and redirects to the same URL **without** the token. Compare in constant time.
4. Everything else gets 401, except `/healthz` (the load balancer) and `POST /shutdown` (bearer token, if there is a hook).
5. State-changing requests also need a custom header (`X-APIDIAG`, `X-PIMS` style) as a CSRF guard, and the server bounds what the browser may set (rates, sizes) since the cluster is billed. Names and paths are not the browser's to set.

## 5. Shutdown hook: only if the app creates things Terraform does not own

If Terraform owns everything and the app creates nothing, **do not add a hook** (automated-api-diagnosis has none). Add one when the app changes things that block `terraform destroy`; the existing example is PIMS switching on Tableflow, which stops Terraform deleting the topics.

Declare a sensitive output holding JSON:

```hcl
output "launchpad_shutdown" {
  value     = jsonencode({ url = "https://${aws_cloudfront_distribution.demo.domain_name}/shutdown", token = random_password.access_token.result })
  sensitive = true
}
```

Before `destroy` (but not when resuming a later slice) the runner sends `POST <url>` with `Authorization: Bearer <token>`: no redirects, 65 s, `url` must be `https`. The app must answer:

| Answer | Runner does |
|---|---|
| any 2xx | destroys |
| 502, 503, 504 or no answer (3 tries, 5 s apart) | destroys. The app is gone, and a gone demo must still be destroyable |
| anything else | **does not destroy**; the run ends `teardown_failed` showing the app's message; the person retries |
| unusable output | logs and destroys |

So:

* Answer **500** with `{"error": "..."}` when you tried and failed. Never 502/503/504 for that: Launchpad would destroy anyway.
* Answer within about 50 s (CloudFront waits 60).
* The call is **idempotent** (it may be repeated after a failure). An already-undone thing counts as done.
* The bearer token is the access token; the cookie and the `?access=` form do not count.
* After shutdown the app must not start work again.
* Never delete anything Terraform owns from the app (PIMS returns `ErrManaged` in server mode). The app undoes only what it did itself, and Terraform must not manage those resources (PIMS's `contract_test.go` checks that no `confluent_tableflow_topic` is in `tf/`).

### Control hook

A demo can also offer a control hook (`launchpad_control`) that lets the admin stop its simulations without a teardown. It is optional. The request, answers and commands are in `demos/launchpad/docs/specs/001_design.md` ("Control hook").

### Lifecycle: launched, then published

An instance is `launched` when it exists, and `published` when the admin has pressed Publish in Launchpad. Until then only the admin sees and opens it. Members see only published instances. Publishing is an optional `publishedAt` on the instance, not a status. It needs a running instance, an update keeps it, and a teardown request clears it. Launchpad is the only gate: a demo cannot tell an admin from a member, because an access link carries no role. See "Publish" in `001_design.md`.

### Initialise step: only if the demo needs setup

If a demo has to prepare itself, such as loading data, follow this convention. Launchpad does not check it.

* A button in the demo's own UI, pressed by the admin after launch and before publish.
* It runs once. Keep that fact in the demo's own persisted state, such as its DynamoDB item, so a restart or a second click does not repeat it.
* It never starts by itself. A person presses it. This keeps the "no autostart" standard.
* The demo cannot tell who presses it. If the admin publishes first, a member could press it, and the once-only state stops only a repeat.

## 6. Build order for a new demo

1. **Design first.** Write `docs/specs/launchpad.md`: diagram of what runs where, setup order, what undoes what at shutdown, the env contract, access, image, regions, known limits. Both existing demos have exactly these sections.
2. **App**: server with `/healthz`, the access gate, config from env, a `contract_test.go`, then the UI embedded in the binary. Build the UI on the shared design system from the first commit (section 10), not restyled afterwards.
3. **Dockerfile** and the image workflow. Mind cgo (`confluent-kafka-go` needs a glibc build with `CGO_ENABLED=1`, as in automated-api-diagnosis' Dockerfile) and `.dockerignore` for `tf`, `docs`, `.git`.
4. **Terraform**: `versions.tf` (providers, `default_tags = var.launchpad_tags`), `variables.tf`, `confluent.tf`, `network.tf`, `cloudfront.tf`, `secrets.tf`, `ecs.tf`, `outputs.tf`. Put a header comment on each file saying what it is for and why.
5. **Terraform tests** in `tf/tests/*.tftest.hcl` with `mock_provider`s, checking the task definition: secrets are injected, ports and image are right, the service waits for the tables it reads.
6. **`demo.json`** (name, description and `tags` from section 1), `README.md`, `CLAUDE.md` (copy the structure of the existing ones: what it is, commands, architecture, invariants, conventions).
7. **Verify locally, then push, refresh, launch** (below).

## 7. Verify

From `demos/<id>` (no cloud account needed for these):

```sh
go vet ./... && go test -race ./...
(cd frontend && npm ci && npm run build)
../../libs/design/sync.sh --check && node ../../libs/design/contrast.mjs   # the UI's stylesheet is the shared one
(cd tf && terraform init -backend=false && terraform validate && terraform test)
docker build -f docker/Dockerfile -t <id> .
```

Also check the interface the way Launchpad does: `cd demos/launchpad/backend && go test ./internal/demoif/...`, and read `demoif.Check` against `tf/*.tf` by eye if in doubt.

Then, to prove it works in the cloud: push, make the image package public (or give it credentials), open Launchpad, click **Refresh** (admin), **Launch**, open the URL, then **Tear down** and confirm no `launchpad:demo=<id>` resources remain (the Confluent environment and the AWS tag are the two places to look). Launch, tear down, launch again: the second launch proves repeatability. Then prove the update: push a change inside the demo's directory, click **Update** (or **Check for update**) on the card, and confirm the running demo changed without being torn down. An update is an `apply` over live resources, so read `terraform plan` for a resource that would be destroyed and created.

## 8. Debugging a failed run

* The demo page in Launchpad shows the **log tail** of the run and the `error`. The runner logs are in the `runner` Lambda's CloudWatch group.
* `invalid_demo` → section 2's list. `credentials_required` → the demo declares the Confluent variables and the user has not saved a key.
* `launch_failed` then retry: the retry runs the **cached** commit. Refresh the catalog first.
* `update_failed`: the update applied the newest commit and failed. A failure before Terraform changed anything (init, the interface check) leaves the demo at the code it had, so it can still be torn down. A failure while applying leaves the new commit, so fix the demo, push, and press **Retry update**, which reads the repository itself. `up_to_date` means nothing inside this demo's directory changed since it was applied. `credentials_required` on an update means the **launcher** has no saved key.
* Apply stuck on the ECS service: the task cannot start or never passes `/healthz`. Check the log group the demo outputs; for a private GHCR image, the circuit breaker should have failed it with an image pull error.
* `teardown_failed` with a message from the app: the shutdown hook answered something other than 2xx/502/503/504. Fix the cause and retry teardown, which asks the hook again.
* `teardown_failed` otherwise: Terraform could not delete something. Common causes are a Confluent resource still in use (Tableflow on a topic, a Flink statement running on the pool) or a dependency order. Retry first, since many deletes are eventually consistent.
* A stale state lock after an interrupted run is cleared by the runner itself (`force-unlock`); do not clear it by hand.

## 9. Conventions in this repository

* Commit messages follow the `git-commit-message` skill: `<asset>: <type>(<scope>): <summary>`, where `<asset>` is the demo's directory name (`repo:` for the image workflow and anything outside a demo), and one commit per asset. Scopes the demos use: `server`, `frontend`, `tf`, `docker`. A change to the shared stylesheet is `repo: …(design)` and is its own commit, with the copies it syncs going in the apps' commits.
* Review Go changes with the `go-code-reviewer` agent, and everything with the `security-reviewer` agent before a commit (`.claude/agents/`).
* Log with slog, sentence-case messages. Never log secrets, tokens or the Launchpad URL.
* Comments say why, as the existing Terraform does; keep the design doc and `CLAUDE.md` in step with the code in the same change.

## 10. The user interface: follow the visual design

Launchpad and every demo share one look and one set of controls, so that opening a demo from Launchpad feels like the same product. The contract is `demos/launchpad/docs/specs/002_visual_design.md` ("Graphite"); read it before writing any UI. The stylesheet that implements it is `libs/design/graphite.css`. When they disagree about a value, the stylesheet wins and the document gets corrected.

**Set up (any framework: both React and Svelte demos exist):**

1. `npm i @fontsource-variable/ibm-plex-sans @fontsource/ibm-plex-mono`. The stylesheet's `@font-face` rules resolve them; never load fonts from a CDN, since a demo must work offline.
2. Add the app to `apps` in `libs/design/sync.sh`, run `libs/design/sync.sh`, and commit `frontend/src/graphite.css`. The copy exists because the Docker build context is the demo's directory and cannot see `libs/`. **Never edit the copy**: change `libs/design/graphite.css`, run the sync, and commit both. CI (`design-check.yml`) fails when a copy differs.
3. `import './graphite.css'` first in the entry file. Your own CSS comes after it and only adds layout.
4. `<body class="dense">` in `index.html`. Demos are compact; only Launchpad is comfortable.
5. `<meta name="color-scheme" content="light dark">`. The page follows the OS theme. There is no in-app toggle.

**Rules:**

* **No colour of your own.** No hex, `rgb()`, `rgba()`, `hsl()` or named colour in CSS, in a Svelte `<style>`, in SVG attributes or in JavaScript. Use `var(--text)`, `var(--surface)`, `var(--accent)`, `var(--s1)`…`var(--s5)`, `var(--code-*)`. A chart or editor theme that needs a colour in JS reads it with `getComputedStyle(document.documentElement).getPropertyValue('--s1')` (re-read it on a theme change). Fonts and radii are tokens too (`--font`, `--mono`, `--r-md`).
* **Use the shared components as they are:** `button` (`.primary`, `.danger`, `.quiet`, `.link`, `.sm`), `.field`, `.pill`, `.tag`, `.notice`, `.card`/`.panel`, `.kpi`, `.health`, `.steps`, `table.data`, `.log`/`.code`, `.statusbar`, `.rail`. Do not redefine a shared class in your CSS; if one is wrong or missing, fix `libs/design/graphite.css` for every app.
* **The shell is fixed.** The top bar is the shared `.topbar`: the Launchpad mark, `Launchpad / <demo name>`, the tabs, a status `.pill`, the main actions at the right. Do not draw your own logo or header. A demo that can also run outside Launchpad shows the `Launchpad /` prefix only when Launchpad launched it.
* **Status language.** Green (`.ok`) is running or healthy, the accent (`.busy`, pulses) is in progress, amber (`.warn`) means a person has something to do, red (`.danger`) is failed. Every status is a `.pill` with a word, never a coloured dot alone, and an in-progress word ends in `…`.
* **Destructive actions** are confirmed inline (the question, a `.danger` button, Cancel), not in a dialog.
* **Charts** use `--s1`… in order, `--grid` for grid lines and `--text-3` for axes, with a legend and an `aria-label`. Never a status colour for a series that is not a status.
* **Layout.** The page does not scroll: top bar, workbench of panels that scroll inside themselves, then `.statusbar`. Only tables, code and charts scroll sideways, inside their own box.
* **Accessible.** Keep the focus outline, use `button` and `a` (not clickable `div`s), give icon-only buttons an `aria-label`, and animate only `.pill.busy` / `.dot.busy`. Colour is never the only signal.

**Check before you commit a UI change:** the review checklist at the end of the visual design document (copy present and in sync, `dense`, shared top bar, no literal colours, pills on every status, chart legends, looks right in light and dark with the keyboard). A quick search for literal colours: `grep -rEn '#[0-9a-fA-F]{3,8}\b|rgba?\(|hsla?\(' frontend/src --include='*.css' --include='*.svelte' --include='*.tsx' --include='*.ts' --include='*.js' | grep -v graphite.css` should print nothing except the shared mark.
