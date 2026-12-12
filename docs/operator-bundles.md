# Updating vendored operator bundles

The CDI, KubeVirt and kubelet-serving-cert-approver operator resources are pinned upstream
artifacts. Refresh them only through
[`scripts/update-vendored-operators.sh`](../scripts/update-vendored-operators.sh): edit its corresponding
version, source commit and SHA-256 constants and run it from any directory in this repository. The updater downloads the
pinned release assets, reapplies the reviewed resource-scoped Checkov dispositions with the tested
`scripts/annotate-vendored-checkov` helper, and runs Checkov before replacing either committed file.
It requires `curl`, `go`, `sha256sum`, and the Checkov version pinned in the script on the local path.
That pin must equal `CI_CHECKOV_VERSION` in `scripts/megalinter-scan-counts.sh`, the version CI's scan
runs. Every mode of the updater, including CI's offline `--validate-committed`, refuses to run while
the two differ, so bump them in the same PR and re-run the updater on the new Checkov.

This convention deliberately keeps the suppressions narrow: only the named upstream ClusterRole and
Deployment receive annotations, no Checkov check is disabled repository-wide, and an unrelated new
finding still fails the update. A vendor rename/removal also fails closed because the annotator
requires exactly one of every expected target. Do not hand-edit the generated bundles or fetch them
directly; the updater is what makes a future vendor bump retain the dispositions instead of silently
reintroducing the scanner backlog (#2899).
The updater scans the unannotated asset first and refuses a disposition that no longer corresponds
to a current upstream finding, then scans the annotated result across both the Kubernetes and secrets
frameworks. That keeps an upstream fix from leaving a stale exception and prevents embedded secret
material from slipping through the non-blocking repository backlog scan.
The scan runs with an isolated home, empty Checkov config, and no inherited `CKV_*` environment;
upstream annotation and inline-comment suppressions are rejected before either framework runs.
The secrets scan adds one synthetic AWS-key canary and requires Checkov's explicit `secrets` report
to contain exactly that finding, so an empty or silently omitted secrets framework cannot pass.
Each reviewed finding also pins its Checkov evaluated keys and a line-number-independent fingerprint
of the affected resource in `scripts/annotate-vendored-checkov/main.go`. A real vendor bump that
changes either target therefore stops before replacement. Review the upstream resource diff and the
new finding evidence before updating those keys or fingerprints alongside the version and asset
digest; never copy a reported fingerprint without inspecting the changed resource.
CI runs the updater's offline `--validate-committed` mode, removes only those exact configured
disposition lines, requires the remaining bytes to match the pinned upstream SHA-256, and binds each
release version to the operator image tag in that source. Any other manual or automated rewrite of a
generated bundle, or a mismatched version/digest pair, therefore fails before merge.
Its isolated-file scan excludes CKV2_K8S_6 only: Checkov does not model the committed
`CiliumNetworkPolicy` that protects every CDI endpoint, while the full-repository CI scan retains the
check and remains authoritative for graph findings. Before applying that file-level exclusion, the
source validator requires every bundled workload to remain in the corresponding `cdi` or `kubevirt`
namespace covered by those policies.

Use `scripts/update-vendored-operators.sh --render-remotes` to refresh only
kubelet-serving-cert-approver. Its source URL uses an immutable commit and its bytes are pinned by
SHA-256. The cert-approver retains its HA deployment and has reviewed resource-scoped dispositions.
Its namespace is likewise protected by
the committed Cilium policy. Its generated files contain one upstream resource each, preserving the
original document bytes apart from the reviewed annotations. Offline CI concatenates the declared
resource order and validates the original digest and operator image version, so manual edits or a
Renovate version-only bump fail until the whole bundle is re-vendored. CI fails a refresh after which
the local PDB no longer selects the upstream pod labels (see the PodDisruptionBudget check under
[Validation Scenarios](../AGENTS.md#validation-scenarios)). All these resources render locally without network
access; `scripts/render-remote-resource-exceptions.tsv` has no remaining exceptions.

The cert-approver image is also pinned by **digest**, in its `kustomization.yaml` `images:` entry
rather than in the vendored bytes, because an upstream tag can move (#3515). The entry's tag and
digest must equal the updater's `cert_approver_version` and `cert_approver_image_digest`:
`scripts/guard-cert-approver-image-pin.sh` enforces that inside `--validate-committed`, and
`--render-remotes` re-resolves the tag from the registry and refuses to refresh until the constant
matches. On a bump, review the image the new tag points at, then update the version, the digest
constant and the `images:` entry together.

Crossplane provider packages have a release-age exception because neither
`xpkg.upbound.io` nor `ghcr.io` gives Renovate a release date for them, and an undated release never
clears the cooldown, so with it no provider update was ever proposed (#4754). Their rule also sets
`0 days`. Keep it: provider updates are never automerged and cannot merge without the review and
the signature check that rule describes. Providers carry no authorization ledger entry (#6270).

The flux-operator chart is also published on `ghcr.io`
without a release date, so no update was proposed after 0.50.0 (#4985). Its rule sets `0 days` and
turns automerge off for every update, because the operator installs and upgrades Flux itself; review
each update against the operator's release notes and the HelmRelease's post-renderers before merge.

The KRO controller chart is a fourth, for the same reason: `registry.k8s.io` gives no release date
(#5204). Its custom manager is grouped with the `github.com/kubernetes-sigs/kro` Go module, which the
web-app compiler check requires to match the controller, and both take `0 days` so a release arrives
as one PR rather than as a module bump that cannot pass alone; `minimumGroupSize: 2` holds the PR
until both have an update. Automerge is off; review the update
against KRO's release notes. `scripts/tests/test-kro-renovate-group.sh` pins this policy.
