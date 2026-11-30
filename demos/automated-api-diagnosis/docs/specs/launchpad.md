# Automated API diagnosis as a Launchpad demo

The demo is a [Launchpad](../../../launchpad/README.md) demo.

* Launchpad runs `tf/`.
* `tf/` creates the Confluent Cloud and Flink resources.
* `tf/` deploys the app into ECS behind CloudFront.
* The demo began as a Wails desktop app. It was removed once Launchpad could launch the web UI.

## What runs where

```
Browser ─HTTPS─► CloudFront ─VPC origin─► internal ALB :80 ──► ECS task (Fargate): app :8080
                                                               simulator + monitor + web UI + API  (Go, ghcr.io/…/automated-api-diagnosis)
                                                                  │ produce                 ▲ consume
                                                                  ▼                         │
 Confluent Cloud   gateway-logs ──► Flink: detect_anomalies ──► api_unhealthy_events ──► (monitor tab)
                                                  │
                                                  └──► api_anomalies ──► Flink: EmitAfterGap ──► AI agent ──► Bedrock
                                                                                                   │
                                                          api_anomaly_ai_reports ──► (AI reports tab)
```

* The app is one Go binary with the Svelte build embedded. It holds:
  * the simulator, which produces Avro gateway logs to `gateway-logs`;
  * two readers that follow `api_unhealthy_events` and `api_anomaly_ai_reports` from their tails.
* The app's state lives in memory:
  * the API settings;
  * the last 500 monitor events and 200 reports, so a tab opened later catches up.
  * The Flink job emits rows for every 10-second window, so the last 500 hold each API's latest state.
  * A replaced task starts from the defaults.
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
4. **AWS.** Create the network, load balancer, CloudFront, secret, task definition and service.
   * The service waits for the two tables, so the app's readers always have a topic.
   * Terraform waits until the load balancer sees `/healthz`.

The app starts the simulation by itself (`APIDIAG_AUTOSTART`, on by default). The detector
then has a baseline by the time anyone opens the page. After about five minutes, break an API.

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
* So there is no `launchpad_shutdown` output.
* Terraform deletes the Flink statements before the compute pool.
* Terraform deletes the service before the cluster.

## Contract between Terraform and the app

Secrets come from Secrets Manager. `internal/server/contract_test.go` checks that Terraform
sets exactly what the server reads.

Environment variables of the app:

| Variable | Secret | Meaning |
|---|---|---|
| `APIDIAG_ACCESS_TOKEN` | yes | Required to use the UI. See below |
| `APIDIAG_AWS_REGION`, `APIDIAG_DEMO_NAME`, `APIDIAG_ENVIRONMENT_ID`, `APIDIAG_KAFKA_CLUSTER_ID` | | Shown in the page header |
| `APIDIAG_KAFKA_BOOTSTRAP` | | `host:port` |
| `APIDIAG_KAFKA_API_KEY`, `APIDIAG_KAFKA_API_SECRET` | yes | |
| `APIDIAG_SCHEMA_REGISTRY_URL`, `APIDIAG_SCHEMA_REGISTRY_API_KEY`, `APIDIAG_SCHEMA_REGISTRY_API_SECRET` | key and secret | |
| `APIDIAG_TOPIC` | | The simulator's topic. Default `gateway-logs` |
| `APIDIAG_AI_REPORTS` | | `true` when the agent is deployed, which `ai.tf` always does. Default `false` |
| `APIDIAG_AUTOSTART` | | Start the simulation at start-up. Default `true` |
| `APIDIAG_LISTEN` | | Default `:8080` |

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

The access token:

* Terraform makes a random access token. `launchpad_url` is
  `https://<domain>.cloudfront.net/?access=<token>`.
* The server sets a `Secure`, `HttpOnly` cookie from it. It knows the viewer used HTTPS from
  the `CloudFront-Forwarded-Proto` header.
* The server then redirects to a URL without the token.
* Anything else gets 401, except `/healthz`, which is for the load balancer.
* Requests that change something also need the `X-APIDIAG` header.
* The UI cannot ask the simulator for more than 100 events a second per API.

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
