# Automated API diagnosis

Ten simulated API gateway services write Kong-style access logs to Confluent Cloud.

- Flink finds the APIs whose error rate turns anomalous.
- A service health view shows them as they change.
- An AI agent can write up why.
- You can break an API: more 500s, 403s or 404s, slower responses, or an unreachable upstream.
- You can cascade the failure to the APIs that depend on it.

It is a [Launchpad](../launchpad/README.md) demo. Launch it from Launchpad and open the link.
Terraform deploys everything, including the Flink statements.

- Design: [docs/specs/launchpad.md](docs/specs/launchpad.md).
- Original brief: [SPEC.md](SPEC.md).

## Using it

The rail on the left has **Console** and **Resources**. **Narrate**, in the top bar, walks you through the demo.

| Area | What it does |
|---|---|
| Console, Simulator | One tile per API. Sliders set rates and latency. *Gateway error* toggles a gateway failure. *Depends on* sets a dependency. |
| Console, Service health | Right of the tiles. A tile turns red when Flink flags the API. Flink needs about five minutes of normal traffic first. |
| Console, AI reports | A tab next to Simulator. One report per anomaly, if an AI agent is deployed. |
| Resources | What the demo created in Confluent Cloud, each with a link into the console: the environment, cluster, topics, Flink statements and the AI agent's objects. |

- A failing dependency fails its dependents 90% of the time.
- *Start/Stop simulation* and *Reset all to defaults* are at the top of the Simulator.
- **Nothing starts by itself.** Press *Start simulation*, then wait about five minutes for the detector's baseline (30 ten-second windows) before you break an API.
- If someone else has started it already, your Start is ignored: it changes nothing, and the page shows the settings that are running. Launchpad can also stop the simulation from its list.
- The links on Resources have not been opened against a live Confluent Cloud console yet, and say so. See [docs/specs/launchpad.md](docs/specs/launchpad.md#resources).

## The AI agent

An Amazon Bedrock agent writes up each anomaly.

| Setting | Value |
|---|---|
| Model | `openai.gpt-oss-120b-1:0` (variable `bedrock_model_id`) |
| Region | `ap-southeast-2` (variable `bedrock_region`) |
| Prerequisite | Enable access to the model in the Bedrock console |
| Report limit | One per API and HTTP status every five minutes |

- Terraform makes the credential: an IAM user that may invoke only that model.
- Its key goes straight into the Flink connection. No credential is in the repository or printed. See [tf/ai.tf](tf/ai.tf).
- The report limit is `EmitAfterGap`, a custom Flink function. Its Java project is in [udf/emit-after-gap](udf/emit-after-gap).
- A GitHub workflow publishes its jar as a release and Terraform downloads it. Nothing to build or commit by hand.

## The image

`.github/workflows/automated-api-diagnosis-image.yml` publishes `ghcr.io/<owner>/automated-api-diagnosis` on every push.

- Tags: the bare commit SHA (no `sha-` prefix), the branch name, and `latest` on the default branch.
- Launchpad passes the commit it downloaded the demo at as `launchpad_ref`. Terraform uses it as the tag.
- A launch or an update therefore runs the image of that commit.
- Set `image_tag` to use another tag.

## Develop

```sh
go vet ./... && go test -race ./...                    # unit tests
cd frontend && npm ci && npm run build                 # the UI, which the server binary embeds
cd tf && terraform init -backend=false && terraform test
docker build -f docker/Dockerfile -t automated-api-diagnosis .
```

The tests need no Confluent Cloud account.
