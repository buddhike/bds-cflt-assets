# Lightning inventory

A retailer streams inventory positions to a Kafka topic in Confluent Cloud.

- Fields: `sku`, `location_id`, `quantity` (the latest quantity at that location).
- Key: the SKU and location pair.
- A Confluent Cloud **Lightning Table** on the topic makes the positions queryable with SQL.

The demo asks the table two questions at a rate you set, and charts how long each takes:

- **By SKU**: the inventory of all locations for one SKU.
- **By locations**: one SKU at a set of 1 to 50 locations.

A second part shows **read-after-write** for one position: select it, query it, sell or stock one unit (a write to Kafka), and query again to watch the table catch up.

It is a [Launchpad](../launchpad/README.md) demo. Launch it from Launchpad and open it from there: the link Launchpad makes expires after 24 hours (open the demo again from Launchpad for a new one).
[docs/specs/launchpad.md](docs/specs/launchpad.md) covers how it fits together, what was verified in Confluent's documentation and what was not.

## Using it

0. Press **Narrate** in the top bar for a guided tour of all this. It starts only when you press it.
1. Wait for **Table: Active** in the top bar. Terraform creates the table during the launch. It can take a few minutes more to become active.
2. **Catalogue**: choose its size, then press **Initialise**. This loads the catalogue and runs once.
   - An admin does this before publishing the instance in Launchpad, so members find it ready. Nothing runs until a person presses it.
   - After it has started, the button is gone and the panel shows the progress, then **Loaded**.
   - The default and the maximum are 1,000,000 SKUs at 2,000 locations (stores), each SKU stocked at about 10 of them: some 10 million positions, loaded in about 7 minutes.
   - Set fewer SKUs or locations (for example 100 SKUs at 5 locations, 288 positions) and click **Apply**. The panel shows how many positions that makes.
   - At the default density a SKU is stocked at 1 to 19 locations (mean 10), and never at more than the catalogue has.
   - **The size is fixed** once the catalogue starts to load or the events start. The table keeps its rows, so launch the demo again for another size.
   - The size and the load's progress are saved in DynamoDB, so a replaced control task still knows the catalogue was loaded.
3. **Inventory events**: set events per second (1 to 200, default 10) and **Start**. They update random positions of the catalogue.
   - If someone else has already started them, your Start is ignored: the page says so, and the rate you set is not applied.
4. **Queries**: set queries per second (1 to 1000, default 1) and **Start**. A second Start is ignored the same way, scenario by scenario.
   - The rate is split evenly between the three scenarios.
   - The charts show p50, p95 and p99 per second for 5, 15 or 60 minutes.
   - A few percent of queries ask for SKUs that do not exist.
5. **Reported by Confluent** shows the table's compute, scanned bytes and storage from the Metrics API. It is usage, not latency, and arrives minutes late.
6. **Resources** in the left rail lists the environment, the cluster, the topic, its schema and the Lightning Table, with links into the Confluent Cloud console. Confluent does not document the console's page addresses, so the links have not been checked against a live console yet, and the page says so.
7. **Inventory console**: read-after-write of one position. It needs the catalogue loaded. Click **Console** in the left rail, then:
   1. **Select** picks a random store and SKU that the catalogue stocks. The SKU and location ID show large.
   2. **Query** reads the position's quantity from the table by primary key. It shows the quantity, the time and the latency.
   3. **Sell 1** or **Stock 1** writes the quantity minus or plus 1 to Kafka. The result shows the quantity read, the quantity written, the acknowledgement time, the partition and the offset. The quantity from step 2 does not change: it is marked "Changed since this query".
   4. **Query** again to see the table reflect the write. A read right after a write may still return the old quantity: that lag is what the demo shows.
   - A list under the buttons keeps the last 8 results for the position.
   - Sell at 0 and Stock at 500 are refused. At most 5 adjustments per second.
   - The first Sell or Stock after the control task starts takes longer, because it connects to Kafka.
   - The API is `POST /api/inventory/select|query|adjust` (see the design doc).

- Nothing starts by itself. The events and the queries run until you stop them, and the cluster is billed meanwhile. Launchpad's **Stop simulations** action (for its admin) stops the events and the queries from outside; it does not stop a catalogue load.
- The query tasks measure latency from request sent to answer fully read.
- They run in the same AWS region as the cluster, so the latency includes the network.

## Scaling

Three ECS services run one image:

| Service | Role |
|---|---|
| `control` | UI, API, the table's status, the inventory console |
| `producer` | Produces events and the catalogue load |
| `query` | Runs the query load |

`producer` and `query` scale out on CPU, up to 4 and 8 tasks. They split the rate you set between them.

## The Lightning Table

- Terraform creates the table (`confluent_rtce_topic`) and removes it on destroy. There is no Launchpad shutdown hook.
- The control task reads the table's status. It shows it and keeps the loads off until the table is active.
- The control task keeps the catalogue's size and the load's progress in a DynamoDB table that Terraform makes and removes, and which loads run in a second item of it (what makes a second Start a no-op). It may read and write items of that table and nothing else in DynamoDB.
- Launchpad links to the demo with a signed link that expires, and can stop the simulations through a control hook (`POST /control`, with its own token). Both are described in the design doc ("Access").
- For the console, the control task also looks one position up in the table and writes one record at a time. It does so with the keys of its own service account (`console`), not the producers' or the query tasks'.
- Six Confluent service accounts keep each task to what it uses. See "Confluent permissions" in the design doc.

## The image

`.github/workflows/lightning-inventory-image.yml` publishes `ghcr.io/<owner>/lightning-inventory` on every push.

- Tags: the bare commit SHA, the branch name and `latest`.
- Launchpad passes the commit as `launchpad_ref`. Terraform uses it as the tag.
- A GHCR package starts private. Make it public once, or set `registry_credentials_secret_arn`.

## Develop

```sh
go vet ./... && go test -race ./...
(cd frontend && npm ci && npm run build)
(cd tf && terraform init -backend=false && terraform validate && terraform fmt -check -recursive && terraform test)
docker build -f docker/Dockerfile -t lightning-inventory .
```
