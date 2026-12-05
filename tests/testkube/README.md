# Platform end-to-end tests

Testkube exercises a running Platform component from a consumer entry point.
GitHub Actions runs lint, manifest and policy validation, and Go and SMTP
package tests in their repository CI jobs.

| Suite | Running system | Trigger |
| --- | --- | --- |
| [WebApp HTTP journey](workflows/webapp-e2e.yaml) | A signed WebApp deployed by the real KRO controller in a disposable Kind cluster. The [HTTP suite](../e2e/webapp-smoke.sh) reaches the generated Kubernetes Service and opens the English and Danish company pages. It also checks the health response and the public app's refusal of the private path. | The WebApp job in [required CI](../../.github/workflows/ci.yaml) and [Validate Main](../../.github/workflows/validate-main.yaml). Run it independently with **Actions → Platform End-to-End Tests → Run workflow**. |
| [Public data product journey](workflows/data-product-e2e.yaml) | A client reads Harbour observations, the KSail release interface, and Publisher Review over the live public routes. The [public HTTP checks](../e2e/data-product-http.lib.sh) also run between the deployment verifier's readiness observations. | [Validate Main](../../.github/workflows/validate-main.yaml) after a push to main. Select `data-product` to run it independently from **Platform End-to-End Tests**. |

GitHub Actions verifies the fixture image and starts the disposable cluster.
The TestWorkflow downloads the selected commit and checks the revision before
calling the fixture Service. The image verification token stays in the hosted
preparation step. The fixture deletes its cluster on exit.

Download `testkube-webapp-e2e-*` for the tested commit, HTTP verdicts, and
Testkube output. The report contains verdicts and fixed fixture path names.

## Add an end-to-end suite

Keep the test under [`../e2e/`](../e2e) and its TestWorkflow under
[`workflows/`](workflows). Use an immutable image, descriptive steps, resource
requests, and a deadline. Verify the source revision, publish evidence on
failure, and select the suite from the Actions event that already owns its
environment and permissions. [Test Workflow best practices](https://docs.testkube.io/articles/test-workflows-best-practices)
