# KHoist release and contract probe diagnostics

KHoist releases itself. Flux follows its signed chart releases in the `khoist` stage,
and nothing waits for that stage: a KHoist release that fails never blocks a platform deploy.
Helm rolls a failed upgrade back to the last working release, and the platform's Flux
alert reports it.

To see which release runs, read the `data-product-controller` HelmRelease and the `khoist`
Flux Kustomization through the authorized read-only path. To hold KHoist at one release, set
`semver: "X.Y.Z"` (11.5.0 or newer) in its
[chart source](../../k8s/bases/infrastructure/controllers/khoist/oci-repository.yaml)
in a reviewed pull request.

After each platform deploy, the deploy job runs the
[production data product test](../../scripts/run-production-data-product-test.sh) once
through Testkube, when the `khoist` and `apps-tests` stages are ready. Its result is one line
in the job. A failure, or a test that could not start, is a warning on the run and names the
Testkube execution that holds the logs. A KHoist release does not start this test. Run the
`Testkube` workflow by hand to test one between platform deploys.

## Contract probe metrics

The private contract probe exports completed results to Coroot. Its pod discovery
annotations select the HTTP `/metrics` endpoint on port 8081. The collection rule
selects the existing Coroot cluster-agent in `observability` and that port. Scraping
reads the last completed observation and does not initiate another public probe.

Use these PromQL queries to distinguish failure reasons and telemetry freshness:

```promql
sum by (result) (increase(contract_probe_requests_total[1h]))
contract_probe_requests_total
contract_probe_failures_total
contract_probe_ready
time() - contract_probe_last_observation_timestamp_seconds
```

Each result series first appears when that result first occurs. `increase()` can
report zero for a failure that happened before its series was first scraped, so
also read the raw per-pod counter. A non-zero raw value shows that the result
occurred since that pod started, but cannot establish when it occurred.

The result counter distinguishes unavailable or invalid responses, configuration
failures, cancellation and concurrent requests. The separate failure counter
records completed unavailable observations using fixed `stage`, `reason` and
`http_status` labels. Stages distinguish request, rejected status and body reads;
reasons classify typed DNS, timeout, TLS, connection and EOF failures. HTTP labels
are bounded numeric statuses or `none`/`other`; raw errors, addresses, headers and
bodies are never exported. These observations narrow the failure mechanism but
do not establish its root cause. Cancelled work publishes no new failure event.
Missing series are an observation gap, not zero failures; a healthy latest sample
does not clear earlier failures or establish long-term reliability.

The services CI suite starts the probe from the reviewed chart version as a non-root user
with no networking, a read-only filesystem and bounded resources. It checks startup, one
isolated DNS failure, and two metric scrapes. A skipped or missing image test fails.
