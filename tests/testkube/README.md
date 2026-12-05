# Platform tests in Testkube

[Required CI](../../.github/workflows/ci.yaml) runs the SMTP race tests, module
guards, and complete Go regressions in Testkube on pull requests and merge
groups. The [manual Testkube workflow](../../.github/workflows/testkube.yaml)
uses the same runner setup and suite scripts. Use **Actions → Testkube → Run
workflow** to run the suites on the selected branch. Each job starts a standalone Testkube
runner in a disposable KSail cluster on a GitHub-hosted runner.

Open the Testkube job log to see the revision checks and Go test results. Download
the `testkube-results-*` artifact to inspect the console output, tested commit,
and suite reports. The Go job deliberately feeds the SMTP suite an incorrect
expected commit once to verify that Actions receives a failed command. Each
suite runs on the event's checked-out commit and requires a passing test report.

## Suite locations and triggers

Keep TestWorkflows under [`workflows/`](workflows) and keep tests in the
directory where their tool discovers them. Use the table to find the workflow
that selects a suite and the source it tests.

| Suite | Test sources | GitHub Actions trigger |
| --- | --- | --- |
| SMTP protocol regressions | [SMTP Go module](../../third_party/go-smtp) | The [SMTP TestWorkflow](workflows/smtp.yaml) runs the full race suite as part of required CI and manual runs. |
| Go tools and module checks | Root Go module, [internal packages](../../internal), and [scripts](../../scripts) | The [module guards](workflows/go-module-guards.yaml) and [full Go TestWorkflow](workflows/go-regressions.yaml) run in required CI and manual runs. The organization Go workflow runs its independent test and coverage checks. Nested modules also run in their associated validation jobs. |
| Talos machine configuration | [Talos suite](../talos), [production patches](../../talos), and [local patches](../../talos-local) | The [Talos TestWorkflow](workflows/talos.yaml) runs for Talos pull requests, every merge group, and manual Testkube runs. |
| Manifest naming | [Naming rules](../../.github/manifest-naming.yaml), [verification script](../manifests/validate-naming.sh), and the shared naming validator | The [naming TestWorkflow](workflows/manifest-naming.yaml) runs for PRs that change manifests, machine patches, or the naming suite, and on manual Testkube runs. |
| Workload overlay validation | [Overlay suite](../manifests/validate-overlays.sh), [local KSail configuration](../../ksail.yaml), and [production KSail configuration](../../ksail.prod.yaml) | The [overlay TestWorkflow](workflows/manifest-overlays.yaml) runs for manifest and bridge changes and on manual Testkube runs. The disposable runner reuses the kubeconform schema cache between Actions runs. |
| Nested RGD workload templates | [Static scan and refusal controls](../../scripts/tests/test-rgd-template-static-scan.sh) | The [nested-template TestWorkflow](workflows/rgd-templates.yaml) runs alongside the direct validator for pull requests and merge groups that change Kubernetes manifests. It also runs on manual Testkube dispatch. |
| WebApp compiler and compiled scan | [Compiler module](../../scripts/tests/webapp-compiler) and [suite](../manifests/validate-webapp-compiler.sh) | The [compiler TestWorkflow](workflows/webapp-compiler.yaml) compares the input, compilation, and security findings with the direct jobs. It retains the Tenant API baseline commit for each run. |
| Helm post-renderer guard | [Helm suite](../manifests/validate-helm-postrender.sh) | The [Helm TestWorkflow](workflows/helm-postrender.yaml) compares the post-renderer fixtures, pinned Whoami chart, and changed releases on pull requests, merge groups, and manual dispatches. It retains the base and candidate revisions. |
| Manifest contracts | [Manifest contracts suite](../manifests/validate-contracts.sh) | The [contracts TestWorkflow](workflows/manifest-contracts.yaml) compares the six environment and policy contracts on relevant pull requests and manual dispatches. |
| Rendered image tags and disruption budgets | [Tag suite](../manifests/validate-floating-image-tags.sh) and [budget suite](../manifests/validate-pdb-selectors.sh) | The [image tag](workflows/floating-image-tags.yaml) and [budget](workflows/pdb-selectors.yaml) TestWorkflows are available through the `remaining-contracts` manual option. |
| Workflow contracts | [Repository suite](../repository/validate-workflow-contracts.sh) | The [workflow contracts TestWorkflow](workflows/repository-workflow-contracts.yaml) is available through the `remaining-contracts` manual option. |
| Rendered authorization | [Authorization suite](../manifests/validate-authorization-contracts.sh) | The [authorization TestWorkflow](workflows/authorization-contracts.yaml) is available through the `remaining-contracts` manual option. |
| Repository, supply-chain and deployment contract regressions | [Shell regressions](../../scripts/tests), [scripts](../../scripts), and [workflow fixtures](../../.github/workflows) | [CI](../../.github/workflows/ci.yaml) guard, publication, matcher, release-recovery, and deployment-control jobs. |
| Cluster policies and rendered manifests | [Policy fixtures](..), [shell regressions](../../scripts/tests), [Kubernetes manifests](../../k8s), and [Talos patches](../../talos) | [CI](../../.github/workflows/ci.yaml) path-selected manifest, policy, naming, and Talos jobs. The PR policy matrix covers fixtures, tenant, services, placement, storage, and observability. [Validate Main](../../.github/workflows/validate-main.yaml) also runs selected checks after a push to main. |
| Native integration proofs | [Shell and tool-specific suites](../../scripts/tests) | [CI](../../.github/workflows/ci.yaml) WebApp compiler, native manifest regression, and render-validation jobs. Their container or tool setup is part of the proof. |
| Live, recovery, and access verification | [Verification scripts](../../scripts) and [operating runbooks](../../docs/operations) | [GitHub workflows](../../.github/workflows) for post-merge observation, scheduled checks, and protected manual verification. The workflow that owns each test defines its authorization and evidence handling. |

[`ci.yaml`](../../.github/workflows/ci.yaml) defines path filters, required
checks, and deployment prerequisites. For each cutover, compare both execution
paths on the same revision and confirm their positive and negative results.
Preserve the selected events, deadlines, permissions, and deployment
dependencies. Keep production credentials and private evidence in the
protected workflow that owns them.

## Add a TestWorkflow

Use descriptive step names, an immutable test image, resource requests, and a
job deadline. Pass the event's commit SHA as configuration, verify the revision
inside the workflow, and retain reports and diagnostics even on failure. Use a
sparse Git checkout when the suite only needs part of the repository. See the
[Test Workflow best practices](https://docs.testkube.io/articles/test-workflows-best-practices).
