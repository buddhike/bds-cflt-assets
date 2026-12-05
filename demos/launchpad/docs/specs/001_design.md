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
| Who signs in | The admin is the owner (`SuperUserEmail`) and signs in with a phone code. Anyone with an address on an allowed domain (`AllowedEmailDomains`) can ask for access, and the admin approves or denies each request. An approved person is a `user`. See [Sign in](#sign-in). | The code goes to one phone number, so only its holder is the admin. A `user` can see demos and open them. A `user` cannot launch, update, tear down or use the Confluent Cloud key, so cannot spend money. |
| Sign in | The admin types their phone number. If it matches the number in a Secrets Manager secret, a one-time code is texted to it through SNS. The page is always told that a code was sent. A `user` types their email address. An approved address is emailed a one-time code through Gmail SMTP. A new address becomes a request, and the admin is texted at most 3 times an hour, for all requests together. | The recipient's DMARC policy, `p=reject`, dropped SES mail from a company address. The admin's code is therefore a text. This supersedes the overview's emailed OTP and company-domain registration. A `user`'s mail leaves from a Gmail account, with its app password in a stack secret. |
| Access links | A demo's link expires 24 hours after Launchpad makes it. Launchpad signs it with an asymmetric KMS key (`AccessSigningKey`) each time someone opens an instance. The demo verifies it with the public key it was given. A demo that does not opt in keeps its old link. See [Access links](#access-links). | A link pasted in a chat stays valid for good today. The signing key lets the API make links without being able to decrypt credentials. |
| Control hook | Launchpad can send a command to a running demo. The only command stops its simulations, and only the admin sends it. The runner calls the demo, not the API. See [Control hook](#control-hook). | Stopping a billed simulation should not need a teardown. The control URL and token are stored KMS-encrypted, and only the runner decrypts, so the API stays encrypt-only. |
| Credentials store | KMS encrypted blob in DynamoDB. | The overview says DynamoDB for storage. KMS keeps the secret off the page and out of backups in plain text. |
| Language | Go, on the `provided.al2023` runtime (x86_64), as three programs: `api`, `runner` and `sitedeployer`. | The overview says the functions are written in Python. That was changed on request. One static binary per function starts fast, and the runner needs no interpreter next to Terraform. |
| Terraform compute | Lambda, container-less. The binary is downloaded to `/tmp`, checksum pinned. A new invocation resumes a run that hits the Lambda time limit and was interrupted. | The overview says Lambda for compute. Terraform is idempotent, so resuming is safe. |
| Updating a demo | A new `terraform apply` updates a running demo in place. It applies the commit now at the tip of `DemosRepoRef`. The demo is not torn down first. | Destroying and launching again loses whatever the demo holds outside its Terraform, and takes much longer. Terraform's own plan already works out what to change. |
| Front end hosting | S3 + CloudFront. `/api/*` goes to an HTTP API. | Serverless, one origin, so no CORS. |

## Architecture

```mermaid
flowchart LR
    Browser --> CloudFront
    CloudFront --> Site["S3 (React build)"]
    CloudFront -->|"/api/*"| HttpApi["HTTP API"]
    HttpApi --> Api["Lambda api"]
    Api --> Table["DynamoDB (single table)"]
    Api --> Sns["SNS (the admin's sign-in code and approval text)"]
    Api --> Secrets["Secrets Manager (the admin's number, the Gmail sender)"]
    Api --> Gmail["Gmail SMTP (a user's code, the approval notice)"]
    Api --> Kms["KMS (credentials, access link signing)"]
    Api -->|"async invoke (launch, update, teardown), sync invoke (control)"| Runner["Lambda runner"]
    Runner --> GitHub["GitHub (demo source, read only)"]
    Runner --> State["S3 (terraform state)"]
    Runner --> Terraform["terraform: the demo's resources"]
    Runner -->|"control command"| Demo["the running demo"]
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

* `auth`, `sms`, `mail`, `users`, `credentials`, `catalog`, `runs`, `github`,
  `source`, `terraform`, `db`, `metrics` and `config`, and the packages below.
* `mail` sends the emails of the [email sign in](#email-sign-in-for-a-user) over
  the standard library's SMTP client, with no new dependency.
* `address` checks the email address a person types, in the one narrow form that
  is safe to put in a header, a text and a table key, and checks its domain.
* `access` holds the requests for access: the `ACCESS` items, the admin's
  decisions, their caps and expiry, and the text that tells the admin of a request.
* `limiter` is a budget that every request shares, a number of uses in a fixed
  window: the `LIMIT#...` items. The approval texts and the sign-in emails each
  have one.
* `accesslink` makes the expiring links that open a demo, signs them through KMS, and
  reads the public key a demo verifies them with. See [Access links](#access-links).
* `control` is what the API and the runner agree on for the
  [control hook](#control-hook): the one command, the event that carries it
  to the runner, and the reply.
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
| `USER#<email>` | `PROFILE` | `role` (`admin` or `user`), `createdAt`. The owner has one after the first sign in, and a `user` after theirs |
| `USER#<email>` | `CREDS` | `ciphertext` (KMS), `apiKeyHint` (last 4), `updatedAt`. Only the owner has one |
| `ACCESS` | `<email>` | `status` (`pending`, `approved`, `denied`), `requestedAt`, `decidedAt`, `notified`, `ttl`. One per address that asked for access. `ttl` is on a pending request only |
| `OTP#owner` | `OTP` | `salt`, `hash`, `attempts`, `sentAt`, `hourStart`, `hourCount`, `ttl` |
| `OTP#email:<address>` | `OTP` | The same attributes as `OTP#owner`, one item per address |
| `LIMIT#approval-sms` | `LIMIT` | `hourStart`, `count`. The budget of approval texts |
| `LIMIT#email` | `LIMIT` | `hourStart`, `count`. The budget of sign-in emails, for all addresses together |
| `SESSION#<sha256 token>` | `SESSION` | `email`, `ttl` |
| `CATALOG` | `DEMO#<id>` | `name`, `description`, `path`, `ref`, `version`, `latest`, `needsConfluent` |
| `CATALOG` | `META` | `refreshedAt`, `ref` |
| `DEMO#<id>` | `STATE` | The `default` instance of the demo. `status`, `runId`, `ref`, `version`, `prevRef`, `prevVersion`, `prevPath`, `prevNeedsConfluent`, `launchedBy`, `credsOwner`, `url`, `error`, `logTail`, `resumes`, `updatedAt`, `label`, `createdAt`, `accessLinks`, `controlCipher`, `publishedAt` (optional) |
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

The attributes that came with the email sign in, access links, the control
hook and publishing are all optional. An item written by an older release loads as before:

| Attribute | Meaning | When it is missing |
|---|---|---|
| `accessLinks` | `signed` when the demo checks signed links. See [Access links](#access-links) | The instance is **legacy**: its `url` carries the access token |
| `controlCipher` | The demo's `launchpad_control` output, KMS ciphertext (binary, like `ciphertext` on `CREDS`). Never returned by the API. See [Control hook](#control-hook) | The instance has no control hook |
| `publishedAt` | When an admin published the instance, in Unix seconds. See [Publish](#publish) | The instance is unpublished: only the admin sees it |

The `ACCESS` items:

* The sort key is the normalised address (see [Email sign in](#email-sign-in-for-a-user)).
  `Query(pk=ACCESS)` lists every request, so no index is needed.
* `status` is the one source of truth for approval. Nothing else grants a `user`
  access.
* `decidedAt` is absent while the request is `pending`.
* `notified` is set to true when a request is claimed to be texted about, and set
  back to false if the text is suppressed or fails. It is true once an approval text
  for the request was published. See [Approval requests](#approval-requests).
* A `pending` request has a `ttl`, 30 days after `requestedAt`. An approval or a
  denial removes it, so the admin's decision is kept until someone changes it.
  Deletion is lazy, so a read treats a pending request past its `ttl` as if there
  were none. A person who asks again then makes a new request.
* At most 500 requests may be `pending`. A new address over that is refused (see
  below). The count is not atomic with the write, so requests at the same moment can
  go a few over.
* `role` in a profile is for display. The role of a request is worked out from
  the session's address (see [The session](#the-session)).

## Sign in

There are two ways in, and each has its own routes. Both end in a session.

| Who | Proves it by | Routes |
|---|---|---|
| The admin, `SuperUserEmail` | A code texted to the number in `SIGN_IN_SECRET` | `/api/auth/start`, `/api/auth/verify` |
| A `user`, on an allowed domain | A code emailed to an address the admin approved | `/api/auth/email/start`, `/api/auth/email/verify` |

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

### Email sign in for a user

A person on an allowed domain asks for access with their address. The admin
decides. Only an approved address gets a code.

`AllowedEmailDomains` is a stack parameter, a comma separated list of domains. It
has no default, and no domain is written in the repository. With none set, every
address answers `domain_not_allowed`.

#### `POST /api/auth/email/start {email}`

1. **Normalise.** Trim surrounding white space and lower-case the address.
2. **Check it.** Each failure is a `400`, and no answer lists the allowed domains.

   | Answer | When |
   |---|---|
   | `invalid_email` | The input is not text. It is over 254 bytes. A byte is outside `0x21` to `0x7e`, which rules out spaces, control characters and non-ASCII. `net/mail`'s `ParseAddress` fails, or its `Address` is not the input, which rules out a display name, angle brackets, a comment and a quoted local part |
   | `domain_not_allowed` | The text after the `@` is not exactly one of the allowed domains. A subdomain does not match: `example.test` does not allow `mail.example.test` or `example.test.evil.test` |

3. **The owner.** If the address is `SuperUserEmail` (compared lower-cased), answer
   `200 {state: "admin"}`. Nothing is stored, sent or texted. The page shows the
   phone step.
4. **The request.** If there is no `ACCESS` item, create one with a conditional
   write: `status=pending`, `requestedAt`, `notified=false`, and a `ttl` of 30 days.
   Count `ApprovalRequested`. If 500 requests are already `pending`, a new address is
   refused with `429 too_many_requests` and nothing is saved. An address that already
   has a request is not affected, and gets its answer below.
5. **The answer**, by `status`:

   | `status` | Action | Answer |
   |---|---|---|
   | `pending` | Text the admin if `notified` is false and the budget allows (see below) | `200 {state: "pending"}` |
   | `denied` | None. No text, no mail | `200 {state: "denied"}` |
   | `approved` | Make a 6 digit OTP and email it to the address | `200 {state: "code_sent"}` |

The address is used as typed, after step 1. `ana+1@example.test` and
`ana@example.test` are two requests.

The answer to an approved address is honest, because the address is already known
to be approved. These failures are not hidden the way the admin's are:

| Answer | When |
|---|---|
| `429 too_soon` | A code was sent to this address less than 30 s ago, or another ask for it won the same moment |
| `429 too_many` | 10 codes were sent to this address in the hour, or 60 codes were emailed in the hour to all addresses together (see below) |
| `502 mail_failed` | The Gmail secret is a placeholder or unreadable, or the send failed. The message is "We could not send the code" |

A failed mail is counted in `EmailNotSent{reason}`, and a sent one in
`EmailCodeSent`. The code and the address are never logged.

Rules for the OTP of an address, the same as the admin's code:

| Rule | Value |
|---|---|
| Stored as | `HMAC-SHA256(salt, otp)`, compared in constant time |
| Valid for | 10 minutes |
| Guesses | 5 |
| Between sends | 30 s |
| Sends | 10 per hour, per address |
| Sends, all addresses | 60 per hour, together (`LIMIT#email`) |
| Item | `OTP#email:<address>` / `OTP`. A new code replaces the old one |

How the rules are kept:

* **A send is atomic.** The code is stored with a conditional write: the first code
  only if there is none, a later one only if the item still has the `sentAt` that was
  read. Of several asks at the same moment one wins and sends the mail. The others
  answer `429 too_soon` and send nothing. The admin's code is kept the same way.
* **A code signs in once.** Using a correct code deletes it with a conditional write
  on its hash. Of several people who use one code at the same moment, one signs in,
  and the rest answer `400 invalid_code`. One code never makes two sessions.
* **A failed send uses up a send.** The code is stored before the mail goes, as the
  admin's is before the text goes. A person told "We could not send the code" must
  wait 30 s, and the failed send counts toward the 10 an hour.
* **The budget of all addresses.** A Gmail account sends about 500 mails a day, and
  one caller must not use them all. After an address passes its own limits, and
  before its code is stored, the send takes one of 60 uses an hour from
  `LIMIT#email`, a fixed window that opens at the first use (as the approval texts' does).
  Over the budget the answer is `429 too_many`, no code is stored, and `EmailSuppressed`
  is counted. An address held back by its own limits does not spend it. The
  approval note, which only the admin can cause, and the admin's texts do not
  spend it either.

The mail has a fixed sender and subject. It holds the code and how long it lasts,
and nothing else. The address is the only text a person supplies, and step 2
makes it safe to use in a header. The sender is in the secret `SMTP_SECRET`, one
JSON value:

```json
{"username": "you@gmail.com", "password": "abcd efgh ijkl mnop"}
```

* The password is a Google app password. Google shows it with spaces. Launchpad
  strips them.
* The API reads the secret on each send, so a change needs no deploy.
* The stack creates it with a placeholder. Until it is replaced, an approved
  address gets `502 mail_failed`.
* Mail goes to `smtp.gmail.com:587`. STARTTLS is required, the certificate is
  checked, and a send gives up after 15 s.

#### `POST /api/auth/email/verify {email, otp}`

* The address is normalised and checked as above. Any failure, an address that is
  not `approved` and the owner's address included, answers
  `400 invalid_code`, as a wrong code does.
* The code follows the rules above: 10 minutes and 5 guesses.
* On success, the API creates the `user`'s profile if it is missing, with the role
  `user`, then a session for the address.

#### Approval requests

The admin is told of a request by text, and decides in the page.

* The text goes only to the number in `SIGN_IN_SECRET`, through the same path as the
  admin's code. It names the requester's address, which has passed step 2, and
  holds no link. It is never sent to a number a person typed.
* **The budget is 3 texts an hour, for all requests together.** It is the item
  `LIMIT#approval-sms` / `LIMIT`:
  * The hour opens at the first text and does not slide. When it is over, the next
    text opens a new one. Three texts at the end of one hour and three at the
    start of the next can therefore come close together.
  * A text takes a slot first, with a conditional write (`count` below 3), then
    publishes. Two requests at the same moment cannot take the same slot.
  * A request that finds no slot is **suppressed**. It stays `pending` with
    `notified=false`, it is counted in `ApprovalSmsSuppressed`, and it is listed.
  * A published text sets `notified=true` and counts `ApprovalSmsSent`.
  * A publish that fails leaves `notified=false`. The slot is spent. The reason is
    logged.
* **The `notified` retry.** A `pending` person who asks again texts the admin only
  if `notified` is false. A request that has been texted is never texted again, so
  one person cannot text the admin twice.
* **The claim.** Before it takes a slot or publishes, a request is claimed: a
  conditional write sets `notified` from false to true. A request that loses the
  claim does nothing, so requests at the same moment for one address send one text and
  spend one slot. If there is no slot, or the text fails, the claim is put back to
  false, so a later ask tries again. If the function ends between the claim and the
  text, the request stays claimed and is not retried. It is still on the admin's list.
* `GET /api/admin/requests` lists the requests, newest first:
  `{requests: [{email, status, requestedAt, decidedAt}], truncated}`. It holds at
  most 200. When there are more, the `pending` ones are chosen first, newest first,
  then the approved and denied ones fill what is left, and `truncated` is true. The
  list is then in order newest first as a whole. A pending request past its `ttl` is not
  in it. `decidedAt` is `null` while a request is `pending`. The page shows the
  number of `pending` ones as a badge.
* `POST /api/admin/requests/{email}/approve` and `.../deny` set the decision. The
  address in the path is percent-encoded. They answer `200 {email, status}`, and
  `approve` adds `emailed`, true or false.

  | Call | Allowed from | Does |
  |---|---|---|
  | `approve` | `pending`, `denied` | Sets `approved` and `decidedAt`. Counts `AccessApproved`. Emails a short note that the person can sign in, with **no link**, because the API function cannot know the site's address without a cycle in the template. If the mail fails, the approval stands and the answer says `emailed: false` |
  | `deny` | `pending`, `approved` | Sets `denied` and `decidedAt`. Counts `AccessDenied`. Revokes access at once |

  The same decision twice answers `200` and changes nothing, and sends no second
  mail. An address with no request answers `404`.

What bounds the requests: anyone can create a `pending` request for any address on an
allowed domain, so the route's throttle bounds the rate, a pending request expires after 30
days, and at most 500 may be pending. A flood can still fill the 500 for 30 days, which
keeps new addresses out until the admin decides some, or they expire. The admin's page then
shows the badge and the pending ones first. The cap is the price of a table that cannot be
filled without limit.

Open questions:

* The 500 are shared by all addresses, so a flood by one caller can keep out the others.
  A cap per caller needs something that identifies the caller, which the route does not have.
* More than one admin needs more than one number. It is out of scope.

### The session

* The session is an opaque 32 byte token in an `HttpOnly; Secure;
  SameSite=Strict` cookie.
* Only the token's hash is stored.
* Mutating calls also require the `X-Launchpad: 1` header.
* The role is not stored with the session. It is worked out **on every request**
  from the session's address:

  | Address | Role | Needs |
  |---|---|---|
  | `SuperUserEmail` | `admin` | Nothing more |
  | Any other | `user` | An `ACCESS` item whose `status` is `approved`, and an address whose domain is one of `AllowedEmailDomains` |

* A request with no valid role answers `401`. A deny therefore takes effect on that
  person's next request, and so does taking a domain out of `AllowedEmailDomains`,
  which ends the sessions of every member on it. The admin is exempt from the domain
  check. Neither deletes the sessions, so an approval, or the domain coming back,
  makes the old ones work again until they expire.
* The route for the email step has the same throttle as `/api/auth/start`.

## HTTP API

Who may call a route:

| Who | Means |
|---|---|
| anyone | No session |
| session | The admin, or a `user` whose `ACCESS` item is `approved` right now |
| admin | The session of `SuperUserEmail` |

A route that needs a session answers `401` without one. A route that needs the
admin answers `403 forbidden` to a `user`.

The routes, and who may call each:

| Method and path | Who | Does |
|---|---|---|
| `POST /api/auth/start`, `/api/auth/verify`, `/api/auth/logout` | anyone | the admin's sign in, and sign out |
| `POST /api/auth/email/start`, `/api/auth/email/verify` | anyone | a `user`'s sign in. See [Email sign in](#email-sign-in-for-a-user) |
| `GET /api/me` | session | the user, with their `role`, and whether credentials are saved |
| `GET/PUT/DELETE /api/credentials` | admin | Confluent Cloud key. `GET` never returns the secret |
| `GET /api/admin/requests` | admin | the access requests, newest first, at most 200 and the pending ones first. See [Approval requests](#approval-requests) |
| `POST /api/admin/requests/{email}/approve`, `.../deny` | admin | decide a request |
| `GET /api/demos` | session | catalog merged with each demo's state |
| `POST /api/demos/refresh` | admin | re-read the repository now |
| `GET /api/demos/{id}` | session | one demo. The log tail is in the answer for the admin only |
| `GET /api/demos/{id}/open` | session | answer `303` to the `default` instance's link. See [Open](#open) |
| `POST /api/demos/{id}/launch` | admin | start `terraform apply` of the `default` instance |
| `POST /api/demos/{id}/update` | admin | re-read the repository, then start `terraform apply` of the new commit on the running `default` instance |
| `POST /api/demos/{id}/teardown` | admin | start `terraform destroy` of the `default` instance |
| `POST /api/demos/{id}/instances` | admin | launch a new instance. The optional body `{"label": "..."}` names it |
| `GET /api/demos/{id}/instances/{instance}` | session | one demo. The log tail is in the answer for the admin only |
| `GET /api/demos/{id}/instances/{instance}/open` | session | answer `303` to that instance's link. See [Open](#open) |
| `POST /api/demos/{id}/instances/{instance}/launch` | admin | retry a failed launch of that instance |
| `POST /api/demos/{id}/instances/{instance}/update` | admin | as `update`, for that instance |
| `POST /api/demos/{id}/instances/{instance}/teardown` | admin | as `teardown`, for that instance |
| `POST /api/demos/{id}/instances/{instance}/publish` | admin | show a `running` instance to members. See [Publish](#publish) |
| `POST /api/demos/{id}/instances/{instance}/unpublish` | admin | hide an instance from members, in any status |
| `POST /api/demos/{id}/instances/{instance}/control` | admin | send a command to the running demo. See [Control hook](#control-hook). `default` is named as `instances/default` |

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

Each state carries its `instance` and `label`. The log tail holds Terraform's
output, so only the admin gets `logTail`. For a `user` the field is absent.
Besides the stored fields, a state carries these flags:

* `canUpdate`: the user may update the demo. It is true for the admin.
* `canTearDown`: the user may tear the demo down. It is true for the admin.
* `canControl`: the user may send the instance a command. It is true when the
  user is the admin, the status is `running` or `update_failed`, and a control
  hook is stored (`controlCipher`). It is false for every other user.
* `published`: members can see and open the instance. It is true when `publishedAt` is set.
* `canPublish`: the admin may publish the instance. It is true when the user is the admin,
  the status is `running` and `published` is false. It is false for every other user.
* `updateAvailable`: the demo is `running` or `update_failed`, follows the
  interface, and its `version` is behind the catalog's. The page uses it to offer
  an update.

The stored `controlCipher` is never in an answer. The `url` stays in an answer as
before for the admin. It has no token for an instance whose `accessLinks` is `signed`, and it
carries the access token for a legacy instance (see [Access links](#access-links)).
A page opened before this release keeps working: no field was removed or renamed.

**What a `user` sees.** A user needs to see that a demo is there, whether it is up, and to
open it, and no more. In every answer that carries a state, which is the list, a demo, an
instance and the answer of an action, for a `user`:

* `error` is the empty text. It is what a run said, and can hold account details.
* `launchedBy` is the empty text. It is the admin's address.
* `url` is the empty text for an instance that is not `signed`, a legacy one, whose address
  holds its access token. The page opens it through [Open](#open), which still takes a user to
  the legacy address, so an older demo keeps its old link working. For a `signed` instance,
  `url` is as it is, with no token in it.
* `logTail` is absent, as above, and the three flags are false.
* Only published instances are there. An unpublished instance is missing from `instances`
  and from the list, and `state` is `null` if `default` is unpublished. A route that names
  an unpublished instance answers `404`, as if it were not deployed. See [Publish](#publish).

The admin's answers carry every instance, with `published` and `canPublish`.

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
| absent | Nothing is deployed. The demo is in the catalog only | The admin can launch |
| `launching` | A runner is applying Terraform | Wait. The page shows the log tail |
| `running` | Applied. `url` holds `launchpad_url` | The admin can open it and publish it (see [Publish](#publish)). Once it is published, anyone signed in can open it. The admin can also update it to a newer version, stop its simulations (see [Control hook](#control-hook)) or tear it down |
| `launch_failed` | The apply failed or could not start. `error` says why | The admin can retry the launch, or tear down what was partly created |
| `updating` | A runner is applying a newer commit to a demo that was running. `url` still holds the old address | Wait. The page shows the log tail |
| `update_failed` | The apply of the newer commit failed or could not start. `error` says why. The demo is partly updated and may not work | The admin can retry the update, stop its simulations, or tear down |
| `tearing_down` | A runner is destroying | Wait |
| `teardown_failed` | The destroy failed. Resources may remain | The admin can retry the teardown |

### Publish

An instance goes from not launched, to launched, to published. Launched means the instance exists and only the
admin sees it, so the admin can prepare it. Published means members see and open it.

* Published is the optional `publishedAt` attribute on the `STATE` item, in Unix seconds. It is not a status: the
  statuses drive the update, teardown and open rules, and a new one would change them. An item without it is unpublished.
* `POST .../publish` is for the admin and works from `running` only. The write is conditional on `status=running`
  and the `runId` that was read. Otherwise the answer is `409 not_publishable`. It changes nothing if the instance
  is already published, and it leaves `updatedAt` alone.
* `POST .../unpublish` is for the admin and works in any status, and any number of times.
* An update keeps the flag, and so do a failed update and a retry. A teardown request clears it, so members stop
  seeing the instance at once. If the teardown then fails (`teardown_failed`), the instance stays hidden from
  members. Publish needs `running`, and from `teardown_failed` the only way forward is to retry the teardown, because
  an update needs `running` or `update_failed`. So the instance stays hidden until the teardown succeeds and it is gone. A launch creates the item, so a new instance starts unpublished.
* Unpublishing an instance that is not published changes nothing and counts nothing.
* The demos cannot tell the admin from a member, because an access link carries no role. The gate is Launchpad's
  alone: it hides the instance and refuses `/open`. A member who holds a signed link or a cookie keeps access for
  up to 24 hours after an unpublish.
* Each call counts `DemoPublished` or `DemoUnpublished`.

#### Initialise step

A demo may need setup before people use it, such as loading data. The convention, which Launchpad does not enforce:

* The demo has a button for the admin, pressed in the demo after launch and before publish.
* It runs once. The demo keeps that fact in its own persisted state, so a restart or a second click does not repeat it.
* It never starts by itself. A person presses it.
* Because the demos cannot tell the admin from a member, an admin who publishes first lets a member press it. The
  once-only state stops a second load, not who presses it.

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
   * anyone but the admin (`403 forbidden`)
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
   needs the admin, as teardown does (otherwise `403`). It answers `404` when the
   instance is not deployed. It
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

Two things are accepted, because only the admin can launch or update:

* The request names no commit. It applies whatever is at the tip of
  `DemosRepoRef` when it is handled. The branch's own review rule controls that,
  as for a launch.
* Every update forces the repository to be re-read, as a refresh does, at a cost
  of a few GitHub calls.

#### Safe updates

Terraform decides what an update does, so a demo author makes the change safe.
A change to a resource that cannot be changed in place makes Terraform destroy
and create it. Check `terraform plan` for such changes before merging a change
to a demo that people have running.

### Open

`GET /api/demos/{id}/open` and `GET /api/demos/{id}/instances/{instance}/open`
take a person to the demo. Any session may call them. The page links to them with
`<a target="_blank">`, so no pop-up blocker is involved. They change nothing, so
they need no `X-Launchpad` header.

| Condition | Answer |
|---|---|
| The instance is not deployed | `404` |
| The instance is not published and the caller is a `user` | `404`. No link is signed and `DemoOpened` is not counted |
| The status is not `running`, `updating` or `update_failed`, or `url` is empty or not `https` | `409 not_openable` |
| `accessLinks` is `signed` | `303` to the stored `url` with a new signed link in its query: `?access=<token>` |
| `accessLinks` is missing (legacy) | `303` to the stored `url`. It carries the access token, which does not expire |
| KMS cannot sign | `502 link_unavailable` |

For a signed instance:

* The payload is `{"aud": "<demo id>/<instance id>", "exp": <now + 86400>}`. The
  `default` instance has the id `default`. See [Access links](#access-links) for
  the encoding.
* The API signs with `kms:Sign` on `AccessSigningKey`, and nothing else. Every call
  makes a new link.
* The answer has `Cache-Control: no-store` and `Referrer-Policy: no-referrer`.
* The link and the `Location` are never logged. Each call counts `DemoOpened`.

A legacy link never expires. Any signed-in person who opens a legacy instance
learns its token. An update to a demo that opts in ends that: the demo then refuses the
raw token, and it makes a new access token when it moves from legacy to signed mode
(see [Access links](#access-links)), so the token a person learned stops meaning anything.

### Teardown

1. `POST /api/demos/{id}/teardown`, or the same under `/instances/{instance}`,
   needs the admin (otherwise `403`). It is allowed from
   `running`, `launch_failed`, `update_failed` and `teardown_failed`. Otherwise the answer is `409 not_tearable`.
2. It sets `status=tearing_down` with a fresh `runId`.
   * The `ref` is **not** changed, so the destroy uses the code that was last
     applied.
   * `publishedAt` is removed, so members stop seeing the instance.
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
* publish: from `running`, with the same `runId`. Unpublish needs only that the item exists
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
   * The check runs for a destroy as well. Its warnings go to the log tail and
     never stop a run.
   * If the check says the demo declares `launchpad_access_public_key`, the runner
     passes `TF_VAR_launchpad_access_public_key`: the public key of
     `AccessSigningKey`, from KMS `GetPublicKey`, cached in the container.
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
7. On success of an apply, read `launchpad_url` with `terraform output`. Then
   write the instance's access and control attributes:
   * `accessLinks` is set to `signed` if the demo declares
     `launchpad_access_public_key`, and removed if not. It is written in the same
     update as `url`, so the two always agree. A failed apply writes neither.
   * If the demo declares `launchpad_control`, the runner reads it, checks it and
     stores it as `controlCipher` (see [Control hook](#control-hook)). If Terraform
     cannot read the output at all, after 3 tries, the hook the instance had is kept and
     the log says so. Only a demo that no longer declares the output, or whose value is
     unusable, loses its hook.

The runner also handles a `control` event, next to the launch and destroy events.
It is synchronous and never changes `status`. See [Control hook](#control-hook).

Secrets reach Terraform only as process environment (`TF_VAR_*`, and
`CONFLUENT_CLOUD_API_KEY`/`_SECRET`). The public key of `AccessSigningKey` is not
a secret. The log tail is scrubbed of the Confluent Cloud key and, once read, of
the demo's access, shutdown and control tokens. A demo's URL, and those tokens, are
never logged.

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
| `launchpad_access_public_key` | string, default `""` | no | the public key that verifies signed access links. A demo that declares it opts in to expiring links. See [Access links](#access-links) |

Outputs and backend:

* The demo must declare the output `launchpad_url`: a string, the URL the user
  opens, empty if there is none. For a demo with signed links it has no token.
* The demo may declare `launchpad_shutdown` (see
  [Shutdown hook](#shutdown-hook)).
* The demo may declare `launchpad_control` (see
  [Control hook](#control-hook)).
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

### The interface check

`demoif.Check` reads the top-level `tf/*.tf` files of a demo. It reports problems,
warnings and what the demo declares.

| Finding | Kind | Effect |
|---|---|---|
| A missing variable `aws_region` or `launchpad_tags` | problem | The demo is `invalid_demo` |
| A missing output `launchpad_url` | problem | The demo is `invalid_demo` |
| A `backend` block | problem | The demo is `invalid_demo` |
| Only one of `confluent_cloud_api_key` and `confluent_cloud_api_secret` | problem | The demo is `invalid_demo` |
| `launchpad_access_public_key` declared with no `default` | warning | Logged in the run's log tail. A Launchpad from before links passes no value, so the apply would fail |
| `launchpad_access_public_key` declared without `launchpad_instance_id` | warning | Logged. The demo cannot build its audience |
| `launchpad_control` declared and not `sensitive = true` | warning | Logged. The token would show in Terraform's output |

The result also says what the demo declares:

| Field | True when the demo |
|---|---|
| `NeedsConfluent` | declares both Confluent Cloud variables |
| `SignedLinks` | declares the variable `launchpad_access_public_key` |
| `Control` | declares the output `launchpad_control` |

The runner checks the interface before a destroy as well as before an apply. A
rule that fails a demo that was valid when it was applied could make a running
demo impossible to tear down. A new rule is therefore a warning, or applies to
launch and update only. Every demo in the repository must pass it before it fails
anything.

### Access links

A demo can opt in to a link that expires. Launchpad signs the link, and the demo's
gate verifies it.

To opt in, declare the variable `launchpad_access_public_key`, a string with
`default = ""`. Launchpad passes `TF_VAR_launchpad_access_public_key` only to a demo
that declares it. The demo also declares `launchpad_demo_id` and
`launchpad_instance_id`, because its audience is `<demo id>/<instance id>`.

The key decides the mode, and an empty key is today's behaviour exactly:

| | Key is `""` (legacy) | Key is set (signed) |
|---|---|---|
| Who sets it | Nobody. Launchpad is older, or the demo did not opt in | Launchpad, from `AccessSigningKey` |
| `launchpad_url` | `https://<host>/?access=<access token>` | `https://<host>/`, with no token |
| `?access=` is accepted for | the raw access token | a signed link only. The raw token is refused |
| Session cookie | as the demo has it today | `<exp>.<mac>`, below |

A demo whose key is set but does not parse **does not start**. It never falls back
to the legacy mode.

**A demo makes a new access token when it moves from legacy to signed mode.** The access
token of a legacy demo is in its link, and so in the hands of everyone who opened it. In
signed mode it is only the key of the session cookie, and is in no URL. A demo
therefore changes it when it moves between the modes, with the Terraform resource that makes
it: `random_password` with
`keepers = var.launchpad_access_public_key != "" ? {signed = "true"} : null`. The value
is `null` in legacy mode on purpose: adding a `keepers` map to an existing password forces
its replacement even while the key is empty, which would rotate every legacy token on
its first update for no reason. This is what ends a legacy link when an update succeeds. The demo's old link is refused as
a raw token, and the token it carried no longer opens anything.

#### The link

The link is `https://<host>/?access=<token>`. The token has three parts joined by
`.`:

| Part | Encoding |
|---|---|
| `v1` | The literal version |
| payload | The UTF-8 JSON `{"aud":"<demo id>/<instance id>","exp":<unix seconds>}`, base64url **without padding** (RFC 4648 section 5, Go's `base64.RawURLEncoding`) |
| signature | The ASN.1 DER `ECDSA-Sig-Value` (a sequence of `r` and `s`) of a P-256 signature over `SHA-256(payload bytes)`, base64url without padding |

* `aud` is the demo's directory name and the instance id. The `default` instance
  is `<demo id>/default`.
* `exp` is an integer, in seconds since 1970. Launchpad sets it to the time the
  link is made plus 86400.
* Launchpad writes the payload as compact JSON with `aud` first. A verifier does not
  depend on the order or the spacing, and ignores fields it does not know.
* The whole token is at most 512 bytes.

#### The keys

| | Detail |
|---|---|
| Signing key | KMS `AccessSigningKey`, key spec `ECC_NIST_P256`, usage sign and verify |
| Signing call | `kms:Sign` with `SigningAlgorithm=ECDSA_SHA_256` and `MessageType=RAW`. KMS hashes the payload with SHA-256 and signs the digest. The API role may call `kms:Sign` and nothing else on the key |
| Public key | The base64 (standard alphabet, with padding) of the DER `SubjectPublicKeyInfo` that `kms:GetPublicKey` returns. The runner may call `kms:GetPublicKey` |
| Verifying | Parse with `x509.ParsePKIXPublicKey`. The key must be an ECDSA key on P-256. Verify with `ecdsa.VerifyASN1` over `SHA-256(payload bytes)` |

The runner's role is also denied `kms:Sign` and `kms:Verify` on the key, and
`secretsmanager:GetSecretValue` on the sign-in secret and the Gmail secret, by an explicit deny
in its own policy. Terraform runs a demo's code with that role, and the role may carry
`AdministratorAccess` through `DemoDeployPolicyArn`, which an allow would not stop. An explicit deny
does. The role keeps `kms:GetPublicKey` on this key, and `kms:Encrypt` and `kms:Decrypt` on the
credentials key.

#### What the gate does

On `GET /?access=<token>` with a key set, in this order. Any failure answers `401`,
as any other bad `?access=` does:

1. The token is at most 512 bytes and has no carriage return and no line feed in it. Go's
   base64 decoder skips those two characters, so a token with one would be a second
   spelling of one token: it is refused before anything is decoded. It splits on `.` into
   exactly three parts, and the first is `v1`.
2. The second and third parts decode as base64url without padding. Padding is
   refused.
3. The signature verifies over the SHA-256 of the **decoded payload bytes**, as
   they were sent. The gate never re-encodes the JSON.
4. Only then is the payload parsed. `aud` must be a string and `exp` an integer.
5. `aud` equals the demo's own `<demo id>/<instance id>`.
6. `exp > now`.
7. `exp - now <= 86400 + 300`: 24 hours, and 5 minutes of clock skew. A link
   therefore cannot outlive that, even if a signature is made for a later time. The
   comparison is made in whole seconds, as integers. A gate never turns `exp` into a
   duration or multiplies it: an `exp` of 18 digits wraps a 64 bit duration, and a link
   that is meant to last for ever would pass.

**The link comes first.** In signed mode a `GET` with a valid `?access=` is always honoured,
even when the request already has a valid session cookie: the gate sets a new cookie and
redirects, as below. A live link therefore never stays in the address bar of a person who
was already signed in, where it could be copied or shown on a screen.

On success the gate sets the session cookie and redirects, as it does today, to the
same URL without `access`. A link can be used more than once until `exp`: anyone
who has it can open the demo until then.

The session cookie in signed mode:

* The value is `<exp>.<mac>`. `exp` is the payload's, as decimal text. `mac` is the
  lower-case hex of `HMAC-SHA256(key = the demo's access token, message =
  "session:" + exp)`.
* The name and the other attributes (`Secure`, `HttpOnly`, `Path=/`, `SameSite`)
  are the demo's own, as today. `Max-Age` is `exp - now`.
* On **every** request the gate splits the value at the first `.`, requires
  `exp > now` and `exp - now <= 86400 + 300`, in whole seconds, and compares the `mac` in
  constant time. A cookie made for a later time than a link may be is refused, as a link
  is. A stream that stays open, such as Server-Sent Events, ends at `exp`.
* The access token stays the cookie's key. It is in no URL.

Limits that are accepted:

* There is **no key rotation.** The public key is part of each running demo's
  configuration. A new `AccessSigningKey` makes every signed instance refuse links
  until it is updated with the new key. KMS does not rotate an asymmetric key by
  itself.
* A Launchpad from before links cannot open a signed instance. Its `url` has no
  token, so the demo answers `401`. The instance can still be updated and torn
  down. Deploy the newer Launchpad again.
* An instance whose `accessLinks` is missing is legacy. Its link never expires, and
  it ends when an update to a demo that opts in succeeds.
* **A deny does not end a link or a cookie that is already out.** A person who was
  approved, opened a demo, and was then denied, or whose domain was taken out of the list,
  keeps their demo cookie, and any link they hold, for up to 24 hours. Launchpad stops
  giving them links at once, but it cannot take back what a demo accepted.
* **A link is for a demo and an instance, not for one deployment of them.** `aud` is
  `<demo id>/<instance id>`. If an instance is torn down and the same id is launched again
  within 24 hours, which only the `default` instance can be, a link that was made for the old
  one opens the new one, if it was given the same public key. That is every deployment of
  one Launchpad, since the key does not change.

Each demo carries its own copy of the verifier, about 60 lines, because the demos
share no Go library. The golden vector below keeps the copies and Launchpad's
signer in step.

#### Golden test vector

The vector was made with a throwaway P-256 key pair whose private key was
discarded, so it cannot be re-signed. A change to the format needs a new vector.
Go's `ecdsa.VerifyASN1` and OpenSSL 3 (`openssl dgst -sha256 -verify`) both accept
it.

```text
public key    MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEGki3yJR4hjLadhpnXs8fNyGrt/GetNZUaR+WVkNVpBugNgaLlSKF1lcuUckO1fveCGvOJ7sa30WCabFjTiZNyQ==
audience      sample-demo/3f9a1c
payload       {"aud":"sample-demo/3f9a1c","exp":1796342400}
token         v1.eyJhdWQiOiJzYW1wbGUtZGVtby8zZjlhMWMiLCJleHAiOjE3OTYzNDI0MDB9.MEYCIQD30X3IDR17uDUrf9CikcpxAgMS4GmDgtU5r37OV_eASAIhAPMszswCy5yrahS6uI464RAmFnyVm6quxXtfdnkzT9D0
test clock    1796256060   (2026-12-03T00:01:00Z, 60 s after the link was made)
access token  0123456789abcdefghijklmnopqrstuv
cookie        1796342400.4c1519f05431ef43eaa481208c8e33be1ff2948e9499552a5b776d38035f2811
```

`exp` is 1796342400, which is 2026-12-04T00:00:00Z. At the test clock it is 86340 s
away. The cookie is for the access token above and that `exp`.

Every test sets the clock to a fixed value and does not read the time. Each demo's
verifier test, and Launchpad's signer test, must show:

| Case | Setup | Result |
|---|---|---|
| Valid | The demo's audience is `sample-demo/3f9a1c`. The clock is the test clock | Accepted. The `exp` is 1796342400 |
| Valid, last second | The clock is `exp - 1` (1796342399) | Accepted |
| Valid, at the cap | The clock is `exp - 86700` (1796255700) | Accepted |
| Wrong audience | The demo's audience is `sample-demo/000000`, or `other-demo/3f9a1c` | Refused |
| Expired | The clock is `exp` (1796342400), or any later time | Refused |
| Too far out | The clock is `exp - 86701` (1796255699) | Refused |
| Altered signature | Change the last character of the signature | Refused |
| Altered payload | Change the payload, for example its audience, and keep the signature | Refused |
| Wrong version | Replace `v1` with `v2` | Refused |
| Padding | Add `=` to the payload or the signature | Refused |
| Line feed | Put a line feed (`\n`) inside the payload part, inside the signature part, or at the end of the token | Refused, before decoding |
| Carriage return | The same with a carriage return (`\r`), or a carriage return and a line feed | Refused, before decoding |
| Raw token | Send the access token as `?access=` while the key is set | Refused |
| Huge `exp` | A token whose payload has the right audience and an `exp` of 18 digits, such as `999999999999999999`, signed by the test with a key it made, and checked with that key | Refused, and no overflow. The same for `9223372036854775807`, and for `9223372037`, which in nanoseconds wraps a 64 bit duration |
| Not an integer | The same with an `exp` of `1796342400.5`, `1.7963424e9` or `"1796342400"` as a string | Refused |
| Cookie | The cookie above at the test clock | Accepted |
| Expired cookie | The cookie above with the clock at `exp` | Refused |
| Altered cookie | Change one character of the `mac` | Refused |
| Cookie too far out | A cookie the test makes for the access token above with `exp` = clock + 86701 | Refused |
| Cookie at the cap | The same with `exp` = clock + 86700 | Accepted |
| Link first | In signed mode, a request that has a valid cookie and a valid `?access=` | The gate sets a new cookie and redirects to the URL without `access`. The cookie does not stand in for the link |

Launchpad's signer test also shows that its encoder produces exactly the golden
payload for the audience `sample-demo/3f9a1c` and `exp` 1796342400, and that it
accepts the golden token. The signature of a new link differs each time, so a
test cannot compare it with the golden one.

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
* The token is the demo's own `shutdown_token`, not the access token (see
  [Standards for every demo](#standards-for-every-demo)). A demo from before this
  rule used the access token, and the runner works with either.

### Control hook

A running demo can take commands from Launchpad. The control hook is for a demo
that is up what the shutdown hook is for a demo that is being destroyed. Today it
has one use: stopping a billed simulation without a teardown.

A demo that wants it declares the optional output `launchpad_control`, a sensitive
JSON string:

```json
{"url": "https://<demo>/control", "token": "<secret>"}
```

Rules for the output:

* The `url` must be `https`. The token travels with the request, so a demo whose
  output says otherwise is not stored.
* The `token` is the demo's own `random_password.control_token`. It is never the
  access token, the shutdown token or a worker token. It is never in a URL.
* The output is `sensitive`. `demoif` warns when it is not.

#### The request

* `POST <url>` with `Authorization: Bearer <token>`, `Content-Type:
  application/json` and the body `{"code": "SetSimulatorState", "body": "Stopped"}`.
* `code` matches `^[A-Za-z][A-Za-z0-9]{0,63}$`.
* `body` is an opaque string of at most 4096 bytes. It may be empty. A command may put
  JSON in it.
* Launchpad sends no redirects and waits at most 10 seconds.

What the demo does:

* The route sits outside the cookie gate, as `/shutdown` does, and takes only the
  bearer token. It compares the token in constant time.
* It reads the whole request through a limit of 16 KiB, and answers `413` to more, before it
  decodes anything. The request is one JSON object. Fields it does not know are ignored, and
  anything after the object is a `400`. A `body` field of more than 4096 bytes is a
  `400 invalid_body`.
* It keeps a small table of commands, so a new code is one entry.
* It answers within 10 seconds.

#### The answers

What Launchpad does with each answer:

| The demo answers | Meaning |
|---|---|
| `200` with `status` `applied` or `noop`, and a `message` | Done. `noop` means there was nothing to do, such as no simulation running |
| `400 invalid_body` | The body is not valid for that code, for example `Started`, or is over 4096 bytes. Also a request that is not one JSON object |
| `413` | The request is over 16 KiB |
| `401` | Wrong token |
| `501 unknown_command` | The demo does not know that code. A newer Launchpad can add codes without breaking an older demo |
| `500` with `{"error": "..."}` | The demo tried and failed |
| no answer, `502`, `503`, `504` | Launchpad reports that the demo did not answer |

A command is **idempotent**. Sending it twice is safe, and the second one is a
`noop`.

#### The commands

| `code` | `body` | Does |
|---|---|---|
| `SetSimulatorState` | `Stopped` | Stops every simulation, by the same path as the user's Stop button: the engine stops, then `running=false` is written. Answers `applied`, or `noop` if none was running |

* Any other `body` for `SetSimulatorState` is `400 invalid_body`. In particular
  `Started` is refused, because starting is a user action.
* Lightning inventory stops its events and every query scenario. It does **not**
  stop a catalogue load, which is seeding and not simulation.
* Launchpad rejects any other code or body before it calls a demo, with
  `400 invalid_command`. It only ever sends `{"code": "SetSimulatorState", "body": "Stopped"}`,
  which is far inside the demo's limits, in the API and again in the runner.

#### Launchpad's side

**Storing the hook.** After a successful apply, for a launch or an update, the
runner reads `launchpad_control`.

* It checks that the output is JSON, that `url` is `https` and that `token` is
  at least 16 characters. The shutdown hook has no such rule, for the demos that have one.
  The token is added to the log tail's scrub before anything is logged, and is
  removed from the lines that are already in it.
* It encrypts the JSON with the credentials key, with the encryption context
  `launchpad:demo=<id>` and `launchpad:instance=<instance id>`. It stores the
  ciphertext as `controlCipher` on the instance's `STATE` item. A ciphertext copied
  to another item does not decrypt.
* If the output is empty or unusable, it removes any stored `controlCipher` and
  logs why. A failed update keeps the old one.
* If Terraform cannot read the output at all, which is a command that exits with an error,
  it reads it again, 3 tries in all, 2 seconds apart. If it still cannot, it keeps the
  `controlCipher` the instance had and logs a warning. A bad moment of the state backend is
  not a reason to lose a hook that works. The hook is removed only when the demo no longer
  declares the output, or its value is unusable.
* A teardown deletes the item, and the hook with it.

**Sending a command.** `POST /api/demos/{id}/instances/{instance}/control` takes
`{code, body}` and the `X-Launchpad: 1` header. The answers:

| Condition | Answer |
|---|---|
| The caller is not the admin | `403 forbidden` |
| `code` is not `SetSimulatorState`, or `body` is not `Stopped` | `400 invalid_command` |
| The instance is not deployed | `404` |
| The status is not `running` or `update_failed`, so a run may be in flight | `409 not_controllable` |
| No `controlCipher`: the instance was launched before this release | `409 control_not_supported`. It gets a hook on its next update |
| The demo answers `200` | `200 {status, message}`, as the demo said |
| The demo answers `501` | `409 control_not_supported` |
| The demo answers `500` | `502 control_failed`, with the demo's `error` cut to 200 characters |
| The demo answers `400`, `401`, a redirect or anything else | `502 control_failed`, with a fixed message. The demo and Launchpad disagree |
| No answer, `502`, `503`, `504`, a timeout, or no reply from the runner in time | `502 control_unreachable`: the demo did not answer |

* The API invokes the runner **synchronously**, with a budget of 15 seconds. API
  Gateway allows 30.
* The runner loads the instance, requires the status again, decrypts the hook,
  sends the command with the shared HTTPS-only client that has no redirects, and
  returns the demo's answer. Only the runner decrypts. The API role stays
  encrypt-only.
* The runner never changes `status`. It refuses the command when a run is in
  flight for the instance, because the status is then not `running` or
  `update_failed`.
* The token is never in a log or an answer.
* Each call counts `ControlSent`, or `ControlFailed` when the demo did not apply
  the command.

### Standards for every demo

Launchpad's demos meet these standards. The interface check does not test them. A
conformance review does. The other security
standards (the access gate, HTTPS only, secrets in Secrets Manager, everything
destroyable, least privilege on Confluent Cloud, signed images) are in the
`demo-builder` skill.

| Standard | Rule |
|---|---|
| Left rail | The UI has a left rail with at least **Console** and **Resources**. Resources lists the demo's Confluent Cloud objects, each with a link into the Confluent Cloud console. Each link pattern is opened once against a live console before it ships, and the date is recorded beside it |
| Narrate | A **Narrate** button in the top bar starts a guided tour of the demo, built on the shared guide module `libs/guide` |
| No autostart | No simulation starts by itself, at launch, at task start or after a restart. The UI says how long it takes before anything happens. A one-shot seed, a fixed number of records the demo needs to work, is not a simulation and never touches simulation state |
| Simulation state | The state is in a DynamoDB table of the instance, made by the demo's own Terraform. The name carries the instance suffix, deletion protection is off, and `terraform destroy` removes it. A demo that already has such a table may keep the state as one item in it |
| One start | A start is a conditional write that sets `running` from absent or false to true. The winner starts the engine. A loser is answered `200` with `started: false` and `running: true`, and **its settings are not applied**. The claim comes first, and a failed engine start releases it. If DynamoDB cannot be reached, the start fails with an error. A stop writes `running=false`. A **lost claim while the demo's own engine is not running that load is stale**: it is an ambiguous write, such as a reply that was lost, or an SDK retry that then met the condition it had itself made true. The demo releases the claim and claims once more, and logs a warning. It does so once, so a real second start is still refused |
| Restored as stopped | On task start a stored `running=true` is reset to false. A billed cluster never resumes a load nobody asked for |
| Task role | The task has a role limited to that one table, on its ARN: a subset of `dynamodb:GetItem`, `dynamodb:PutItem` and `dynamodb:UpdateItem`, and only what the demo's code calls. A table that holds a single item key, one that a demo keeps its state in as one item, adds a condition on every one of those actions: `ForAllValues:StringEquals` on `dynamodb:LeadingKeys` with that key, so the role can reach that item and no other in the table. No other resource and no other action. One kind of exception stays: an action that AWS cannot limit to a resource, which the demo already uses and records as deliberate in its `docs/specs/launchpad.md`. Lightning inventory has two, `cloudwatch:PutMetricData` and `cloudwatch:GetMetricData`, narrowed as far as AWS allows. A new exception needs `launchpad-dev`'s agreement. The ECS execution role is unchanged. This replaces "no AWS permissions for the app" |
| No error text | A demo never returns the text of an AWS or SDK error to a client, and never writes it to a log that the UI shows. It logs the cause where only the operator reads it, and answers with a fixed sentence. The text can hold account ids, ARNs and the names of resources |
| Console links | An id a demo puts in a Confluent Cloud console URL is checked first, against `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`. An id that fails is not put in a link |
| Separate tokens | The shutdown hook's bearer is its own `shutdown_token` and the control hook's is `control_token`. Neither is the access token, and they are not each other. PIMS used the access token as its shutdown bearer, and gets its own. A worker token, if there is one, is separate too |

A demo that follows these needs more of `DemoDeployPolicyArn`: DynamoDB tables and
an IAM role for the task. An operator who narrows that policy adds them.

**Operator SQL beside the app.** A demo that runs operator SQL next to the app, as PIMS does
with the DuckDB container in its task, cannot keep the task role's credentials, or any secret in
that container's session, from that SQL. They are expected to be reachable by it. This was a risk
only to the admin, who was the only person who could open a demo. Approved users can now open a
demo and run it, so for a demo like that:

* the task role is narrowed as far as the Task role standard says, to one item of one
  table and only the actions it calls, so that what the SQL can reach is that item;
* nothing else in the session is a secret that matters more than that item; and
* the demo's own documentation says so, in the words above, so that an admin who approves
  people knows what opening a demo gives them.

### Changes

Each change to the contract, and to Launchpad's own API where a page that is
already open or a stored item depends on it, and whether it is compatible with
demos that are already deployed:

| Date | Change | Compatible |
|---|---|---|
| 2026-12-01 | New optional variable `launchpad_instance_id`. New tag `launchpad:instance` on instances other than `default`. New state key `demos/<id>/instances/<instance>/terraform.tfstate` for those | Yes. A demo that does not declare the variable ignores it. `default` keeps its state key and its tags, so a running demo is updated and destroyed as before |
| 2026-12-03 | New optional variable `launchpad_access_public_key`. A demo that declares it gets signed links that expire after 24 hours, and its `launchpad_url` has no token. New state attribute `accessLinks`. New route `GET /api/demos/{id}[/instances/{instance}]/open` | Yes. A demo that does not declare the variable ignores it. An empty key is today's behaviour exactly, and Launchpad passes a key only to a demo that declares the variable. A missing `accessLinks` reads as legacy, so a running demo keeps its link. A Launchpad rolled back past this change cannot open a signed instance but still updates and destroys it. `demoif` only warns |
| 2026-12-03 | New optional output `launchpad_control`, the control hook, and the runner's `control` event. New state attribute `controlCipher`. New route `POST /api/demos/{id}/instances/{instance}/control` | Yes. A demo that does not declare the output is not called. A missing `controlCipher` means no hook, and the instance gets one on its next update. A run in flight during the deploy is unaffected. `demoif` only warns when the output is not `sensitive` |
| 2026-12-03 | Access request limits and what a `user` sees: a pending request expires after 30 days and at most 500 are pending (`429 too_many_requests`); `GET /api/admin/requests` holds at most 200 and has `truncated`; a `user`'s state has `error`, `launchedBy` and a legacy `url` blank; the budget of 60 sign-in emails an hour (`LIMIT#email`, `EmailSuppressed`); a member's domain is checked on every request; the control hook's token is at least 16 characters, and an output Terraform cannot read keeps the stored hook; the gate's rules for a link (line breaks, the cap in whole seconds, link first, the cookie's cap) and a new access token when a demo moves from legacy to signed | Yes. Only the admin has used Launchpad until now, so no `user` sees a change, and the admin's answers are the same. `truncated` is a new field. A demo that follows the rules for links is compatible with one that does not: the golden vector is unchanged. A running demo is updated and destroyed as before |
| 2026-12-03 | Standards for every demo: a rail with Console and Resources, Narrate, no autostart, a table per instance with a task role limited to it, and separate shutdown and control tokens. The standard "no AWS permissions for the app" becomes "a task role limited to one table" | Yes for the interface. `demoif` does not test them, and a running demo is updated and destroyed as before. A demo meets them when its own agent next changes it. An operator who narrowed `DemoDeployPolicyArn` adds DynamoDB and IAM rights for demos that do |
| 2026-12-03 | Roles and routes: the role `user`; email sign in (`/api/auth/email/*`); `GET /api/admin/requests` and `POST /api/admin/requests/{email}/approve` and `deny`; the items `ACCESS`, `OTP#email:<address>` and `LIMIT#approval-sms`; the state flags `canTearDown` and `canControl`. Launch, new instance, retry launch, update, teardown, credentials, refresh and the log tail become admin only | Yes. A demo sees none of it. No route or field the page uses was removed, so an open tab keeps working. Only the owner ever signed in, and the owner is the admin, so nobody loses a right. Items written by an older release load as before |
| 2026-12-05 | Publish step: the optional state attribute `publishedAt`, and the routes `POST /api/demos/{id}/instances/{instance}/publish` and `.../unpublish` (admin). A `user` sees only published instances, and `/open` answers `404` for an unpublished one. States carry `published` and `canPublish`. A teardown request clears `publishedAt`. The initialise step convention for demos | Yes for demos: nothing in the interface changed, and no demo needs a change. **Behaviour change:** an instance running before this release has no `publishedAt`, so it is unpublished, and members stop seeing it until the admin publishes it. Updates and teardowns of running demos work as before. A page opened before the release keeps working: the new fields are additions, and an older page ignores them |

## Observability

Both Lambdas emit CloudWatch Embedded Metric Format lines in the `Launchpad`
namespace. The metrics are:

* `SignInStarted`, `SignInFailed`, `UserRegistered`
* `ApprovalRequested`, `ApprovalSmsSent`, `ApprovalSmsSuppressed`,
  `AccessApproved`, `AccessDenied`
* `EmailCodeSent`, `EmailNotSent{reason}`, `EmailSuppressed`
* `DemoOpened`, `ControlSent`, `ControlFailed`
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
