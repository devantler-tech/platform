# Email secure defaults

The setup program (`scripts/private-mail-config`) declares the Email server's
security settings, applies them at every start and reads each one back before the
server serves. A setting changed in the web interface returns to its declared
value at the next start. The audit behind these values is recorded on #5387; it
was checked against the Stalwart v0.16.27 source. Production runs 1.2.1 since
30 November 2026, whose plan declares the same policy under its own names.

## Declared

### Inbound checks

- **DKIM and ARC verification**

  **Value**  relaxed on `smtp-inbound`, off elsewhere

  **Why**  Upstream keys every verification on local port 25, and the inbound listener is 1025. The server
  ignores a quoted value and falls back to relaxed on every listener, so each verification value is a bare
  constant.

- **SPF verification of the EHLO name and MAIL FROM; reverse-IP verification**

  **Value**  relaxed on `smtp-inbound` when the deployment names its mail load balancer (`--mail-proxy-source`,
  which production sets); off otherwise

  **Why**  The listener then takes the client address from that load balancer's PROXY header, so these judge the
  sender. Without it the address could be the load balancer's own, so they stay off. Relaxed records each result
  in the Authentication-Results header and for the spam filter. The MAIL FROM result, or the EHLO result when
  MAIL FROM is empty, also feeds DMARC; reverse IP never does. Strict would refuse every sender whose domain
  publishes no SPF record and every host without matching reverse DNS.

- **DMARC verification**

  **Value**  strict on `smtp-inbound` when the deployment names its mail load balancer, relaxed there otherwise;
  off elsewhere

  **Why**  Strict applies the sender's published policy. A message that fails DMARC is refused when its domain
  publishes `p=reject`, and deferred when that result is a temporary error. A domain without a record, `p=none`
  or `p=quarantine` is accepted, and so is a message whose policy could not be read. Quarantine only adds to the
  spam score. A mailing list or forwarder that passes on mail from a `p=reject` domain and breaks its DKIM
  signature makes that mail fail DMARC, so it is refused: the refusal does not consider the ARC result.

- **Non-FQDN HELO rejection; Received and Return-Path headers**

  **Value**  on `smtp-inbound` only

  **Why**  The same port-25 keying left them off.

- **Authentication-Results header**

  **Value**  on `smtp-inbound` only

  **Why**  Outbound mail no longer carries this server's verdicts.

### SMTP

- **VRFY and EXPN**

  **Value**  off

  **Why**  Address enumeration.

### Bans

- **Period for authentication, abuse, loiter and scan bans**

  **Value**  one day

  **Why**  Upstream bans never expire. Mail apps, programs and people on its web pages reach the server with their own address (#5448,
  [below](#bans-and-limits-on-the-web-pages)).

### Logging

- **Bans and blocked addresses**

  **Value**  logged

  **Why**  They name only an address. Sign-in and mail activity stay out of the console log (#5416).

### Outbound

- **DKIM signing by the server**

  **Value**  off for everything it sends: a sender's mail, delivery notices, Sieve replies, and DKIM, SPF, DMARC
  and TLS reports

  **Why**  Amazon SES signs every relayed message for the domain, and refuses a message that already carries two
  `DKIM-Signature` headers (`554 Transaction failed: Duplicate header 'DKIM-Signature'`). Upstream signs each of
  these with two keys it makes itself (Ed25519 and RSA), so SES refused a sender's mail to an outside address.
  What SES does with the rest of it is under [Other outgoing mail](#other-outgoing-mail). A sender's mail is set
  on `SenderAuth` in 0.16.27 and on `MtaStageData` in 1.x.

- **Signing keys**

  **Value**  the mail domain makes none (`Manual`), and a key it already has is removed

  **Why**  Upstream makes two at the first normal start, and `Manual` keeps the ones an earlier setup's domain
  made. Without a key the server signs nothing, even when a setting above was changed by hand. A key of the mail
  domain is drift, whoever made it. Nothing outside the server changes: its DNS management is `Manual` too, so
  it publishes no record for a key, and Amazon SES signs with its own. The previous setup still starts on the
  store. Its domain then makes two new keys, which its settings do not use.

- **Own `Message-ID` as `References` (system Sieve script `reply-threading`, run at the DATA stage)**

  **Value**  a signed-in sender's message without `References`

  **Why**  Amazon SES replaces the `Message-ID` of every message it relays, so a reply names one the sent copy
  does not have and is not grouped with it (#6809). SES leaves `References` alone, and a reply repeats it. The
  script only writes that header above the message, so the rest of it and the sent copy do not change. A message
  that has `References` is left alone: a reply repeats those, and the sent copy has them too. The server could
  add to them only by writing the whole message out again, and loses lines it cannot parse. A script that fails
  leaves the message unchanged.

- **Redirects by a person's Sieve filter**

  **Value**  none (`maxRedirects` 0)

  **Why**  A redirected message keeps its author's From, so Amazon SES refuses it, and the server tells nobody:
  a message whose filter kept no copy here was gone. The redirect now does nothing, so the message stays in the
  mailbox and the filter's other actions still run. The server tells mail apps the limit (`maxNumberRedirects`),
  from which the webmail knows that a forward does nothing. This includes redirects that SES would accept and
  those to an address here. The previous setup does not declare it, so it leaves the 0 in place. See [Other
  outgoing mail](#other-outgoing-mail).

### Spam

- **Pyzor lookups**

  **Value**  off

  **Why**  Egress allows only DNS and the relay, so they only time out, and they would also send message digests
  to a third party.

- **Classifier training samples**

  **Value**  kept 30 days

  **Why**  Samples are private message data.

- **Filter rules**

  **Value**  spam-filter v3.0.5 from the image (v3.0.2 on 0.16.27), without the shortened-link list

  **Why**  The upstream default downloads the latest release, which egress blocks, so every score was zero. See
  [Spam filter rules](#spam-filter-rules).

- **Network and country of a sender**

  **Value**  not looked up: the lookup names no source (1.x only)

  **Why**  The server downloads four lists from GitHub for this, and egress blocks that. It tried again up to
  once a minute and filled the log. No setting or spam rule here uses them. "Disabled" is the default, which an empty
  store does not keep, so the server would add its own lists at its first start. The hourly check's key cannot read
  this setting, so only a start checks it.

### Reports

- **DMARC, DKIM and SPF failure reports**

  **Value**  off

  **Why**  They carry message content to whoever a sender's domain names. Aggregate DMARC and TLS reports stay
  on.

### Retention

- **Trash and Junk expunge**

  **Value**  30 days

  **Why**  Pins the upstream default.

### Throttles

- **Sender IP, sender-to-recipient, and submission per account**

  **Value**  5 per second, 25 per hour, 100 per hour

  **Why**  The server seeds the first two only into an empty collection, so all three are declared.

### Submission

- **Sign-in required and offered over TLS, sender checked, submission throttle**

  **Value**  on both `submission` (587, STARTTLS) and `submissions` (465, implicit TLS, served only with
  `--hostname`)

  **Why**  Each rule is built from one list of the submission listeners, whether or not 465 is served. A rule
  that named only one would let the other accept mail without sign-in. Without `--hostname` the setup removes a
  stored `submissions` listener, so the previous setup image can start on the store.

### Server names

- **Default hostname; web host**

  **Value**  `--hostname` (production: `mail.devantler.tech`), else the settings' `hostname`; `--web-hostname`
  (production: `stalwart.platform.devantler.tech`)

  **Why**  The default hostname is the SMTP greeting and EHLO name and the host mail apps are given for IMAP and
  SMTP. The serving process's `STALWART_PUBLIC_URL` names the same web host for OAuth and JMAP.

### Advertised services

- **What autoconfig, autodiscover and the PACC document offer**

  **Value**  IMAP and SMTP at the default hostname with implicit TLS only (993, 465); JMAP, CalDAV, CardDAV and
  WebDAV at the web host; no POP3 or ManageSieve

  **Why**  Upstream also advertises POP3 and ManageSieve, which this server does not serve. Upstream always
  offers 465 for SMTP, so without `--hostname` it is offered but not served, as before. Read back exactly, so a
  stored POP3 entry is drift.

- **MTA-STS policy for other mail servers**

  **Value**  mode `enforce`, lifetime seven days, the mail host only

  **Why**  Senders that implement MTA-STS must use TLS and validate the mail host's certificate.
  The hourly check compares the mode, lifetime and host.

### HTTP

- **Upload endpoint**

  **Value**  refused except at the maintainer's own upload URL

  **Why**  The endpoint ignores the JMAP permission list, and the access rule runs before sign-in, so it can
  only name the maintainer's account in the path. Another signed-in account can still store an unusable
  temporary upload there, counted against the maintainer's upload quota. On the first start of an empty store,
  before the account exists, uploads stay refused for everyone.

## MTA-STS enforcement

Enable enforcement after inspecting a clean, authenticated external TLS report
delivered to the domain's reporting address. Configure `--mta-sts-enforce`
for mail setup. The hourly drift check inherits the same flag.

Deploy the HTTPS policy first and verify the served mode, MX, and lifetime
over IPv4 and IPv6. Verify public SMTP STARTTLS against that MX. Then publish
a fresh `_mta-sts` record ID in the DNS endpoint, its admission rule, and the
rendered policy test. Verify the new ID at the authoritative DNS servers.
Follow the same order when returning to testing mode, using a fresh ID to
refresh sender caches.

## Web pages behind the GitHub sign-on

People sign in with GitHub before they reach the mail server's own sign-in,
account and administration pages at `stalwart.${domain}`. The route
(`k8s/bases/infrastructure/stalwart/administration/http-route.yaml`) sends everything
to `oauth2-proxy-mail` except these paths, which go straight to the server as before:

| Open path | Match | Who calls it |
| --- | --- | --- |
| `/jmap` | whole path segments | The webmail, in the browser and on its server; the bookkeeper; the agents' account, which can read mail only here; the account and administration pages once signed in. |
| `/dav` | whole path segments | Calendar and contact apps on phones and computers, and the webmail's server. |
| `/auth/token` | exact | The webmail's server, to exchange and renew its tokens; the account and administration pages. |
| `/.well-known/jmap` | exact | The webmail, in the browser and on its server (its readiness check too). |
| `/.well-known/caldav`, `/.well-known/carddav` | exact | Calendar and contact apps, and the webmail's server, to find `/dav`. |
| `/.well-known/oauth-authorization-server` | exact | The webmail's server, to find the sign-in page. |
| `/healthz/ready` | exact | Stalwart readiness for the approved webmail origin. |

`/jmap` and `/dav` ask for a mailbox sign-in themselves (without one, the JMAP
session document names no account). `/auth/token` takes only a code or token the
server issued, and the rest are public documents. The setup
and the drift check reach the server inside the cluster, and autoconfig and
MTA-STS have routes of their own, so none of them uses this list. A new entry
needs a caller that cannot sign in with GitHub. The tests in
`scripts/tests/private-mail-preparation` and `scripts/tests/bulwark` fail when the
list changes, when an open match is neither exact nor a listed prefix, and when
anything else leads straight to the server.

Behind the sign-on, the auth-proxy forwards only the server's own pages and the
API they call: `/`, `/login`, `/device`, `/account`, `/admin` and `/api`. For the
pages of the 1.x server it also forwards `/ui-<hash>.css`, `/ui-<hash>.js` and
`/auth/logout`, each exactly; 0.16.27 serves nothing there. The sign-on decides only
who reaches the pages. The server ignores the identity headers it adds, and the
mailbox sign-in stays.

### Bans and limits on the web pages

The server counts failed sign-ins and anonymous requests per address, and bans an
address for a day after 100 failed sign-ins in a day. The Gateway writes each
person's address into `X-Mail-Client-Address`, replacing anything the client
sent. The sign-on passes that header on, and the mail server's client proxy reads
the address from it alone. So people on the web pages are counted and banned by
their own address, as mail apps and programs are, and one person's failed
sign-ins do not affect anyone on another address. A ban also stops mail apps on
the banned address. The client proxy answers 400 to
a request without exactly one valid address there.

To end a ban early, follow the steps for a blocked address in
[Own address blocked](#own-address-blocked).

### When GitHub or Dex is down

Mail apps, programs and people already signed in to the webmail keep working. If
`oauth2-proxy-mail` itself is down, the webmail stops too, as before, and mail apps and
programs still work. An administrator reaches the pages with the cluster's
[admin access](../oidc-kubectl.md), which needs neither GitHub nor Dex and is
not affected by a ban. The mailbox sign-in stays:

```sh
kubectl --context admin@prod -n private-mail port-forward pod/private-mail-0 8080:8080
# then open http://localhost:8080/admin
```

### GitHub sign-in for webmail and administration

Stalwart 1.2.1 setup takes `--oidc-issuer` for the reviewed HTTPS Dex issuer.
Use the same argument for the drift check. Set `--web-hostname` to the Stalwart
host and `--webmail-hostname` to the separate Bulwark host. The administration
client uses the `/admin/oauth/callback` and `/account/oauth/callback` URLs on the
Stalwart host. The webmail client uses the locale-specific callback URLs on the
Bulwark host. Dex keeps the verified GitHub email in both tokens and identifies
the Stalwart account separately. Stalwart sends the entered address as the OIDC
`login_hint`. Dex selects the GitHub identity's registered personal account
when no address is supplied. An explicitly requested administrator account
requires fresh membership in the configured GitHub team. Repeated, unlisted,
and unauthorized selections are denied. Bulwark selects the registered personal
account and receives mail, calendar, contact and file access. Stalwart checks the
configured issuer and audience before it maps the token to the account and
applies its permissions.
Stalwart reaches the issuer through a private TLS relay that accepts only Dex's
hostname. Stalwart verifies Dex's certificate directly.

With GitHub sign-in selected, setup manages the mailbox records without reading
account password files or rewriting stored credentials. The initializer uses a
fresh credential for its temporary recovery server. The explicit local recovery
path uses the separately managed account credentials.

While GitHub sign-in is enabled, Stalwart sends normal password authentication
to the external directory. For independent local administration, run setup with
`--oidc-issuer` omitted. Setup selects the local directory and clears the
managed external client and scopes from the administration application. On a
fresh store, Stalwart 1.2.1 assigns the default roles on its first normal start
and preserves them when setup switches directories. Use the recovery path above
to sign in after startup.

If Dex was unavailable at mail server startup, an authenticated settings
reload reopens the directory once Dex is reachable. If no administrator session
is available, use the protected GitOps deployment to restart the mail server.
Verify both GitHub sign-ins after the directory reopens.

#### Keep native clients working

Before enabling GitHub sign-in, verify IMAP and SMTP on the maintainer's native
client using its Stalwart app password. App passwords also work for HTTP Basic
clients using JMAP, CalDAV and CardDAV. They are checked against the local
account even when GitHub sign-in is enabled or Dex is unavailable.

The agent needs its own Stalwart app password for SMTP submission and read-only
JMAP. While the local directory still serves, use an authorized administrator
session to [create an app password for the existing agent account](https://stalw.art/docs/auth/accounts/manage/#add-an-app-password-or-api-key).
Use `Inherit` permissions so it carries the account's existing grants and the
SMTP recipient restrictions still apply. The maintainer saves the generated
secret in the [agent mail Keychain item](../../scripts/verify-agent-mail/README.md).
The ordinary directory password stays in OpenBao for recovery of the local setup.

For a managed rotation, the protected staging runner can call
`scripts/stage-agent-mail-custody.sh` with its approved loopback OpenBao tunnel,
the projected staging identity token, and the private memory-backed directory.
The directory holds `agent-rotation-approval.json` from the verified host
request and `agent-rotation-receipt.json` from Stalwart. The approval binds
the rotation, native account and predecessor IDs, current custody version,
and SHA-256 digest of the host's public recipient. The staging identity can
create a pending record and confirm the exact readback. The enrolled host and
the separately approved promotion must verify the same pending generation
before the predecessor can retire.

The staging workflow records the Job and Pod identities and signed image digest
in `agent-rotation-source.json`. While it holds the production deployment lock
and the Job is running, `scripts/capture-agent-mail-staging.sh` verifies the
running container before and after the read. The workflow supplies registry
read access through memory-backed Docker configuration. Continue after
`AGENT_MAIL_STAGE_TRANSFER=PASS` confirms the immutable pending record.

Run the protected Rotate Agent Mail Credential workflow after Stalwart has
staged the replacement and custody has verified the pending record. Supply the
approved rotation, native account and predecessor, prior custody version,
temporary public Age recipient, and host receipt key fingerprint. The workflow
checks the current custody version and confirms the immutable pending record
matches those inputs before sealing the replacement. Its one-day artifact
contains the ciphertext and Sigstore bundle. Match the GitHub run ID and signed
revision to the local approval before installing the handoff. The local
approval holds the predecessor verifier on the Mac.

The protected promotion runner uses `scripts/promote-agent-mail-custody.sh`
with its own projected identity and the verifier built from the reviewed
revision. It checks the signed host receipt against the approved request and
the exact pending credential. It uses the approved prior version for the
conditional write and confirms the successor in OpenBao. The active record
retains the verified receipt for subsequent retirement. If the dispatch stops
after OpenBao commits the write, submit the same approval and receipt in a new
protected dispatch. It confirms the exact successor without creating another
version.

A protected retirement workflow must hold the production deployment lock while
using `scripts/read-agent-mail-retirement.sh` to read the current generation.
The script uses a dedicated read-only identity, rechecks the signed host receipt,
and writes a password-free ticket to the private memory-backed directory.
Pass the directory to Stalwart bootstrap to verify the replacement and remove
the single predecessor. Require `AGENT_MAIL_RETIREMENT=VERIFIED` and live
authentication readback before recording retirement as complete.

Require a pass from `go run ./scripts/verify-agent-mail -require-app-password`
before and after activating GitHub sign-in. It checks allowed authenticated
submission and rejected recipients and senders without sending a message. After
activation, also verify the maintainer's native client. A restored mailbox
datastore retains the app-password record. When rebuilding from configuration
alone, enroll a new app password and update the Keychain before relying on agent
mail again.

The protected bootstrap can stage a replacement for the declared agent mailbox
with `--agent-rotation-staging-dir`. With the flag unset, enrollment is disabled.
The staging directory must be a private tmpfs mount. The protected input
`agent-rotation-request.json` supplies the rotation ID and, when available, the
preceding credential ID. Initial enrollment without a preceding ID requires
exactly one existing app password.

Use the staged receipt only after the bootstrap reports `AGENT_MAIL_ENROLLMENT=STAGED`.
The receipt stays in the memory-backed staging directory for the protected
custody handoff. A failed stage leaves normal mail startup and the prior
credential available.

Render the staging or retirement Job with
`scripts/render-agent-mail-rotation-job.sh` from the approved pre-maintenance
StatefulSet snapshot. The protected caller verifies the exact signed serving
image, fences the serving workload, verifies exclusive custody of the bound
claim, and checks that the rotation network policy is active before launching
one Job. Create its immutable input Secret with the name of the Job. Staging
uses the approved request and makes its receipt available after a verified
bootstrap shutdown. Retirement uses the verified promotion ticket and fails
the Job if bootstrap cannot confirm retirement. Remove the maintenance Job and
confirm that the store is released before resuming the serving workload.

Deploy a signed bootstrap image with both credential rotation modes before
starting the first rotation. Staging checks both modes on the serving image
before pausing mail, using a local container without mounted data or network
access. Retirement checks its own mode on the image serving mail at that
time.

The protected launcher uses `scripts/fence-agent-mail-rotation.sh` with the
recorded run, source revision, workload and storage UIDs, and suspended Job UID.
Install the admission policy and binding produced by `render` before `pause`.
The fence checks rejection of an unrelated Pod and admission of the exact
Job-owned Pod on every serving API instance. Wait for `detached` before
starting the worker. After removing the Job, wait for `released` while the
admission fence is still in place. Remove the run-owned policy, binding, and
input Secret, then call `resume` and check `ready`. The StatefulSet annotation
preserves the approved owner and workload spec digest if an API response is
interrupted.

Dispatch **Maintain Agent Mail Credential** from main with `stage` and
`stage-agent-mail`. The approval contains the account ID, predecessor ID,
rotation ID, approved recipient fingerprint and current OpenBao version. The
run takes custody of the staged replacement in OpenBao and resumes serving mail.
Before Stalwart issues the replacement, the worker records the exact pre-issue
inventory on the encrypted store. It seals the one-time receipt to the approved
post-quantum recovery recipient before returning it to the protected runner. The
existing production SOPS identity opens that receipt in runner memory. The
approved host recipient fingerprint stays bound to the later host handoff.

An interrupted transfer can resume with the same stage approval once mail is
serving. An existing OpenBao record is read back. If no pending record has ever
existed and the approved current version still matches, the worker retries
from the sealed receipt on the store. A lost native creation response can be
retried only if the inventory proves the exact orphan and all pre-existing
credentials. Retirement removes the sealed receipt after the promoted OpenBao
and native credentials are verified.

Pipe the successful signed host install into
`scripts/prepare-agent-mail-promotion.sh <local-approval.json>` with Bash
`pipefail` enabled. The helper reads the production post-quantum recipient
from the signed main revision and emits only the protected dispatch JSON.
Use that output with `gh workflow run maintain-agent-mail-credential.yaml
--repo devantler-tech/platform --ref main --json` after the install and
preparation pipeline has succeeded. The predecessor fingerprint stays in the
local approval file. The protected runner uses the existing production SOPS
identity and verifies the original signed publisher and the host's receipt
before updating the OpenBao generation.

After promotion passes, dispatch `retire` with `retire-agent-mail` and the
same promotion approval. Retirement verifies the current generation and its
signed host receipt before it pauses mail. The dispatch approval carries only
identifiers, version numbers and fingerprints.

The protected operation records its run, source revision, rotation and resource
identities in an immutable ConfigMap before pausing mail. If the run ends while
its fence remains, dispatch **Maintain Agent Mail Credential** with `recover`
and confirmation `recover-agent-mail`. Supply the original `phase`, `run`,
`source` and `rotation` in the approval JSON. The operation confirms the
original dispatch is terminal, removes only the resources it owns, and checks
that the same volume serves mail again before removing the recovery record.

Do not re-run a failed run: a re-run stops at its first check and restores nothing.
Dispatch `recover` instead, also after a cancelled or timed-out run. It works when
`main` has moved on since the interrupted run. It tries three times. If it still
refuses, dispatch it again: every step can be repeated.

## Drift check

`private-mail-bootstrap check --api-key --url http://<host>:8080` reads the serving
configuration back with a scoped API key and compares it with the
declared plan, without writing. It exits 0 when they match, 1 on drift (a
setting changed by hand, an unexpected listener or account, or a setting it
could not read) and 2 when it could not run. Use the same production proxy source,
mail hostname, web hostname and webmail hostname flags as the setup.

An account that is not declared, such as a person's second mailbox, does not stop the
setup, and a start does not remove it. The check reports it, without its name, when
nothing else differs.

Declare the agent's mail aliases in `agentAliases` in the encrypted settings. Each
alias belongs to the existing agent mailbox. SMTP still limits the agent to the
maintainer when it signs in with the primary address or an alias.

To make a new address the agent's sole primary address, set `agent` to the new
local part and `agentPreviousName` to the previous primary local part. Leave
`agentAliases` empty. Setup reuses the existing account ID, removes the promoted
alias and binds the recipient restriction to the new address. Update the account
name in the agent's Keychain item and verify SMTP and JMAP with the new address.
For a protected rollback, install the rollback settings with the same bootstrap
image before activation. Set `agent` to the original primary and
`agentPreviousName` to the rollout primary. If the rollout primary was an alias
before the rename, list it as the sole `agentAliases` entry in the rollback settings.

It requires `settings.json`, `drift-api-key`, `relay-username` and
`maintainer-aliases`. A dedicated namespaced store projects the key from OpenBao.
Create and verify a replacement key before retiring the old one. The check waits
up to 30 seconds for the server to accept a connection, then asks once and
reports what it got.

In production the CronJob `private-mail/private-mail-drift-check` runs it at 37
minutes past every hour. It notices a change made in the web interface that is
still there at a run; a start before that run reverts the change unseen. The
kustomization copies the setup's flags and the server's image digest onto it, so
neither can differ. Its pods reach the server's management port through the
`private-mail-management` Service, without DNS, and nothing else. The only other
source admitted to that Service is the Crossplane provider for the server's
settings, `devantler-tech-provider-stalwart` (monorepo#5328). It signs in with
its own key, described below, and watches the settings in
`k8s/bases/infrastructure/stalwart/settings`: each `Setting` there reports in its
status whether the server differs from the declared value. Where its
`managementPolicies` include `Update`, the provider also puts the declared value
back. The setup still sets every value at a start, and a test keeps the two equal.
This check stays the authority on drift. The
lookup of a sender's network and country is the one declared setting that neither
this check nor a `Setting` watches: only a start restores it. The
`Setting`s cover the server's other single settings objects, and each listener, route,
limit, certificate, account and other list entry the setup declares. The
maintainer's receiving aliases come from the list in OpenBao. The agent's
account must have none.
Flux fills the three private account names into the `Setting`s from an
encrypted Secret; after a name changes, run
`scripts/write-private-mail-variables.sh` and commit the file it writes. The
provider reads the relay's user name from the `private-mail-relay` Secret, as the
setup does. The relay's password is in the same Secret, and the server reads it from
a file. The settings hold only the file's path. After the login changes, restart the
server: its setup writes the new user name, and a settings reload alone would pair
the old name with the new password. Then check that a message is delivered. Until
then a message the relay refuses stays queued. A
`Setting` does not notice an entry the setup does not declare, such as another
listener.

An administrator creates the provider's key once, by hand, because the server has no
other way to hand out a first key:

1. In the mail server's web interface, sign in with the administrator's address. An
   empty address signs you in to your own mailbox account, which cannot create this key.
   An account may have five keys, and expired ones count, so delete those first. Then
   create an API key with the description `temporary`, permissions `Inherit` and an
   expiry tomorrow, and copy it.
2. Run `scripts/create-mail-settings-key.sh` on a Mac. It takes the temporary key from
   the clipboard, puts the new key there and deletes the temporary one.
3. In OpenBao, add the new key to `infrastructure/email/drift-check` as
   `settings-key`. Keep the other property, which the hourly check uses.

To replace the key, delete `Crossplane mail settings` in the web interface first. If
the script is interrupted, delete both `temporary` and `Crossplane mail settings` there
and start again. If it stops by itself, it says what to do.

That key reads and changes every kind of setting that Git describes, also entries
Git does not name, such as another domain. It deletes nothing and changes no account: the server lets a key change an account only if the key holds
all of that account's permissions itself, a mailbox's included. A test keeps
`scripts/create-mail-settings-key.permissions.json` equal to what the `Setting`s need.

To run the check now, and follow it to its one line:

```sh
job="private-mail-drift-check-$(date +%s)"
kubectl -n private-mail create job --from=cronjob/private-mail-drift-check "$job"
kubectl -n private-mail logs --follow --pod-running-timeout=5m "job/$job"
```

For the production drift exercise, run **Verify Scheduled Mail Drift** from
protected main during a clear production window. A reviewed deployment can arm
the bootstrap with `PLATFORM_MAIL_DRIFT_WRITER_UNTIL` and an expiry up to two hours away
in UTC. Mount the dedicated memory volume in the bootstrap and mount it
read-only in the mail server. Check that the bootstrap reported
`MAIL_DRIFT_WRITER=STAGED` before dispatching. The hourly check keeps its
read-only key. Plan for the operation to reach its exercise step 30 seconds to
three minutes before the next scheduled check. The staged credential must
remain valid through the scheduled observation and the cleanup that follows.

The preceding scheduled check must confirm it can detect an exercise
registration. The exercise creates one randomly named, expiring OAuth
registration with no grants, scopes, redirects or credential. The next
scheduled check detects the registration, then the exercise deletes it and
verifies its absence. Existing OAuth registrations are never edited. Verify the
alert on the maintainer's GitHub channel and its recovery after the next clean
scheduled check. Remove the bootstrap setting and memory mount through the
reviewed deployment path after the run. Stalwart expires the credential at the
configured UTC time. If an exercise used the legacy environment secret, revoke
that credential and remove the secret after the run. A normal cancellation
forwards the runner signal to the exercise so it can remove its registration
and record the result in the encrypted output. If the readback is missing or unverified, including after a
runner loss, use the protected Stalwart administration path to check the
registration inventory before trying another exercise. Remove only the
expired disposable registration from that run.

A failed run is not retried. The mail alert publisher checks every 15 minutes
for a failed run, two and a half hours without a finished run, or a missing
CronJob. It opens or updates an issue in the Platform repository and records
recovery on the same issue when a later scheduled run finishes successfully.
Use the Job log to distinguish configuration drift from a check that could
not run. The issue contains the alert state and no mail configuration details.

## Bookkeeper receipt routing

On Stalwart 1.x, the private `bookkeeperReceiptRouting` setting opts the setup
and drift check into receipt routing. The SMTP DATA scripts remove any supplied
receipt marker. They add one for mail to the maintainer or a declared alias
when the single From domain passes DMARC, has a verified DKIM signature from
that exact domain, and passes the spam filter.

The maintainer's mailbox rule uses the marker, the approved sender address,
and a PDF attachment to copy the message to the receipt folder. Keep the
existing personal filter in effect with a Sieve include. Activate the new
script against the observed JMAP `ifInState` value, then verify the active script
and the folder's read-only share. Bookkeeper independently verifies the
original message signature and the attached PDF.

For rollback, reactivate the previous personal script with a fresh state
check before turning off receipt routing in the private settings. Keep the
sender list and mailbox details in the approved private configuration.

The initializer can declare an isolated Bookkeeper mailbox with
`--bookkeeper-sandbox-mailbox`. Its permission set lets Bookkeeper list
mailboxes, find and read messages, download attachments, and mark handled
receipts. The candidate rehearsal checks that company-mailbox access and
message deletion are refused.

Use `--bookkeeper-sandbox-fixture` alongside the sandbox enrollment directory
in a protected rollout to seed the fictional receipt for the development
collector. The initializer checks the mailbox revision when importing and
verifies the PDF before reporting `BOOKKEEPER_SANDBOX_FIXTURE=VERIFIED`.
It records that verification on the mail volume so a restart can find the
same receipt, and a later deletion does not cause a second import. The sandbox
mailbox disables SMTP delivery and the collector keeps its read and mark
permissions. An unverified fixture leaves mail service available.

The optional `--bookkeeper-sandbox-enrollment-dir` writes a private receipt
for one app password while the initializer owns the recovery process. The
initializer creates the private staging directory under its existing parent
on the mail volume when needed. Reuse the enrollment directory until the
verified receipt has been stored in
OpenBao. If the one-time response is lost, reconcile the uniquely labeled
attempt through the protected recovery procedure before retrying. Connect the
collector after custody and synthetic fixture delivery have been verified.

## Enroll the portal booking credential

The encrypted booking selection records the approved owner calendar ID under
`portal-booking-source-calendar`. The mail overlay projects the bootstrap's
fixed past working-hours proof under `portal-booking-proof-start`. With both
inputs, the initializer grants free/busy access and stages the dedicated
portal credential on the encrypted mail volume.

Run **Seed Website Mail or Booking Credential** with `seed-portal-stalwart-calendar`
after the mail rollout is Ready. The protected workflow moves the staged record
into OpenBao and removes the staging file after matching the stored record. Run
the protected Stalwart calendar verification separately before enabling booking.
Supply the digest of the approved serving Business Site release. The verifier
checks the serving replicas against that digest before projecting the calendar
credential and again after appointment cleanup.

## Recover portal booking enrollment

The mail initializer reports `PORTAL_BOOKING_ENROLLMENT=STAGED` when it writes the
credential projection. If it reports `UNVERIFIED`, use the fixed `stage` field to distinguish
availability, discovery, credential, and staging failures. The output contains
no account identifiers, credential values, or raw provider errors.

The initializer uses the company mailbox’s Copenhagen working hours for
availability verification. It configures the approved weekday and weekend
schedule when the mailbox has no working hours, and leaves a different schedule
for the owner to resolve. The verification reads a fixed period outside those
hours. Appointment and verification events belong in the dedicated booking calendar.

Keep the same private enrollment directory for a retry. The pending journal records
the exact attempt before issuance and holds the receipt after Stalwart returns it.
A retry with a receipt checks the stored credential and publishes the projection
for the separate provider verification. Keep the directory out of logs and artifacts.

An intent without a receipt can mean Stalwart issued a credential before the response
or disk write failed. Use the private journal's exact description and account to
identify the credential in the protected recovery session. If the matching credential
was created by that attempt and has never been published or used, revoke that specific
credential through the protected recovery procedure and retry from the same directory.
Leave ambiguous cases for inspection.

## Other outgoing mail

What the server sends outside besides a sender's own message (#6791). The replies,
redirects and notices were observed on the 0.16.27 server with a stand-in relay; the
reports and calendar mail are read from its source. What Amazon SES does with each is
from AWS's documentation: nothing was sent through SES to find out.

| Mail | Envelope sender | From | Amazon SES |
| --- | --- | --- | --- |
| Vacation reply | the account | the account | sends it |
| DMARC aggregate and TLS reports | `noreply-dmarc@` or `noreply-tls@` the mail domain | the same | sends it |
| Calendar invitations and alarms | an address of the mail domain | the same | sends it |
| A filter's redirect | the account | the message's author | refuses it, unless the author is in the mail domain |
| Delivery notice to an outside sender | empty | `MAILER-DAEMON@` the mail domain | not documented |

- **Reports that are due.** Both 0.16.27 and 1.2.1 write one DMARC aggregate report for
  each sender domain that asks for them, once a day, and send it up to three hours later.
  0.16.27 plans it 24 hours after the domain's first message. The migration keeps the ones
  that are planned and their times, so 1.2.1 sends each once; an overdue one is written at
  its first start. Through the relay neither version makes a TLS report.
- **What SES checks.** It sends only from a verified identity, and checks the From,
  Source, Sender and Return-Path addresses (`554 Message rejected: Email address is
  not verified`, [SMTP responses](https://docs.aws.amazon.com/ses/latest/dg/troubleshoot-smtp.html)).
  The mail domain is the only identity the relay may use, and the relay's policy
  allows only a From in that domain (`554 Access denied`,
  [address conditions](https://docs.aws.amazon.com/ses/latest/dg/control-user-access.html)).
- **Redirects.** Either rule refuses an outside author's From. The server sends no
  notice about mail it made itself, so it redirects nothing.
- **Delivery notices to a sender here** never reach SES. The server delivers them.
- **Delivery notices to an outside sender** follow only when the server accepted a
  message and could not deliver it: a person's filter rejects it (`reject`), it cannot
  be read, its account may no longer receive, or delivery keeps failing for days. An
  outside sender cannot ask for one. AWS says the envelope sender must be
  [a valid address](https://repost.aws/knowledge-center/ses-501-errors-smtp-endpoint)
  and names no exception for an empty one. If SES refuses it, the outside sender is
  not told. No message is lost here that its recipient meant to keep, so this is left
  as it is.
- **1.x.** There a vacation reply has an empty envelope sender too. No reply was tested
  through SES, so test one before relying on it.

## Own address blocked

Mail at home stops while the server is fine and mail works on other networks: the
server has blocked the home network's address. Unusual web requests or many wrong
passwords from one address cause it. It ends by itself after a day. To lift it earlier:

1. Sign in to `/admin` as the mail administrator from another network, for example a
   phone on mobile data.
2. Delete the address under **Settings > Security > Blocked IPs**.
3. Run `ReloadBlockedIps` (**Reload: Blocked IPs list**) under
   **Management > Actions**.

Deleting the address alone changes nothing: the server keeps using the list it loaded.

## Spam filter rules

The image fetches the stalwartlabs/spam-filter v3.0.2 release by its digest.
That release, built from tag commit `3d2eea7f`, is the last in the rule format
of Stalwart 0.16.27. The initializer derives the image's copy from it at build
time and refuses any other bytes or object counts. `spamFilterRulesUrl` names
that copy as a `file://` path, so the server never downloads rules. The
maintainer chose this set (#5387):

- **DNS blocklists on.** All 18 stay as upstream ships them, 17 of them
  enabled. The mail pod's DNS reaches any name, so they send sender IP addresses,
  the domains a message names and hashed sender email addresses to their operators.
- **Shortened-link check off.** For a link through one of the 1,076 hosts in
  the `url-redirectors` lookup, the filter requests the link to read where it
  leads. Egress denies those requests, so each link would wait five seconds.
  The copy leaves those keys out, and the check runs only for a listed host.
- **Remote lists unchanged.** The four lists the rules download over HTTPS
  (two phishing feeds, disposable and free-mail domains) are denied by egress,
  so they stay empty and the rules that use them never match.

The server imports the rules only at a normal start that finds none stored. A
later release therefore needs a new derived copy and a spam filter maintenance task of
type update rules; a new file alone changes nothing on a store that already holds
rules. On 0.16.27 an administrator starts that task. For 1.x the setup plans it, as said
below. That task only adds objects and replaces changed
ones. It never changes a stored tag, so a release's new tag scores need a manual
review and update; it keeps each HTTP list's enable flag, and it removes nothing
the new release dropped. For the same reason this copy turns the shortened-link
check off only on a store that holds no upstream `url-redirectors` keys. A store
that ever imported the upstream rules keeps those keys until their
`MemoryLookupKey` objects are destroyed. The production store never imported
them, because egress blocks the upstream download, so it has none. After a
restart, check that the lookup's key count is the derived 1,008 and that the
`url-redirectors` namespace has none. 1.2.1
has another rule format, so its image and its plan name v3.0.5, derived the same
way. It has no schedule for rules either: it plans the update-rules task by itself only
for a store without any rule, so a migrated store comes with the 66 rules of v3.0.2. From
the setup of #6925 on (image digest `acbac312`, live since 1 December 2026, 05:18 UTC),
the setup plans that task when the store
holds another number of rules than the release, and the server runs it at its next normal
start. An earlier setup plans nothing. With any setup an administrator can run the task by
hand, also when the planned one was refused or failed. The number is only a hint: one rule
added by hand makes every start plan the task, which
overwrites local edits of upstream's objects except a list's enable flag, while a later
release with the same number of rules, or a task that failed for good after it stored the
rules, is not tried again and needs an administrator.
v3.0.5 drops no rule and changes no
score of a tag that v3.0.2 has. The tags that only v3.0.2 has stay, and no rule sets them.

## Before public SMTP and IMAP

The public SMTP and IMAP listeners take the real client address from the mail
load balancer's PROXY header only when the deployment names that load balancer
(`--mail-proxy-source`, which production sets). Without it every client shares
one address, so a single ban or throttle would block all of them. Still to be
declared on those listeners:

- Bans and the sender IP throttle on the SMTP and IMAP listeners.

## Not declared

- **Password policy.** The upstream minimum is 8 characters at strength three.
  Generated passwords are 40 or more random characters, so the policy binds only
  a reset made by hand. On a fresh store the server installs its native role
  defaults at first start only while the Authentication settings have no stored
  row. Storing a stricter policy during setup creates that row and leaves the
  administrator without permissions, so the setup stores only default values there.

- **Web sign-in provider.** Anonymous client registration is on and registered
  clients are not required. Declaring the provider during setup on a fresh store
  would stop the server generating its signing keys at first start, and requiring
  registration needs a registered client for the web interface first.
- **Two-factor sign-in.** Stalwart 0.16.27 has no switch to require it, and app
  passwords are created only by the account itself. A TOTP seed for the
  administrator could be declared from OpenBao once the maintainer enrols it.
- **TLS 1.3 only.** TLS 1.2 stays for mail servers that lack 1.3.
- **HSTS.** The gateway route already sends a stronger header than the server's
  fixed one.
