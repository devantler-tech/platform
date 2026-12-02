# Declarative GitHub management

The devantler-tech GitHub org is managed declaratively as GitOps: GitHub
repositories (and, over time, rulesets, labels, branch protection, …) are
**Crossplane managed resources** reconciled by
[provider-upjet-github](https://github.com/crossplane-contrib/provider-upjet-github)
against the GitHub API. Change a manifest, merge, and Flux + Crossplane converge
GitHub to it — including reverting out-of-band UI edits.

The desired state does **not** live in this repo. It lives in
[`devantler-tech/.github`](https://github.com/devantler-tech/.github) under
`deploy/`, onboarded here as a **normal app** (`github-config`) using the same
pattern as every other tenant (cosign-verified OCI artifact → namespace-scoped
`Kustomization`) — only the artifact carries managed resources instead of a
workload. There is **no** bespoke Flux Kustomization for GitHub; it rides the
existing `apps` layer.

## Why an app, and why namespaced

GitHub's managed resources ship in two flavours: cluster-scoped
(`repo.github.upbound.io`) and **namespaced** (`repo.github.m.upbound.io`,
Crossplane v2). We use the **namespaced** variants. That choice is what lets
`github-config` be a *genuinely isolated* app: a namespaced managed resource can
be applied by a namespace-scoped `ServiceAccount` with a plain `Role` — no
`ClusterRoleBinding`, no cluster RBAC. The app's authority to touch GitHub is
confined to its own namespace and is **not** aggregated into the built-in `edit`
ClusterRole, so no other tenant inherits it.

## Architecture

Three tiers, each in its conventional place — controller in `controllers/`, its
CRs one tier later in `infrastructure/`, the workload in `apps/`:

| Piece | Where | Notes |
| --- | --- | --- |
| Crossplane core | `k8s/providers/hetzner/infrastructure/controllers/crossplane/` | HelmRelease; prod-only. `provider.defaultActivations: []` keeps unused provider CRDs inactive. Installs the pkg.crossplane.io CRDs. |
| Provider + activation policy | `k8s/providers/hetzner/infrastructure/crossplane/` | The `Provider` package + `DeploymentRuntimeConfig` + `ManagedResourceActivationPolicy` (namespaced MRDs only). One tier after the controller (needs its CRDs), like Coroot/Flagger CRs. Establishes the namespaced github CRDs. |
| The `github-config` app (platform scaffolding) | `k8s/bases/apps/github-config/` | namespace, SA, least-privilege `Role`, and the cosign-verified `OCIRepository` + `Kustomization`. Applied by the existing `apps` Flux Kustomization. Prod-only in practice (the docker provider deploys no apps). The package is **public**, so the OCIRepository pulls anonymously — no ghcr pull credential. |
| Desired state (tenant-owned) | [`devantler-tech/.github`](https://github.com/devantler-tech/.github) `deploy/` | The `Repository`/ruleset/label managed resources, **plus the namespaced `ProviderConfig`** (applied by the app's own SA). Published as a cosign-signed OCI artifact to `ghcr.io/devantler-tech/github-config/manifests` on `v*` tags by the `publish-app` action. |
| Credentials | `k8s/providers/hetzner/github-tokens/crossplane-github/` and `k8s/providers/hetzner/apps/github-config-token/` | A one-hour GitHub token from the token broker ([monorepo ADR 0020](https://github.com/devantler-tech/monorepo/blob/main/docs/adr/0020-one-github-token-broker.md)). A refresher in the `github-config` namespace proves who it is with its service-account token, gets a new token every five minutes and writes it to the `brokered-github-credentials` Secret the `ProviderConfig` names. Neither it nor the provider holds an App key. |

Ordering is the normal chain: `apps` `dependsOn` `infrastructure`, so by the
time the app reconciles, the provider (infrastructure tier) has installed the
namespaced github CRDs the `ProviderConfig` and managed resources need. On a
fresh install the app's `Kustomization` retries benignly until those CRDs exist.

GitHub API reconciliation is asynchronous: the tenant Kustomization uses
`wait: false` and has no explicit managed-resource health checks. A repository
awaiting manual bootstrap cannot freeze unrelated application delivery. Artifact
verification, admission and apply failures still fail the tenant reconciliation;
the parent continues checking application health. Crossplane's separate sync
exporter and the `crossplane-sync-alerter` CronJob report unsynced repositories and failed
alert delivery rather than hiding them behind Flux readiness. The bootstrap
isolation guard checks the rendered tenant before publication.

What the token may do is the broker policy
[`crossplane-github.sts.yaml`](https://github.com/devantler-tech/.github/blob/main/.github/chainguard/crossplane-github.sts.yaml)
in `.github`, which a required check lists in full. The broker mints it from either
botantler App, so both Apps must hold every permission in it: GitHub refuses a token
with a permission the App does not hold. A resource kind that needs another permission
needs it in that list, in the policy and, by the maintainer's own grant, in both Apps.

The provider builds a client from the Secret at most every 30 minutes, so a new token,
or a changed `ProviderConfig`, can take that long to be used. While the broker is down
the last token keeps working until it expires; then the resources report `Synced=False`,
nothing is written, and the Crossplane sync alert fires.

## Optional organization runners

The inactive ARC preparation uses the separate production platform App used for
GitHub sign-in, not the token broker's Apps. Its selected-repository access, dedicated
credential reader and activation proofs are described in
[Organization Linux runners](operations/arc-runners.md).
Retiring ARC does not change GitHub management.

## Adopting an existing repository (Observe-first)

Desired-state manifests live in `devantler-tech/.github` under `deploy/`. Never
let Crossplane *create* what already exists — **bind** to it:

1. In `.github`, add `deploy/repositories/<name>.yaml`: a namespaced
   `Repository` (`apiVersion: repo.github.m.upbound.io/v1alpha1`), external-name
   annotation = the repo name, `managementPolicies: ["Observe"]`,
   `providerConfigRef: {kind: ProviderConfig, name: default}`. (Namespaced MRs
   have no `deletionPolicy`; "never delete" is expressed by omitting `Delete`
   from `managementPolicies`.)
2. Tag a `v*` release of `.github`; wait for the managed resource to become
   Ready and inspect what Crossplane observed:
   `kubectl -n github-config get repository <name> -o yaml` →
   `status.atProvider` is the live GitHub state.
3. Backfill `spec.forProvider` from `status.atProvider` (the fields you want to
   pin: `visibility`, `hasIssues`, `deleteBranchOnMerge`, …).
4. Promote `managementPolicies` to the full set **except `Delete`**
   (`["Observe", "Create", "Update", "LateInitialize"]`). From now on GitHub
   follows the manifest, drift included, but deleting the CR never deletes the
   real repository.

Roll the org over incrementally: one or two repos per release, watch them
reconcile, then batch the rest.

## Adding more GitHub resource kinds

1. Activate the namespaced MRD in
   `k8s/providers/hetzner/infrastructure/crossplane/managed-resource-activation-policy.yaml`
   (plural.group form, e.g. `repositoryrulesets.repo.github.m.upbound.io`); add
   its API group to the app `Role` in `k8s/bases/apps/github-config/role.yaml`
   if it is a new group.
2. Add the managed resources in `.github`'s `deploy/` — same Observe-first flow
   where an external object already exists. Each active MRD costs the apiserver
   ~3 MiB; activate only what is used.

## Safety rails

- **Never `Delete`** — every managed resource omits `Delete` from
  `managementPolicies`, so pruning a CR, or deleting it outright, detaches the
  object from Crossplane and leaves the real GitHub repository, team or ruleset
  in place.
- **Removals are acknowledged in the open** — `deploy/` lives in
  [`devantler-tech/.github`](https://github.com/devantler-tech/.github). Its CI
  renders that tree before and after a pull request and compares the two. A
  resource that leaves the render fails the check unless the pull-request body
  names it in a `Deletion-Acknowledged: <Kind>.<group>/<name>` line, so a
  removal cannot ride along unnoticed inside a larger diff. The comparison is
  by resource identity rather than file path, so cutting one document out of a
  multi-document file counts the same as deleting the file, and a line naming
  a resource the diff does not remove fails too — the body stays an accurate
  record.
- **Observe-first adoption** — a new managed resource for an existing object
  always starts `managementPolicies: ["Observe"]` (read-only).
- **Least privilege (RBAC)** — the app SA's authority is a namespaced `Role`
  over the GitHub MR groups + its own `ProviderConfig` only, never aggregated into
  `edit`.
- **Least privilege (secrets)** — the tenant reads no OpenBao path. The refresher may
  change the one Secret it fills and no other, and the broker gives this token to its
  exact service account only.
- The GitHub token is org-scoped and lives for an hour; the provider pod's egress is
  FQDN-pinned to `api.github.com` by the `crossplane-system` CiliumNetworkPolicy.
