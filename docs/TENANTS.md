# Onboarding a GitOps tenant

A **tenant** owns desired state in its own repository. An app tenant publishes
its Kubernetes manifests from `deploy/` as a signed OCI artifact. Infrastructure
repositories can use the same tenant boundary for Crossplane managed resources.
Flux verifies the artifact and applies it with the tenant's namespace-scoped
identity.

New application tenants use a [KRO `Tenant` registration](#5-register-the-tenant-on-the-platform).
The [tenant abstraction decision](./tenant-abstraction.md) explains the resources
the graph creates and the optional resource limits.

## Where tenants live

| Type | Shared registration | Production selection |
| --- | --- | --- |
| Infrastructure | [Infrastructure tenant registrations](../k8s/bases/infrastructure/tenants/) | [Hetzner infrastructure tenants](../k8s/providers/hetzner/infrastructure/tenants/) |
| Applications | [App tenants](../k8s/bases/apps/tenants/) | [Hetzner app tenants](../k8s/providers/hetzner/apps/tenants/) |

Flux applies `infrastructure` first so the Crossplane provider APIs are ready.
Production reconciles the Anthropic, AWS, GitHub, Healthchecks.io, and UniFi
registrations and credentials in `infrastructure-tenants` before
`infrastructure-services` and `apps`. The tenant stage owns tenant configuration
and access. Platform services own their workloads and mail-specific access
policies in their own stage. The local target applies `apps` directly after
`infrastructure`.
The same stage applies the Umami analytics configuration after the service is
ready. When a tenant artifact needs a specific infrastructure resource,
declare the dependency on that tenant's Flux Kustomization.

Keep identities and manifests shared in bases. Provider overlays select the
tenants they can run and carry environment-specific patches. Docker leaves
infrastructure tenants opt-in. Cloudflare's OpenTofu bootstrap supplies account
and DNS resources before Flux starts. [Cloudflare bootstrap](https://github.com/devantler-tech/cloudflare)

There are two halves to onboarding, in two repos:

1. **The tenant repo** — created from the
   [`application-template`](https://github.com/devantler-tech/application-template)
   with platform tenancy, which ships the shared CI/CD plumbing and keeps it current
   via [template-sync](https://github.com/AndreasAugustin/actions-template-sync).
2. **The platform registration** — a small directory in *this* repo under
   `k8s/bases/apps/tenants/<tenant>/` that grants the tenant a namespace, identity, RBAC,
   and the Flux resources that pull its artifact. The tenant's own
   `CiliumNetworkPolicy` allow-lists and its namespaced `SecretStore` live in the
   **tenant repo's `deploy/`** — the platform provides only the default-deny
   network floor and the Vault role those resources authenticate against, and
   grants the tenant `edit` aggregates (`cilium-tenant-edit`,
   `external-secrets-tenant-edit`) so its ServiceAccount may manage them.

Use the [example website's registration](../k8s/bases/apps/tenants/eksempelby-cykler/)
as the reference for a new application tenant.

## 1. Create the tenant repository

Open a pull request in [`devantler-tech/.github`](https://github.com/devantler-tech/.github).
Add the tenant to [`deploy/repositories/`](https://github.com/devantler-tech/.github/tree/main/deploy/repositories)
using the [example website's repository declaration](https://github.com/devantler-tech/.github/blob/main/deploy/repositories/eksempelby-cykler.yaml).
Set the repository name and visibility there, keep `application-template` as
the creation template, and add the manifest to `deploy/repositories/kustomization.yaml`.
Follow the [organization configuration guide](https://github.com/devantler-tech/.github/blob/main/deploy/README.md#authoring-changes)
for the accompanying repository declarations and local checks.

After the reviewed configuration is published and Crossplane creates the repository,
clone it and scaffold the application. This example starts a static website:

```sh
gh repo clone devantler-tech/example-tenant
cd example-tenant
scripts/scaffold.sh svelte-site --tenancy example-tenant
```

Use the same tenant name in the repository declaration and the platform registration.
Choose a different stack from the [template guide](https://github.com/devantler-tech/application-template#readme)
when appropriate.

The template gives you the shared plumbing it keeps in sync (`cd.yaml`,
`release.yaml`, `template-sync.yaml`, `CLAUDE.md`, `zizmor.yml`) plus scaffolding
you then customise and own (`AGENTS.md`, the `maintain` skill, `ci.yaml`,
`Dockerfile`, `deploy/`, `.releaserc`, `.gitignore`, `.github/dependabot.yml`).
See the template's `README.md` for the exact owned-vs-synced split.

## 2. Fill in your stack

- **Application code + `Dockerfile`** — your app, building to a container that
  listens on the port your `deploy/` manifests expose.
- **`deploy/`** — your Kubernetes manifests (`kustomization.yaml`,
  `deployment.yaml`, `service.yaml`, `httproute.yaml`, an optional
  CloudNativePG `cluster.yaml`, and — when the app needs secrets — a namespaced
  `SecretStore` + `ExternalSecret` sourcing them from OpenBao; see §3).
  - The `HTTPRoute` attaches to the shared platform Gateway:
    `parentRefs: [{ name: platform, namespace: kube-system, sectionName: https }]`.
  - **The Deployment's container `name` MUST equal the repository name.** `cd.yaml`
    publishes via the platform's signed-publish path and pins the freshly-built
    image digest into the container named after the repo (see §4).
- **`ci.yaml`** — replace the example job with your stack's lint/test/build, kept
  behind the `aggregate-job-checks` required-checks gate.
- **`.templatesyncignore`** — list every file in the repo that *you* own so
  template-sync never overwrites it (your `AGENTS.md`,
  `.claude/skills/maintain/SKILL.md`, `ci.yaml`, `Dockerfile`, `deploy/`,
  `.releaserc`, `.gitignore`, `.github/dependabot.yml`, `README.md`, `LICENSE`,
  and the `.templatesyncignore` itself). Everything the template ships that is
  not ignored is kept in sync.

## 3. Secrets

Tenant secrets come from **OpenBao** via **External Secrets** — never SOPS. No
tenant ships a SOPS-encrypted Secret.

### App secrets (DB creds, API keys, … — only for tenants that need them)

A tenant gets a store + Vault role **only if it needs app secrets** — a purely
static site with no integrations gets none. The **tenant owns its app secrets
end-to-end**; the platform only provisions the store + isolation and never seeds
a tenant's app values. How a value gets *into* the tenant's path is the tenant's
business: **paste it straight into OpenBao** (the usual flow for
externally-issued credentials — e.g. ascoachingogvaner's simply.com DNS
credentials at `apps/ascoachingogvaner/simply`), or seed it from a committed
generator/`PushSecret`. The platform's contract is just two rules: nothing
sensitive sits in git in plaintext (whatever is committed is secure at rest),
and workloads consume the values **from OpenBao via `ExternalSecret`s**.

- **Tenant (`deploy/`)** — own your secret end-to-end. Your `edit` RoleBinding
  aggregates `external-secrets-tenant-edit`, so you may create `Password`
  generators, `PushSecret`s and `ExternalSecret`s in your namespace. They all
  reference the platform-provided **namespaced** store (`secretStoreRef:
  { name: openbao, kind: SecretStore }`) — never the shared `ClusterSecretStore`
  (the `restrict-tenant-secret-stores` Kyverno policy blocks that). The store
  authenticates via your tenant Vault role, scoped to `apps/<tenant>/*` (read **+
  write**), so you both seed and read your own path. The standard pattern for a
  generated value (an admin code, a token): a `Password` generator → a `PushSecret`
  (`selector.generatorRef`, `refreshInterval: "0"`) that writes it once to
  `apps/<tenant>/*` → an `ExternalSecret` that reads it back into the Secret your
  app consumes. See `wedding-app`'s `deploy/admin-code-*.yaml`.
- **Platform (one-time per such tenant)** — add an `app-<tenant>` policy scoped to
  `secret/{data,metadata}/apps/<tenant>/*` (read **+ write**, so the tenant can
  seed) as a Crossplane `Policy` in
  [`k8s/providers/hetzner/apps/openbao/`](../k8s/providers/hetzner/apps/openbao/)
  (mirror `policy-app-wedding-app.yaml`), and grant its name to Crossplane in the
  `openbao-crossplane` policy of
  [the OpenBao configuration job](../k8s/bases/infrastructure/openbao/config/job.yaml).
  Beside the policy, add a dedicated `AuthBackendRole` bound to the tenant SA
  (mirror `auth-backend-role-wedding-app.yaml`), and grant its path
  `auth/kubernetes/role/<tenant>` in the same `openbao-crossplane` policy. The
  tenant ships its own namespaced `secretstore.yaml` (`kind: SecretStore`, named
  `openbao`) in its `deploy/` — its `edit` RoleBinding aggregates
  `external-secrets-tenant-edit`, so it owns the store too. The store can never
  reach infra or another tenant's path, and the platform does **not** seed tenant
  app values.

### Public packages: no image-pull secret

A tenant's container image and its `<tenant>/manifests` package are **public**
(#6272), so the platform ships no pull secret: the `OCIRepository` has no
`secretRef`, the ServiceAccount has no `imagePullSecrets`, and Talos verifies
image signatures on the nodes anonymously. Keep a new tenant's packages public
(GitHub package settings). A private package would need a deliberate design for
node-level signature reads first; do not add a shared pull credential.

Platform-authored resources in a registration dir are reconciled by flux-system
(not your tenant SA), which is why they may use the ClusterSecretStore where
your own resources may not (the Kyverno policy carves out flux-system-applied
resources, and the External Secrets controller's own spec-preserving updates of
them, such as adding its cleanup finalizer). KRO-rendered Tenant children get no
such exception. KRO's bind permission names the constructor's four exact roles,
including `tenant-edit`, rather than the unrelated built-in `edit` role.

- The release and template-sync workflows get their GitHub token from the **token
  broker**, so a tenant stores no App key. Each calling job grants `id-token: write`,
  and the broker's organization-wide policies admit every devantler-tech repository, so
  no other per-repo setup is needed.

## 4. How publishing & trust fit together

Each product signs its own releases (monorepo ADR 0017): on a `v*` tag, the product's own
release workflow calls the `devantler-tech/.github/actions/publish-app` composite action, which
builds and pushes the image, pins its digest into `deploy/deployment.yaml`, pushes the manifests
as an OCI artifact, and **cosign-signs** both (keyless, via GitHub OIDC). Because the action runs
inside the product's own workflow, the signer is that workflow in the product's own repository at
its release tag. The platform's `OCIRepository` (§5) **verifies** that signature against that
identity. The shared reusable publishers are no longer trusted at any revision
([#6266](https://github.com/devantler-tech/platform/issues/6266)).

A `Tenant` follows its own signed releases instead ([ADR 0019](https://github.com/devantler-tech/monorepo/blob/main/docs/adr/0019-tenants-follow-their-signed-release-tags.md)):
its source takes the newest stable release of `oci://ghcr.io/devantler-tech/<name>/manifests`
and accepts only the tenant's own repository's release workflow on a release tag. A release goes
live with no platform change. See [Releases reach production by themselves](#releases-reach-production-by-themselves).

A publisher signs two artifacts separately: the OCI **manifest** artifact and the
container **image**. Three verifiers check them, and they do not check the same thing:

| Verifier | Artifact | What it accepts |
| --- | --- | --- |
| **Flux** — a registered tenant's `OCIRepository` | manifest | Only the one workflow that consumer releases from, named in its source, in its own repository, on a release tag ([#6265](https://github.com/devantler-tech/platform/issues/6265), [#6306](https://github.com/devantler-tech/platform/issues/6306)). Usually that is `cd.yaml`, as for `github-config`. No shared-publisher revision is accepted ([#6266](https://github.com/devantler-tech/platform/issues/6266)). |
| **Flux** — a `Tenant` instance's `OCIRepository` | manifest | Only the workflow the tenant releases from, in `devantler-tech/<spec.name>`, on a stable release tag ([#6265](https://github.com/devantler-tech/platform/issues/6265), ADR 0019, [#6306](https://github.com/devantler-tech/platform/issues/6306)): `cd.yaml`, or `publish-runtime.yaml` for business-site. The graph validates `spec.name` as a DNS label itself. No shared-publisher revision is accepted. |
| **Admission** — the `verify-app-images` Kyverno policy | image | A first-party repository's release workflow on a release tag ([#6265](https://github.com/devantler-tech/platform/issues/6265)), from the GitHub OIDC issuer: `cd.yaml` by convention, `publish-runtime.yaml` for business-site and `publish.yaml` for bookkeeper only ([#6306](https://github.com/devantler-tech/platform/issues/6306)). The repository name follows the organisation's naming rule: lowercase letters, digits and hyphens. A product that releases from another workflow is added by name when it is onboarded. The shared publishers are refused at every revision: the `.github` repository is excluded ([#6266](https://github.com/devantler-tech/platform/issues/6266)), and the deleted legacy `actions` repository's commit-pinned identities never match ([#6264](https://github.com/devantler-tech/platform/issues/6264)). |
| **Node pull** — the Talos image-verification rule | image | The same as admission. |

Because the signatures are separate, a release can pass one layer and fail another: if only the
manifest is signed, Flux applies the manifests and then admission denies the Pod, or the node
refuses the pull (`ImagePullBackOff`).

`scripts/guard-oci-repository-verify.sh` requires every devantler-tech `OCIRepository` subject to
name one first-party repository's own workflow on a branch or tag ref, never the deleted
`actions` publisher and, in `.github`, only its own `cd.yaml`, so a retired identity cannot return
unnoticed. It runs on pull requests, the merge queue, the merge-queue heal, direct pushes to `main`,
the manual CD route and the DR rebuild.

### Releases reach production by themselves

A `Tenant`'s source checks for a new release every minute and takes the newest stable `X.Y.Z`
release signed by the tenant's own release workflow. Flux refuses an artifact whose signature does
not match and dry-runs the whole package before it applies anything, so a release that fails
either check changes nothing. One that fails while it is applied, or never becomes healthy, can
leave part of the package applied, so serve through a rolling update that keeps every old pod
until its replacement is ready, never `Recreate`. A tenant's health never fails the platform (§8).
A package that changes its database ships the migration as a Job in the package, and its new
revision becomes ready only once the schema it needs exists (business-site does this). Old pods
keep serving meanwhile, so a migration only adds what the new revision needs; removing what the
old revision reads waits for a later release.

- **What runs:** `kubectl -n <tenant> get ocirepository,kustomization <tenant>` shows the applied
  `<version>@sha256:<digest>`. The tenant's GitHub release (tag, notes and signed artifacts) and the
  Flux events are the record of each change.
- **Recover from a bad release:** publish a fixed release with a new signed tag. If the
  maintainer suspends the tenant Kustomization during recovery, resume it after the
  OCIRepository reports Ready with the fixed version.
- **Hold one tenant at an older release:** use this only when a fixed release can't come soon
  enough. First check that the older release works with the tenant's current database: a pin
  restores the package, not the data. In the
  [Tenant graph](../k8s/bases/infrastructure/resource-graph-definitions/tenant/resource-graph-definition.yaml),
  change `ociRepository`'s `semver` in a pull request:

  ```yaml
  semver: '${schema.spec.name == "business-site" ? "3.133.1" : ">=0.0.0"}'
  ```

  Use an existing release, as an exact `X.Y.Z`, that the tenant's own release workflow signed.
  Business Site releases before 3.16.0 were signed by the shared publisher, so Flux refuses them.
  Every other tenant keeps following its releases. The pull request also updates three records of
  the graph; the checks print the new values:

  - the `tenant.kro.run` hash in `scripts/validate-eks-ci-role-policy/main.go`
  - the graph's line in `scripts/validate-eks-ci-role-policy/approved-surface.txt`
  - the graph's records in `scripts/rgd-template-static-scan-baseline.tsv`

  After the merge, check that the pin took hold: the command under **What runs** must show the
  pinned version and Ready for both objects. CI can't see a misspelled tenant name, a version that
  doesn't exist or a refused signature. In all three cases the bad release keeps running.

  Revert the pull request to follow stable releases again. CI compiles the graph with a pin and
  without one on the deployed KRO version, and checks that only the named tenant is held and that
  the Tenant API stays the same. It does not run the downgrade in Flux.
- **API compatibility:** a pin lives in the graph, not in a Tenant field, because KRO refuses to
  remove a field again and that would block recovery. The API retains
  `spec.source.digest` and `spec.source.publisherRevision` for schema compatibility.
  The source validation accepts only empty values for these retired fields.
- **Changing the Tenant API:** KRO updates the installed API only when its compatibility check
  sees a change, and that check ignores CEL rules and formats. CI compiles the Tenant API from
  the base revision too, and it fails a change KRO would not install. Pair such a change with
  one KRO does compare, such as a field description.

**What this means for a registered tenant:** a release needs no platform approval. A new
version of the composite action is adopted by the product's own dependency update, and its
releases keep the same signer because the signer is the product's own workflow.

No verifier accepts the deleted legacy location at any commit
([#6264](https://github.com/devantler-tech/platform/issues/6264)), which retires the
compatibility rule accepted in [#3746](https://github.com/devantler-tech/platform/issues/3746),
and none accepts the shared `.github` publishers at any revision
([#6266](https://github.com/devantler-tech/platform/issues/6266)). Package write access,
namespace, RBAC, network policy and admission policy bound what a release can do. A tenant that
needs authority outside those bounds requires a reviewed platform change.

**A product's own release workflow ([#6265](https://github.com/devantler-tech/platform/issues/6265)).**
The keyless signer names the product's own repository at its release tag, for example
`https://github.com/devantler-tech/wedding-app/.github/workflows/cd.yaml@refs/tags/v1.2.3`.
Every verifier above accepts exactly that form, as one anchored subject:

- the workflow file sits directly in `.github/workflows/` and the ref is a release tag in the
  strict OCI-semver grammar of the KSail `cd.yaml` rule, pre-releases included; branches,
  commits, other tags and anything after the version are refused;
- a manifest source accepts only its own repository: a `Tenant` derives it from `spec.name`,
  regex-escaped (the artifact URL is `oci://ghcr.io/devantler-tech/<name>/manifests`), and a
  registered consumer's matcher names its current repository. The KHoist documentation source
  (`oci://ghcr.io/devantler-tech/khoist/manifests`) trusts only `devantler-tech/khoist`'s release
  workflows on a release tag, with the `Tenant` graph's grammar;
- the image rules accept any first-party repository whose name starts with a letter or digit, as
  one path segment, so every first-party repository except `.github`. A repository named
  `actions` would be a first-party repository like any other, so its release tag passes them;
  the deleted publisher's commit-pinned identities stay refused there. These rules bind a
  signature to the organisation, not to one product: the per-tenant binding is the tenant's
  signed manifest source, which accepts only its own repository and pins its image digests.

The `.github` repository is excluded from the image rules and from the any-workflow form: it
hosts reusable workflows, and a tag of a reusable workflow carries that repository's
identity whoever calls it, so another repository's release could verify as its own. Only the
`github-config` source names it, through the narrower rule
`.github/.github/workflows/cd.yaml@refs/tags/v<semver>`
([devantler-tech/.github#926](https://github.com/devantler-tech/.github/issues/926)): exactly
that one file, which runs only on `.github`'s own tag pushes and which `.github`'s CI keeps free
of a `workflow_call` trigger. These verifiers match only the issuer and the subject, so
a product must not expose a signing workflow other repositories can call.

> Tags come from `release.yaml` → semantic-release: merge Conventional-Commit
> PRs to `main` and a `vX.Y.Z` tag (and thus a publish) follows automatically.

## 5. Register the tenant on the platform

Create `k8s/bases/apps/tenants/example-tenant/tenant.yaml` with the same name as
the repository.

```yaml
apiVersion: kro.run/v1alpha1
kind: Tenant
metadata:
  name: example-tenant
  namespace: flux-system
spec:
  name: example-tenant
```

Copy the [directory's `kustomization.yaml`](../k8s/bases/apps/tenants/eksempelby-cykler/kustomization.yaml)
and add the new directory to the [app tenant base](../k8s/bases/apps/tenants/kustomization.yaml).
Record a storage decision for every tenant. For this static website, add `example-tenant`
and the reason it stores no files to the [no-files list](../scripts/check-restored-projects/projects-without-files.yaml).
Follow the [storage and backup checklist](#10-backups-of-a-hosted-projects-database)
for file claims and databases.

Render the app tenant layer with `kubectl kustomize k8s/bases/apps/tenants/` and
check that it contains the new `Tenant`. Follow the [Tenant approval checks](#tenant-approval-checks)
to review the RGD template scan and authorization-surface results, add the matching
records to both ledgers, and rerun both checks. Then open the platform registration
as a draft pull request.

The [tenant graph](../k8s/bases/infrastructure/resource-graph-definitions/tenant/resource-graph-definition.yaml)
creates the Flux source for `oci://ghcr.io/devantler-tech/example-tenant/manifests`.
It accepts the `cd.yaml` signer from `devantler-tech/example-tenant` at a stable
release tag. The graph supplies the signature verification, so the declaration
only needs the tenant name.

### Existing hand-written registrations

The [coaching site](../k8s/bases/apps/tenants/ascoachingogvaner/) illustrates
the files used by an existing hand-written registration:

| File | Purpose |
| --- | --- |
| `kustomization.yaml` | Kustomize entrypoint listing the resources in this directory |
| `namespace.yaml` | Namespace, `pod-security.kubernetes.io/enforce: restricted` |
| `service-account.yaml` | SA with `automountServiceAccountToken: false` (no `imagePullSecrets`: tenant packages are public) |
| `role-binding.yaml` | Binds the SA to the `edit` ClusterRole in the namespace |
| `role-binding-external-dns*.yaml` + `cluster-role-binding.yaml` | *Only if the tenant runs its own external-dns for a tenant-owned domain* — bind the tenant's `external-dns` SA to the `tenant-external-dns(-global)` ClusterRoles (HTTPRoutes in its namespace, the shared Gateway in kube-system, namespaces) — mirror `ascoachingogvaner/` |
| `oci-repository.yaml` + `flux-kustomization.yaml` | `OCIRepository` (semver `>=1.0.0`, cosign `verify`, label `platform.devantler.tech/tenant-source: "true"`) + Flux `Kustomization` (prune, `serviceAccountName: <tenant>`, annotation `ksail.devantler.tech/reconcile-exclude: "true"`) |

> **Tenant-owned (in the tenant repo's `deploy/`, not here):** the
> `CiliumNetworkPolicy` allow-lists (`networkpolicy.yaml`, and
> `external-dns-networkpolicy.yaml` for an external-dns tenant) and — for a tenant
> with app secrets — the namespaced `secretstore.yaml`. The tenant's `edit`
> RoleBinding aggregates `cilium-tenant-edit` and `external-secrets-tenant-edit`,
> so its ServiceAccount applies them from its own artifact; the platform keeps
> only the default-deny floor, the external-dns cross-namespace
> grants, and the Vault role/policy.

Tenant `CiliumNetworkPolicy` Service references must explicitly set the Service
namespace to the policy's own namespace. This applies to both `k8sService` and
`k8sServiceSelector`: Cilium treats an omitted or empty namespace as a match across
namespaces, so admission refuses those forms as well as foreign namespaces. For
example, a policy in `my-tenant` can allow its own database Service with:

```yaml
egress:
  - toServices:
      - k8sService:
          serviceName: db
          namespace: my-tenant
```

Service selectors likewise need `namespace: my-tenant` beside `selector`, plus a
specific label or an `In` expression. Platform-generated DNS and other policies
applied by the platform controllers retain their existing identity exemptions.

For a hand-written registration, use the same tenant name in the source URL,
resource names and namespaces. The [coaching site's source](../k8s/bases/apps/tenants/ascoachingogvaner/oci-repository.yaml)
matches its own repository's `cd.yaml` signer on a release tag. Tenant secrets
come from OpenBao through External Secrets (§3).

Tenant network rules must omit `fromNodes`, `toNodes`, `fromGroups`, and `toGroups`,
including empty or null fields. Node selectors reach the host network, while
provider groups resolve infrastructure addresses outside the namespace. Use
ordinary pod selectors or the supported explicit destinations instead. A tenant
use case for node or provider selection needs a deliberate platform boundary
change with validation before enabling it; turning on a Cilium integration alone
does not grant that capability. The platform controllers retain their existing
identity exemptions.

## 6. Provider overlays — what may be patched platform-side

Tenant manifests ship in the tenant's OCI artifact. To adapt an app tenant for
the production provider, put a patch in
`k8s/providers/hetzner/apps/tenants/<tenant>/patches/flux-kustomization-<purpose>.yaml`
and register it under `patches:` in the provider's [app tenant entrypoint](../k8s/providers/hetzner/apps/tenants/kustomization.yaml).
The provider patch changes the platform-side Flux `Kustomization`. Flux then
applies that Kustomization's `spec.patches` to the tenant's resources after pulling its artifact.

A platform-side patch is legitimate **only for what the environment-agnostic artifact cannot
carry itself**:

- **Environment adaptations** — values that must differ per provider/cluster and so cannot be
  hardcoded in the single artifact that deploys to both local/docker and prod/hetzner. The
  only example in the repo: `wedding-app`'s CNPG `Cluster` `storage.storageClass: longhorn`
  (local/docker has no longhorn, so the artifact stays class-agnostic and the overlay supplies
  the class).
- **Operational-safety settings** — `kustomize.toolkit.fluxcd.io/prune: disabled` preserves
  a stateful resource when its manifest is removed. Platform and generated tenant Flux layers
  set `spec.force: false` so immutable conflicts fail rather than replace resources. Jobs that
  need recreation can opt in with `kustomize.toolkit.fluxcd.io/force: enabled`; persistent claims
  and database clusters must not opt in. A resource's `force: disabled` annotation cannot
  override a forcing layer.

**Everything a tenant can express in its own `deploy/` is tenant-owned and must NOT be patched
here** — **hostnames**, **`gethomepage.dev/*` dashboard annotations**, routes, and app config:

- List all of a tenant's hostnames (local + prod + any custom domains) directly in its
  `deploy/httproute.yaml`, and add every approved hostname to the platform-side
  Kyverno allow-list in
  [`restrict-tenant-route-hostnames.yaml`](../k8s/bases/infrastructure/cluster-policies/best-practices/restrict-tenant-route-hostnames.yaml).
  The shared platform Gateway intentionally accepts routes from all namespaces, so the
  admission policy is the boundary that prevents a tenant artifact from claiming another
  platform hostname. A customer's own domain declared as in
  [section 12](#12-a-hosted-sites-own-domain) needs neither: that declaration supplies both the
  approval and a route of its own.
- **A tenant uses only its own first-party images.** In a tenant namespace, every image under
  `ghcr.io/devantler-tech/` and every Flux OCI source URL there must sit under
  `ghcr.io/devantler-tech/<namespace>/…`, so name the tenant namespace after its repository.
  The nodes authenticate every first-party pull, so a per-tenant pull credential cannot keep
  one tenant from running another tenant's private image; the admission policy
  [`restrict-tenant-image-repositories.yaml`](../k8s/bases/infrastructure/cluster-policies/best-practices/restrict-tenant-image-repositories.yaml)
  is that boundary and refuses any other first-party reference at admission. Third-party
  images are unaffected.
- **A tenant with no allow-list of its own is denied by default.** Adding the allow-list entry is
  therefore part of onboarding, not an optional hardening step: until a tenant namespace has
  an allow-list naming its approved hostnames, its HTTPRoutes are refused at admission with a
  message saying exactly that. The alternative — enumerating only some tenants — is
  fail-open, and a tenant once ran that way, able to claim any hostname because no policy
  matched its namespace. The pair of names from section 12 is approved on its own, and one
  route may not mix it with names from the allow-list.
- **`HTTPRoute` is the only route kind a tenant can use.** The hostname allow-list above
  matches `HTTPRoute`, so every other Gateway API route kind is closed off rather than left
  to reach the shared listener unchecked: the tenant role grants only `httproutes` and
  `referencegrants`, and each Gateway listener pins `allowedRoutes.kinds` to `HTTPRoute`
  (an HTTPS listener would otherwise accept `GRPCRoute` too). A tenant needing another kind
  is a platform change, not a tenant one — extend the hostname policy to cover that kind
  and relax both layers together. CI runs the rendered two-layer route-kind boundary test
  alongside the canonical Kyverno policy fixtures, so neither half can widen silently.
- The platform's `homepage` app discovers `gethomepage.dev/*` annotations on the tenant's
  HTTPRoute cluster-wide, so the tenant authors them in its own artifact — they are tenant
  self-presentation, not platform config. Homepage links the card to the route's first
  hostname plus its first rule's first path, so a route whose first rule matches a sub-path
  (an `/api` or `/mcp` bypass, say) must set `gethomepage.dev/href`; admission denies it
  otherwise
  ([`require-homepage-href-for-non-root-routes.yaml`](../k8s/bases/infrastructure/cluster-policies/best-practices/require-homepage-href-for-non-root-routes.yaml)).

Use an existing tenant's `deploy/httproute.yaml` (e.g. `ascoachingogvaner`, which owns its
hostnames *and* its dashboard annotations) as the reference.

> **Validation gotcha:** these patch files are schema-validated **standalone** by
> `ksail workload validate`. If removing a patch leaves the file empty, **delete the file and
> its `- path:` entry** in
> [`k8s/providers/hetzner/apps/tenants/kustomization.yaml`](../k8s/providers/hetzner/apps/tenants/kustomization.yaml)
> — a partial `Kustomization` (no `spec.interval`) fails validation on its own.

## 7. Staying current

template-sync opens a PR in the tenant whenever the template's shared plumbing
changes (a bumped action pin, a workflow fix, an updated convention). Review and
merge it like any dependency update — your owned files are untouched.

## 8. A tenant's health is its own

A tenant cannot fail the platform ([ADR 0019](https://github.com/devantler-tech/monorepo/blob/main/docs/adr/0019-tenants-follow-their-signed-release-tags.md)).
The `infrastructure-tenants` stage registers infrastructure tenants before `apps` starts.
Both stages count every tenant `Kustomization`, and every source labelled
`platform.devantler.tech/tenant-source: "true"`, as healthy once they exist. The protected deploy
reconciles platform-owned resources and skips tenant `Kustomization` objects marked
`ksail.devantler.tech/reconcile-exclude: "true"`. Platform chart sources keep Flux's usual
readiness check, and workloads continue to wait for the prerequisites they use. A broken tenant
release stays isolated in its own reconciliation. Flux refuses an
artifact whose signature does not match and dry-runs the whole package before it applies anything.
The `platform-reconciliation` alert reports the tenant's own error events.

Mark every tenant `Kustomization` with that annotation and its source with that label.
`scripts/tests/tenant-health` fails when either production tenant stage renders a `Kustomization` without the
annotation, a tenant source without the label, a labelled source a platform `HelmRelease` reads, or
a platform `HelmRelease` that stops being gated. The `platform-reconciliation` alert watches every
namespace holding an OCIRepository or GitRepository (`scripts/validate-alert-coverage.sh`).

## 9. Offboarding a tenant

When hosting for a project ends, follow
[Offboard a hosted project](operations/offboard-hosted-project.md). It takes the project offline first and
keeps its data until the customer's 30 days are over. CI refuses to remove a tenant from Git before that.
Removing the tenant directory alone can leave its data in the cluster.

## 10. Backups of a hosted project's database

Each hosted project backs up its database to its own bucket with its own key, so one project can never
reach another's backups. Before the database goes live:

1. **Write the manifests.** Run `scripts/new-hosted-backup.sh <project>`. It writes the `ExternalSecret`,
   the `ObjectStore` and the daily `ScheduledBackup` in the project's directory, and the OpenBao policy
   that lets the platform read the key. List the three files in the project's `kustomization.yaml`, and the
   project in [the tenants kustomization](../k8s/providers/hetzner/apps/tenants/kustomization.yaml). The
   script also prints the bucket and its rule for the next step.
2. **Bucket.** Add the printed `<project>-db-backups` and its rule to
   [devantler-tech/cloudflare](https://github.com/devantler-tech/cloudflare). The rule deletes every
   object after 29 days, for running projects too, so keep the `retentionPolicy` at 21 days or less.
3. **Key.** The operator creates an R2 key with **Object Read & Write** for that bucket only, and
   stores it in OpenBao at `apps/<project>/backup/r2` as `access_key_id` and `secret_access_key`. This is
   the only step outside Git. The key goes nowhere else.
4. **Read access.** List the policy in
   [the OpenBao kustomization](../k8s/providers/hetzner/apps/openbao/kustomization.yaml). In
   [the OpenBao configuration job](../k8s/bases/infrastructure/openbao/config/job.yaml), grant its name
   to Crossplane in the `openbao-crossplane` policy, and add it to the policies of the
   `external-secrets` role. Without this, the database has no key and makes no backups.
5. **Database.** Name it `<project>-db`, never exactly `<project>`: it would share the project's service
   account, which gets no API token, and never start. Let it archive through the `ObjectStore`, with the
   `barman-cloud.cloudnative-pg.io` plugin, `isWALArchiver: true` and `barmanObjectName: <project>-db`.
   The test project of [#8246](https://github.com/devantler-tech/platform/pull/8246) shows this, and the
   priority class, monitoring and network policy CI asks for. Only its backup used the common key.
6. **Register the database** in `hostDatabases` in `scripts/migrate-longhorn-v2/host_reboot.go`. Without
   it, the storage maintenance tool refuses to restart a server. A new entry also needs a higher
   `hostRebootRecordVersion`, as in #8246.
7. **Restore once** into a scratch database with only this key, and check that the key is refused for
   another bucket ([restore drill](dr/restore-drill.md)).

8. **Add it to the restore lists.** A restore then starts the database from its archive. The archive's
   name is the plugin's `serverName`, not the name of the `ObjectStore`. For a new database it is
   `<project>-db`. For one that already writes to an archive, keep today's name: with another name, a
   running database starts a new, empty archive.

   Add the database to `scripts/restored-databases.yaml`:

   ```yaml
   <project>/<project>-db:
     archive: <project>-db
     variable: <project>_db_archive # underscores, no hyphens
   ```

   Add this patch to the project's Flux `Kustomization`, as
   [`wedding-app`](../k8s/providers/hetzner/apps/tenants/wedding-app/patches/flux-kustomization-protect-wedding-db.yaml)
   does. The name after `:=` must equal `archive` above:

   ```yaml
   - target:
       group: postgresql.cnpg.io
       kind: Cluster
       name: <project>-db
     patch: |
       - op: add
         path: /spec/plugins/0/parameters/serverName
         value: ${<project>_db_archive:=<project>-db}
   ```

   If the database is declared in the project's directory here, write the same value in its manifest
   instead. Last, add `<project>/<project>-db-*` to the claims of the databases that start from their
   own archives in `scripts/restored-volumes-left-out.yaml`.

**Files.** Every project directory needs a decision about files, with or without a database:

- **It stores files:** before it stores the first one, add each claim as `<project>/<claim>` under
  `after-mail` in `scripts/restored-volumes.yaml`. If only the project's own repository declares the claim,
  also add `"<project>/<claim>": "apps"` to `charts` in `scripts/tests/test-restored-volumes-list.sh`.
- **It stores none:** add the project to `scripts/check-restored-projects/projects-without-files.yaml`
  with the reason.

CI refuses a project without a decision, and a backup store whose database is not on the restore list.

CI checks the backups in two tests:

- `scripts/tests/test-hosted-backup-isolation.sh` refuses the common backup key, another project's key,
  a bucket with another name and a longer window. It also reads what production would apply, and names
  what is missing from steps 1 and 4 to 6. Every database of a hosted project needs its own backups and
  lives in the namespace of the project.
  A project's database in its own repository is checked less: its schedule and archiving are not seen.
- `scripts/tests/test-hosted-backup-restore.sh` backs up and restores two made-up projects with the
  manifests from step 1. Neither key can list, read, change or delete the other's backups. It runs
  against a local object store, so step 7 is still needed for the real key.

### What it costs

A bucket and a key are free. Cloudflare charges for the stored backups: $0.015 per GB-month, and
$0.0185 from 15 March 2027 ([R2 pricing](https://developers.cloudflare.com/r2/pricing/)). A subscription
that starts in 2027 pays the new price at once.

At most 29 daily copies are kept. For each GB that one compressed copy takes, that is at most 29 GB, or
**$0.44 a month per project, and $0.54 from 15 March 2027**. The change log between the copies comes on
top and grows with how much the database writes, and so do requests beyond the free million a month.
Cloudflare rounds the account's use up to a whole GB-month. All buckets share the account's free
10 GB-month, so do not count on it.

## 11. Sending email

A project can write to its customer's own mailbox, for example from a contact form, without a password and
without changes to the customer's DNS. It sends as `<project>@send.devantler.tech`, and it can write to that
one mailbox only. So a project that somebody takes over can't send spam in our name or in another project's.

Mail to anybody else, such as receipts and invitations, must come from the customer's own domain. That isn't
built yet ([platform#8949](https://github.com/devantler-tech/platform/issues/8949)).

### On the platform

Create `k8s/providers/hetzner/apps/mail-senders/<project>/` with two files, and list the folder under
`resources` in `k8s/providers/hetzner/apps/kustomization.yaml`:

```yaml
# mail-sender.yaml
apiVersion: platform.devantler.tech/v1
kind: MailSender
metadata:
  name: <project>
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  recipient: <the customer's mailbox>
```

```yaml
# kustomization.yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - mail-sender.yaml
  - ../../../../../bases/components/mail-sender
transformers:
  - ../../../../../bases/components/mail-sender/project
```

`<project>` is the project's namespace. The first file is only read while the manifests are built and never
reaches the cluster. The [shared folder](../k8s/bases/components/mail-sender/kustomization.yaml) turns it into an
AWS role, a mail tenant of its own at Amazon SES, and a network rule.

A made-up project, [`mail-check`](../k8s/providers/hetzner/apps/mail-senders/mail-check/kustomization.yaml), has a
sender too. It proves every evening that Amazon takes a project's own mail and refuses everything else.

This repository is public. If the mailbox is somebody's private address, agree with the customer on an address
that may be seen, such as the one on their website.

### In the project

The pod shows Amazon who it is with a short-lived token. In `deploy/`, add a `ServiceAccount` named
`mail-sender` with `automountServiceAccountToken: false`, set it as the pod's `serviceAccountName`, and mount
the token in the container that sends:

```yaml
volumes:
  - name: mail-identity
    projected:
      sources:
        - serviceAccountToken:
            audience: sts.amazonaws.com
            expirationSeconds: 3600
            path: token
```

Any AWS SDK then signs in by itself from `AWS_WEB_IDENTITY_TOKEN_FILE` (the mounted file), `AWS_ROLE_ARN`
(`arn:aws:iam::939001610192:role/mail-sender-<project>`) and `AWS_REGION` (`eu-central-1`). Call `SendEmail` in
the SES v2 API. Amazon refuses the mail unless all of these are set:

| Field | Value |
| --- | --- |
| `TenantName` | `<project>` |
| `ConfigurationSetName` | `mail-sender-<project>` |
| `FromEmailAddress` | `<project>@send.devantler.tech` |
| `FeedbackForwardingEmailAddress` | `postmaster@devantler.tech`, so that we see mail that bounces |
| `Destination` | the mailbox in the declaration, and nobody else |

Put the visitor's address in `ReplyToAddresses`, so that the customer can answer directly. An app that can
only speak SMTP can't use this: SMTP needs a password that never expires.

### Limits

Amazon counts bounces and complaints for each project alone, and stops that project alone when there are too
many. Limit how often the app sends as well, because Amazon has no limit on the number of messages for one project.

## 12. A hosted site's own domain

Register the project first. Its Service must already serve the site in the project's namespace.
Allow the Cilium `ingress` identity to reach the application's serving port. Confirm the customer
controls the domain and wants both names on this site. Check that the names can appear in public Git.

### One declaration

In `k8s/bases/apps/tenants/<project>/`, add this block to the existing `spec` in
[tenant.yaml](../scripts/tests/hosted-domain/harbour-gym/tenant.yaml).
Use one production Tenant per build, with previews in a separate directory.

```yaml
hostedDomain:
  domain: bakery.example
  service: web
  port: 8080
```

Use the lowercase domain without `www.` or a trailing dot (up to 63 characters to fit a
namespace label). Give the local Service name and its numeric **Service port**. The project
name must fit 45 characters to leave room for the monitor's name.

For a [hand-managed Namespace](../scripts/tests/hosted-domain/corner-bakery/) without a
KRO Tenant, put that same block under `spec` in a local `hosted-domain.yaml` alongside
`namespace.yaml`. Use the namespace as the name. Keep the local-config annotation so
Kustomize consumes this file without deploying it.

```yaml
apiVersion: platform.devantler.tech/v1
kind: Tenant
metadata:
  name: corner-bakery
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  hostedDomain:
    domain: bakery.example
    service: web
    port: 8080
```

For either registration, keep the existing resources in `kustomization.yaml`. Add the
shared base and [transformer](../k8s/bases/components/hosted-domain/project/replacement-transformer-hosted-domain.yaml).

```yaml
resources:
  # ...the existing registration...
  - hosted-domain.yaml  # only for a hand-managed Namespace
  - ../../../components/hosted-domain
transformers:
  - ../../../components/hosted-domain/project
```

Run `bash scripts/tests/test-hosted-domain.sh`. The transformer only reads the KRO Tenant.

### Tenant approval checks

When adding or changing `tenant.yaml`, review the checksums printed by
`bash scripts/scan-rgd-templates.sh` and `go run ./scripts/validate-eks-ci-role-policy .`.
Add or update only the matching Tenant records in `scripts/rgd-template-static-scan-baseline.tsv`
and `scripts/validate-eks-ci-role-policy/approved-surface.txt` and rerun both checks.

### Who can use the names

The declaration approves both names. The platform sets the namespace label
`platform.devantler.tech/hosted-domain` directly or through `Tenant.spec.hostedDomain.domain`.
KRO updates the label when the spec changes and leaves it out without a domain: Cilium counts
namespace labels in each pod's identity. The Gateway requires a nonempty label and
a `ksail` or `kro` owner label. CI checks all registrations for duplicate names, reserved
zones and conflicts with existing Gateway listeners.

[`restrict-hosted-domains`](../k8s/bases/infrastructure/cluster-policies/best-practices/restrict-hosted-domains.yaml)
limits ListenerSets to those two names and HTTPS on port 443. Each listener accepts only
HTTPRoutes from its own namespace. During dry-run, platform Flux can present the approval
before KRO sets the label. Projects cannot do that, change approvals or write ListenerSets.
[`restrict-tenant-route-hostnames`](../k8s/bases/infrastructure/cluster-policies/best-practices/restrict-tenant-route-hostnames.yaml)
keeps the approvals in section 6 and also allows routes using only the new pair.

Keep the approved platform route while the customer changes DNS. Both addresses work
side by side, but a route that mixes the two lists of hostnames is refused.
Remove the old route later if the customer no longer needs it.

Leave sites with hand-managed listeners and DNS issuers as they are.

### Connecting and monitoring the site

Check the public IPv4 address on both the `kube-system/cilium-gateway-platform` Service
and the load balancer. Send it through the agreed channel with the
[Danish](connect-domain-da.md) or [English](connect-domain-en.md) instructions.
Offer IPv6 only after testing it. Never send a private address, a node address or one
found by looking up a proxied site. If CAA records restrict Let's Encrypt for either name,
ask the customer to resolve this with their provider before the switch.

Use an A record at the root and a `www` CNAME pointing to the root. Both names serve the
site directly. Each page's canonical link points to the address the site was built for.
Ordinary HTTP requests redirect to HTTPS on the same name, never between names.

A root CNAME usually conflicts with other required records. Separate address records need
two updates on a move. A dedicated DNS-only platform alias could move `www` automatically,
but the customer would still need to update the root. Our proxied names may reject customer
hostnames. Forwarding still needs DNS and a valid certificate at the starting address,
and providers vary in their support for HTTPS forwarding.

A rebuild that keeps the load balancer's addresses needs no DNS edits. If a new load balancer
or provider changes them, update only the root. A stale IPv6 address can break validation.
Before a planned move, arrange a short DNS lifetime, give the customer the new addresses
and keep the old entrance serving until caches expire. After an unexpected replacement,
contact each affected customer immediately.

The [Gateway](operations/hosted-domain-gateway.md), certificate and
[HTTP-01 solver](operations/hosted-domain-solver.md) share a namespace. A grant names only
this project's Secret. Renewal is automatic while both records and public port 80 work.
Flux counts the generated Issuer, Certificate and ListenerSet as current on creation so
pending customer DNS cannot hold up a deploy. It still waits for unrelated resources.

Every half hour `hosted-<project>` in `kube-system` fails if the stored certificate is
missing, unreadable, lacks either name or expires within 14 days. The
[scheduled job alert](dr/alerting.md) reports persistent failures after an hour plus
detection and delivery intervals. Check the job log, Certificate, Order and Challenge
events, public DNS and the ListenerSet and HTTPRoute conditions.

Confirm the job runs. The alert misses suspended or missing jobs. Check both HTTPS
addresses in a browser too. A valid stored certificate alone cannot prove the site is
reachable. [Remove the declaration when hosting ends](operations/offboard-hosted-project.md#remove-a-hosted-domain).
