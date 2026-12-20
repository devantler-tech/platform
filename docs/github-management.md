# Declarative GitHub management

The devantler-tech GitHub org is managed declaratively as GitOps: GitHub
repositories (and, over time, rulesets, labels, branch protection, …) are
**Crossplane managed resources** reconciled by
[provider-upjet-github](https://github.com/crossplane-contrib/provider-upjet-github)
against the GitHub API. Change a manifest, merge, and Flux + Crossplane converge
GitHub to it, including reverting out-of-band UI edits.

The desired state lives in
[`devantler-tech/.github`](https://github.com/devantler-tech/.github) under
`deploy/`. The `github-config` infrastructure tenant applies the managed
resources from a cosign-verified OCI artifact with a namespace-scoped
`Kustomization`.

## Tenant isolation

GitHub's managed resources ship in two flavours: cluster-scoped
(`repo.github.upbound.io`) and **namespaced** (`repo.github.m.upbound.io`,
Crossplane v2). We use the **namespaced** variants. That choice is what lets
`github-config` apply its resources with a namespace-scoped `ServiceAccount`
and `Role`. That role is scoped to the tenant and kept separate from the
built-in `edit` ClusterRole.

## Architecture

| Piece | Where | Notes |
| --- | --- | --- |
| Crossplane core | `k8s/bases/infrastructure/controllers/crossplane/` | HelmRelease; prod-only. `provider.defaultActivations: []` keeps unused provider CRDs inactive. Installs the pkg.crossplane.io CRDs. |
| Provider + activation policy | `k8s/bases/infrastructure/crossplane/` | The `Provider` package + `DeploymentRuntimeConfig` + `ManagedResourceActivationPolicy` (namespaced MRDs only). One tier after the controller (needs its CRDs), like Coroot/Flagger CRs. Establishes the namespaced github CRDs. |
| The `github-config` tenant (platform registration) | `k8s/bases/infrastructure/tenants/github-config/` | Namespace, ServiceAccount, Role, and the cosign-verified OCIRepository and Kustomization. Hetzner selects it under `infrastructure-tenants`. Flux pulls the public artifact anonymously. |
| Desired state (tenant-owned) | [`devantler-tech/.github`](https://github.com/devantler-tech/.github) `deploy/` | The `Repository`/ruleset/label managed resources, **plus the namespaced `ProviderConfig`** (applied by the app's own SA). Published as a cosign-signed OCI artifact to `ghcr.io/devantler-tech/github-config/manifests` on `v*` tags by the `publish-app` action. |
| Credentials | `k8s/bases/infrastructure/github-credentials/runtime/tokens/crossplane-github/` and `k8s/bases/infrastructure/github-credentials/crossplane/` | `infrastructure-operations` creates the `brokered-github-credentials` Secret that the `ProviderConfig` names. A refresher in `github-config` uses its service-account token to obtain a new GitHub token every five minutes and writes it to the Secret. [Token broker ADR](https://github.com/devantler-tech/monorepo/blob/main/docs/adr/0020-one-github-token-broker.md) |

`infrastructure-tenants` depends on `infrastructure`, where the provider
installs the namespaced GitHub CRDs used by the tenant. The broker and
refresher run in `infrastructure-operations`, so their health checks stay
independent of app readiness.

GitHub API reconciliation is asynchronous: the tenant Kustomization uses
`wait: false` and has no explicit managed-resource health checks. A repository
awaiting manual bootstrap cannot freeze unrelated application delivery. Artifact
verification, admission and apply failures still fail the tenant reconciliation;
the parent reports the tenant's Flux readiness. Crossplane's separate sync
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
   `k8s/bases/infrastructure/crossplane/managed-resource-activation-policy.yaml`
   (plural.group form, e.g. `repositoryrulesets.repo.github.m.upbound.io`); add
   its API group to the app `Role` in `k8s/bases/infrastructure/tenants/github-config/role.yaml`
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
