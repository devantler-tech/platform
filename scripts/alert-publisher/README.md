# Alert publisher

The company mail CronJob runs this publisher every 15 minutes. It collects the
mail check result, obtains a short-lived GitHub token from the token broker and
stores its incident journal on a persistent volume.
[CronJob configuration](../../k8s/providers/hetzner/infrastructure/controllers/mail-alert-publisher/cron-job.yaml)

The command accepts observations for a fixed list of platform routes, all owned
by the public Platform repository. Each route has one reviewed issue title in
`publisher.go`; `platform-alert` is the fallback for a signal the deployment
cannot attribute to a narrower route. A new route needs public-message review
(#4683).

The caller supplies one JSON observation on standard input:

```json
{
  "route": "cnpg-degraded",
  "state": "firing",
  "observedAt": "2026-10-24T20:00:00Z",
  "complete": false
}
```

States are `firing`, `healthy`, and `unknown`. A healthy observation requires
`complete: true` after a complete successful detector scan. The caller must
authenticate its source and establish that scan before invoking the command.
An expired signal or failed scan uses `unknown`. Unknown fields, routes and
states are refused without echoing their contents. The input contains no public
body, repository, resource identity, diagnostic, URL or destination.

An init container can write the same observation to a regular file. Give the
publisher the absolute path with `--observation-file` and mount it read-only.

To observe several routes in one run, init containers write one `<route>.json`
file per route into a directory and the publisher reads it with
`--observation-dir`. A subdirectory, link, pipe, other file name, file whose
observation names another route, invalid observation, or one outside the time
window refuses only its own slot. The run still records the other routes in one
journal commit and still publishes pending work. The log names each refused slot
by file name or route, never by its contents, and the run then fails. A
directory that is not one, or that holds more than 32 entries, refuses every
slot in the same way. An empty directory only processes persisted work.

## Publication boundary

The deployment supplies an installation token minted by the existing GitHub token
broker. The reviewed broker policy must grant Issues write only on Platform.
GitHub includes Metadata read. The broker supplies an opaque token, so the policy
is the authority for its permissions. Before writing, the publisher confirms
that the token can access exactly the Platform repository and checks its
immutable identity, visibility, archival state and issue availability through
GitHub. Only the two approved broker bot identities can confirm an incident
receipt.

The publisher reads the short-lived credential from a private file once per
invocation. The workload that supplies it must confine the token to the
publisher. The token must not appear in arguments, observations, logs or
detector environments. The deployment also needs private durable state and
constrained GitHub egress.

Explicit activation uses these operator-supplied facts:

```sh
alert-publisher --enabled --state-dir /state/alert-publisher \
  --token-file /credentials/github-token
```

`--drain` processes persisted work without reading a new observation. Credential
and network access require `--enabled`. The company mail CronJob passes it with
its observation, token and local journal paths.

GoReleaser builds the Linux executable and the local snapshot image. The
package workflow tests the image, archives it, and publishes those same bytes
from reviewed main. It signs the resulting digest and records the source
revision and tested archive in the build attestation.

## Durable handling

The state directory must live on durable storage, have private permissions, and
be shared by every process publishing this route. A single filesystem lock
serializes writers. An atomic, synchronized journal records the intended
operation before network access. Runner-local temporary storage is unsuitable
for cross-run state.

Each route holds at most three pending operations, so new work never takes the
journal past 54. The journal still reads up to 64, the bound before routes had
their own share, so an older journal stays readable; no observation adds work
while the journal holds 64. The journal is also bounded at 128 KiB, write
attempts at 33 per UTC day across all routes, eight per route and six per
operation, and uncertainty at seven days. Of the 32 ordinary attempts, one is
held for every route that has not attempted a write that day. Repeats share
the rest. At saturation, a route that fires after a confirmed recovery can
use one extra attempt. Recoveries wait when the ordinary allowance is full.
Deferred work reports the local publication quota and its route, and the
heartbeat still shows the backlog until it can drain.

A route that used its own eight writes waits differently. A recovery never takes
the eighth, not even when GitHub refused it and it is tried again, so the last
write always reports a condition that needs attention.
After that, only the newest state of the route waits for the next UTC day. The
journal records the state of each route's last confirmed update. When that update
shows a condition on an open issue, the run names the route and succeeds, so one
noisy route no longer looks like a broken publisher. Otherwise the run still
fails: GitHub refused the last write, someone closed the issue while the
condition is still firing, or the journal has no confirmed state yet. An image
built before the journal recorded that state refuses the newer journal.

Confirmed operation receipts are retained for a rolling eight days, which
touch nine UTC days of the write budget. The journal keeps up to 315 receipts
across that window, including one earlier write per route. Recovery must use
an image that can read these bounds after the extra attempt has been used.
A full share or outbox refuses that route's observation rather than
acknowledging work it did not save.

Each route keeps its own order. When a route's next operation cannot proceed,
because it is deferred, unconfirmed, quarantined, out of its daily share or its
own read failed, publication skips that route for the run and continues with the
others. An authentication or rate-limit refusal applies to every request and
stops the run. Setup (opening storage, reading the journal and recording
observations) and publication each get 45 seconds. A new write starts only while
30 seconds of publication remain, so a run never runs out of time between saving
an intent and its write. Confirming a write already sent always proceeds. Work a
run does not start waits for the next run.

A POST timeout or server error leaves an unconfirmed operation. Later runs read
bounded, paginated history for its exact marker and verified bot actor. They
never automatically repeat an unproven write. Multiple matches, incomplete
history, changed identity or expired uncertainty require operator reconciliation.
Authentication and rate-limit refusals retain work with a bounded retry time.

An initial actionable message mentions the maintainer once. Repeated observations
share the issue. Recovery and loss of signal add fixed messages while retaining
open remediation. A later transition into firing reuses an open issue and creates
a new issue when the earlier issue is closed. This includes `unknown` to
`firing`: closure never establishes a healthy observation, and a newly confirmed
actionable condition still needs tracking. The command never closes a remediation
issue.

Exit 0 means processing completed, including an initial healthy or duplicate
observation that required no publication, and a route waiting only because it
used its own daily share. Exit 2 means invalid input, deployment
facts or storage. Exit 3 retains deferred or unconfirmed work. Deferred outcomes
use fixed reasons for a local quota, a scheduled retry, the publication time
budget, or the GitHub response category. Exit 4 requires operator reconciliation.
A refused observation still fails the run after the
other routes are recorded and published. Only journaled object receipts prove
GitHub delivery.

The platform alert routes moved here from Slack in #4683: detector CronJobs
report through their Job result, and the in-cluster Alertmanager and Coroot are
read, never written. Alertmanager stays as the receiver for pushed alerts, and
the external heartbeat stays. The inbox, mobile and same-thread delivery checks
in #2755 remain open. The shared Slack credential is retired (see
`docs/dr/alerting.md`).

## Cluster-independent journal

The optional `r2` backend supports the independent journal needed by #5328
and #4683. It uses the maintained AWS S3 SDK with explicit static credentials,
the configured account's global Cloudflare R2 S3 endpoint, region `auto`,
bounded requests, no redirects and no automatic request retries. It does not
discover credentials from the environment or create a bucket. The existing
declarative Cloudflare owner provisions storage; no browser writes are needed.

Two private projected JSON files supply every storage fact. Configuration has
exactly `accountId`, `bucket`, `key` and `instance`. The account ID is 32 lower-case
hex characters; the bucket is a 3–63 character lower-case bucket name without
dots. The object key is a lower-case relative path ending in `.json`, using
letters, digits, slashes, underscores and hyphens. The explicit instance name
uses 1–64 lower-case letters, digits and hyphens, starting with a letter or digit.
Credentials have `accessKeyId` and `secretAccessKey`, with an optional
`sessionToken` for explicitly supplied short-lived R2 sessions. When present,
the session token must be a nonempty 16–6144 character string containing only
letters, digits, slash, plus, equals, underscore, dot or hyphen. The SDK signs
and sends that exact token with each storage request; ambient session tokens
are never loaded. Expired or refused credentials fail the storage operation
without automatic refresh, retry or a fallback credential. This command does
not mint, renew or persist provider credentials. Both files are
bounded at 8 KiB, regular, and inaccessible to other users; write permission for
the projected credential's group is refused. Unknown, duplicate, missing or
malformed facts are refused without echoing them. Operator facts never come
from the observation payload.

Initialize an absent journal **once**, without any GitHub credential:

```sh
alert-publisher --enabled --journal-backend r2 --initialize-journal \
  --r2-config-file /config/r2-journal.json \
  --r2-credential-file /credentials/journal.json
```

Initialization uses `If-None-Match: *` and reads the committed object back,
checking its acknowledged revision, random identity and instance. It refuses an
existing object. An uncertain initialization returns failure, never a receipt
or automatic retry. A missing live journal is an error, even if a prior write
has an uncertain outcome: a negative read does not cancel an in-flight write.

Normal explicit activation uses the same storage files alongside the
projected broker token:

```sh
alert-publisher --enabled --journal-backend r2 \
  --r2-config-file /config/r2-journal.json \
  --r2-credential-file /credentials/journal.json \
  --token-file /credentials/github-token
```

Do not pass `--state-dir` in remote mode. `--drain` remains available. Disabled
commands read no input, credentials or network; invalid invocations and
observations stop before credential loading. Initialization cannot be combined
with draining or GitHub publishing facts.

Each invocation reads the complete bounded object and its ETag together and
owns a separate revision. Every journal barrier uses `PutObject` with
`If-Match`, advancing a generation and random nonce only after an acknowledged
new revision. Writes are paced at one per second per backend instance;
provider throttling, conflicts, cancellation, missing acknowledgements and
uncertain responses stop that invocation without another GitHub write or a
local fallback. The provider still enforces limits across independent processes.
Remote envelopes are bounded at 132 KiB around the unchanged 128 KiB journal.
Wrong instance, partial or ambiguous JSON and invalid revisions are refused.

The saved send intent still precedes every POST. Loss of its storage response
never authorizes sending; later invocations reconcile the persisted operation
marker. Receipt persistence also uses the conditional session. A UTC-day change
after persistence defers the unsent operation durably, so its next attempt
reserves the new day's budget. Expiry and cancellation are checked again after
the storage wait before publication.

### Recovery and activation limits

Conditional writes protect competing current writers. They **cannot detect a
privileged restore of an older valid object**. Generation and nonce do not
provide an independent rollback floor. This publisher does not automate a
restore or repair corrupt state. Keep all publishers disabled, establish that
prior in-flight writes have ended, and use a reviewed operator recovery
procedure that reconciles the authoritative bot-authored GitHub objects,
operation markers, receipts and current-day budget before replacing state.
Missing or duplicate markers and incomplete reads remain quarantined. Never
hand-edit the live object, initialize it again as a retry, or replay an old
snapshot as if it established fresh state.

Before activating a route with this backend, verify
the actual private bucket, retention and lifecycle rules, available least
privilege and independent credential/state custody through the declarative
Cloudflare owner. Keep the bootstrap credential out of the publisher; its
storage client issues only GetObject and conditional PutObject. Do not reuse a
backup credential or publish the journal via a custom domain. Demonstrate real
provider conflicts, uncertain writes and runner-crash recovery, then bind the
fixed heartbeat and cut over routes with rollback. Neither a local file copy
nor a runner cache/artifact is a transactional journal. The controlled inbox,
phone and same-thread acceptance in #2755 remains required.

The opt-in native storage test uses the actual R2 client and a dedicated proof
configuration. Its key must be `proofs/alert-journal-native-v1.json` and its
instance must be `alert-journal-native-proof`; the ordinary journal target is
refused. Use only the independently approved journal proof bucket and credential,
never a backup credential. With both private JSON files prepared, run once:

```sh
ALERT_R2_PROVIDER_PROOF=run-once \
ALERT_R2_PROOF_CONFIG_FILE=/private/proof/config.json \
ALERT_R2_PROOF_CREDENTIAL_FILE=/private/proof/credential.json \
go test -count=1 -v ./scripts/alert-publisher \
  -run '^TestR2NativeProviderConflictLostResponseAndProcessExit$'
```

It refuses an existing proof object, demonstrates actual conditional-write
conflicts, hides one real committed write's acknowledgement from its caller,
and reads a durable intent after an owned child exits without cleanup. It emits
only a closed verdict and retains the proof object. A failed or interrupted
attempt must be investigated; do not delete or replace it to retry. Ordinary
tests skip this proof. A skip or an offline fixture pass does not establish
provider acceptance, and this storage proof does not establish GitHub delivery
or controlled inbox and phone acceptance.

Sources: [R2 consistency and in-flight writes](https://developers.cloudflare.com/r2/reference/consistency/),
[conditional PutObject](https://developers.cloudflare.com/r2/api/s3/extensions/#conditional-operations-in-putobject),
and [AWS SDK retry policy](https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/configure-retries-timeouts.html).
