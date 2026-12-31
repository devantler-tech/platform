# CI/CD and production deployment

How production is deployed and which workflows run. [AGENTS.md](../AGENTS.md) keeps the summary every session needs.

## Production deployment

Production uses **Talos + Hetzner** via KSail's native Hetzner provider. KSail owns the full lifecycle: Talos boot, Hetzner CCM + CSI install, kubeconfig handoff, and workload push. The committed `ksail.prod.yaml` also drives the KSail-managed Cluster Autoscaler and pins the Talos version/ISO.

**How it works:**

1. Merging a PR through the merge queue runs the `deploy-prod` job in `ci.yaml` (the normal path). A direct push to `main` bypasses the queue, so deploy it manually by running the `CD` workflow (`cd.yaml`, `workflow_dispatch`). Both run the same `ksail` steps below.
2. The `deploy-prod` composite action (shared by both paths) uses `ksail --config ksail.prod.yaml` to target the committed prod config.
3. `ksail.prod.yaml` has `kustomizationFile: clusters/prod`, so KSail/Flux use `k8s/clusters/prod/kustomization.yaml` as the entry point — no root `k8s/kustomization.yaml` or file rewriting is needed.
4. `scripts/run-ksail-prod.sh cluster create|update` provisions / reconciles the Hetzner servers, Talos, CCM, and CSI. It injects no registry credential: every first-party package the cluster uses is public (#6272).
5. Before the mutable `latest` tag can move, `scripts/detach-flux-root-pull-secret.sh` proves an anonymous pull of the synced root artifact and removes a FluxInstance `spec.sync.pullSecret` left from an older bootstrap. DR runs it right after cluster creation.
6. `scripts/run-ksail-prod.sh workload push <staging-ref>` packages manifests and pushes them with the separate
   Actions write token to a
   unique `oci://ghcr.io/devantler-tech/platform/manifests:staging-<sha>-<run>-<attempt>` reference (the wrapper
   rejects any other target). Its only caller is the `publish-platform-manifests` composite action
   (`.github/actions/deploy-prod/publish-platform-manifests/`), which both the `deploy-prod` action
   and `dr-rebuild.yaml` use: it signs and attests that staged digest, verifies the evidence, and only then
   promotes the digest to `latest`.
7. `scripts/reconcile-flux-workloads.sh` triggers Flux through the same wrapper (DR
   calls `scripts/run-ksail-prod.sh workload reconcile` directly). It permits one further reconciliation after a
   proven control-plane restart, or after the fixed obsolete mail-probe recovery verifies a conditional Pod
   replacement and its retained claim. Unreadable observations and refused recovery earn no retry; a remaining
   failure still fails the deployment. Both normal delivery and DR then require `infrastructure-controllers` to
   apply the exact newly-published digest and report `Ready`.
8. DR applies the same Cilium rollout guard around publish and convergence.

**Key differences from local:**

- OCI artifacts are pushed to **GHCR** (not a local registry).
- Nodes are real Hetzner servers; `ksail cluster update` can scale workers in place or swap ISO versions, and the KSail-managed Cluster Autoscaler adds/removes compute-only workers within configured pools.
- Ingress is a real Hetzner Cloud Load Balancer provisioned by the hcloud CCM from the Cilium Gateway's Service.
- DNS records follow the LB IP automatically: external-dns (`policy: sync`, `gateway-httproute` source) keeps them pointed at the load balancer once the Gateway has accepted the HTTPRoutes. Edit records by hand only when external-dns itself is broken (see `docs/dr/runbook.md` scenario 4, step 5).

### Dual-Provider Model

- **Local / CI:** `ksail cluster create` → Talos + Docker provider → local OCI registry → `ksail workload push` / `reconcile`.
- **Production:** `scripts/run-ksail-prod.sh cluster create|update` → Talos + Hetzner provider → Hetzner CCM + CSI installed by KSail → the same wrapper's `workload push` to a GHCR staging reference → signed digest promoted to `latest` → `workload reconcile`.

## CI/CD pipelines

- **`ci.yaml`** — runs on `pull_request` (static manifest validation + Kubescape scan, no cluster) and `merge_group` (deploys prod via the Hetzner provider). Concurrency is shared with `cd.yaml` so a manual deploy and a merge-queue deploy can never run against the prod cluster at the same time.
- **`cd.yaml`** — runs on `workflow_dispatch` (manual). Deploys to the production Hetzner cluster using `ksail --config ksail.prod.yaml`. Covers direct pushes to `main`, which bypass the merge queue and so are not deployed by `ci.yaml`.
- **`resize-permanent-servers.yaml`** — runs on `workflow_dispatch` with the control planes or the workers and
  a Hetzner server type. It replaces those servers one at a time on that type (`cluster update --yes`, which
  the deploy never passes), after a plan check that allows no other change. A new worker joins before the old
  one leaves, so that needs room for one more server. Workers wait for the KSail release that does so.
  They stay in the main location, and the run stops when the type is sold out there or costs more than the
  highest price you give.
  Dispatch it with the merge queue empty, then enqueue the pull request that writes the same type to
  `ksail.prod.yaml`. The steps are in the workflow's header.
- **`remove-iscsi-from-servers.yaml`** — runs once, on `workflow_dispatch`, for #5781. It restarts the six permanent
  servers one at a time on an image without iSCSI and replaces none. Before each server it checks etcd, the volumes,
  the databases, running backups, the room on the other workers and KSail's plan. A stopped run can be started again.
  See [runbook scenario 2](dr/runbook.md#restart-the-servers-on-the-image-without-iscsi).
- **`check-deploy-sign-ins.yaml`** — runs every Monday and on `workflow_dispatch`. It warns before a deploy
  certificate expires. Follow [Renew the deploy sign-ins](renew-deploy-sign-ins.md) when it warns. It also
  fails when the recorded Claude sign-in has 60 days or fewer left. The maintainer renews it using
  [Give it its sign-in](../k8s/providers/hetzner/infrastructure/agents/claude-subscription/README.md#give-it-its-sign-in).
  The public log shows the verdicts and the days left for the Claude sign-in.
- **`watch-control-plane-price.yaml`** — runs once a day and on `workflow_dispatch`. It reads Hetzner's server
  types and comments on #7976 (control planes) and #9106 (workers) when a cheaper type that is large enough can be
  ordered. It changes no server. Delete it with the change that closes the last of the two issues.
- **`validate-main.yaml`** — runs on every push to `main` and repeats the gates a direct push would otherwise
  skip. Its `Observe Production Convergence` job takes the `prod-deploy` lock, reads whether production runs
  what `main` says, and redeploys `main` when production is behind. A job takes its lock before it gets a
  runner, so the job `Wait for an idle merge queue` runs first, without the lock
  ([`scripts/await-idle-merge-queue.sh`](../scripts/await-idle-merge-queue.sh)): it decides when the observer
  takes the lock, so the observer no longer takes it on every push while a change's deploy is waiting. A push
  whose own change did not deploy (a push past the merge queue, or a queued change that merged without
  deploying) is observed at once, as before. After a queued change that deployed, the job waits while changes
  are queued and then lets the observer run; it stops without an observation only when a later change has
  deployed, because that deploy carried this push to production and that change's own run watches from there.
  Each wait lasts about an hour at most, whatever merges meanwhile, and then the observer runs. A wait that
  cannot read the queue or a check run lets the observer run as before and says so in a warning (#6205).
- **`scan-go-vulnerabilities.yaml`** — runs on pull requests that change Go code or module files, and daily
  on `main`. It fails on advisories a Go module reaches, and on a scan whose report shows no analysed package
  with Go code in the module. Every tracked module needs a row in `scripts/go-vulnerability-modules.tsv`, and a
  negative-control fixture must report its known advisories in every run. It is not a required check, so a red
  scan does not stop a merge on its own. See [`docs/go-vulnerability-scan.md`](go-vulnerability-scan.md).
- **Current-main recovery** — healing, manual CD and disaster recovery require their validated checkout to remain the current `main` tip before production changes and artifact promotion. A stale or unreadable revision stops recovery; restart from current `main` with all validation. See the [production recovery runbook](operations/production-recovery.md).
- **`.github/actions/deploy-prod`** — the composite action both regular deploy paths call (detach the root
  source from any pull secret → push → cosign-sign → attest SBOM + SLSA provenance → reassert root
  verification → Flux reconcile → exact published-revision Ready proof → failed-prune check →
  Talos `cluster update` → gateway route check), so the merge-queue and manual deploys can never drift. The
  failed-prune check fails the deploy when a Flux layer recorded `PruneFailed` at the revision just published,
  naming each object it could not delete; a removed resource otherwise keeps running unmanaged behind a green
  deploy (#4734). The last step fails the deploy when the gateway has not applied every HTTPRoute at its current
  generation within five minutes, when it rejected a route or a route names a missing Gateway, or when a running
  Cilium operator logged that its Gateway API controller failed to start (#4198). DR uses the same
  exact-revision wait and rollout guard. **No Cilium rollout gate is active**, so every deploy runs its `cluster
  update` Talos machine-config sync. The guard still runs on both paths and is machinery for the next staged
  rollout: it reads as active only while the `homogeneous-devices` component is referenced **and**
  carries `type: OnDelete`. While that holds it suspends Cluster Autoscaler, proves no provider-side node
  addition is in flight before publish, and skips `cluster update` until a reviewed completion or rollback
  artifact has applied — a skip that happens inside an otherwise-green deploy, so it is time-bounded against
  a `platform.devantler.tech/rollout-gate-activated:` marker declared beside the component
  reference: `scripts/report-cilium-rollout-gate-suppression.sh` **warns** from `warn_after_days` (7)
  and **fails the deploy** from `fail_after_days` (14). Resolve an expired gate by stepping the remaining Cilium
  agents onto the current DaemonSet revision or rolling the component back — raising either bound is not a
  resolution. Secrets are passed as inputs because composite actions cannot read `secrets`.
- **The plan check before cluster update** — `scripts/run-ksail-prod.sh cluster update` first runs
  [`scripts/guard-ksail-plan.sh`](../scripts/guard-ksail-plan.sh), which reads KSail's plan and stops unless it is
  harmless. The check runs after the manifests are live, so a stopped deploy fails with the servers untouched. On the
  merge queue the heal job then restores the manifests of `main` before it reaches its own plan check.
  - **Passes by itself:** an empty plan, Talos settings applied in place, one more worker than now (KSail puts a lost
    one back) and a refreshed registry login.
  - **Must be named** in [`scripts/planned-server-changes.txt`](../scripts/planned-server-changes.txt), in the
    pull request that makes the change: a Kubernetes upgrade, also from Renovate, and any other KSail setting. A line
    ends by itself on its last day. For autoscaler pools that covers a new pool and a higher `min`, `max` or
    `maxNodesTotal`, which also change `cluster.autoscaler.node.chartValues`. That
    setting cannot be named alone: a removed pool could hide behind it. If a new KSail version changes only that,
    it needs a reviewed change of the check.
  - **Cannot be named,** because it can replace, remove or restart servers: another Talos version or boot image, up or
    down; fewer workers; another number of control planes; any other pool change except removing one of the two
    `autoscale-longhorn-*` pools while `autoscalerNodePoolNames` still lists it; another network plugin, disk quota or
    disk encryption. A settings diff that KSail cuts off stops too: split the change.
  - **Every server must run the pinned Talos version,** and both versions must be pinned in `ksail.prod.yaml`. KSail
    can replace a pool server on another version without saying so.
  - **A merge that also brings another KSail version** passes only with an empty plan or with named changes,
    `setting machine.config` included, because a new version may do more than its plan shows. A Kubernetes upgrade in
    such a merge needs that line too.
  - **While two pool servers have an extra storage disk** (#5842), a commit that does not declare that disk passes only
    with an empty plan. For any change KSail rebuilds every server's settings from Git, and the disk's setting would go.
    That also holds for a heal, which goes back to an older commit. A commit without the whole
    pool passes if `autoscalerNodePoolNames` still lists it: KSail then leaves those servers alone.
  - **Anything else stops:** a missing plan, an unknown message, a timeout. KSail's own count of changes is not proof:
    it can be zero while an upgrade waits (devantler-tech/ksail#8542).
  - **Not visible to the check:** KSail also brings its firewall rules, its token secret and the autoscaler's settings
    up to date. That restarts or replaces no server. In the settings diff it judges each changed line by itself, so a new URL
    under `cni:` or another key slot under `encryption:` passes. It reads the servers' Talos version from Kubernetes: a
    server that has not joined is not seen.

  **To continue after a stop:** read the log. It names what was refused, and the lines to add if the change is planned
  and may be named. If it is not planned, find out why KSail plans it; do not run KSail directly to get past the check.

  **A deploy never changes the Talos version or the boot image,** because that restarts every server. Keep such an
  update, also from Renovate, out of the merge queue. The one image that `remove-iscsi-from-servers.yaml` brings passes
  the check only in that workflow. For any other change see
  [runbook scenario 2](dr/runbook.md#scenario-2--planned-rolling-talos--kubernetes-upgrade).

  **If a deploy fails after it already changed a named setting,** its line never reaches `main`. The heal and every
  later deploy then stop at the way back, so the merge queue is blocked until one pull request is merged: the corrected
  one again, or one that names the setting. A pool limit that was raised cannot be lowered this way; merge the raise.

  In a production update on 18 December 2026 KSail needed about two minutes to work out its changes; the check stops
  after five.
- **Production inputs** — [`scripts/production-inputs/inputs.txt`](../scripts/production-inputs/inputs.txt)
  lists every path a production deploy can read: the manifests, the Talos and cluster configuration, the
  workflows and deploy action, and each script, library, data file and Go program the deploy runs. The
  merge-queue, manual and recovery deploys remove every other tracked file from their working tree before the
  deploy action installs a tool or reads production (`production-inputs-only` on the deploy action), and the
  rebuild does so before it creates the cluster, so a file that is not listed cannot influence any of them.
  Recovery and rebuild validate the whole checkout first. A queued change that matches the `k8s` filter
  publishes unless the `changes` job answers `production=false`: it touches no listed path (#5077). Its deploy
  job still waits behind every validator and takes the production lock, then skips only the publishing step. A
  missing or failed answer deploys, and so does a change to the classifier, its list or the Go module files.
  The steps and matrix strategy of the existing pull-request-only manifest regression job can change
  without a deployment when the rest of the workflow and the other production inputs match. Required CI
  still checks the job on the pull request. The post-merge observer (`scripts/resolve-prod-convergence`)
  uses the same comparison. **When a change makes the deploy read a new file, add its path to the list in
  the same change.** `go
  test ./scripts/production-inputs` fails when the list misses a script, sourced library, Go package or imported
  JavaScript module the deploy can reach, or a file a root configuration such as `ksail.prod.yaml` names; when
  the list names a path that no longer exists; and when a reachable script starts reading files out of Git
  history, which the restricted working tree cannot prove. The trace is static, so it cannot see a path computed
  at run time. A missing file it cannot see fails the first deploy that reads it: the change's own queue deploy
  when the step always runs, a later deploy when the step runs only on a retry or a failure path. A step that
  tolerates an absent file fails nothing, so review those paths by hand.

**Required GitHub Secrets:**

- `SOPS_AGE_KEY` — Age private key for SOPS secret decryption.
- `HCLOUD_TOKEN` — Hetzner Cloud API token (read/write), used by the KSail Hetzner provider and by the Hetzner CCM / CSI at runtime.
- `KUBE_CONFIG` — kubeconfig for the prod cluster (must contain the `admin@prod` context).
- `TALOS_CONFIG` — talosconfig for the prod cluster, used by `ksail cluster update`.
- `DR_GH_ADMIN_TOKEN` — optional, DR only: lets `dr-rebuild.yaml` refresh the `KUBE_CONFIG` / `TALOS_CONFIG` environment secrets after a rebuild.
- `RECOVERY_R2_ACCESS_KEY_ID` / `RECOVERY_R2_SECRET_ACCESS_KEY` — the recovery bucket's credential, which
  OpenBao also holds at its own key, `recovery/r2-credential` (the `vault-config` Job copies it there
  from `r2_recovery_credential` while that key is absent). Every `dr-rebuild.yaml` run writes it to that key in
  the fresh OpenBao, and a restoring one writes it again into the restored OpenBao before Velero restores; both
  fail closed without it while prod overrides `r2_recovery_credential`. Velero's `default` backup location and
  OpenBao's snapshot mirror read it there.

The **root Flux source needs no credential**: `ghcr.io/devantler-tech/platform/manifests`
is public (#6272), so `ksail.prod.yaml`'s `localRegistry` carries none, KSail sets no
FluxInstance `spec.sync.pullSecret`, and both production entrypoints run
`scripts/detach-flux-root-pull-secret.sh` before the mutable tag moves. It proves an
anonymous pull of the synced artifact, removes a `pullSecret` left over from bootstrap,
and waits for the source to be re-rendered without it (not for the source to be Ready,
since a bad verify matcher is repaired only after publish); a detached cluster takes no write. Only
`workload push` gets a credentialed registry, with the Actions write token.

**No production pull credential exists.** Every first-party package the cluster
uses is public, so tenants, Kyverno, kubelet and Talos' node-level signature
verification all read `ghcr.io` anonymously (#6272). A first-party package that
must stay private needs a deliberate design for node-level signature reads
first; see `docs/dr/runbook.md` Scenario 10 for a pull denial.

**Required GitHub Variables:** none.

### Production supply-chain tools

The shared publication action installs Cosign and Syft through
`.github/scripts/setup-supply-chain-tools.sh`. Both Linux x86_64 release assets must match their
repository-local SHA-256 pins before either tool is installed or executed. Keep each version and
digest together in the same PR, taking the digest from that release's published checksum manifest;
a version-only Renovate update fails verification. Do not replace this path with installer actions.
Run `bash scripts/tests/test-setup-supply-chain-tools.sh` and `go test ./scripts/validate-dr-signing`
when changing the installer or publication action. CI also runs the verified tools and generates a
CycloneDX SBOM without production credentials.

The action signs through `.github/scripts/retry-signing.sh`, which repeats the command up to three
times when a signing service answers with a server error or not at all. Any other failure stops the
deployment at once, and the evidence is still verified before anything is promoted.
