# Platform end-to-end tests

Testkube exercises a running Platform component from a consumer entry point.
GitHub Actions runs lint, manifest and policy validation, and Go and SMTP
package tests in their repository CI jobs.

The [Coroot infrastructure suite](../../scripts/tests/coroot-security-native/README.md)
exercises dashboard persistence, native panel queries, and Chromium rendering
against the released Coroot image in a disposable fixture.

| Suite | Running system | Trigger |
| --- | --- | --- |
| [WebApp HTTP journey](../../k8s/bases/apps/tests/webapp) | A signed WebApp deployed by the real KRO controller in a disposable Kind cluster. The [HTTP suite](../../k8s/bases/apps/tests/webapp/webapp-smoke.sh) reaches the generated Kubernetes Service and opens the English and Danish company pages. It also checks the health response and the public app's refusal of the private path. | The WebApp job in [required CI](../../.github/workflows/ci.yaml). [Validate Main](../../.github/workflows/validate-main.yaml) reuses the successful report for the same merge-queue revision, and runs its own fixture when a report is unavailable. Run it independently from [WebApp End-to-End Tests](../../.github/workflows/testkube-webapp.yaml). |
| [Public data product journey](../../k8s/providers/hetzner/apps/tests/data-product) | A client reads Harbour observations, the KSail release interface, and Publisher Review over the live public routes. | The protected deployment starts one Testkube execution after Flux applies the suite. Run it independently from [Public Data Product End-to-End Tests](../../.github/workflows/testkube.yaml). |

GitHub Actions verifies the fixture image and starts the disposable cluster.
The TestWorkflow downloads the selected commit and checks the revision before
calling the fixture Service. The image verification token stays in the hosted
preparation step. The fixture deletes its cluster on exit.

Download `testkube-webapp-e2e-*` for the tested commit, HTTP verdicts, and
Testkube output. The report contains verdicts and fixed fixture path names.

The [GitHub Broker smoke suite](../../k8s/bases/infrastructure/tests/github-broker)
runs daily through [GitHub Actions](../../.github/workflows/github-broker-smoke.yaml).
The same workflow supports manual runs from `main`. It requests a short-lived
GitHub OIDC token for the broker after it sets up a disposable Testkube runner.
The TestWorkflow uses a read-only volume
for that token, tests exchange and authorization against the live broker, and
revokes the scoped installation token. The result retains only the checked
commit and verdicts.

## Production tests

Each production test Kustomization depends on its owning deployment layer.
The deployment layers reconcile independently of the test stages.

| Test stage | Production manifests |
| --- | --- |
| `bootstrap-tests` | [Cluster bootstrap tests](../../k8s/clusters/prod/bootstrap/tests/) |
| `infrastructure-controllers-tests` | [Hetzner controller tests](../../k8s/providers/hetzner/infrastructure/controllers/tests/) |
| `infrastructure-tests` | [Hetzner infrastructure tests](../../k8s/providers/hetzner/infrastructure/tests/) |
| `apps-tests` | [Hetzner app tests](../../k8s/providers/hetzner/apps/tests/) |

The first three entry points are ready for future suites. Before adding a
TestWorkflow to an earlier layer, make its test stage wait for the Testkube
CRDs and runner.

The [production test Kustomization](../../k8s/clusters/prod/flux-kustomization-apps-tests.yaml)
applies the [TestWorkflow](../../k8s/providers/hetzner/apps/tests)
once `apps` is Ready. The `infrastructure-operations` stage starts the
[Testkube runner](../../k8s/providers/hetzner/infrastructure/testkube/runtime)
after `infrastructure` completes an authenticated PostgreSQL query and
readies the artifact storage credentials.

The protected deployment requires the Testkube HelmRelease and the kagent
schedule Job, then waits for `apps-tests` to apply the verified OCI
revision. It starts one Testkube execution and waits for its result between
readiness observations. The observations must agree before the deployment
can pass. The deployment receipt identifies the Testkube execution.

Both hosted Actions workflows support manual dispatch and workflow calls for
an independent run. The data-product workflow applies the base suite to a
disposable runner, supplies the feature flags from the selected checkout, and
retains the tested commit and verdicts in
`testkube-data-product-e2e-*`.

## Add an end-to-end suite

Put each suite in a component folder under its owning layer's `tests/`
directory, such as [`k8s/bases/apps/tests/`](../../k8s/bases/apps/tests).
Keep the runtime check beside its TestWorkflow. The provider or cluster test
Kustomization selects the suites it runs.
Include production test content in the suite's manifests so it travels in the
signed OCI artifact, and give automatic execution a single owner.
Use pinned images, descriptive steps, requests, a deadline, and a retained
result with the tested revision. [Test Workflow best practices](https://docs.testkube.io/articles/test-workflows-best-practices) · [Flux integration](https://docs.testkube.io/articles/flux-integration)
