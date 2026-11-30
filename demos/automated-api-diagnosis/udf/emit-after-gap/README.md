# EmitAfterGap

A Flink process table function (PTF) for Confluent Cloud.

- It lets through the first row of each `PARTITION BY` key.
- It drops later rows until `gapSeconds` of wall-clock time pass since it last let one through.
- A sustained failure therefore produces one AI report, not one per 10-second window.

`tf/flink/ai_reports.sql` calls it:

```sql
EmitAfterGap(
  input      => TABLE api_anomalies PARTITION BY (api_id, http_status),
  gapSeconds => CAST(300 AS BIGINT),
  uid        => 'emit-after-gap-v1'
)
```

## Build

```sh
./build.sh      # test, and build target/emit-after-gap.jar (needs only Docker)
```

- It runs the tests and builds the jar in a pinned Maven image.
- The image uses Java 17 and compiles for Java 11, which Confluent Cloud runs.
- Flink is `provided`, so the jar holds only this class.

## Release

You do not publish the jar, and it is not committed. Launchpad's runner has no Java, so a workflow does it.

| Item | Detail |
|---|---|
| Workflow | `.github/workflows/automated-api-diagnosis-udf.yml` |
| Trigger | A push to `main` or `launchpad` that touches this directory |
| Steps | Build, test, publish a GitHub release |
| Release name | `emit-after-gap-<hash>` |
| Hash input | `pom.xml`, `build.sh` and `src/main/**` |
| Hash source | [`tf/modules/udf-release`](../../tf/modules/udf-release), shared by the workflow and Terraform |

- Both sides use one module, so they always agree on the name.
- A release is never replaced.
- Nothing is committed to say which jar a commit wants. Change the source and push.
- The release appears a minute or two after the push.
- A launch before then fails with a "jar not published yet" message. Launch again when the workflow finishes.
- Do not delete a release. A commit whose source hashes to it needs it.

## Deployment

`tf/ai.tf` deploys it as part of the demo.

1. It computes the release tag from this source.
2. It downloads `emit-after-gap.jar` from that release.
3. It uploads the jar with `confluent_flink_artifact`.
4. The statement from `tf/flink/create_emit_after_gap.sql.tftpl` runs:

```sql
CREATE FUNCTION EmitAfterGap AS 'org.example.EmitAfterGap' USING JAR 'confluent-artifact://<artifact id>'
```

- Renaming the class or package means changing that file too. `contract_test.go` checks.
- The function is registered once per demo.
- A new jar reaches a running demo only after teardown and a new launch.
