# Platform end-to-end tests

Testkube exercises a running Platform component from a consumer entry point.
GitHub Actions runs lint, manifest and policy validation, and Go and SMTP
package tests in their repository CI jobs.

| Suite | Running system | Trigger |
| --- | --- | --- |
| [WebApp HTTP journey](../../k8s/bases/tests/webapp) | A signed WebApp deployed by the real KRO controller in a disposable Kind cluster. The [HTTP suite](../e2e/webapp-smoke.sh) reaches the generated Kubernetes Service and opens the English and Danish company pages. It also checks the health response and the public app's refusal of the private path. | The WebApp job in [required CI](../../.github/workflows/ci.yaml) and [Validate Main](../../.github/workflows/validate-main.yaml). Run it independently from [WebApp End-to-End Tests](../../.github/workflows/testkube-webapp.yaml). |
| [Public data product journey](../../k8s/clusters/prod/tests) | A client reads Harbour observations, the KSail release interface, and Publisher Review over the live public routes. The [public HTTP checks](../e2e/data-product-http.sh) also run between the deployment verifier's readiness observations. | After a verified merge-queue deployment lands in [CI](../../.github/workflows/ci.yaml), or after a verified deployment from [CD](../../.github/workflows/cd.yaml). Run it independently from [Public Data Product End-to-End Tests](../../.github/workflows/testkube.yaml). |

GitHub Actions verifies the fixture image and starts the disposable cluster.
The TestWorkflow downloads the selected commit and checks the revision before
calling the fixture Service. The image verification token stays in the hosted
preparation step. The fixture deletes its cluster on exit.

Download `testkube-webapp-e2e-*` for the tested commit, HTTP verdicts, and
Testkube output. The report contains verdicts and fixed fixture path names.

For live public tests, the [production test Kustomization](../../k8s/clusters/prod/tests)
selects the [Hetzner suites](../../k8s/providers/hetzner/tests). Actions applies
that Kustomization to the disposable runner's cluster. Download
`testkube-data-product-e2e-*` for the public HTTP verdicts and tested commit.
Automatic runs resolve the staged manifest from the successful protected
deployment attempt and compare it with the current publication before and
after the probes. The run summary records when a newer deployment supersedes
those results. Manual runs use the feature flags from the selected ref.

## Add an end-to-end suite

Keep the test under [`tests/e2e/`](../e2e) and its TestWorkflow in a suite
Kustomization under [`k8s/bases/tests/`](../../k8s/bases/tests). Use an immutable
image, descriptive steps, resource requests, and a deadline. Verify the source
revision, publish evidence on failure, and select the suite from the Actions
event that already owns its environment and permissions. [Test Workflow best practices](https://docs.testkube.io/articles/test-workflows-best-practices)
