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
2. Install the schema.
3. Register the Debezium connector.
4. Run the simulator.
5. Wait for the `<topic>-value` subjects in Schema Registry, then stop the simulator.
6. Enable Tableflow on each topic through the Confluent Cloud API
   (`POST /tableflow/v1/tableflow-topics`). Topics become Iceberg tables in
   managed storage. The call signs in with the Tableflow API key that Terraform
   made.
7. Start the Tableflow metrics monitor.
8. Let the DuckDB page attach the Tableflow catalog.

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
Authorization: Bearer <access token>
```

Authentication:

* The token is the access token.
* The cookie does not work here, and neither does the token in the address.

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
| `PIMS_ACCESS_TOKEN` | yes | Required to use the UI. See below |
| `PIMS_AWS_REGION` | | |
| `PIMS_CC_API_KEY`, `PIMS_CC_API_SECRET` | yes | The launching user's Cloud API key, for the Metrics API |
| `PIMS_ORGANIZATION_ID`, `PIMS_ENVIRONMENT_ID`, `PIMS_KAFKA_CLUSTER_ID` | | |
| `PIMS_KAFKA_BOOTSTRAP` | | `host:port` |
| `PIMS_KAFKA_API_KEY`, `PIMS_KAFKA_API_SECRET` | secret | |
| `PIMS_SCHEMA_REGISTRY_URL`, `PIMS_SCHEMA_REGISTRY_API_KEY`, `PIMS_SCHEMA_REGISTRY_API_SECRET` | secret | |
| `PIMS_TABLEFLOW_API_KEY`, `PIMS_TABLEFLOW_API_SECRET`, `PIMS_TABLEFLOW_CATALOG_ENDPOINT` | secret | |
| `PIMS_TOPICS` | | comma separated |
| `PIMS_MYSQL_ROOT_PASSWORD`, `PIMS_MYSQL_APP_PASSWORD`, `PIMS_MYSQL_DEBEZIUM_PASSWORD` | yes | |
| `PIMS_AGENT_TOKEN` | yes | Shared with the DuckDB container |
| `PIMS_LISTEN`, `PIMS_MYSQL_ADDR`, `PIMS_CONNECT_URL`, `PIMS_DUCKDB_AGENT_URL` | | Default to `:8080`, `127.0.0.1:3306`, `http://127.0.0.1:8083`, `http://127.0.0.1:8081` |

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

Token and cookie:

* Terraform makes a random access token. `launchpad_url` is
  `https://<domain>.cloudfront.net/?access=<token>`.
* The server sets a `Secure`, `HttpOnly` cookie from the token. It knows the
  viewer used HTTPS from the `CloudFront-Forwarded-Proto` header.
* The server then redirects to a URL without the token.
* Anything else gets 401, with two exceptions: `/healthz`, which is for the
  load balancer, and `POST /shutdown`, which wants the token as a bearer token.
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
