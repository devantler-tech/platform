# Architecture

## Environments

### Local

Local development cluster running on Docker via KSail. Uses Talos with the
Docker provider. A small, thin manual test-bed (see
[local development](local-development.md)) — bring up a component, try it, then
promote it to prod.

- 1 control-plane node + 1 worker node (Docker containers)
- Config: [`ksail.yaml`](../ksail.yaml)

### Production

Cloud cluster running on Hetzner Cloud via KSail's native Hetzner provider.
Changes are verified through the production-deploying merge queue before landing
on the default branch.

- Control planes, static workers, and autoscaling compute workers; sizing lives
  in the configuration.
- Config: [`ksail.prod.yaml`](../ksail.prod.yaml)

To see a change across the full production overlay, use the
[rendered GitOps preview](validation.md#preview-the-effective-gitops-configuration).

## Find a service

Start with the shared manifests for a change that applies to every consumer.
Use the provider overlay for a difference specific to that environment.

| Service | Shared manifests | Production configuration | Flux stage and runbook |
| --- | --- | --- | --- |
| Stalwart | [Stalwart packages](../k8s/bases/infrastructure/stalwart) | [Stalwart entrypoint](../k8s/providers/hetzner/apps/stalwart) | `apps` waits for the infrastructure tenant stage and owns the mail-specific OpenBao grants. [Mail operations](../k8s/bases/infrastructure/stalwart/README.md#operations) |
| Webmail (Bulwark) | | [Bulwark](../k8s/providers/hetzner/apps/bulwark) | `apps`. [Company email](adr/email.md) |
| OpenBao | [Release](../k8s/bases/infrastructure/controllers/openbao) · [Configuration and jobs](../k8s/bases/infrastructure/openbao) | [Release patches](../k8s/providers/hetzner/infrastructure/controllers/openbao) · [Backup and seed](../k8s/providers/hetzner/infrastructure/openbao) | Release in `infrastructure-controllers`. Configuration in `infrastructure`. [Secret rotation](secret-rotation.md) |
| Coroot | [Operator](../k8s/bases/infrastructure/controllers/coroot) · [Instance](../k8s/bases/infrastructure/coroot) | [Add-ons and patches](../k8s/providers/hetzner/infrastructure/coroot) | Operator in `infrastructure-controllers`. Instance and add-ons in `infrastructure`. [Alerting](dr/alerting.md) |
| Analytics (Umami) | [Umami and its database](../k8s/bases/infrastructure/umami) · [Teams, websites, and logins](../k8s/bases/infrastructure/umami/configuration) | [Production assembly and database patches](../k8s/providers/hetzner/infrastructure/umami) | `infrastructure` runs Umami. `apps` applies the analytics configuration. [Umami operations](operations/umami.md) |
| Testkube | [Runner and database](../k8s/bases/infrastructure/testkube) | [Storage and runner configuration](../k8s/providers/hetzner/infrastructure/testkube) | `infrastructure` readies the database and storage credentials. `infrastructure-operations` starts the runner. [Production tests](../tests/testkube/README.md#production-tests) |
| KHoist | [Controller and data-product services](../k8s/bases/infrastructure/controllers/khoist) | [Production selection](../k8s/providers/hetzner/infrastructure/khoist) | `khoist` follows KHoist's signed releases. Nothing waits for it. [Diagnostics](operations/data-product-rollout-diagnostics.md) |
| Networking and ingress | [Cilium](../k8s/bases/infrastructure/controllers/cilium) · [Gateway](../k8s/bases/infrastructure/gateway) · [External DNS](../k8s/bases/infrastructure/external-dns) | [Cilium patches](../k8s/providers/hetzner/infrastructure/controllers/cilium) | Cilium in `infrastructure-controllers`. Gateway and external DNS in `infrastructure`. [Cilium notes](../k8s/bases/infrastructure/controllers/cilium) |
| Sign-in (Dex) | [Dex](../k8s/bases/infrastructure/controllers/dex) | [Dex patches](../k8s/providers/hetzner/infrastructure/controllers/dex) | `infrastructure-controllers`. [Cluster access](oidc-kubectl.md) |
| Kubernetes OIDC discovery | [Issuer proxy, route and network policy](../k8s/bases/infrastructure/oidc-issuer) | [Production selection](../k8s/providers/hetzner/infrastructure/kustomization.yaml) | `infrastructure`. [Issuer keys](dr/crypto-custody.md) |
| Block storage (Longhorn) | | [Longhorn](../k8s/providers/hetzner/infrastructure/controllers/longhorn) | `infrastructure-controllers`. [Storage and retention](deletion-and-data-retention.md) |
| Homepage | [Homepage](../k8s/bases/apps/homepage) | [Homepage patches](../k8s/providers/hetzner/apps/homepage) | `apps`. The [base configuration](../k8s/bases/apps/homepage/config-map.yaml) defines the dashboard. |
| Device management (FleetDM) | [Fleet server](../k8s/bases/infrastructure/fleetdm) | [Storage and operator access](../k8s/providers/hetzner/infrastructure/fleetdm) | `infrastructure`. [Server setup](../k8s/bases/infrastructure/fleetdm/README.md) |
| Business-site | [Application deployment](https://github.com/devantler-tech/business-site/tree/main/deploy) · [Bookkeeper](https://github.com/devantler-tech/business-site/tree/main/deploy/bookkeeper) | [Tenant and production inputs](../k8s/bases/apps/tenants/business-site) · [Practice workspace](../k8s/bases/apps/tenants/business-site/practice) | `apps`. [Tenant onboarding](TENANTS.md) |
| Customer sign-in | [ZITADEL and customer Dex](../k8s/bases/apps/customer-identity) | [Database placement and storage](../k8s/providers/hetzner/apps/customer-identity) | `apps`. [Customer branding](brand.md) |
| GitHub credentials | [Broker resources](../k8s/bases/infrastructure/github-credentials) · [Broker and token refreshers](../k8s/bases/infrastructure/github-credentials/runtime) | [Production broker configuration](../k8s/providers/hetzner/infrastructure/github-credentials) | `infrastructure-operations` owns the broker and refreshers after `infrastructure` is Ready. [GitHub management](github-management.md) |
| Infrastructure tenants | [Base tenant registrations](../k8s/bases/infrastructure/tenants/) | [Tenant selection](../k8s/providers/hetzner/infrastructure/tenants/) | `infrastructure-tenants`. [Tenant ordering](TENANTS.md#where-tenants-live) |
| Tenant apps | [Shared app registrations](../k8s/bases/apps/tenants/) | [Production tenants](../k8s/providers/hetzner/apps/tenants/) | `apps` registers the tenant. The tenant repository owns its application manifests. [Tenant onboarding](TENANTS.md) |

The [Docker app assembly](../k8s/providers/docker/apps/kustomization.yaml)
documents local opt-ins. The [Hetzner app assembly](../k8s/providers/hetzner/apps/kustomization.yaml)
lists production apps. The optional
[Longhorn user namespace smoke test](../k8s/providers/hetzner/infrastructure/longhorn-userns-smoke)
is listed in the [Hetzner infrastructure assembly](../k8s/providers/hetzner/infrastructure/kustomization.yaml).

## Platform components

A high-level inventory of what Flux reconciles onto the cluster. The manifests
live under [`k8s/bases/infrastructure/`](../k8s/bases/infrastructure) and
[`k8s/bases/apps/`](../k8s/bases/apps), with provider-specific pieces (Hetzner
CCM/CSI, Longhorn, external-dns, …) under [`k8s/providers/`](../k8s/providers).
The sections below describe the main building blocks, not every deployed
resource. The provider overlays select the exact set; the local Docker overlay
ships only core controllers by default and makes additional components opt-in.

### Infrastructure

- **GitOps & config** — Flux Operator, Reloader
- **Networking** — Cilium (CNI + Gateway API), CoreDNS, external-dns
  (Cloudflare), Hetzner CCM (prod)
- **Certificates** — cert-manager and trust-manager
- **Secrets** — OpenBao + External Secrets Operator (runtime), SOPS + Age
  (at-rest seeds)
- **Identity / SSO** — Dex (OIDC) with oauth2-proxy / auth-proxy; see
  [`docs/oidc-kubectl.md`](oidc-kubectl.md)
- **Policy & runtime security** — Kyverno, Kubescape, Tetragon; see
  [`docs/runtime-security.md`](runtime-security.md)
- **Storage** — Longhorn (replicated block/RWX, stored on each worker's own
  disk), Hetzner CSI (separately billed block volumes, prod only),
  CloudNativePG (PostgreSQL operator); see
  [`docs/rwx-storage.md`](rwx-storage.md)
- **Autoscaling** — Cluster Autoscaler (nodes), SIG Descheduler (pod
  rebalancing + node consolidation), Vertical Pod Autoscaler, KEDA request-rate
  autoscaling (homepage/umami); see
  [`docs/node-autoscaling.md`](node-autoscaling.md)
- **Progressive delivery** — Flagger (Gateway API canary deployments with
  SLO-gated automated rollback, metrics from Coroot); see
  [`docs/progressive-delivery.md`](progressive-delivery.md)
- **Observability** — Coroot (self-hosted, eBPF: metrics, logs, traces,
  profiling, service map, SLO alerting, cost allocation); see
  [`docs/dr/alerting.md`](dr/alerting.md)
- **Analytics** — Umami and its CloudNativePG database (prod only)
- **Backup / DR** — Velero with CloudNativePG backups; see [`docs/dr/`](dr)
- **Future virtual machines** — Use [Talos Hypervisor](https://www.siderolabs.com/talos-hypervisor) when VM workloads are needed.

### Apps

Application manifests live in [`k8s/bases/apps/`](../k8s/bases/apps).

- Homepage (dashboard), Actual Budget (budgeting), and
  `whoami` (debug) are in the [shared apps assembly](../k8s/bases/apps/kustomization.yaml).
- Webmail (Bulwark) is selected by the
  [production apps assembly](../k8s/providers/hetzner/apps/kustomization.yaml).
- **Tenants** — apps deployed from their own repositories (`ascoachingogvaner`,
  `wedding-app`); see [`docs/TENANTS.md`](TENANTS.md)

## Structure

The cluster uses Flux GitOps to reconcile the state of the cluster with the
single source of truth stored in this repository and published as an OCI image.
KSail is used for local development, CI/CD testing, and production deployments.
For prod, nodes are provisioned on Hetzner Cloud by KSail's native Hetzner
provider, which also installs the Hetzner CCM and CSI drivers.

All environments use the Talos Kubernetes distribution. Local development uses
Talos with the Docker provider; prod uses Talos with the Hetzner provider. CI
validates manifests without creating a local cluster; the merge queue also
verifies changes against production.

The cluster configuration is stored in the `k8s/*` directories where the
structure is as follows:

- [`clusters/`](../k8s/clusters): Contains the cluster-specific configuration
  for each environment.
  - [`base`](../k8s/clusters/base): Contains the shared Flux Kustomizations with
    sentinel paths (`__CLUSTER__`, `__PROVIDER__`).
  - [`local`](../k8s/clusters/local): Contains the local cluster-specific
    configuration.
  - [`prod`](../k8s/clusters/prod): Contains the production cluster-specific
    configuration.
- [`providers/`](../k8s/providers): Contains the provider-specific
  configuration.
  - [`docker`](../k8s/providers/docker): Contains the Talos+Docker specific
    configuration for local development.
  - [`hetzner`](../k8s/providers/hetzner): Contains the Talos+Hetzner specific
    configuration for production.
- [`bases/`](../k8s/bases): Contains the different bases that are used for the
  different clusters and providers.
  - [`infrastructure`](../k8s/bases/infrastructure): Contains the different
    infrastructure components that are used for the different clusters and
    providers.
  - [`apps`](../k8s/bases/apps): Contains the different apps that are used for
    the different clusters and providers.
  - [`bootstrap`](../k8s/bases/bootstrap): The foundational **bootstrap layer**.
    Holds the shared substitution variables (`variables-base` ConfigMap +
    SOPS-encrypted Secret) and cluster-scoped PriorityClasses (e.g.
    `platform-critical`), reconciled by the `bootstrap` Flux Kustomization
    before everything that `dependsOn` it.

### How the layers fit together

Two things stack up. First, each environment points at a provider, which patches
the shared resources — so a change can be made for one cluster, for one
provider, or for everything at once:

```mermaid
graph LR
  subgraph "Cluster-specific"
    local["clusters/local"]
    prod["clusters/prod"]
  end

  subgraph "Provider-specific"
    docker["providers/docker"]
    hetzner["providers/hetzner"]
  end

  subgraph "Shared"
    bases["bases/*"]
  end

  local --> docker
  prod --> hetzner
  docker --> bases
  hetzner --> bases
```

The [shared Flux definitions](../k8s/clusters/base) set the reconciliation
order. The [production overlay](../k8s/clusters/prod/kustomization.yaml) adds
an infrastructure tenant stage, an infrastructure operations stage, and
one test stage per layer.
Cluster-level manifest filenames use the
[`flux-kustomization-<layer>-<purpose>.yaml` convention](manifest-naming.md).
The graph shows the production Flux resource names and dependencies.

```mermaid
graph TB
  bootstrap["bootstrap"]
  controllers["infrastructure-controllers"]
  infra["infrastructure"]
  apps["apps"]
  subgraph production["Production only"]
    bootstrapTests["bootstrap-tests"]
    controllersTests["infrastructure-controllers-tests"]
    infraTests["infrastructure-tests"]
    infraTenants["infrastructure-tenants"]
    appTests["apps-tests"]
    operations["infrastructure-operations"]
    khoist["khoist"]
  end

  controllers -- "depends on" --> bootstrap
  infra -- "depends on" --> controllers
  bootstrapTests -- "depends on" --> bootstrap
  controllersTests -- "depends on" --> controllers
  infraTests -- "depends on" --> infra
  infraTenants -- "depends on" --> infra
  apps -- "depends on" --> infraTenants
  appTests -- "depends on" --> apps
  operations -- "depends on" --> infra
  khoist -- "depends on" --> infra
```

The controllers, infrastructure, and apps layers have matching folders under
`providers/<provider-name>/` and `bases/`. The `infrastructure` layer, for
example, is backed by `k8s/providers/<provider-name>/infrastructure/` and
`k8s/bases/infrastructure/`.

The Flux Operator manages the root `flux-system` Kustomization, which reads the
signed production release and applies the stage definitions. Bootstrap applies
the FluxInstance, PriorityClasses, and substitution ConfigMaps and Secret from
`k8s/clusters/<cluster-name>/bootstrap/`. The controller stage needs those
substitution inputs before it can apply any manifests and waits for Flux to
install its current CRDs. Infrastructure waits for the controllers to establish
APIs such as Crossplane and External Secrets before it applies resources that
use those APIs. [Shared FluxInstance](../k8s/bases/bootstrap/flux-instance/) · [Production profile](../k8s/clusters/prod/bootstrap/flux-instance/)

The cluster overlays fill in the shared definitions' cluster and provider path
placeholders. Local apps depend directly on infrastructure. In production,
the infrastructure tenant stage registers tenants and their access policies
after infrastructure applies the Crossplane provider packages and configures
OpenBao. The tenant stage can retry while those packages establish the APIs for
resources such as AWS access keys and OpenBao policies. Apps start applying after
the tenant access checks pass and wait for Stalwart and Umami configuration.
`infrastructure-operations` starts Testkube after the authenticated database
check, reconciles kagent schedules, and runs the GitHub broker and refreshers.
The protected deployment requires the Testkube release and the schedule Job. It
does not wait for the rest of that stage, whose health checks report broker,
provider, and database failures independently of app readiness. Each production
layer has a test stage that waits for its deployment. `apps-tests` applies the
production TestWorkflow. [Production tests](../tests/testkube/README.md#production-tests)
Guarded storage operations read provider and database health directly on the
authenticated revision.
The `khoist` stage follows KHoist's own releases and is also outside the deployment gate.

- [`docs/TEMPLATING.md`](TEMPLATING.md) — the exact files a fork must edit,
  including how those placeholders get filled in.
- [`docs/TENANTS.md`](TENANTS.md) — adding a **tenant**: an app that runs on the
  platform from its own repository.
