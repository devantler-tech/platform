# Updating vendored operator bundles

The kubelet-serving-cert-approver is pinned upstream. Refresh it through
[`scripts/update-vendored-operators.sh`](../scripts/update-vendored-operators.sh) after updating the
version, source commit, and SHA-256. The updater verifies the upstream asset, applies the reviewed
Checkov annotations, and scans it before replacing the committed resources. Run it from any directory
in this repository with `curl`, `go`, `sha256sum`, and the pinned Checkov on the local path.
Keep the Checkov version synchronized with `CI_CHECKOV_VERSION` in `scripts/megalinter-scan-counts.sh`.
The updater checks this pin in every mode, including `--validate-committed`.

Each exception applies to a named upstream resource. The updater requires exactly one of every
expected target. Regenerate the bundle through the updater so every refresh preserves the checked
provenance and dispositions.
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
changes a target therefore stops before replacement. Review the upstream resource diff and the
new finding evidence before updating those keys or fingerprints alongside the version and asset
digest; never copy a reported fingerprint without inspecting the changed resource.
CI runs the updater's offline `--validate-committed` mode, removes only those exact configured
disposition lines, requires the remaining bytes to match the pinned upstream SHA-256, and binds each
release version to the operator image tag in that source. Any other manual or automated rewrite of a
generated bundle, or a mismatched version/digest pair, therefore fails before merge.
The isolated-file scan excludes CKV2_K8S_6 because Checkov cannot see the Cilium network policy.
The full-repository scan retains the check. The source validator requires every bundled workload to
remain in the namespace covered by that policy. Generated files contain one upstream resource each,
with the original document bytes preserved apart from the reviewed annotations.
Offline CI concatenates the resources in the declared order and validates the original digest and operator image version, so manual edits or a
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
