# AGENTS.md

This file is the **single canonical instructions file** for AI agents and assistants working on this repository (read natively by GitHub Copilot, Cursor, Codex, and — via `CLAUDE.md` (`@AGENTS.md`) — Claude). It provides project-specific conventions, operational workflows, and maintenance guidance.

Always reference these instructions first; fall back to search or ad-hoc commands only when you hit something that does not match what is written here.

## Project Overview

This is a **GitOps-based Kubernetes platform**. Kubernetes YAML manifests are managed with Kustomize overlays and deployed via Flux CD; operational Go commands and Bash scripts live under `scripts/`.

GitHub is the portfolio's developer platform: owning repositories are the application catalog,
GitHub templates are project starters, README badges present Actions-evaluated scorecards, and
approved `workflow_dispatch` workflows provide self-service. See [developer-platform.md](docs/developer-platform.md).

### Technology Stack

- **Flux CD** — GitOps engine reconciling from OCI artifacts
- **Kustomize** — manifest templating and overlays
- **Cilium** — CNI and Gateway API. WireGuard wire encryption is enabled for pod-to-pod traffic in prod.
  Cilium authentication and its SPIRE integration are disabled while no narrowly scoped authentication policy
  consumes them; enabling SPIRE without a consumer causes delegated-identity subscriptions to emit
  continuous `no identity issued` errors. Re-enable both only alongside a narrow consumer. The platform
  does **not** install a blanket cluster-wide mTLS policy: Cilium ingress rules are allow rules, so an
  authentication rule with a semantically empty source selector would impose no allow-list and weaken
  namespace/application isolation. Empty forms include `fromEndpoints: [{}]` and selectors with `matchLabels:
  {}`, `matchExpressions: []`, or both fields empty. The Docker provider overlay also disables encryption for
  local/CI.
- **Talos Linux** — immutable Kubernetes OS
- **KSail** — unified cluster and workload lifecycle management (Talos + Docker for local, Talos + Hetzner for prod)
- **SOPS + Age** — secret encryption at rest (per-environment Age keys)
- **GHCR** — OCI artifact storage (production)
- **Kyverno** — policy engine

## Repository Structure

```text
k8s/                  # All Kubernetes manifests
  bases/              # Shared base resources (never modify directly from overlays)
    bootstrap/        # Flux post-build substitution variables (ConfigMap + SOPS secret)
    infrastructure/   # Component-folder-first: controllers/, gateway/, vault-*/, plus
                      #   plural-Kind CR folders (cluster-policies/, external-secrets/, …)
    apps/             # Application deployments
  providers/          # Provider-specific overlays (docker, hetzner)
  clusters/           # Per-environment overlays (local, prod)
    base/             # Cluster-level Flux Kustomization wiring (bootstrap, infra, apps ordering)
talos-local/          # Talos machine config patches for Docker (local)
talos/                # Talos machine config patches for Hetzner (prod): cluster/, control-planes/, workers/
docs/                 # Additional documentation (incl. docs/dr/ disaster-recovery runbooks)
hosts                 # Host entries mapping *.platform.lan names to 127.0.0.1 for local access
ksail.yaml            # KSail local cluster config (Talos + Docker, kustomizationFile: clusters/local)
ksail.prod.yaml       # KSail production cluster config (Talos + Hetzner, kustomizationFile: clusters/prod)
.sops.yaml            # SOPS encryption rules and Age public keys
.releaserc            # semantic-release configuration
```

Detailed, topic-scoped conventions live in this file's sections below — Kustomize overlays,
Flux dependency ordering and HelmRelease conventions (manifest structure), Talos machine-config
patch structure, and the SOPS encryption workflow and key rules. This file (`AGENTS.md`) is what
GitHub Copilot code review reads.

## Prerequisites and Tool Installation

The tooling below is needed to run a cluster locally. **Maintenance work does not require a cluster** (see [Validation](#validation)); these are only for full local development.

```bash
# Docker (if not already installed)
curl -fsSL https://get.docker.com -o get-docker.sh && sudo sh get-docker.sh

# Age — secret encryption
sudo apt-get update && sudo apt-get install -y age

# SOPS — secret management
wget -O /tmp/sops_amd64.deb https://github.com/getsops/sops/releases/download/v3.13.3/sops_3.13.3_amd64.deb
sudo dpkg -i /tmp/sops_amd64.deb

# yq v4 — exact YAML field queries in production lifecycle/recovery scripts
brew install yq

# KSail — cluster + workload lifecycle (Homebrew)
brew install --cask devantler-tech/tap/ksail
```

Verify the toolchain:

```bash
docker --version && ksail --version && kubectl version --client
sops --version && age --version && yq --version
docker ps              # Docker daemon is running
ksail cluster list     # existing Talos clusters
```

## Validation

The `validate-go-regressions` job runs the root Go suite and the lane-state
module's tests on every pull request and merge group. Production and the
required check wait for both.

The repository has static manifest checks, Go tests and linters, and MegaLinter. **Never run a cluster for
maintenance.** For Go changes, run the affected packages' tests from the repository root (for example, `go test
./scripts/validate-eks-ci-role-policy`) and the relevant offline script regressions. The Go module and
organization-workflow checks are in [docs/validation.md](docs/validation.md#go-checks). For manifest changes,
validate with:

```bash
# Preferred when KSail is installed: schema-aware validation with Flux variable
# substitution (per the repo README). `validate` does not start a cluster.
ksail workload validate
ksail --config ksail.prod.yaml workload validate

# Fallback (no KSail): build the cluster overlays and every layer Flux reconciles —
# kubectl has Kustomize built in; standalone `kustomize` may not be installed. These
# catch YAML and Kustomize errors, but substitute no Flux variables and check no schemas.
kubectl kustomize k8s/clusters/local/
kubectl kustomize k8s/clusters/prod/
kubectl kustomize k8s/providers/docker/infrastructure/controllers/
kubectl kustomize k8s/providers/docker/infrastructure/
kubectl kustomize k8s/providers/docker/apps/
kubectl kustomize k8s/providers/hetzner/infrastructure/controllers/
kubectl kustomize k8s/providers/hetzner/infrastructure/
kubectl kustomize k8s/providers/hetzner/apps/
kubectl kustomize k8s/clusters/local/bootstrap/
kubectl kustomize k8s/clusters/prod/bootstrap/

# Validate a single manifest's YAML/schema. Like the builds above, this applies no
# Flux postBuild substitution, so `${VAR}` placeholders stay literal.
kubectl apply --dry-run=client -f <file>
```

The cluster overlays (`k8s/clusters/local/`, `k8s/clusters/prod/`) render Flux
`Kustomization`s that point at the layer manifests. Build the overlays and the
changed layer paths to verify their resources. For production end-to-end tests,
run `bash scripts/tests/test-testkube-gitops-wiring.sh` to verify all four
stage dependencies and the protected Testkube trigger.

A zero exit does not show that a changed file was checked. Confirm coverage by finding each changed
file in the output: its path in `ksail workload validate`'s output, or its resource (`metadata.name`)
in the build of the layer that includes it.

`flux check` and other cluster-dependent checks require a running cluster — they are **not** part of static validation and should not be run during maintenance.

CI's validation jobs, the Kubescape gate and its limits, and the WebApp compiler fixture are in
[docs/validation.md](docs/validation.md#ci-validation-jobs). Read it before changing a CI
validation job or the Kubescape floor.

### Updating Vendored Operator Bundles

The kubelet-serving-cert-approver operator is pinned to upstream source. Refresh it only through
[`scripts/update-vendored-operators.sh`](scripts/update-vendored-operators.sh), and read
[docs/operator-bundles.md](docs/operator-bundles.md) before changing any of them.

## Local Development Cluster

**Primary method (requires KSail + Docker):**

```bash
# NEVER CANCEL: full bootstrap takes 3-5 minutes. Set timeout to 10+ minutes.
ksail cluster create

# Push manifests and trigger Flux reconciliation
ksail workload push
ksail workload reconcile
```

The local cluster is a **thin manual test-bed** with the core infrastructure only, not a prod
stand-in. Heavier infrastructure and apps are opt-in. What it runs and how to opt in are in
[docs/local-development.md](docs/local-development.md#what-the-local-cluster-runs), with its
timings and known limitations.

**Cleanup:**

```bash
ksail cluster delete
```

### Local Development Workflow

1. **Setup** — install prerequisites and verify the toolchain.
2. **Start** — `ksail cluster create` (3-5 min, NEVER CANCEL).
3. **Deploy** — `ksail workload push` then `ksail workload reconcile`.
4. **Develop** — edit YAML in `k8s/`.
5. **Apply** — `ksail workload push` and `ksail workload reconcile` again.
6. **Cleanup** — `ksail cluster delete`.

## Production Deployment

Production uses **Talos + Hetzner** via KSail's native Hetzner provider. KSail owns the full lifecycle: Talos boot, Hetzner CCM + CSI install, kubeconfig handoff, and workload push. The committed `ksail.prod.yaml` also drives the KSail-managed Cluster Autoscaler and pins the Talos version/ISO.

Merging through the merge queue runs `deploy-prod` in `ci.yaml` when the change matches the `k8s` path
filter. It publishes nothing when the change touches no production input (`production=false`). A
direct push to `main` is deployed by running the `CD` workflow. A deploy publishes a signed manifest
digest to GHCR, promotes it to `latest` and waits for Flux to apply it. The steps, the dual-provider
model and how production differs from the local cluster are in [docs/ci-cd.md](docs/ci-cd.md#production-deployment).

## CI/CD Pipelines

`ci.yaml` validates pull requests and deploys production from the merge queue, `cd.yaml` is the
manual deploy, and `validate-main.yaml` re-checks every push to `main` and redeploys a production
that has fallen behind. **When a change makes the deploy read a new file, add its path to
[`scripts/production-inputs/inputs.txt`](scripts/production-inputs/inputs.txt) in the same change.**
The deploy pipeline, the production-input rule, the required secrets and the supply-chain tool pins
are in [docs/ci-cd.md](docs/ci-cd.md#cicd-pipelines). Read it before changing a workflow, the deploy
action or a script the deploy runs.

## Working with Secrets

This platform uses SOPS with Age encryption for all secrets. **Never decrypt a secret into a
terminal, transcript, or file — use the non-printing primitives** (see the absolute rules under
*Validate before any manifest PR* below):

```bash
# Change a value in place — nothing is printed, the file stays encrypted
sops set k8s/clusters/local/bootstrap/secret.enc.yaml '["stringData"]["key"]' '"value"'
sops unset <file>.enc.yaml '["stringData"]["obsolete-key"]'

# Re-encrypt to new recipients after a .sops.yaml change
sops updatekeys <file>.enc.yaml

# Use the destination path to select the environment's rule, then delete the plaintext source.
sops encrypt --filename-override k8s/clusters/local/bootstrap/new-secret.enc.yaml \
  < secret.yaml > k8s/clusters/local/bootstrap/new-secret.enc.yaml
```

You **cannot** decrypt existing secrets without the proper Age keys. For local development on a fork:

1. Fork the repository.
2. Generate your own Age keys: `age-keygen -o key.txt`.
3. Update `.sops.yaml` with your public key.
4. Re-encrypt all `*.enc.yaml` files with your key.

## Previously Protected Files — Editable Since 2026-07-16

The maintainer lifted the never-modify list on 2026-07-16 — no file in this repo is off-limits any
more. `ksail.prod.yaml` is ordinary config (draft PR, validated, reasoning in the body). `*.enc.yaml`
and `.sops.yaml` are editable **only** through the non-printing SOPS workflow and its absolute rules
(never decrypt into the session; verify `ENC[AES256_GCM,` before staging) — see *Working with
Secrets* above and the rules under *Validate before any manifest PR* below.

## Conventions

- **Semantic commits** — use Conventional Commit messages (e.g. `feat:`, `fix:`, `chore:`); semantic-release runs off them.
- **Draft PRs** — always create PRs as drafts.
- **Small, focused changes** — one concern per PR.
- **Never commit plaintext secrets** — all secrets must be SOPS-encrypted with the `.enc.yaml` suffix.
- **Put a change in the layer that matches its scope** — edit `k8s/bases/` when it should hold for **every
  consumer of that resource**; add an overlay `patches/` fragment only for a genuine per-consumer difference.
  "Every consumer" is **not** "every cluster": much of `k8s/bases/` has a single consumer today by design, since
  the local Docker overlay opts *in* to apps and heavier infrastructure rather than deploying them. A shared
  component's canonical configuration still belongs in its base — patching it into the one provider that
  happens to use it today leaves the base stale for whoever opts in next. Bases are shared, not frozen: editing
  them is the ordinary case, not an exception — `k8s/bases/` changes in about half of all commits, far more
  often than the overlays it feeds. What to avoid is mutating a base to obtain a *per-overlay* result — that
  silently moves every other consumer with it. One question decides it: **would every consumer of this resource
  want the change?** If yes, the base is correct.
- **Flux dependency order** — `bootstrap` → `infrastructure-controllers` → `infrastructure` → `apps`.
  Bootstrap waits for the Flux instance so upgraded CRDs are ready before the later layers are applied. The
  prod-only autoscaler buffer (`CapacityBuffer` in `k8s/providers/hetzner/infrastructure/overprovisioning/`) is
  part of the Hetzner `infrastructure` layer. Declarative GitHub org management runs as a normal **app**
  (`github-config`) consuming the `devantler-tech/.github` artifact, with its Crossplane provider in
  the `infrastructure` layer. See [the production graph](docs/architecture.md#how-the-layers-fit-together) for
  the test and app substages and [GitHub management](docs/github-management.md) for the tenant.
- **File & directory naming** — kebab-case folders, one resource per file, and filenames led by the resource
  Kind (CR folders and `patches/` excepted — both name files by intent). Talos machine-config patches
  (`talos/`, `talos-local/`) also hold one document per file with intent names; only the k8s-manifest-specific
  rules don't apply to them. Enforced by the `naming` CI job. See [File and Directory Naming
  Conventions](#file-and-directory-naming-conventions) below.
- **Every database is monitored in Coroot** — a PR that adds a CloudNativePG `Cluster` ships its Coroot Postgres integration in the same PR. That means four things:
  - the `coroot.com/postgres-scrape` annotations in `spec.inheritedMetadata`;
  - a `coroot_monitor` login in `pg_monitor`, with its generated `ExternalSecret`;
  - `pg_stat_statements`;
  - outside `observability`, a CiliumNetworkPolicy that admits only Coroot's cluster-agent on 5432.

  Copy `k8s/bases/infrastructure/kagent/` (its `cluster.yaml` and `*coroot*` files). `scripts/tests/test-coroot-postgres-scrape-policy.sh` fails on any production database without the integration. Tenant databases carry the same integration in their own repositories.

### File and Directory Naming Conventions

Folders are kebab-case and named after the component or the plural CR Kind; each file holds one
resource; component-folder files are named after their Kind (`helm-release.yaml`); CR-folder and
`patches/` files are named by intent (`‹verb›-‹purpose›.yaml`); and a Flux `Kustomization` CR is
`flux-kustomization*.yaml`. The `naming` CI job enforces these. The full rules, the exceptions and the
local command are in [docs/manifest-naming.md](docs/manifest-naming.md).

### Infrastructure File Structure Convention

Resources under `k8s/bases/infrastructure/` are **component-folder-first**: a component's
HelmRelease/HelmRepository and its own CRs live together in a folder named after the component
— `controllers/<component>/` in the controller layer, and a sibling folder in the `infrastructure` layer
(e.g. `gateway/`, `coroot/`, `policy-reporter/`, `vault-*/`). The central Cilium `Gateway`, its
HTTP→HTTPS `HTTPRoute` and its TLS `Certificate` all live in `gateway/` and deploy to `kube-system` (the
Cilium namespace).

A CR is split out into its own **plural-Kind folder** only when it cannot live with its component:

- **Dependency split** — the CRD ships with the controller's HelmRelease, so the CR must reconcile a layer
  later to avoid the CR-and-its-CRD-in-one-Kustomization deadlock: `metric-templates/`
  (Flagger `MetricTemplate`; see
  [`docs/progressive-delivery.md`](docs/progressive-delivery.md)), `tracing-policies/`
  (Tetragon `TracingPolicy`), the Coroot CR in `coroot/`, and `resource-graph-definitions/` (KRO, which also
  installs its CRD via the controller layer).
- **Cluster-scoped / cross-cutting** — no single owning component: `cluster-policies/`
  (Kyverno), `deleting-policies/`
  (Kyverno `DeletingPolicy`), `cluster-roles/` + `cluster-role-bindings/`, `cluster-secret-stores/`, `external-secrets/` (bootstrap ExternalSecrets) and `cluster-security-exceptions/` (Kubescape). Two cross-cutting folders live outside this layer: `limit-ranges/` and `priority-classes/` in `k8s/bases/bootstrap/`, and the prod system VPAs in `k8s/providers/hetzner/infrastructure/vertical-pod-autoscalers/`.

### Kustomization Flow

The platform uses a hierarchical kustomization structure: **base** configurations in `k8s/bases/`
→ **provider-specific** overlays in `k8s/providers/` → **cluster-specific** overlays in `k8s/clusters/`. The
cluster overlay's `cluster-meta` ConfigMap drives Kustomize `replacements:` that repoint each Flux Kustomization
(`bootstrap`, `infrastructure-controllers`, `infrastructure`, `apps`) at the correct provider/cluster path.

## Validation Scenarios

After making changes, validate at the appropriate level. **For maintenance, only the static checks below apply.**

### Static (always, no cluster)
1. **Kustomize build** — the cluster overlays and every layer listed under [Validation](#validation) build; the overlays alone cover only the Flux wiring.
2. **YAML / schema** — `kubectl apply --dry-run=client -f <file>` on changed manifests (no Flux variable substitution).
3. **Coverage** — each changed file appears in the validator's output (its path for `ksail workload validate`, its resource for a layer build); a zero exit alone proves nothing.
4. **Post-renderers** — when a change touches a HelmRelease that carries `postRenderers` (or its chart version, values, substitution variables or Kubernetes pin), run `scripts/guard-helm-post-renderers.sh` as [docs/validation.md](docs/validation.md#helm-post-renderers) describes. No build above executes post-renderers.
5. **PodDisruptionBudget selectors** — when a change touches a budget, the pod labels or chart of a workload one guards, or a Flagger `Canary`, run `scripts/guard-pdb-selector-match.sh` as [docs/validation.md](docs/validation.md#poddisruptionbudget-selectors) describes. A budget that selects nothing passes every build above.

### Cluster scenarios (CI / full local dev only)
1. **Cluster creation** — `ksail cluster create` succeeds.
2. **Node status** — nodes become `Ready` after Cilium installation.
3. **Pod deployment** — core pods start successfully.
4. **Ingress / app access** — app routes respond (if configured).
5. **Secret handling** — SOPS integration works.

Illustrative healthy local node listing (Kubernetes version tracks the pinned Talos release, so the exact `VERSION` will vary):

```bash
# kubectl get nodes (after Cilium installation)
NAME                  STATUS   ROLES           AGE   VERSION
local-controlplane-1  Ready    control-plane   5m    v1.xx.x
local-worker-1        Ready    <none>          4m    v1.xx.x
```

## Emergency / Recovery Procedures

### Local Cluster Recovery

```bash
# If the local cluster is unresponsive
ksail cluster delete
ksail cluster create

# Then redeploy workloads
ksail workload push
ksail workload reconcile
```

### Production Cluster Recovery

With the KSail Hetzner provider the cluster is cattle — rebuild it in place:

```bash
export HCLOUD_TOKEN=...
export SOPS_AGE_KEY_FILE=~/.config/sops/age/keys.txt
./scripts/run-ksail-prod.sh cluster update
# Publish and reconcile the manifests through CD, which stages, signs,
# verifies and promotes them before Flux reconciles.
gh workflow run cd.yaml --repo devantler-tech/platform --ref main
# For a full rebuild from zero, see docs/dr/runbook.md scenario 4.
```

### Tool Reinstallation

If tools stop working, reinstall in order: Docker (restart the service if needed) → KSail (`brew reinstall --cask devantler-tech/tap/ksail`) → kubectl (check the cluster context) → SOPS, Age, and yq v4 (check the encryption keys and `yq --version`).

## Agent guides

Every session loads this file, so it keeps only what every session needs and stays under the
32 KiB Codex reads; Codex drops the rest without a warning. Put procedure and detail in a guide and
add a row here.

| Guide | Read it before |
| --- | --- |
| [docs/validation.md](docs/validation.md) | changing a CI validation job or the Kubescape floor, or a HelmRelease with post-renderers or a PodDisruptionBudget |
| [docs/ci-cd.md](docs/ci-cd.md) | changing a workflow, the deploy action, production inputs or required secrets |
| [docs/production-lane.md](docs/production-lane.md) | queuing, re-queuing or cancelling a merge-group deploy, or retiring stateful resources or a Crossplane provider |
| [docs/feature-flags.md](docs/feature-flags.md) | adding or changing a feature flag |
| [docs/operator-bundles.md](docs/operator-bundles.md) | refreshing kubelet-serving-cert-approver |
| [docs/local-development.md](docs/local-development.md) | running or changing the local test-bed |
| [docs/manifest-naming.md](docs/manifest-naming.md) | adding, moving or renaming a manifest, or running the naming check locally |
| [docs/operations/mail-replies.md](docs/operations/mail-replies.md) | changing who may read, answer or flag mail |

## Maintenance

Repository maintenance follows the **Agentic Engineer** contract in the [devantler-tech
monorepo `AGENTS.md`](https://github.com/devantler-tech/monorepo/blob/main/AGENTS.md) and its [agent
guides](https://github.com/devantler-tech/monorepo/tree/main/.claude/guides). Resolve trusted identities and the
registered writer namespace from its **Trust gate** and **Writer namespaces**; use the [claim
protocol](https://github.com/devantler-tech/monorepo/blob/main/.claude/guides/claim-protocol.md) and [worktree
rules](https://github.com/devantler-tech/monorepo/blob/main/.claude/guides/git-and-worktrees.md) before editing.
The [readiness guide](https://github.com/devantler-tech/monorepo/blob/main/.claude/guides/pr-readiness.md)
governs draft promotion and user evaluation, the [merge
policy](https://github.com/devantler-tech/monorepo/blob/main/.claude/guides/merge-policy.md) governs PR
ownership, dependency automation and author-specific merge commands, and the [artifact
conventions](https://github.com/devantler-tech/monorepo/blob/main/.claude/guides/github-artifacts.md) govern
titles and disclosure. Shared rules are not redefined here. Before editing manifests, also skim the
manifest-structure sections above.

**Platform evaluation** — inspect rendered output for the intended manifest effect, or use authorized
read-only checks against the running cluster; after deployment, confirm the effect the same read-only way.
Static checks do not prove runtime behaviour or satisfy a named provider or rollout gate. A change with no
exercisable runtime surface (documentation or agent instructions) explains that in its readiness comment.
Maintenance validation starts no cluster.

**Validate before any manifest PR** with the commands under [Validation](#validation), and confirm each changed
file appears in the validator's output rather than trusting a zero exit. CI runs the same static checks, and
there is no full-cluster system test to rely on. **Never run a cluster** (no `ksail up`/create/switch/delete, no
mutating `~/.kube/config`). **No file in this repo is off-limits any more — the maintainer lifted the
never-modify list on 2026-07-16** (`ksail.prod.yaml` first, then `*.enc.yaml` + `.sops.yaml`). `ksail.prod.yaml`
is now ordinary config: draft PR, validated, reasoning in the body — the old rule had left a one-line fix
unshippable through two prod-CD outages. **The SOPS files are editable but NOT ordinary — they carry live
secrets, and the failure mode is irreversible, so these rules are absolute:**
- **NEVER decrypt into the session.** No `sops -d` to stdout, no `cat`/`Read` of a decrypted file, no plaintext in a command's output. Transcripts are durable: a secret that reaches one is leaked, full stop. *(Maintainer's condition, verbatim: "as long as you do not read the unencrypted files into the session".)*
- **Edit in place with the non-printing primitives**, never a decrypt→edit→encrypt round-trip: `sops set <file> '["key"]' '"value"'` and `sops unset` change a value without emitting the document; `sops updatekeys <file>` re-encrypts to new recipients after a `.sops.yaml` change.
- **Verify a file is still ENCRYPTED before you stage it.** It must contain a `sops:` metadata block and `ENC[AES256_GCM,` values. If either is missing it is plaintext — do NOT stage it.
- **`.decrypted*` is gitignored (`.gitignore:16`) and no such file has ever been committed. Keep it that way:** never `git add -f` one, never remove that ignore rule, and stage explicit paths only (never `git add -A`).
- **If plaintext ever reaches git or a transcript, the secret is COMPROMISED** — revoke immediately (containment outranks continuity), then sweep every copy per the monorepo `AGENTS.md` credential-rotation rule. Do not quietly fix it up.

**Platform work areas** — selection, priority and finishing existing PRs follow the monorepo's **Work-selection ladder**:

- **Triage:** issue labelling and triage.
- **Manifest and runtime investigation:** Helm configuration, Flux dependency ordering, policy enforcement and confirmed platform faults.
- **Engineering investments:** HelmRelease chart pins and GitHub Actions/workflow health.
- **Manifest improvements:** Kustomize cleanup, dead-resource removal and documentation gaps.
- **Tooling improvements:** Go and Bash tests, refactoring and measured performance work with the validation described above. Preserve fail-closed behaviour and observed output when simplifying a tool.

**Production-lane rules.** The commands, reasons and edge cases are in
[docs/production-lane.md](docs/production-lane.md). Read it before you queue, re-queue or cancel a
merge-group deploy, or retire anything stateful:

- `main` is gated by a merge queue whose `merge_group` run deploys to production. Use the monorepo
  merge policy's commands without `--squash`, and root-cause an eviction before re-queuing.
- Tell a timeout eviction (`checks_timed_out`) from a failed-check eviction before diagnosing the run.
- Green checks with `mergeStateStatus: BLOCKED` do not identify the blocker, and a failed read is UNKNOWN.
- Cancel a merge-group deploy only with a normal cancellation, never a force-cancel.
- Never cancel a running heal. Deploys go on during the nightly backup; only changes to Velero and changes to stored
  data that cannot be undone wait for it. Check that Longhorn can reserve the space before a change adds or grows a volume.
- Never hold production with an approval on the `prod` environment. Use the fail-fast rule in the
  recovery runbook instead.
- Retire a PVC, HelmRelease or Namespace in two revisions: deploy its protection first, remove the
  manifest in a later PR, then delete the leftover object by hand once nothing depends on it.
- A new Crossplane provider deploys alone, before any object of its kinds.
- Retiring controller-created claims is an explicit, reviewed deletion, not a manifest removal.

**Feature flags.** Land new behaviour off, validate it, then flip it on, using the coarsest layer
that fits. The layers, flag lifecycle and the offline flag check are in
[docs/feature-flags.md](docs/feature-flags.md).
