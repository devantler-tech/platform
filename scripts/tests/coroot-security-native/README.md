# Native Coroot dashboard evidence

The hosted workflow starts the signed checkpoint compatibility build of
Coroot 1.28.1 pinned in the production resource, an ephemeral Prometheus, and
a synthetic metrics server. The
[Testkube suite](../../../k8s/bases/infrastructure/tests/coroot-security)
provisions the versioned dashboard definitions twice, checks persisted configurations and
an unrelated dashboard, queries every panel through Coroot using the same
five-minute relative time range as the browser, and captures all
real browser pages with the pinned Playwright CLI. HAR files verify the
page's panel requests returned HTTP 200. A diagnostic screenshot, full HAR and
Playwright protocol log (kept out of public stdout)
are captured before the first strict canvas wait, preserving evidence even if
that wait fails before Playwright flushes its normal HAR. Inspect the PNGs before accepting UI
quality; synthetic results say nothing about production platform health.

Every configured panel API check finishes before browser capture begins, so a
browser failure cannot prevent later dashboards' API responses from being
validated and retained. The browser phase independently recomputes each
dashboard's expected panel count for its strict HAR check.

Both browser captures use the explicit `en-US` locale. The hosted runner's
inherited `en-US@posix` tag causes Coroot's number formatter to throw before
the first API request; Playwright's `--lang` sets a valid browser locale
without changing the released application or weakening rendering checks.

`synthetic.prom` includes failures, coverage gaps, accepted/skipped outcomes and
unknown scan freshness/runtime delivery. The helper replaces the timestamp
placeholder for each run. It calls the actual shared `bind-project-metrics.sh`
against native Coroot discovery to add the default project's
`coroot_project_id` label, required by Coroot's global Prometheus selector, and
waits for that labeled scrape and actual Coroot range-query chart series with
at least two numeric observations before
testing the panels. This accounts for Coroot truncating range endpoints to the
refresh step. One-day net-change panels have no historical baseline
in this short fixture and may show no data; every other panel must return chart
series. The Testkube runner uses a disposable Kind cluster with synthetic data.

Sources checked for the exact runtime contract:

- [Coroot Docker entrypoint](https://github.com/coroot/coroot/blob/v1.28.1/Dockerfile)
- [Coroot flags](https://github.com/coroot/coroot/blob/v1.28.1/config/flags.go)
- [Coroot default-project bootstrap](https://github.com/coroot/coroot/blob/v1.28.1/config/bootstrap.go)
- [Project selector for the global backend](https://github.com/coroot/coroot/blob/v1.28.1/db/project.go)
- [Native API routes](https://github.com/coroot/coroot/blob/v1.28.1/main.go)
- [Panel response implementation](https://github.com/coroot/coroot/blob/v1.28.1/api/views/dashboards/panel.go)
- [Prometheus range alignment](https://github.com/coroot/coroot/blob/v1.28.1/prom/http.go)
- [Browser routes](https://github.com/coroot/coroot/blob/v1.28.1/front/src/main.js)
- [Playwright 1.66.0 CLI](https://github.com/microsoft/playwright/blob/v1.66.0/packages/playwright-core/src/cli/program.ts)
- [Pinned Playwright registry metadata](https://registry.npmjs.org/playwright/1.66.0)

Coroot binds port `18080` on the disposable Kind Docker bridge. The
TestWorkflow reaches it through a Service in the runner namespace.
The hosted runner installs Playwright from the lockfile. Testkube unpacks
those tools from the fixture Service, so browser capture can run without
registry access from its pod.
Prometheus and the synthetic metrics endpoint bind to the hosted runner's
loopback. Coroot usage statistics and update checks are disabled. The workflow
removes the fixture containers, temporary files, and cluster. It retains
Testkube results and fixture logs for seven days, and a push to main reuses a
completed report for the same merge-queue commit.

The binary version in the real startup log must match the tag on the
digest-pinned image. The compatibility publisher uses that same tag for the
compiled version. Coroot 1.28.1 does not expose a `--version` option.

The compatibility build uses upstream revision
`15137ef2f43e01d0a87245e44b937b25515e0afe` and the reviewed
[checkpoint patch](../../../k8s/bases/infrastructure/coroot/coroot-v1.28.1-checkpoint-record.patch).
That patch changes the PostgreSQL inspection, its metric construction and model,
the alert watcher's handling of unknown, missing and no-longer-applicable check
reports, the ClickHouse space manager's count of a table's remaining partitions and
its last-resort release of even a table's last partition when the disk is nearly
full, how much project state the MCP log and trace searches load to find
applications, and how much decoded log or trace data the server accepts in one upload.
The patch includes regression tests for these cases. The entrypoint, flags, bootstrap,
project selector, dashboard panel API, range-query alignment and browser routes
audited above still use the same upstream code. The final image retains the digest-pinned upstream runtime and
entrypoint. The fixture nevertheless runs the exact proposed image through all
persisted-dashboard, API, browser and negative controls before adoption.

The workflow also runs for changes to the base Coroot resource and production
Coroot patch. A preflight requires the native image to equal the versioned
`communityEdition.image.name` and the reviewed 1.28.1 contract. A Coroot version
change deliberately fails this check until its API/browser compatibility and
the fixture's pinned source references are reviewed together.
