# Rehearsing an isolated customer turn

[Platform #9142](https://github.com/devantler-tech/platform/issues/9142) is **off**.
This folder is outside [production inputs](../production-inputs/inputs.txt) and Flux.
Render the fixture locally. Do not apply it. Reconciling even a standalone template
can start a golden build. The Go package has no executable, network credentials,
default transport, model or trigger. The tests supply all its dependencies.

## Who may run

[Business Site ADR 0032, including the December amendment][queue] applies isolation
to all three classes. The portal alone decides eligibility, order, renewal and stops.
A second agent assesses scope before work. Only the maintainer may lift a stop.
An independent reviewer, checks and live verification are still required.
A worker reporting ready cannot finish an item.

The maintainer approves a customer and their project once. After that the portal
decides which request may start, and only the [exceptions][epic] wait for the maintainer.
[ADR 0014][credit] and [ADR 0015][lanes] decide which agent lanes may receive a customer's
request at all. The [open gate][gate] stays in force: a lane that they exclude gets no
claim, whatever the portal has approved. This fixture selects no lane and changes none
of those decisions.

## Trusted caller and guest

Use the [standalone sandbox API][sandbox] of kagent 1.1.1 with the existing
Substrate 1.1.0 gVisor runtime. The [current agents](../../k8s/providers/hetzner/infrastructure/agents/)
have shared schedules, role memory, transcripts, cluster readers and portfolio
credentials. None belong in a customer workspace. A normal Agent also inherits
some grants. [EgressPolicy][egress] grants every path on an origin, including
public repositories even without a token.

- Keep the client template in its own restricted namespace and Atespace.
  [Cross-namespace placement][placement] lets only the privileged worker pod
  run in the established worker namespace. Pin template/pool writes to operators.
  WorkerPool references carry no namespace authorization of their own.
- The separate zero-size pool has a unique selector and tokenless account. The
  [worker NetworkPolicy][generated] allows DNS to any peer. The shared agent
  namespace allows more internal destinations. The Cilium deny targets only
  this pool and overrides additive egress, including DNS. The router initiates
  guest calls. Verify bootstrap, certificates and return traffic under the deny.
  If they fail, stop. Do not widen shared policy. The guest has zero origins.
- The maintainer must separately review watching the new namespace and the
  controller's roles, and set an approved digest for the currently empty
  [config.sandboxes.guestImage][chart]. The template pins the upstream guest
  as its tools image. Verify provenance and use the same release for both.
  Check observed generation, Ready, EgressPoliciesApplied, actual grants and
  prepared revision. Kagent may retain the last successful revision.
- Outside the guest, use one trusted process per turn. Its fixed tools alone
  may talk to the four worker endpoints, the reviewed one-repo GitHub API,
  an approved inference endpoint and reviewed package registries. No proxy,
  arbitrary fetch, browser, model file/history tools or untrusted code in this
  process. Start with no package downloads. If needed, allow only lockfile-bound
  integrity-checked reads at registry.npmjs.org. Do not add a generic module
  proxy that can fetch other repositories. Stage packages as data. Use a
  separate model project without stored context. These integrations are pending.
  Any allowed text channel still requires review for data disclosure.

## One-shot contract

1. Bind [portal.json](portal.json) outside the guest. It contains public
   identifiers only. Provision a distinct Ed25519 key under the platform's
   protected secret workflow. Register only its PKIX PEM public key and
   the profile's issuer, audience, subject and four explicit grants in
   `PORTAL_WORKER_SUBJECTS`. Remove that one entry and restart the portal to
   revoke it. Never reuse Dex, a browser session, or an administrative agent.
   [Caller identity and adapter][identity] specify EdDSA with a sole audience,
   iat and exp, at most 300 seconds. Sign per call for 120 seconds. Atomically
   replace the owner-only 0600 proof in private memory-backed scratch.
   Run the separately verified `worker-mcp` over stdio with the profile's
   `-origin` and `-bearer-file`. Include its SDK notices. No listener or redirects.
2. Call `work_claim` once with a fresh 26-character uppercase base32 key.
   Reuse a key only for an exact retry. Empty means exit. Use `work_current`
   for lost answers. Only the trusted caller sees these tools or the proof.
   Bind the [returned lease][lease] to a matching independent request approval,
   GitHub ID and reviewed commit. Preserve 64-bit fence and event values.
   Text, including saved notes, never selects credentials, commands or paths.
3. [Run](sandbox.go) expects a fresh UUID and an authenticated, pinned kagent
   CLI binding with fixed server and identity. Retain the UUID plus initial
   fence and create inputs. The rehearsal asks for 15 minutes with two minutes
   of startup margin inside the lease. A window lasts at most 30 minutes and
   the portal caps a turn at four hours. Use a fresh sandbox even after a crash.
   Reconcile uncertain creates with identical inputs for cleanup only.
   No suspend, restore, shared data, workspace source or second claim.
4. [Checkout](checkout.go) reads one complete tree as ordinary files via
   go-github. The trusted WriteFile binding confines paths to the empty
   workspace, creates needed parent directories safely and writes without
   execute permission. Reject links and submodules. Skip Git metadata and
   .github. Trial limits are 500 files, 32 MiB total, portable path characters,
   and 1 MiB per change. Hold larger projects for review. Run proposed code
   only in isolated, secret-free CI. Treat guest files as untrusted bytes.
5. [Publish](publish.go) calls `work_renew` with the latest fence and event
   immediately before **each** GitHub write. No timer renews on its own.
   A refusal, stale head, changed authority or timeout stops work. Reconcile
   ambiguous effects before any retry. Keep a private checkpoint note with
   the verified PR and commit. A fresh claim rechecks these against the
   repository. Never take a URL or revision from a note on trust.
6. Revoke the installation token and require the matching deletion tombstone.
   Save the returned receipt and use the latest position for `work_release`
   with a new key and a private note. Use paused or a defined hold when
   blocked. Ready requires the exact assigned PR URL. Destroy proofs and
   scratch on every exit. On lost authority or caller death let the lease
   expire. A new caller must resolve outstanding cleanup before claiming.

## Remaining decisions

| Choice | Cost and recommendation |
| --- | --- |
| GitHub | Reuse [octo-sts under ADR 0020][broker] through an independently authorized, trusted platform caller. No extra service charge assumed. The existing broker gate does not admit this caller. A separate public App and broker for external owners would add operations and needs a decision. Reject external owners here. |
| Repository protection | Require a reviewed per-repository policy and independently verify the complete installation listing, numeric ID, exact permissions and [one-hour maximum][tokens]. No org-wide token, shared refresher, PAT, workflow or administration grant. The public grant alone cannot prove these checks. A new broker or proxy does not remove the need for rulesets. |
| Cleanup | Use the released runtime only if rehearsal proves disposal. [Substrate marks scrubbing in progress][security]. Its [volume snapshots][snapshots] and process logs may outlive deletion. If isolation cannot be proved, wait for upstream at zero incremental infrastructure cost. A disposable dedicated host still needs backend cleanup and a capacity decision. |
| Capacity | Wait for [migration #5582](https://github.com/devantler-tech/platform/issues/5582). No new spend while off. Compare the measured need with the [platform prices](../../docs/costs.md) before adding a server. |
| Caller, model and accounting | Prefer the existing trusted workflow plus these library bindings once reviewed. A permanent coordinator would add a service, identity and operating cost. No new product is justified yet. Model charges and available credits require a lane decision and real usage evidence. |

GitHub [contents write also permits merging][merge]. Keep the token exclusively
in the trusted transport. Verify the repo listing including pagination before
constructing Installation. Scope it to the named repository, contents and pull
requests write, metadata read. Deny redirects and retries in the transport.
Require [rulesets][rules] forbidding both Apps from bypassing protected refs,
merging, releasing tags or writing outside the approved work ref. Confirm the
existing release-tag bypass cannot apply. Only the trusted caller may update
this ref. File SHA checks alone cannot prevent concurrent branch changes.
Disable auto-merge for worker drafts. Require independent human approval and
secret-free push and PR checks with read-only tokens, no OIDC, environments,
privileged follow-up, shared writable caches or execution via pull_request_target.
If any cannot be enforced, do not issue a token. [Revoke after use][revoke].

The worker reserves its peak of 3 CPU and 6 GiB, so it needs room for that beside the
[agents' own workers](../../k8s/providers/hetzner/infrastructure/agents/worker-pool.yaml).
Measure cold preparation, simultaneous portfolio runs, peak RSS, page cache, disk during
cleanup and evictions first. See [#9011][ram] and [#8966][disk]. Leave the placement label
absent until headroom is proved.

Record a text-free receipt per initial fence outside the guest, including
interrupted runs. Join provider usage including cache input and output with
the actual rate card and currency. Allocate compute by reserved seconds
including idle capacity separately.
Never infer free service from missing usage. Reconcile dead callers from
portal windows and billing records. Decide retention and access before wiring
a sink. Keep customer data out of portfolio stores.

## Evidence required before activation

Run [Business Site #2203][rehearsal] with two fictional projects of our own.
Leave all portal gates off for real work. Verify identity removal, a second
repository including public reads, forbidden GitHub operations, and secret-free
checks. Probe inside gVisor against disposable positive controls for API, peer
namespaces, DNS, IPv4/IPv6, metadata, LAN, unlisted hosts and the permitted
tools. Relax one rule per disposable copy only. Never weaken production.
Kill a turn during upload and after a checkpoint. Observe expiration, stale
fence refusal, a clean second guest and recovery from only the correct notes
and PR. Verify backend data and logs are inaccessible after normal and forced
exit. If uncertain, keep admission stopped and revoke both identities.

Offline checks from the repository root require Go, kubectl, yq v4, jq,
ShellCheck and Docker. Cache the pinned guest image and Go dependencies first.
Set SUBSTRATE_SOURCE to the local v1.1.0 checkout and BUSINESS_SITE_SOURCE to
the [reviewed revision][lease] checkout. Both tests archive committed sources
and require the pinned revisions. No cluster is needed.

```sh
kubectl kustomize scripts/client-work/rehearsal
shellcheck scripts/tests/test-client-work-*.sh
bash scripts/tests/test-client-work-isolation.sh
bash scripts/tests/test-client-work-guest.sh
bash scripts/tests/test-client-work-egress.sh
bash scripts/tests/test-client-work-portal.sh
go test -race -count=1 ./scripts/tests/client-work
```

[queue]: https://github.com/devantler-tech/business-site/blob/7896a5d068e3153255eced1dcafc2862e266aa6e/docs/adr/0032-client-work-queue.md
[identity]: https://github.com/devantler-tech/business-site/blob/7896a5d068e3153255eced1dcafc2862e266aa6e/server/CUSTOMER-IDENTITY.md#client-work-callers
[lease]: https://github.com/devantler-tech/business-site/blob/7896a5d068e3153255eced1dcafc2862e266aa6e/server/internal/workerapi/lease.go
[rehearsal]: https://github.com/devantler-tech/business-site/issues/2203
[epic]: https://github.com/devantler-tech/business-site/issues/2197
[credit]: https://github.com/devantler-tech/monorepo/blob/98a2194db296ad882641806d1b4e59f9690e145e/docs/adr/0014-kagent-claude-api-credit-lane.md
[lanes]: https://github.com/devantler-tech/monorepo/blob/98a2194db296ad882641806d1b4e59f9690e145e/docs/adr/0015-agent-lanes-in-platform-pods.md
[gate]: https://github.com/devantler-tech/monorepo/issues/4885
[broker]: https://github.com/devantler-tech/monorepo/blob/98a2194db296ad882641806d1b4e59f9690e145e/docs/adr/0020-one-github-token-broker.md
[sandbox]: https://github.com/kagent-dev/kagent/blob/v1.1.1/docs/architecture/sandboxes.md
[egress]: https://github.com/kagent-dev/kagent/blob/v1.1.1/docs/architecture/egress-policies.md
[placement]: https://github.com/kagent-dev/kagent/blob/v1.1.1/docs/architecture/configuration-and-compilation.md#workerpools-in-another-namespace
[chart]: https://github.com/kagent-dev/kagent/blob/v1.1.1/helm/kagent/values.yaml
[generated]: https://github.com/kagent-dev/substrate/blob/v1.1.0/cmd/atecontroller/internal/controllers/networkpolicy_controller.go
[security]: https://github.com/kagent-dev/substrate/blob/v1.1.0/docs/security/security.md#defensible-multi-tenancy
[snapshots]: https://github.com/kagent-dev/substrate/blob/v1.1.0/docs/concepts/architecture.md#phase-4-recovery-revertactor-and-deletion-deleteactor
[tokens]: https://docs.github.com/en/rest/apps/apps#create-an-installation-access-token-for-an-app
[merge]: https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request
[rules]: https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets
[revoke]: https://docs.github.com/en/rest/apps/installations#revoke-an-installation-access-token
[ram]: https://github.com/devantler-tech/platform/issues/9011
[disk]: https://github.com/devantler-tech/platform/issues/8966
