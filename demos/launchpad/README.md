# Launchpad

Launches demos into an AWS account, updates them when their code changes, and
tears them down again. The design is in [docs/specs/001_design.md](docs/specs/001_design.md).

* Backend: Go on AWS Lambda, DynamoDB, SNS, Secrets Manager, KMS. See [backend/](backend).
* Front end: React. See [frontend/](frontend). Its look, and every demo's, is specified in [docs/specs/002_visual_design.md](docs/specs/002_visual_design.md).
* Deployment: one CloudFormation template, [template.yaml](template.yaml).

> **Status.** The page has the email sign in, **Approvals**, the compact demo list with
> **Open** (through the expiring link), **Stop simulations**, and a first-visit tour. It was
> checked in a browser against a stub of the API, in light and dark and at 400px wide. It has not
> run against a deployed stack, so these are not verified: real email and texts, **Open** on a demo
> that checks signed links, and **Stop simulations** on a live demo. Delete this note when a
> deployed stack has been checked.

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
| `--allowed-email-domains example.test` | The email domains whose people may ask for access. A comma separated list. The environment variable `LAUNCHPAD_ALLOWED_EMAIL_DOMAINS` does the same, and the flag wins. There is no default. See **Who can sign in** below |
| `--param SuperUserEmail=you@example.com` | The admin, the one person who can launch, update and tear down. Their address names their saved credentials and demos. The template has a default |
| `--param DemosRef=launchpad` | The branch demos are read from. Default `main` |
| `--param DemosPath=launchpad-demos` | The directory whose sub directories are demos. Default `demos` |
| `--param DemoDeployPolicyArn=arn:...` | Narrow what Terraform may create and change. Default is `AdministratorAccess`. A demo that follows the standards creates a DynamoDB table and an IAM role for its task, so a narrower policy must allow both |

**The sign-in phone number.**

- Codes are texted, through SNS, to the number in the Secrets Manager secret the stack creates (the `SignInSecretArn` output).
- The secret holds a placeholder. Nobody can sign in until you replace it. The script prints the commands, which read the value from a file, so that it is not on a command line where other users of the machine can see it in the process list. The file is made private and deleted after:

```sh
umask 077
cat > number.txt <<'EOF'
+61400000000
EOF
aws secretsmanager put-secret-value --secret-id <SignInSecretArn> --secret-string file://number.txt
rm number.txt
```

- Use the E.164 form: the `+` and the country code.
- Later deploys leave the value alone. You can change the number at any time, with no deploy.
- The application sends only to the number in the secret. The number a person types is compared with it and is never a destination.
- While SNS's SMS sandbox is on, verify the number there first (console: End User Messaging, SMS sandbox). Otherwise AWS must grant production access.

**Who can sign in.**

- `AllowedEmailDomains` is the stack parameter behind `--allowed-email-domains`. The first deploy needs a value, and a later deploy that names none keeps the one the stack has.
- An address must be on exactly one of these domains. A subdomain does not match: `example.test` does not allow `mail.example.test`.
- An empty list lets nobody but the admin sign in.
- The domains are stack configuration. They are not in the repository.

**The Gmail sender.** Launchpad emails a sign-in code to an approved person, and a short note when the admin approves. The stack creates a second secret for it, `SmtpSecret` (the `SmtpSecretArn` output).

- It holds a placeholder. Until you replace it, an approved person who asks for a code gets "We could not send the code". The `EmailNotSent` metric counts these.
- **Use a Gmail account that is only for this.** An app password gives full access to the mailbox, not only the right to send, and it is kept in a secret that the API function can read.
- The script prints the commands at the end of a deploy. They read the secret from a file, because the password must not be on a command line, where other users of the machine can see it in the process list. The file is made private and deleted after:

```sh
umask 077
cat > smtp.json <<'EOF'
{"username":"you@gmail.com","password":"abcd efgh ijkl mnop"}
EOF
aws secretsmanager put-secret-value --secret-id <SmtpSecretArn> --secret-string file://smtp.json
rm smtp.json
```

- Never edit the placeholder in `template.yaml`. CloudFormation writes the value of the template over the secret when that text changes, which would replace the real password. Set the secret with the commands above.
- `username` is a Gmail address. `password` is a Google app password, not the account's password.
- To make one, turn on 2-Step Verification for the Google account. An app password needs it. Then create an app password in the account's security settings.
- Google shows the app password with spaces. Paste it as shown. Launchpad strips the spaces.
- Mail goes through `smtp.gmail.com:587` with STARTTLS. The API reads the secret on each send, so a change needs no deploy.
- A Gmail account sends about 500 mails a day. Each code and each approval note is one mail. Launchpad sends at most 60 sign-in codes an hour, to all addresses together, so that one caller cannot use the day's mail. Over that, the page says there were too many codes, and to try later.

**Private repository.** `export GITHUB_TOKEN=...` (read-only contents access)
before running the script.

## Use

There are two roles.

| | Admin | User |
|---|---|---|
| Who | The owner, `SuperUserEmail` | Anyone the admin approved, on an allowed domain |
| Signs in with | A code texted to the number in the sign-in secret | A code emailed to the approved address |
| Sees and opens demos | Every instance | Published instances only |
| Publishes and unpublishes an instance | Yes | No |
| Launches, updates, tears down, stops simulations | Yes | No |
| Saves the Confluent Cloud key | Yes | No |
| Sees the log of a run, the error of a failed one, and who launched it | Yes | No |
| Approves or denies access | Yes | No |

**Sign in as the admin.**

1. Choose **Admin sign-in** and enter your phone number.
   - If it is the number in the secret, a six digit code is texted to it. Enter the code to reach the demos.
   - A code works for 10 minutes and 5 guesses. A new one replaces it.
   - The page says a code was sent whatever you type, so it never shows whether a number is the right one. A wrong number gets no code.
   - If no code comes when it should, look in the API function's log for `Sign-in code not sent`. It names the reason: `too_soon`, `sign_in_unavailable` or `sms_failed`.
   - The `SignInNotSent` metric on the dashboard shows the same.

**Sign in as a user.**

1. Enter your email address. It must be on an allowed domain.
2. The answer is one of four states:
   - `pending`: the request waits for the admin. A new request texts the admin, at most 3 times an hour for all requests together. If that budget is used up, the request still waits in the admin's list.
   - `denied`: the admin refused the request.
   - `code_sent`: you are approved, and a six digit code is on its way by email. It works for 10 minutes and 5 guesses. You can ask again after 30 seconds, up to 10 times an hour. If the email cannot be sent, the page says so.
   - `admin`: the address is the admin's, so use the admin sign-in.
   - `429 too_many_requests`: so many people are waiting for approval, 500, that no new address is taken. Try again later. An address that is already waiting still gets `pending`.
3. The admin approves the request under **Approvals**, and Launchpad emails you that you can sign in. The email has no link. Open the site and enter your address again.
4. The admin can deny later. Access is checked on every request, so a deny works at once. So does taking a domain out of the allowed list: its members are signed out on their next request.
5. A request that nobody decides is dropped after 30 days. Ask again to make a new one.
6. **Approvals** shows the 200 newest requests, the waiting ones first, and says when there are more. Decide some, and the rest appear.
7. A user sees whether each published demo is there and running, and can open it. A demo with no published instance reads **Not available yet**. A user does not see a failed run's error, who launched a demo, or the address of a demo that has an old link, which **Open** still takes them to.

**The rest.**

1. The admin saves their Confluent Cloud API key under **Confluent Cloud key** if the demo needs one.
2. The admin **Launches** a demo. A new instance is **Admin only**: only the admin sees and opens it. When it is running, the admin presses **Publish**, and then anyone signed in can **Open** it. **Unpublish** hides it again. **Tear down** deletes everything it created.
   - **Open** goes to a link that expires 24 hours after you click it. Click again for a new one. A demo launched before this release keeps its old link, which does not expire, until an update brings it to a version that supports expiring links.
   - A link that has been opened keeps working for its 24 hours, and so does the demo's session cookie, after the admin denies the person who opened it. The deny stops them being given new links at once.
   - A demo can run more than once. **Launch another** adds an instance, with an optional name to tell it from the others.
   - Publishing needs a running instance. An update keeps an instance published. A tear down request hides it from users at once. If the tear down fails, it stays hidden, because publishing needs a running instance and a failed tear down can only be retried.
   - A demo that needs setup, such as loading data, may have its own **Initialise** button. The admin presses it in the demo, once, before publishing.
   - A user who already holds an open link keeps access for up to 24 hours after an unpublish.
   - An instance that was running before this release is unpublished. Publish it to show it to users again.
   - Each instance has its own address, log, **Update** and **Tear down**. Tearing one down leaves the others as they are.
   - A demo can have 5 instances. Each one builds its own network and, for most demos, its own Confluent Cloud environment, so the AWS and Confluent Cloud limits on those apply.
   - **Stop simulations** sends a running demo the command to stop every simulation. It works for a demo that offers a control hook. A demo launched before this release gets the hook on its next update.
3. To change a running instance, push the change to the branch demos are read from (`main` unless you set `DemosRef`). Then the admin clicks **Update** on its row.
   - The row says when a newer version of that demo is available.
   - Only a change inside the demo's own directory counts, not a push that touches other demos.
   - The repository is read now and then, so right after a push the button may say **Check for update**. Pressing it reads the repository and applies the update if there is one.
   - The update runs `terraform apply` of the new code over the running demo. It does not tear it down first.
   - If it fails, **Retry update** tries again with the newest commit. **Tear down** is still there.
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
| `launchpad_access_public_key` | no | Opts in to expiring links. Declare it as a string with `default = ""`. Launchpad passes the public key of its signing key. Also declare `launchpad_demo_id` and `launchpad_instance_id`, which make the demo's audience |

And it reads these outputs:

| Output | Required | |
|---|---|---|
| `launchpad_url` | yes | Where the user goes to use the demo. An empty string is allowed. For a demo that opted in to expiring links, it is `https://<host>/` with no token |
| `launchpad_shutdown` | no | `sensitive`. JSON `{"url": "https://.../shutdown", "token": "..."}`. Launchpad calls it before a destroy, for a demo that created things Terraform does not own. See the design's "Shutdown hook" |
| `launchpad_control` | no | `sensitive`. JSON `{"url": "https://.../control", "token": "..."}`. Launchpad stores it, encrypted, after an apply, and sends a running demo the command to stop its simulations. See the design's "Control hook" |

Expiring links, the control hook and the standards are one contract with the demo's own
code. The design's "Demo interface" has the exact formats, including a golden test vector
for the signed link. In short:

- **Links.** With a key set, the demo accepts only a signed link, `?access=v1.<payload>.<signature>`. The signature is ECDSA P-256 over the payload, which holds the demo's audience (`<demo id>/<instance id>`) and an expiry of at most 24 hours. With the key empty, the demo works as it did before. A demo launched before this release stays that way until updated. The gate refuses a token with a line break in it, compares the expiry in whole seconds (never as a duration, which an expiry of 18 digits wraps), refuses a cookie that is further out than a link may be, honours a valid link even when a cookie exists, and makes a new access token when it moves from legacy to signed mode (`random_password` with `keepers = {signed = var.launchpad_access_public_key != ""}`), which is what ends a legacy link when an update succeeds.
- **Control.** The route is outside the cookie gate and takes only a bearer token that is the demo's own `control_token`. It accepts `SetSimulatorState` with the body `Stopped`, and refuses `Started`. The body field is at most 4096 bytes (`400 invalid_body`), the request is read through a 16 KiB limit (`413`), fields it does not know are ignored, and anything after the JSON object is a `400`. The token is at least 16 characters.
- **Tokens.** The access token, the shutdown token and the control token are three secrets. None is in a URL, except a legacy link's access token.
- **No simulation starts by itself.** The state of a simulation is in a DynamoDB table of that instance. A start is a conditional write, so a second start is ignored and its settings are not applied. A task that restarts comes back stopped.
- **Task role.** The task's role may hold only the actions the code calls of `GetItem`, `PutItem` and `UpdateItem`, on that one table. For a table that holds one item key it adds `ForAllValues:StringEquals` on `dynamodb:LeadingKeys` with that key. An existing exception that AWS cannot limit to a resource, recorded in the demo's own spec, stays.
- **Errors and links.** A demo never returns AWS or SDK error text to a client or to a log the page shows, and checks an id with `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$` before it puts it in a Confluent Cloud console URL. A lost claim while its own engine is not running that load is stale: it releases and claims once more, and logs a warning.
- **Operator SQL.** A demo that runs operator SQL beside the app, as PIMS does, cannot keep the task role's credentials from that SQL. Approved users can open a demo and run it, so the role must be narrowed to one item, and the demo's documentation must say so.
- **The page.** A left rail with **Console** and **Resources**, and a **Narrate** button.

The interface check reports a warning, and does not stop the run, when a demo declares
`launchpad_control` and does not mark it `sensitive`, declares `launchpad_access_public_key`
with no default, or declares it without `launchpad_instance_id`.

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
