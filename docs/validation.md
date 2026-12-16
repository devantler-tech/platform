# Validation

Run these checks from the repository root before proposing a change. They do not
start a cluster.

Before pushing, validate manifests with schema-aware checks and Flux variable
substitution:

```bash
# Validate local cluster manifests (default)
ksail workload validate

# Validate prod cluster manifests
ksail --config ksail.prod.yaml workload validate
```

These checks catch YAML errors, missing fields, and broken Kustomize overlays.
Passing static validation does not prove production convergence.

Start with [contributor guidance](../CONTRIBUTING.md#validation). The complete
[validation contract](../AGENTS.md#validation) covers affected Go/Bash tests and
CI path filters.

## Preview the effective GitOps configuration

From the Platform checkout, use `kubectl`, `yq` v4, and `jq` to see production
after combining cluster wiring, provider overrides, and shared manifests.
Comparisons use the experimental `workload diff` command in KSail v7.217.0
or later.

```bash
# See the effective production configuration in the working tree.
bash scripts/preview-gitops.sh prod | less

# See what your working tree would change in production relative to local origin/main.
bash scripts/preview-gitops.sh prod origin/main

# Compare two commits, for example when reviewing a branch.
bash scripts/preview-gitops.sh prod origin/main HEAD
```

Use `local` in place of `prod` for the Docker environment. The preview groups
resources by the Flux Kustomization that applies them, including the
production-only stages. It substitutes values found in the Git configuration
and uses placeholders for unresolved values, including those held only in
Secrets.

The diff gives each changed resource a heading with its kind, namespace, name,
change type, and Flux stage, such as
`StatefulSet private-mail/private-mail [apps] (modified) [flux-system/infrastructure-services]`.
Resources without an explicit namespace show `<unset>`. Secret payload changes
appear under their resource heading with the contents omitted.

When comparing revisions, exit code `0` means the renders match, `1` means they
differ, and `2` means the preview failed.

The preview shows repository-owned desired state, including HelmRelease and
tenant source declarations. Helm chart expansion, tenant artifacts, and live
cluster state are outside this view.

Use the tool that owns reconciliation when comparing desired state with a live
cluster. Platform uses [`flux diff kustomization`](https://fluxcd.io/flux/cmd/flux_diff_kustomization/).
For Argo CD workloads, use [`argocd app diff`](https://github.com/argoproj/argo-cd/blob/v3.6.6/docs/user-guide/commands/argocd_app_diff.md).
For rendered Kubernetes manifests, [`kubectl diff`](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_diff/)
shows what an apply would change. Continue to use the KSail validation commands
above for schema checks.

## Go module files

The required Go regression job checks every tracked `go.mod`, including nested
test helpers, on every PR and merge-group event:

```bash
bash scripts/check-go-modules-tidy.sh
bash scripts/tests/test-go-modules-tidy.sh
```

The guard uses `go mod tidy -diff` with the installed Go toolchain and workspace
mode disabled. It prints proposed changes and fails without editing `go.mod` or
`go.sum`. Run `go mod tidy` in the named module, review the changes and rerun the
guard. Missing sums, failed module discovery and failed Go commands also fail.
The intentional vulnerability fixture keeps its old Go declaration; checking
tidiness does not upgrade module Go versions.

## WebApp compiler

Run the committed WebApp and Tenant graphs through the pinned KRO compiler:

```bash
bash scripts/tests/test-webapp-compiler.sh
bash scripts/tests/test-webapp-compiler-wiring.sh
```

Tenant controls compile the complete graph and submit its generated API schema
to the real API server. They cover the release range a tenant follows, an
emergency pin and its removal, refusal of the retired digest and publisher pins,
source-only creation, later application activation and refusal to disable active
tenants, including objects stored under the earlier schema. These checks do not prove a live controller has reconciled a tenant.
They also use the pinned controller's label decorator and server-side applier
against the isolated API server. A competing writer uses the committed Kyverno
baseline body: the old shared policy is retired only after the independently
named tenant floor exists, then repeated applies must stop mutating it. This
does not run a Kyverno controller or establish production convergence.
`scripts/tests/test-tenant-source-constructors.sh` separately exercises the actual
OCIRepository verification guard against constrained constructors and mutated
graph contexts.

`scripts/tests/test-tenant-controller-namespace-coverage.sh` replays the complete
credential-store, certificate-issuer, hostname and network-policy fixture sets
under both legacy `ksail` and actual `kro` namespace ownership. Exact nonzero
allow/deny counts prevent excluded rows from masquerading as enforcement.

The fixture downloads checksum-verified Kubernetes 1.36.2 API-server assets and
starts a disposable, loopback-only API server. It explicitly refuses an existing
cluster. The KRO CRD matches the chart/library pin; the Gateway API 1.5.1 HTTPRoute
CRD supplies the fixture's route type. These are pinned test
dependencies, not an assertion about every deployed gateway version.

After real OpenAPI publication, the KRO library compiles the repository's graph.
The check requires its Deployment, Service, HTTPRoute and namespaced WebApp schema.
Unknown references, wrong output types and disabled conditional omission are
rejected. Empty or partial compiled graphs cannot count as complete coverage.

Application release checks can pass a rendered WebApp to the same compiler.
Run from a checkout of the signed Platform revision and select exactly one
namespaced production WebApp from the application's package as JSON.

```bash
KRO_API_BASE=HEAD bash scripts/tests/test-webapp-compiler.sh \
  --render-admission-children /absolute/webapp.json /absolute/new-children.json
```

Use the command's successful exit before reading the new file. The JSON array
contains the Deployment, Service and HTTPRoute with KRO and ApplySet labels
derived from the isolated API server's WebApp identity. Application CI can
then evaluate the corresponding admission policies against those objects.

Execution is bound to all three verified binary paths, including when ambient
`TEST_ASSET_*` overrides are present. API processes and temporary state are
removed on completion, including a CRD-admission failure after process startup.
Regression controls exercise the actual binaries and confirm both listeners
have stopped before their backstop cleanup runs.

The chart reference and compiler dependency must name the same version, without
a module replacement. Keep the controller's configured feature gates intact;
the fixture does not turn an alpha feature on to make a graph compile.
Selected PR and merge-group checks fail when compilation does not succeed, and
production deployment depends on that result. Validate Main checks the merged source.

This observes admission and compilation, not controller reconciliation or running
Pods. It supplies no proof of kubelet-projected files, application readiness,
gateway reachability or private portal operation; those remain separate staging
acceptance criteria.

## Signer identities

Every first-party verifier trusts only the signing product's own release
workflow (monorepo ADR 0017, #6265). The shared reusable publishers are no
longer accepted at any revision (#6266), and the deleted legacy publisher
repository is refused at every commit (#6264). The workflow file sits directly
in `.github/workflows/` and the tag follows the strict semver grammar of the
KSail `cd.yaml` rule:

- the admission policy and the Talos node-pull rule accept any first-party
  repository whose name starts with a letter or digit, so every first-party
  repository except `.github`, which hosts reusable workflows other repositories
  call. A repository named `actions` would be a first-party repository like any
  other, so its release tag passes them; the per-tenant binding is the tenant's
  signed manifest source, which pins its image digests;
- a `Tenant` source accepts only `devantler-tech/<spec.name>`, regex-escaped;
- each registered source names its own repository literally, and `github-config`
  accepts exactly `.github`'s own `cd.yaml` on a release tag.

`scripts/guard-oci-repository-verify.sh` requires every devantler-tech
`OCIRepository` subject to name one first-party repository's own workflow: a
literal repository (never `actions`, and in `.github` only `cd.yaml`), one literal
workflow file (never `[^/]+\.ya?ml`, #6306), and a literal branch or tag ref or one of the
exact release-tag patterns the sources use. It runs on pull requests, the merge
queue, the merge-queue heal, direct pushes to `main`, the manual CD route and the
DR rebuild. The offline
controls exercise own, lookalike and other repositories, retired publisher
revisions, branches, non-release and suffixed tags and nested paths at every
layer:

```bash
bash scripts/tests/test-guard-oci-repository-verify.sh
bash scripts/tests/test-tenant-source-constructors.sh
bash scripts/tests/test-webapp-compiler.sh   # compiled Tenant subject
go test ./scripts/tests/arc-staging/         # admission routing
```

A passing offline check is not deployed-policy or publication evidence. Flux
sources have had no entry in the production authorization ledger since
platform#6270, so a matcher change is reviewed in its pull request and by the
guard above rather than by a ledger approval.

## Go checks

The required `validate-go-regressions` job in [`.github/workflows/ci.yaml`](../.github/workflows/ci.yaml) checks
every tracked module once with `bash scripts/check-go-modules-tidy.sh`. Its offline controls are `bash
scripts/tests/test-go-modules-tidy.sh`. The guard leaves module files unchanged and names the module needing `go
mod tidy`; it also refuses failed or empty discovery. The organization's required Go workflow
(`validate-go-project.yaml` in devantler-tech/.github) applies whenever GitHub detects this repository's
language as Go, and Go and Shell are within a few kilobytes of each other, so enrolment can flip with any
change. Keep the repository passing that workflow whichever language is detected: its golangci-lint, dead-code,
test, race-coverage and whole-repository MegaLinter jobs (#5852). The `validate-go-project` job in `ci.yaml`
calls the same workflow read-only on every same-repository pull request, and `CI - Required Checks` requires its
success, so a regression cannot merge while the organization rule is not selecting this repository. MegaLinter's
scope and dispositions live in [`.mega-linter.yml`](../.mega-linter.yml).

## CI validation jobs

The CI jobs that validate a pull request, and the limits of the Kubescape gate.

CI runs **static manifest validation** on PRs that touch k8s-related paths (`k8s/**`, `ksail*.yaml`,
`.sops.yaml`, `talos*/**`, the naming configuration `.github/manifest-naming.yaml`, the validation scripts
`scripts/validate-embedded-json/` / `scripts/validate-embedded-json.sh` /
`scripts/generate-kubescape-exceptions/`, or `ci.yaml` — the authoritative list is the `k8s` filter in
`.github/workflows/ci.yaml`) — the `validate` job in `.github/workflows/ci.yaml` first json-parses every
registered embedded-JSON ConfigMap key via
[`scripts/validate-embedded-json.sh`](../scripts/validate-embedded-json.sh) (keys listed in the Go command's
`registeredKeys` or ending in `.json` — schema validation treats such blobs as opaque strings, so a stray
comma would otherwise ship silently; run `bash scripts/validate-embedded-json.sh` locally when touching one,
from any directory via the script's absolute path), then runs `ksail workload validate` for both the local and
prod overlays plus a Kubescape scan (`scripts/generate-kubescape-exceptions` converts the
`ClusterSecurityException` CRs into Kubescape's exceptions format, then `ksail workload scan --framework
nsa,mitre --exceptions <generated> --compliance-threshold <floor>` gates on the combined score — the exact
floor lives in `ci.yaml`). It is fast, needs no secrets (so it runs on fork PRs too), and starts no cluster. PRs
touching `talos/**` or `talos-local/**` additionally run the `validate-talos` job: it renders the machine config
with every patch applied (placeholder values stand in for env-expanded secrets like `${WG_SERVER_PRIVATE_KEY}`)
and `talosctl validate`s the result, so a broken patch or an empty env expansion fails the PR event instead of
the merge group's deploy (#2477). There is **no longer a full-cluster system test**: the local Docker cluster is
a thin manual test-bed (see [Local Development Cluster](../AGENTS.md#local-development-cluster)), not a CI prod
stand-in.

The complete cluster-policy fixtures and offline regressions run in fixed suites of the
`validate-cluster-policies` PR matrix, under the existing `k8s` path selection. At most three suites run
concurrently in isolated checkouts; every regression step selects exactly one declared suite. The
publication-generator regressions, repository guards and independent guards run in three independent required
jobs. Both guard jobs retain unconditional steps; required CI and production deployment wait for all three. The
independent guard job runs the native gateway receiver proof alongside the complete Go regression job, retaining
its original command, container controls and deadline. Eleven independent manifest regressions run in the
read-only `validate-manifest-regressions` PR matrix with the same pinned tools and inputs, alongside manifest
validation. Its `contracts` and `native` groups use two isolated runners with fail-fast disabled; setting
`max-parallel` to one retains an equivalent serial diagnostic path. The rollout fixture's independent mutation
families use two isolated workers, retaining all cases, assertions and deadlines; foreground cases and
shared-input changes wait for them. Required CI refuses an unsuccessful or unexpectedly skipped selected family.
Run `bash scripts/tests/test-policy-ci-job.sh` for routing and result-boundary controls and `bash
scripts/tests/test-fixture-workers.sh` for worker failure and completion controls; see the [partition
decision](adr/ci-regression-partitions.md). Policy evaluation uses the shared Kyverno CLI version from
`.github/scripts/kyverno-version.sh` and needs no cluster or secrets.

The Talos gate validates both roles offline. Production uses the same pinned KSail release as deployment to
render its machine configurations, including the Image Factory argument fold. The extension-free Docker overlay
uses the pinned talosctl client to apply its patches and validate both roles. The KSail pin check keeps the
deployment callers on one release and verifies that the storage preview pins an explicit release.

The offline production deploy-path shell controls (the stable API endpoint and
the API stability wait) run in `validate-flux-bridge` alongside manifest
validation on pull requests selected by the existing `k8s` or
`bridge_validation` filters. Both keep their names from the retired GHCR
credential bridge (#6272) because validators pin them. Required CI accepts
success for a selected family and an intentional skip otherwise, rejecting
missing selection evidence. The shell job is PR-only, is not a merge-group
production prerequisite, and repeats no Go tests.

The complete nested-RGD template regression runs alongside manifest validation
in the read-only `validate-rgd-templates` PR job, selected by `k8s`. Required CI
rejects failed, cancelled, missing or unexpectedly skipped selected scans. The
scanner pin and full behavioral controls are unchanged; merge-group and recovery
deployment retain their separate exact-checkout scans. See the
[scheduling decision](adr/ci-nested-template-parallelism.md).

The scan is a **hard gate**: it fails the PR if the combined compliance score drops below the threshold, so new
findings must be fixed or justified before merge. It evaluates **two** frameworks, NSA-CISA and MITRE ATT&CK,
because NSA-CISA evaluates 20 controls in total but only 17 of the 76 named by the `ClusterSecurityException`
CRs — the RBAC controls those CRs exist to govern were outside the gate entirely. Three non-obvious limits:

- **ksail is Renovate-managed** (the Setup step, grouped `ksail` with the deploy pins). It was previously frozen
  at 7.65.0 because 7.66.x parallelised the in-process Helm render and made it racy — two distinct symptoms of
  the same regression: `ksail workload validate` non-deterministically corrupted the render with varying YAML
  parse errors ([devantler-tech/ksail#5362](https://github.com/devantler-tech/ksail/issues/5362), closed —
  contained since KSail v7.163.1 by the [ksail#5978](https://github.com/devantler-tech/ksail/issues/5978)
  stream-splitting fix, which is what let the temporary `--skip-helm-render` workaround be removed), and the
  scan's compliance score swung run-to-run
  ([devantler-tech/ksail#5371](https://github.com/devantler-tech/ksail/issues/5371), closed). Both are resolved
  upstream, so the pin is lifted back onto the latest release. Tripwire (kept in sync with the comments in
  `.github/workflows/ci.yaml`): if `validate` output or the `scan` score varies run-to-run again, re-add
  `--skip-helm-render` and reopen ksail#5362 (or re-pin to a known-good version, reopening #5371 if only the
  score swings).
- **52 of the 76 excepted controls are in neither framework, so the gate still cannot see them.** NSA-CISA
  covers 17 of the 76; adding MITRE ATT&CK brings 7 more under the gate — C-0007, C-0015, C-0031, C-0037,
  C-0045, C-0048, C-0053 (measured 2026-08-10, ksail 7.178.20). The residue is tracked on
  [#2823](https://github.com/devantler-tech/platform/issues/2823). Two consequences: an exception naming a
  control outside both frameworks is inert **here** whether or not it is correct, so never read "the score did
  not move" as "the exception is broken"; and a finding on such a control reaches neither the gate nor Code
  Scanning.
- **The threshold is a regression floor, not the actual score — and the scan runs WITH the platform's
  justified exceptions applied.** The `ClusterSecurityException` CRs
  (`k8s/bases/infrastructure/cluster-security-exceptions/`) are the single source of truth, and are converted at
  scan time into Kubescape's native exceptions format by
  [`scripts/generate-kubescape-exceptions`](../scripts/generate-kubescape-exceptions) (fail-closed: an
  unrecognised CR shape aborts the scan step rather than silently dropping or widening an exception; Go unit
  tests alongside it), so runtime-enforced (Kyverno mutation, `CiliumNetworkPolicy`) and except-only findings
  (e.g. **C-0002**, the KubeVirt operator's `pods/exec` RBAC) no longer depress the score and the floor gates
  the residual REAL posture (#2264). The score has historically been **environment-dependent** (Linux CI runner
  vs macOS — a gap that is *not* the render mode, the framework cache, or PR-merge content, all ruled out) and
  shifts with the ksail render, so **CI is the source of truth** (re-baseline the floor after a ksail bump, from
  the combined and per-framework scores the scan step prints in its log and job summary); the observed CI
  reference with exceptions applied is **≈98.9%** (2026-07-11, ksail 7.165.2), with the floor a few points
  under it. Only this scan applies these exceptions. The kubescape-operator's stored scan resources
  (`workloadconfigurationscans` and the two summary kinds) do **not** — their `appliedIgnoreRules` is empty
  — so a posture number read off those says nothing about whether an exception works. They also outlive the
  objects they describe for every non-workload kind, so a stored result is not proof that its object still
  exists either; `scripts/report-kubescape-scan-orphans.sh` classifies them against the live cluster (#3697,
  [`docs/kubescape-result-coverage.md`](kubescape-result-coverage.md)). A new justified exception is added as a
  CSE CR (kind+name-scoped, minimal — see the existing CRs' conventions), never by lowering the
  floor: **ratchet up** as genuine gaps close; never lower it.

Repository-wide shell and source guards run unconditionally in
`validate-repository-guards` on both pull requests and merge groups. This job
starts independently of `changes`, so path classification and downstream
validation do not wait for those guards. Production deployment and the required
CI aggregate both depend on it; the aggregate accepts only a successful result,
never a skipped or cancelled guard. Queue-receipt capture and path-filter outputs
remain in `changes`.

### WebApp compiler fixture

`bash scripts/tests/test-webapp-compiler.sh` checks the committed WebApp graph
with the KRO library version selected by the controller chart pin. It uses
checksum-verified local API-server assets and the pinned KRO/HTTPRoute CRDs,
admits the graph to obtain real schema defaults, then compiles all three children.
The fixture uses no ambient cluster, controller, scheduler, kubelet or credentials.
It is an isolated API-server test, not a full local cluster.

CI requires this check for selected PRs and merge groups before production
deployment, and Validate Main runs it after merge. Run
`bash scripts/tests/test-webapp-compiler-wiring.sh` for the required-result
boundary. A KRO chart bump must update and review the test library pin together;
conditional omission remains disabled unless a separate reviewed change enables it.
Compiler/API proof does not establish controller convergence, Secret projection,
workload readiness or portal activation. See [validation](validation.md#webapp-compiler).

## Helm post-renderers

No manifest build or validator executes a HelmRelease's `postRenderers`; only helm-controller does, against the
chart's rendered output. When a change touches a release that carries them (its post-renderers, chart version,
values, substitution variables or Kubernetes pin), run `bash scripts/guard-helm-post-renderers.sh --flux-version
2.9.6 --base origin/main --base-kube-version "$(git show origin/main:ksail.prod.yaml | yq -er
'.spec.cluster.kubernetesVersion')" --kube-version "$(yq -er '.spec.cluster.kubernetesVersion' ksail.prod.yaml)"
k8s` with Helm v4.3.1 and the signed helm-controller 1.7.1 image and CRD override: it pulls each changed
release's chart, renders it with the release's own values as an install and an upgrade, and applies its
post-renderers, failing where one cannot apply (#3581). The audited offline profile refuses unsupported
historical or SDK capability inputs. CI runs the same check in the `validate-helm-post-renderers` job. A failure
that only appears on the cluster, in an upgrade triggered by nothing but a post-renderer or common-metadata
change, is reported once and then hidden behind `Ready=True`; [the
runbook](operations/helm-release-ready-after-failed-upgrade.md) has the check for it (#4376). Every release with
`postRenderers` explicitly selects `postRenderStrategy: nohooks` for ordinary manifests or `combined` for
ordinary manifests and hooks together. The guard evaluates the selected stream for both install and upgrade; an
omitted strategy, `separate`, or any other unsupported value remains unknown.

## PodDisruptionBudget selectors

A budget whose selector matches no pod is valid YAML and passes every manifest build and scan; its only symptom
is `expectedPods: 0` on the live cluster. When a change touches a budget, the pod labels of a workload one
guards, a chart version or values of a release one guards, or a Flagger `Canary`, run `bash
scripts/guard-pdb-selector-match.sh --kube-version "$(yq -er '.spec.cluster.kubernetesVersion' ksail.prod.yaml)"
k8s`. It needs Go, to build the chart renderer once (`CONTROLLER_HELM` names one already built by
`scripts/build-controller-helm.sh`), and network access to pull charts. It renders both clusters and requires
each budget to select a workload rendered into its namespace, rendering the HelmReleases installed beside a
budget the manifests do not satisfy (with their values and post-renderers, as an install and an upgrade) and
deriving the `<target>-primary` workload Flagger serves from, whose pod labels differ from the target's, for a
`Canary` in the manifests or in a rendered chart (#3596, #4365). Replica counts are not judged. A budget whose
pods nothing here renders (an operator building its workload at runtime, the Talos-installed CoreDNS) takes a
reviewed row in [`scripts/pdb-selector-exceptions.tsv`](../scripts/pdb-selector-exceptions.tsv) naming the one
cluster it applies to, what builds the pods, the version pin their labels were verified at, and where. The guard
does not check an excepted selector against its pods; what it enforces on a row is narrower: it applies to no
other cluster; it is refused while that cluster renders, into the budget's namespace, a workload carrying part
of what the selector names, unless the row lists that workload as reviewed and unrelated; it is refused when it
names a workload or a HelmRelease the guard can render as the producer; and it fails when its pin (a chart
version, or the Talos version in `ksail.prod.yaml`) no longer equals the verified version, so a bump cannot
merge until the labels are verified again. A stale row fails. A budget it cannot decide is exit 2, never clean,
and each such entry leads with the cause; a chart pull is tried three times before it counts as failed. CI runs
it on pull requests in the `validate-pdb-selectors` job.
