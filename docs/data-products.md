# KHoist deployment trial

The **KHoist** tile on Homepage opens the registry behind the platform's
maintainer-team SSO. The registry lists products and their named outputs, contracts
and readiness. It runs no product UI and queries no output by itself: an application
integrates with a product through the product's standard API. See the
[adoption decision](adr/khoist-api-only-adoption.md) for what changed, why, and rollback.

[KHoist](https://github.com/devantler-tech/khoist) is the product's canonical name.
Existing namespaces, release names, workload selectors and the public registry address
keep their historical `data-product-controller` names.
The [KHoist controller manifests](../k8s/bases/infrastructure/controllers/khoist/)
are reconciled by KHoist's own production stage, `khoist`, after `infrastructure`. The stage
follows KHoist's signed releases, and no platform deploy waits for it.

The registry is served at `https://data-products.${domain}`. The fixed Harbour
sample's query API is public at `https://harbour-data.${domain}/api/observations`,
and its OpenAPI contract is `/openapi.json` on that same host. The sample route removes
cookies and authorization headers before forwarding. It contains synthetic observations
and requires no data-source credentials.

KSail's release page is public at
`https://harbour-data.${domain}/ksail-releases/ui`. Its browser reads the fixed
public `https://api.github.com/repos/devantler-tech/ksail/releases` endpoint with no
cookies or credentials. The controller and product workload do not fetch or store release
records. The product's OpenAPI contract is `/ksail-releases/openapi.json` on the same
public host and names GitHub as the server. Catalog readiness confirms registration and
serving state; it does not claim that GitHub is reachable from every consumer's browser.

Open `https://publisher-review.${domain}` to inspect a saved `product-check` v2 JSON
report. Open a local file or paste the report; the browser reads it locally without
uploading it, fetching sources or applying resources. Review findings, public descriptor
previews, declared feature requirements and the dependency plan.

Publisher review is enabled through `PUBLISHER_PREFLIGHT_ENABLED` on its own application.
Withdraw it with an absent or literal `false` value in a reviewed GitOps change, which
removes its pages. Availability on the platform does not establish independent-author
adoption or authorize retiring the publisher release gate.

Each release is a signed chart that names its own controller image by immutable digest. Flux
accepts only charts signed by KHoist's release workflow on a version tag.
Provisioning, engine providers, source exports, composition and DCAT publication remain
disabled. The trial has no database or persistent data volume. A new release arrives by
itself; a new capability is switched on in a reviewed GitOps change.

`demoProduct.ksailReleases.enabled` lists the release page and its descriptor in the
registry on the existing two-replica reference workload. It adds no workload,
service-account grant or cluster egress. Disable that value in a reviewed GitOps change to
delist the product; the page itself stays served by this release.

Harbour readiness observes its serving Deployment and a separate two-replica
contract probe. The probe uses a token-free service account and an exact-host
HTTPS and DNS policy; the controller can GET only the named Harbour and probe
Deployments. All desired replicas must be current and ready. See the [readiness decision](adr/data-product-readiness-observation.md)
for rollback and the remaining fault/recovery acceptance before flag retirement.

Flux owns the release, API definition, product registration, workloads, and routes.
Helm installs the DataProduct API before registering the sample, so a clean rebuild
does not depend on a pre-existing CRD. The chart's broad network policies and direct
registry route are removed by its post-renderer. Platform policies admit the registry
only from the authenticated proxy, and the sample and publisher application only from the
Gateway. The publisher application has no outbound network access, service-account token,
or data-source credentials. Two replicas keep it available during ordinary updates.

Recovery uses a reviewed change that holds the chart at one version, or changes its values, while retaining
the Namespace and HelmRelease. The first version with these values is 11.5.0. The Namespace is
protected from pruning, and removing the whole `khoist` stage leaves its workloads running. Removing
only the HelmRelease uninstalls KHoist, except the publisher and the probe.

Flux installs the chart as `data-product-controller-deploy`. That account can change workloads,
Secrets and access rules in KHoist's namespace, which also holds the documentation source, and a few
named cluster-wide objects. The API server refuses any grant wider than the account's own access.
A release that needs more access fails and rolls back until a reviewed change grants it.

Helm rolls back a release that does not become healthy. Flux applies the chart's CRDs through
`CreateReplace` before it upgrades the workloads, and a rollback does not restore an older CRD,
so KHoist keeps CRD changes additive.

A rollback keeps the publisher and the probe, because releases before 11.5.0 did not contain them.
While the HelmRelease carries that `keep` patch, turning either off in the values does not stop it.

After each platform deploy, one end-to-end test reads the public product and publisher pages.
Its result is reported and does not gate the deploy. See the
[diagnostics](operations/data-product-rollout-diagnostics.md).

Finish in a browser: read a product through the authenticated registry, query an output
from a separate application, and load a report in publisher review, including Light and
Dark.
