# Launchpad

Launches demos into an AWS account, updates them when their code changes, and
tears them down again. The design is in [docs/specs/001_design.md](docs/specs/001_design.md).

* Backend: Go on AWS Lambda, DynamoDB, SNS, Secrets Manager, KMS. See [backend/](backend).
* Front end: React. See [frontend/](frontend). Its look, and every demo's, is specified in [docs/specs/002_visual_design.md](docs/specs/002_visual_design.md).
* Deployment: one CloudFormation template, [template.yaml](template.yaml).

## Deploy

You need the AWS CLI with credentials, Go 1.26 or later, Node.js and `zip`.

```sh
scripts/deploy.sh --stack-prefix acme
```

It prints the site URL and the dashboard URL.

- CloudFormation reads the Lambda code from S3 before it creates anything.
- The script therefore first deploys a small stack, `<prefix>-launchpad-artifacts` ([artifacts.yaml](artifacts.yaml)). Its bucket holds the builds.
- `--stack-prefix` is required. It starts the name of every stack the script makes (`acme-launchpad`), so more than one Launchpad can share an account.

Options:

| Option | Meaning |
|---|---|
| `--artifact-bucket my-bucket` | Stage the builds in an existing bucket in the same region, and skip the extra stack |
| `--param SuperUserEmail=you@example.com` | The one person who can sign in. Their address names their saved credentials and demos. The template has a default |
| `--param DemosRef=launchpad` | The branch demos are read from. Default `main` |
| `--param DemosPath=launchpad-demos` | The directory whose sub directories are demos. Default `demos` |
| `--param DemoDeployPolicyArn=arn:...` | Narrow what Terraform may create and change. Default is `AdministratorAccess` |

**The sign-in phone number.**

- Codes are texted, through SNS, to the number in the Secrets Manager secret the stack creates (the `SignInSecretArn` output).
- The secret holds a placeholder. Nobody can sign in until you replace it. The script prints the command:

```sh
aws secretsmanager put-secret-value --secret-id <SignInSecretArn> --secret-string '+61400000000'
```

- Use the E.164 form: the `+` and the country code.
- Later deploys leave the value alone. You can change the number at any time, with no deploy.
- The application sends only to the number in the secret. The number a person types is compared with it and is never a destination.
- While SNS's SMS sandbox is on, verify the number there first (console: End User Messaging, SMS sandbox). Otherwise AWS must grant production access.

**Private repository.** `export GITHUB_TOKEN=...` (read-only contents access)
before running the script.

## Use

1. Open the site and enter your phone number.
   - If it is the number in the secret, a six digit code is texted to it. Enter the code to reach the demos.
   - A code works for 10 minutes and 5 guesses. A new one replaces it.
   - The page says a code was sent whatever you type, so it never shows whether a number is the right one. A wrong number gets no code.
   - If no code comes when it should, look in the API function's log for `Sign-in code not sent`. It names the reason: `too_soon`, `sign_in_unavailable` or `sms_failed`.
   - The `SignInNotSent` metric on the dashboard shows the same.
2. Save your Confluent Cloud API key under **Confluent Cloud key** if the demo needs one.
3. **Launch** a demo. When it is running, **Open demo** goes to its address. **Tear down** deletes everything it created.
   - A demo can run more than once. **Launch another** adds an instance, with an optional name to tell it from the others.
   - Each instance has its own address, log, **Update** and **Tear down**. Tearing one down leaves the others as they are.
   - A demo can have 5 instances. Each one builds its own network and, for most demos, its own Confluent Cloud environment, so the AWS and Confluent Cloud limits on those apply.
4. To change a running instance, push the change to the branch demos are read from (`main` unless you set `DemosRef`). Then click **Update** on its row.
   - The row says when a newer version of that demo is available.
   - Only a change inside the demo's own directory counts, not a push that touches other demos.
   - The repository is read now and then, so right after a push the button may say **Check for update**. Pressing it reads the repository and applies the update if there is one.
   - The update runs `terraform apply` of the new code over the running demo. It does not tear it down first.
   - If it fails, **Retry update** tries again with the newest commit. **Tear down** is still there.
   - Only the person who launched an instance, or the admin, can update it.
   - A demo that needs Confluent Cloud is updated with the launcher's saved key.

Everything Launchpad creates carries the tag `launchpad:managed=true`.
Everything a demo creates is also tagged `launchpad:demo=<id>`, and
`launchpad:instance=<instance>` for an instance that is not the `default` one.
The `default` instance is a demo that was launched before instances existed. It is not
retagged, so updating it changes nothing about its tags.

## Adding a demo

A demo is a directory under the demos path with a `tf` directory:

```
demos/<id>/
  demo.json    optional: {"name": "...", "description": "...", "tags": ["..."]}
  tf/          Terraform. Must follow the interface below
```

`<id>` is lower case letters, digits and hyphens, at most 31 characters.

Launchpad sets these Terraform variables, so declare the ones you use:

| Variable | Required | |
|---|---|---|
| `aws_region` | yes | The region Launchpad runs in |
| `launchpad_tags` | yes | Map of tags. Put it in the AWS provider's `default_tags` |
| `launchpad_demo_id` | no | The directory name |
| `launchpad_instance_id` | no | Which instance this is: `default`, or 6 hex characters. Two instances of a demo have the same code and different values |
| `launchpad_ref` | no | The commit SHA the demo was downloaded at. Use it as the image tag, so that an update deploys the images of that commit |
| `confluent_cloud_api_key`, `confluent_cloud_api_secret` | no | The launching user's key. Declare both, and Launchpad makes the user save one before launching. The Confluent provider also reads them from its environment variables |

And it reads this output:

| Output | Required | |
|---|---|---|
| `launchpad_url` | yes | Where the user goes to use the demo. An empty string is allowed |

Do not declare a `backend`. Launchpad uses an S3 backend and keeps state in the state bucket,
at `demos/<id>/terraform.tfstate` for the `default` instance and at
`demos/<id>/instances/<instance>/terraform.tfstate` for any other.

Instances of one demo run side by side in one AWS account and one Confluent Cloud organisation.
Name every resource so that two instances never collide. The existing demos build names from
`<launchpad_demo_id>-<random_id>`, and each instance makes its own `random_id`. Do not set a
fixed name that must be unique in the account or the organisation, such as an S3 bucket or an
IAM role.

- Each Lambda invocation runs for at most 15 minutes. Launchpad resumes runs, so a slow `apply` is fine.
- Make `apply` and `destroy` safe to repeat.
- An update is a new `apply` over the live resources.
- Before you merge a change to a demo that people have running, check `terraform plan` for changes that destroy and create a resource.

## Develop

```sh
(cd backend && go vet ./... && go test -race ./...)
(cd frontend && npm ci && npm run typecheck && npm run build)
cfn-lint template.yaml
```

The backend tests keep their table in memory. To run them against a real
DynamoDB, which is what keeps that stand-in honest, start DynamoDB Local and name
it:

```sh
docker run -d --rm -p 8000:8000 amazon/dynamodb-local -jar DynamoDBLocal.jar -inMemory
(cd backend && LAUNCHPAD_DYNAMODB_ENDPOINT=http://localhost:8000 go test ./...)
```

`npm run dev` serves the app. To use a deployed stack's API, run
`LAUNCHPAD_API=https://<distribution>.cloudfront.net npm run dev`.
