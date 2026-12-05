# Platform tests in Testkube

[Required CI](../../.github/workflows/ci.yaml) runs the SMTP race tests, module
guards, and complete Go regressions in Testkube on pull requests and merge
groups. The [manual Testkube workflow](../../.github/workflows/testkube.yaml)
uses the same runner setup and suite scripts. Use **Actions → Testkube → Run
workflow** to run the same suites on a selected branch. The job starts a standalone Testkube runner in a
disposable KSail cluster on a GitHub-hosted runner.

Open the Testkube job log to see the revision checks and Go test results. Download
the `testkube-results-*` artifact to inspect the console output, tested commit,
and Go JSON events. The job deliberately feeds the suite an incorrect expected
commit once to verify that Actions receives a failed command. It then runs the
suite on the event's checked-out commit and requires the passing test report.

## Suite locations and triggers

Keep TestWorkflows under [`workflows/`](workflows) and keep tests in the
directory where their tool discovers them. Use the table to find the workflow
that selects a suite and the source it tests.

| Suite | Test sources | GitHub Actions trigger |
| --- | --- | --- |
| SMTP protocol regressions | [SMTP Go module](../../third_party/go-smtp) | The [SMTP TestWorkflow](workflows/smtp.yaml) runs the full race suite as part of required CI and manual runs. |
| Go tools and module checks | Root Go module, [internal packages](../../internal), and [scripts](../../scripts) | The [module guards](workflows/go-module-guards.yaml) and [full Go TestWorkflow](workflows/go-regressions.yaml) run in required CI and manual runs. The organization Go workflow runs its independent test and coverage checks. Nested modules also run in their associated validation jobs. |
| Kyverno policy fixtures | [Policy fixtures](..) and [fixture suite](../cluster-policies/fixtures.sh) | The [fixture TestWorkflow](workflows/policy-fixtures.yaml) runs in the fixtures partition of the required policy matrix and on manual Testkube runs. |
| Storage policy regression checks | [Storage suite](../cluster-policies/storage.sh) | The [storage TestWorkflow](workflows/policy-storage.yaml) runs in the storage partition of the required policy matrix and on manual Testkube runs. |
| Tenant admission and isolation policy checks | [Tenant suite](../cluster-policies/tenant.sh) | The [tenant TestWorkflow](workflows/policy-tenant.yaml) runs in the tenant partition of the required policy matrix and on manual Testkube runs. |
| Observability and controller policy checks | [Observability suite](../cluster-policies/observability.sh) and [controller pull-secret test](../../scripts/tests/test-tenant-kro-pull-secret.sh) | The [observability TestWorkflow](workflows/policy-observability.yaml) runs both checks in the required policy matrix and on manual Testkube runs. |
| Workload admission and placement policy checks | [Placement suite](../cluster-policies/placement.sh) | The [placement TestWorkflow](workflows/policy-placement.yaml) runs in the required policy matrix and uses the compiler module's pinned Go version. |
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
