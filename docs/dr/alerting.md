# Observability & Alerting

**Coroot** (Community Edition, fully self-hosted) is the single observability
tool — metrics, logs, traces, continuous profiling, a service map, predefined
dashboards/inspections, SLO-based alerting and cost allocation, all out of the
box. No SaaS tier, no remote-write, and no separate cost UI.

It replaces the previous `kube-prometheus-stack` + Loki + Alloy assembly: one
operator and one custom resource collapse Prometheus, Grafana, Alertmanager,
node-exporter, kube-state-metrics, the log store and the log shipper into a
single eBPF-based stack.

## Architecture

The `coroot-operator` HelmRelease installs the operator + the `Coroot` CRD; the
`Coroot` custom resource (`coroot.yaml`) is reconciled into the workloads:

| Component         | Role                                                          | Persistence (prod)   |
| ----------------- | ------------------------------------------------------------- | -------------------- |
| Coroot (UI/app)   | Web UI, dashboards, inspections, alerting and cost allocation | `hcloud` PVC, 2 Gi   |
| Prometheus        | Bundled metrics TSDB (14 d retention)                         | `hcloud` PVC, 20 Gi  |
| ClickHouse        | Logs, traces and continuous profiles (+ 1 keeper)             | `hcloud` PVC, 15 Gi  |
| node-agent        | eBPF DaemonSet: per-node + per-pod metrics, logs, traces      | n/a                  |
| cluster-agent     | kube-state-metrics-equivalent cluster inventory               | n/a                  |

The node-agent uses eBPF, so it observes every pod's traffic, latency, errors,
logs and traces **without** per-app scrape config or ServiceMonitors — there is
no prometheus-operator and no `ServiceMonitor`/`PodMonitor`/`PrometheusRule`
CRD any more. It runs `platform-critical` so per-node telemetry survives memory
pressure (the operator only exposes `priorityClassName` on the node-agent).

Local/CI (docker provider) runs the same CR on the cluster's default storage
class (ephemeral — losing telemetry on a restart is fine there). The `hcloud`
PVC overrides and longer retention live in the hetzner overlay
(`k8s/providers/hetzner/infrastructure/coroot/patches/`), the same
way OpenBao gets block storage.

## SSO

Coroot CE has no native OIDC (SSO is an Enterprise feature), so the UI is
fronted by **oauth2-proxy** (Dex) — the same forward-auth pattern the Prometheus
and Alertmanager UIs used. The `observability.${domain}` HTTPRoute backends to
oauth2-proxy; after authentication, auth-proxy routes by Host to the Coroot
Service (`coroot-coroot.observability.svc:8080`). The CR sets `authAnonymousRole:
Admin`, so whoever clears the GitHub SSO gate (oauth2-proxy, `devantler` only)
is the operator — mirroring the old "everyone → Grafana Admin" posture.

## Alerting → GitHub issues

Coroot ships **built-in alerting** with no rules to author: SLO-based alerts
(per-application latency/error budgets) plus automatic inspections — node down,
OOM kills, container restarts/crashloops, disk filling up, deployment issues,
CPU/memory saturation. They stay in the Coroot UI.

Nothing sends platform alerts to Slack any more (#4683). Slack is not a
sub-processor in the hosting data processing agreement, and an alert body could
carry a hosted project's log lines, addresses or request URLs. Every route now
ends in **one GitHub issue per fixed route in `devantler-tech/platform`**, opened
or updated by the **platform alert publisher**
(`providers/hetzner/infrastructure/controllers/mail-alert-publisher/`, the
company-mail publisher extended to every route). Every 15 minutes (at :14, :29,
:44 and :59, when no detector run can still be in progress) its CronJob:

1. reads the result of the mail drift check, as before;
2. reads the platform sources, read-only, with no credential beyond its own
   service account: the last result of each detector CronJob, the active alerts
   on both Alertmanager peers, and Coroot's open incidents;
3. hands the publisher one observation per route (`firing`, `healthy` or
   `unknown`), and the publisher opens or updates the route's issue.

The issue text is fixed per route in `scripts/alert-publisher/publisher.go`. No
label, resource name, log line, address, URL or message from a source reaches
GitHub; the details stay in the cluster (the detector's Job log, the alert in
Alertmanager, the incident in Coroot). The publisher mentions the maintainer only
when it opens a new issue, adds a fixed note on recovery or loss of signal, and
never closes an issue. Its README describes the journal and delivery guarantees.

| Source | Route | Issue title |
| --- | --- | --- |
| `cnpg-degraded-alert` CronJob | `cnpg-degraded` | Database health requires investigation |
| `cnpg-backup-alert` CronJob | `cnpg-backup` | Database base backup requires investigation |
| `posture-staleness-alert` CronJob | `posture-staleness` | Security posture scan freshness requires attention |
| `stranded-volume-attach-alert` CronJob | `stranded-volume-attach` | Volume attachment requires investigation |
| `cronjob-failure-alert` CronJob | `cronjob-failure` | Scheduled platform job requires attention |
| `velero-backup-result-alert` CronJob | `velero-backup-result` | Nightly backup result requires investigation |
| `velero-maintenance-oom-alert` CronJob | `velero-maintenance-oom` | Backup repository maintenance requires investigation |
| `prune-protected-orphan-alert` CronJob | `prune-protected-orphan` | Prune-protected resource cleanup requires attention |
| Alertmanager `Kubescape*` | `kubescape-runtime` | Runtime threat detection requires investigation |
| Alertmanager `Flux*` | `flux-reconciliation` | Flux reconciliation requires investigation |
| Alertmanager `Crossplane*` | `crossplane-sync` | Crossplane resource sync requires investigation |
| Alertmanager `StrandedAutoscalerNode` | `stranded-autoscaler-node` | Autoscaler node registration requires investigation |
| Alertmanager `LonghornDiskSpaceLow` | `longhorn-disk-space` | Storage disk space requires attention |
| Alertmanager `LonghornDiskSpaceCritical` | `longhorn-disk-space-critical` | Storage disk space is critically low |
| Any other Alertmanager alert, such as `ImagePullFailing` | `platform-alert` | Platform alert requires investigation |
| Coroot open incident | `coroot-incident` | Application service level requires investigation |
| Mail drift check | `mail-drift-check` | Company mail configuration check requires attention |

The publisher can also accept these fixed routes for hosted applications. The
production reader uses the shared `flux-reconciliation` route until an image
with the new routes is pinned and the reader is updated.

| Hosted application | Route | Issue title |
| --- | --- | --- |
| AS Coaching og Vaner | `flux-ascoachingogvaner` | AS Coaching og Vaner reconciliation requires investigation |
| Devantler Tech website | `flux-business-site` | Devantler Tech website reconciliation requires investigation |
| Eksempelby Cykler | `flux-eksempelby-cykler` | Eksempelby Cykler reconciliation requires investigation |
| KHoist documentation | `flux-khoist-documentation` | KHoist documentation reconciliation requires investigation |
| Wedding App | `flux-wedding-app` | Wedding App reconciliation requires investigation |
| World at Ruin | `flux-world-at-ruin` | World at Ruin reconciliation requires investigation |

How each source is judged:

- **Detector CronJobs** print their findings to the Job log and fail the Job.
  The last finished run decides: succeeded is `healthy`, failed is `firing`.
  While a run is in progress, the run before it decides. A failed run is read
  the same way whether it found something or could not check, so the log says
  which. Kubernetes copies the end of a failed run's log into the pod status, where it can be
  read without log access:
  `kubectl -n NAMESPACE get pod POD -o jsonpath='{.status.containerStatuses[0].state.terminated.message}'`.
  A missing CronJob, or one not scheduled for two of its periods plus
  15 minutes (27 hours for a daily detector), is `firing`; an unreadable one is
  `unknown`. The `DETECTORS` table in the publisher CronJob names each
  CronJob, its route and that staleness bound, and its Role may `get` only
  those CronJobs.
- **Alertmanager** (`controllers/alertmanager/`) no longer sends anything: its
  only receiver is `"null"`. It holds the alerts the Kubescape node-agent, the
  Flux `alertmanager` Provider and the two alerter CronJobs push. Its peers do
  not share pushed alerts, so a route is `firing` when either peer holds a
  matching alert and `healthy` only when both peers were read. Flux events
  carry no end time, so `resolve_timeout: 1h` ends them.
  The Kubescape node-agent and the two alerters push to both peers, but Flux
  posts through the `alertmanager` Service, which delivers each event to one
  peer. While that peer is down, an alert that landed only on it is hidden:
  its route reads `unknown`, never `healthy`, so no recovery is recorded, but
  no issue opens for it either. The Service sends Flux's next event for a
  failure that persists to the peer that is up, so the alert surfaces then.
- **Coroot** sends no notification (its webhook integration is off). Any open
  incident is `firing`, except for the `host-runtime` category, whose incidents
  were already muted. An unreadable incident list is `unknown`. The publisher
  reads one page of 20; Coroot lists open incidents first, so a page that is
  not full, or that reaches a resolved incident, holds them all. A full page of
  open, muted incidents is `unknown`, because more could follow.

**Finding out what it was.** An issue doesn't name the resource, because the
tracker is public. The check prints it to its Job log. Kubernetes deletes that
log within minutes for a check that runs often, but Coroot keeps a copy for two
days, also when the alert has already ended. Search it for the minutes before
the issue opened: `not synced` for `crossplane-sync-alerter`, and
`ALERT_STATE=firing` for most of the detectors, with the findings right before
it. Then write the cause in the issue, without private details, and close it
when the cause is gone. If many resources of one kind failed at once, look first
at the service they all belong to.

The platform reader fails soft: if it breaks, it writes `unknown` for every
platform route it did not read and lets the publisher run, so the mail route
and queued work are still published. It then leaves a marker slot
(`platform-sources-unread`) that the publisher refuses after publishing
everything else, so the Job still fails. The reader's raw source bodies stay
in a memory-backed scratch volume, capped at 4 MiB each by curl and reduced
before the next read (the arithmetic is in the CronJob).

**The publisher has its own dead-man switch.** It cannot report its own
failure, so `alert-publisher-heartbeat` in the `healthchecks` namespace
(`providers/hetzner/infrastructure/services/alert-publisher-heartbeat/`) runs
every 5 minutes and pings the `alert-publisher` Healthchecks check only while
the publisher's last successful run is under 25 minutes old. If the publisher
stops succeeding (a crash, a refused slot, a broken reader or a lost
credential), the pings stop and Healthchecks opens an issue in
`devantler-tech/platform` out-of-band, as for the
[cluster heartbeat](#dead-mans-switch-off-cluster-heartbeat). Its Role may `get`
only the publisher CronJob. The check and its ping URL come from the
`devantler-tech/healthchecks` tenant; until that tenant declares the check, the
Job finds no ping URL and pings nothing.

Routing is fixed: a destination is never chosen from alert text, and every
route lands in `devantler-tech/platform`, the only repository the token broker
lets the publisher write. Routing tenant Flux failures to the owning tenant
repository is a follow-up.

The project's agent API key (`coroot-api-key`) is **created automatically by the
operator** (generated in-cluster, no seed), so describing the project doesn't
break agent telemetry. This lives only in the hetzner overlay — the base Coroot
CR has no `projects`/webhook integration — and the publisher, Alertmanager and
the Flux alert are prod-only too, so local/CI stays quiet by design.

### Changed from the old stack

- **Custom PromQL platform alerts: partially re-instated.** The old
  `alerts/platform-critical.yaml` (Velero/CNPG backup, cert expiry,
  `FluxKustomizationNotReady`, autoscaler) had no 1:1 in Coroot's SLO/inspection
  model and was dropped. Node/pod/OOM/disk/crashloop health is covered by
  Coroot's auto-inspections. The **`FluxKustomizationNotReady`** check is now
  back — re-expressed the Flux-native way rather than as a Coroot rule: a
  notification-controller `Provider` + `Alert`
  (`providers/hetzner/infrastructure/flux-notifications/`) posts every
  reconciliation error to the in-cluster Alertmanager, which the publisher reads
  into the `flux-reconciliation` issue: event-driven, with no polling pod for
  the kubescape scan to flag. The four top-level
  Kustomizations (`bootstrap → infrastructure-controllers → infrastructure →
  apps`) wait on their children, so a failed controller / app / HelmRelease
  surfaces here as its parent going NotReady. Sustained CNPG continuous-WAL
  archival failure is covered by the degraded-cluster check below, and the
  nightly Velero backup result and each database's daily base backup by their
  own daily checks, also below. The remaining **cert-expiry** check is not a Flux
  resource, so it needs a scan-safe synthetic check of its own and is still TODO.
- **Degraded CNPG clusters alert on their own, not via the merge-queue gate.**
  A database losing a replica used to be reported only through the gate
  described above — as a *Flux* error naming a Kustomization, 20 minutes late,
  after `apps` had already timed out and evicted every PR from the merge queue.
  That happened twice in three weeks (coroot-db 2026-07-14, umami-db
  2026-08-05, the latter degraded for over five hours with no alert). Coroot's
  inspections cover crashloops, but the 07-14 case was a pod that stayed
  Running, never Ready, with zero restarts.
  `bases/infrastructure/controllers/coroot/cron-job-cnpg-degraded-alert.yaml` now
  checks every CNPG `Cluster` every 30 minutes and fails its Job, opening the
  `cnpg-degraded` issue, when its replicas or configured continuous WAL archiver have been
  degraded past a 15-minute grace. The archive branch also treats a missing
  `ContinuousArchiving` condition as `Unknown` after the Cluster creation grace;
  this catches a sidecar that never reports state. The check also
  reports any database instance that has used 60% of its disk. If Prometheus cannot
  answer, the check fails and opens the same issue although the databases may be
  healthy; the Job log tells the two apart. It is deliberately
  independent of any Flux health gate, so relaxing that gate cannot silently
  remove this coverage. When the Job log shows fewer ready instances than
  requested, follow the [CNPG replica recovery runbook](cnpg-replica-recovery.md).
  The archive branch was added after wedding-db remained
  3/3 Ready while Barman rejected WAL from a replacement system ID for roughly
  three days.
- **Flux reports unhealthy Crossplane Providers and CNPG Clusters (platform#6269).** kstatus has no
  readiness rule for a Crossplane `Provider`, so the `wait: true` gate above
  does not cover one: during #3454 every Provider was `Healthy=False` with no
  provider pod running while `infrastructure` stayed Ready.
  The production-only leaf Kustomization `infrastructure-operations` deploys
  the GitHub credential services and health-checks the broker, refreshers,
  Providers and CNPG Clusters by name. It requires `Healthy=True` for Providers
  and checks database replica readiness and continuous WAL archiving. The health
  check has a 15-minute timeout. A failure reaches the `flux-reconciliation`
  issue through the `platform-reconciliation` Alert. The Kustomization depends on
  `infrastructure-services`, and the deploy's `ksail workload reconcile` skips
  it (`ksail.devantler.tech/reconcile-exclude`), so it can report degradation
  during credential recovery. `scripts/validate-alert-coverage.sh` fails CI
  when a Provider or database in this repository is missing from the list. A
  database defined in a tenant's own repository is added to the list by hand.
- **The agents' snapshot storage fills up.** Substrate keeps the copy that every new Agent version starts from, and
  the state of every run, in `ate-system/rustfs-data-v2`. When it is full, no new version gets its copy, and a
  deployment that changes an Agent can't finish. That happened on 29 December 2026 without any warning (#9030).
  `bases/infrastructure/substrate/cron-job-snapshot-storage-space.yaml` reads its fill level every hour and fails at
  70%, or when it can't read it. The first failed run opens the `cronjob-failure` issue. When it fires:
  1. Read in the Job's log what fills it: starting copies of versions or states of runs per agent, their memory and their age.
     An agent that leaves large files or programs in its sandbox stores them with every run. States of runs older than
     `idleTtl` should not exist.
  2. Look at how long finished runs are kept: `idleTtl` in the kagent release.
  3. Give the volume more room last (`persistent-volume-claim-rustfs-v2.yaml`).
- **Velero maintenance OOMKills remain visible after a successful retry.**
  `bases/components/coroot-velero-maintenance-oom-alert/cron-job-velero-maintenance-oom-alert.yaml`
  checks retained repository-maintenance pod status every 30 minutes. It alerts
  on an `OOMKilled` termination from the previous two hours even when a later
  Job for the same repository succeeds and restores `BackupRepository` readiness.
  Its cross-namespace Role is limited to `list` on pods in `velero`.
- **A nightly Velero backup that is not `Completed` alerts.** The old
  Prometheus backup rule was not carried over, and from 24 November 2026 the
  nightly `daily-full` backup ended `PartiallyFailed` on all but one night
  without any alert; the one `Completed` backup was a week from expiring when
  it was noticed (#7335).
  `bases/components/coroot-velero-backup-result-alert/cron-job-velero-backup-result-alert.yaml`
  runs daily at 11:00 UTC, almost nine hours after the 02:17 schedule and past
  Velero's own limits for a backup (four hours for file-system volumes and
  four for the asynchronous data uploads). It alerts when the newest
  `velero-daily-full` backup is anything but `Completed` with no errors,
  including still running, and when that backup is 26 hours old or there is
  none, because the schedule did not run. The Job log names the newest good
  unexpired backup and when it expires: after that a rebuild has no full backup
  to restore.
  Its `velero-backup-result` issue stays firing until a daily run succeeds. Its
  cross-namespace Role is limited to `list` on `backups.velero.io` in `velero`.
  A run that cannot check also fails its Job, and the publisher treats the check
  as firing when it has not been scheduled for 27 hours.
- **A CloudNativePG database whose daily base backup did not complete alerts.**
  `cnpg-degraded-alert` sees only continuous WAL archiving, which stays healthy
  while base backups fail; the umami and coroot databases each have a failed
  base backup on record that nothing reported (#7925). The hosting data
  processing agreement promises a daily check that each backup completed.
  `bases/infrastructure/controllers/coroot/cron-job-cnpg-backup-alert.yaml`
  runs daily at 08:00 UTC, after the 03:00-03:45 base backups, and reads every
  CNPG `Cluster` that is backed up together with its `Backup` objects. A Cluster
  counts as backed up when it has the Barman Cloud plugin (with or without
  `isWALArchiver`), a Barman object store or a volume snapshot configured, a
  `ScheduledBackup`, or any `Backup`. A **hibernated** database
  (`cnpg.io/hibernation=on`) and a **replica** database without a
  `ScheduledBackup` of its own are not judged, so neither alerts for as long as
  it sits idle. It alerts when the
  newest completed backup is 26 hours old or older, when no backup has completed
  and the database is itself 26 hours old or older, and when the newest failed
  backup is newer than the newest completed one. A database younger than 26
  hours is left alone so that a new tenant is not reported before its first
  scheduled backup has had a day to run. No per-database configuration exists:
  a new `Cluster` is covered as soon as it is backed up in any of those ways. A
  finding fails its Job, and the `cnpg-backup` issue stays firing until a daily
  run succeeds. Its ClusterRole is limited to `list` on `clusters`, `backups` and
  `scheduledbackups` in `postgresql.cnpg.io`. A run that cannot check also fails
  its Job, and the publisher treats the check as firing when it has not been
  scheduled for 27 hours.
  **Tenant repositories must schedule their database base backups before 06:00
  UTC.** The check runs at 08:00 UTC and judges the newest backup then; a backup
  still running or not yet taken is not seen, so the previous day's result
  decides and a late schedule reads as a missed night. The test checks only the
  ScheduledBackups in this repository.
- **A CronJob that keeps failing alerts.** The detector finds every CronJob in the
  cluster and reports one whose newest finished run failed and that has not
  succeeded for an hour (#6269). A job that runs every few minutes must therefore
  fail several times in a row, while an hourly or daily one is reported on its
  first failure. The alert clears with the next success. Suspended CronJobs are
  left out, and so are those in `REPORTED_ELSEWHERE`: the detectors the publisher
  reads directly, and the publisher and the two heartbeats, which Healthchecks
  watches from outside the cluster. An alert about the publisher therefore never
  travels through the publisher.

  The CronJobs in its `WATCH` list have limits of their own and are also reported
  when they stop finishing. For any other CronJob only a failed run counts, so give
  each one an `activeDeadlineSeconds`: a run that hangs then fails. All CronJobs
  share the `cronjob-failure` issue, so read the Job log for the full list while it
  is open.
  The daily `umami/umami-retention` job, which deletes Umami visitor statistics older than 12
  months ([the job](../operations/umami.md#data-retention-visitor-statistics-older-than-12-months)),
  alerts on its first failed run and after 26 hours without a finished one.
  The daily `umami/umami-usage-report` job, which logs how often our own websites' pages are used
  ([the job](../operations/umami.md#which-pages-and-features-are-used)), alerts on its first failed
  run and after 26 hours without a finished one.
  `umami/umami-provision-tenants`, which rotates Umami's default admin password
  to the managed one, retries on its own 15-minute schedule, so one
  failed run is expected and absorbed, while the daily
  `kubescape/kubescape-hostdata-cleanup` alerts on its first failed run. The
  latter uses a 26-hour completion-age window so its daily cadence does not read
  as stale between healthy runs (#3739).
  `bases/components/coroot-cronjob-failure-alert/cron-job-cronjob-failure-alert.yaml`
  carries a per-target failure threshold and completion-age window, and also
  alerts when a watched CronJob no longer exists. Its
  ClusterRole grants `get` and `list` on CronJobs and `list` on Jobs, and nothing
  else. The hourly
  `private-mail/private-mail-drift-check` alerts on its first failed run, which is
  a drift or a check that could not run, and after two and a half hours without a
  finished run ([the check](../operations/email-secure-defaults.md#drift-check)).
  On a rebuild the detector's own runs fail until the mail app is applied (#6802).
  The 15-minute `customer-identity/customer-identity-setup`, which keeps customer
  sign-in configured in ZITADEL and renews the portal's and Crossplane's ZITADEL
  tokens, uses Umami's thresholds: one failed run is absorbed, two in a row or an
  hour without a finished run alert. A watched
  CronJob the detector cannot read is reported in the Job log with the HTTP code,
  next to the other watches' findings, and the run fails like any finding.
  The production voucher collector (`business-site/bookkeeper`) alerts when its schedule is
  suspended or it has gone 48 hours without a successful run. For a collector that has never
  succeeded, that window starts when the CronJob was created. The detector reads the CronJob
  status and reports through the existing `cronjob-failure` issue.
- **A workload that cannot download its image alerts.** The 15-minute
  `stranded-autoscaler-node-alerter` raises `ImagePullFailing` for a workload that has
  waited 15 minutes for an image (#8667), so it reaches the publisher within half an
  hour. The clock and the alert belong to the workload: a replaced pod keeps both, and
  each workload has one alert. The run after the image arrives no longer renews the
  alert, which then ends within 45 minutes. It opens the `platform-alert` issue; the
  Job log and the alert name the workload
  ([what to do](runbook.md#a-workload-cannot-download-its-image)).
- **A stranded volume attach alerts within about fifteen minutes.** On
  2026-07-01 one hcloud volume that stayed attached to a departed node took all
  prod delivery down for nine hours: the rescheduled `openbao-0` logged
  `FailedAttachVolume … volume is attached` 26,632 times, OpenBao stayed down,
  the `vault-config` Job timed out, `infrastructure` and `apps` went NotReady and
  every merge-group deploy was evicted — and nothing reported the strand itself
  (#2363). `bases/infrastructure/controllers/coroot/cron-job-stranded-volume-attach-alert.yaml`
  now reads the `FailedAttachVolume` / `FailedMount` events every 5 minutes and
  fails its Job, opening the `stranded-volume-attach` issue, when a pod has been
  failing to attach for more than 10 minutes, is still failing, and is still not
  Ready. The Job log names the pod, node, PVC, PV and the CSI message. It reads the symptom rather than the
  `VolumeAttachment`, because the strand lives in the cloud provider while the
  Kubernetes objects can look consistent; it is read-only, and force-detach
  stays a manual step (#2754).
- **kube-apiserver audit logs are searchable in Coroot again.** The
  previous alloy-audit → Loki pipeline was removed with the migration. The
  `audit-log-forwarder` (`bases/infrastructure/audit-log-forwarder/`,
  a control-plane-only OpenTelemetry Collector DaemonSet) re-introduces that
  capability against Coroot: it tails `/var/log/audit/kube/audit.log` and ships
  it to the Coroot OTLP logs endpoint as the `kube-apiserver-audit` application.
  It is the only collector of that file: the Coroot node agent skips
  `/var/log/audit/kube/` (#6143). Re-creating a forwarder pod sends the current
  audit log again, so those events can appear twice.
  Retention in Coroot follows the Coroot CR's `logsTTL` (3d in the base, 2d in
  prod); the on-node file backend (`talos/cluster/enable-audit-logging.yaml`,
  30-day rotation) remains the resilient primary for forensics beyond that
  window.

### Log privacy counts

The [log privacy CronJob](../../k8s/bases/infrastructure/controllers/coroot/cron-job-log-privacy-check.yaml)
ships suspended. It reads the previous complete six-hour UTC interval, with a
17-minute delay for ingestion. ClickHouse counts lines that resemble an email
address or a Danish CPR number. A line matching both patterns counts once. The
job reports application names and counts. An unavailable or empty answer fails
with an unknown result.

Before enabling observation, install the [aggregate view](../../k8s/bases/infrastructure/controllers/coroot/log-privacy-view.sql)
in the Coroot project database on each ClickHouse replica serving the job. The
view owner needs access to the three source columns it reads. Give the separate
job login only `SELECT` on `log_privacy_counts` and set its default database to
the project database. Supply the `coroot-log-privacy-reader` Secret with a
`netrc` entry for the configured ClickHouse service. Verify that this login can
query the view and is refused access to `otel_logs`.

Observe counts for a week and record any expected matches before wiring the
check into the alert publisher. Keep application counts in the cluster and use
a fixed message for any published alert.

## Kubescape runtime-detection alerts

The Kubescape node-agent's **runtime-detection** alerts (rule violations,
malware) are the one signal that does **not** fit the Coroot model, because the
node-agent can push them only to a Prometheus **Alertmanager**. It cannot write
to Coroot's Prometheus (a metrics store, not an Alertmanager). So a **single,
minimal Alertmanager** is reintroduced *scoped to Kubescape* — not a re-adoption
of the Prometheus stack. It now also holds the Flux and alerter CronJob alerts
(see [Alerting](#alerting--github-issues)). It lives in the `kubescape` namespace, prod-only
(`providers/hetzner/infrastructure/controllers/alertmanager/`), ~10m CPU / 32Mi
RAM, ephemeral (no PVC).

The node-agent fans each alert out to **both destinations** (wired in
`providers/hetzner/infrastructure/controllers/kubescape/patches/`):

| Destination | Path |
| --- | --- |
| **GitHub issue** | `nodeAgent.config.alertManagerExporterUrls` → both Alertmanager peers → the platform alert publisher's `kubescape-runtime` issue, with a fixed message. The rule, workload and process details stay in Alertmanager. |
| **Coroot** | `nodeAgent.config.stdoutExporter` (on by default) → Coroot's eBPF log capture surfaces the alert in the **Logs** view (Coroot CE has no inbound alert receiver). |

## Dead-man's-switch (off-cluster heartbeat)

In-cluster alerting cannot tell you the cluster is down — it's down too. A tiny
`cluster-heartbeat` CronJob (`healthchecks` namespace, every minute) covers
that. It lists the nodes and reports to an **external**
[Healthchecks](https://healthchecks.io) check, which opens an issue in
`devantler-tech/platform` through its GitHub integration, out-of-band:

| What the job sees | What it does | When the issue opens |
| --- | --- | --- |
| Every server is ready | Pings. That also proves a node, the scheduler, kubelet, the CNI, DNS, egress and the API server work | — |
| A server has not been ready for a minute, or a permanent server is gone | Reports a failure | At once |
| The nodes cannot be read, or the job cannot run | Nothing | When the check's timeout and grace have passed |

The issue's text is fixed and never names a server. While the check is down,
further failure reports open no new issue.

**Planned restarts.** Cordon the server first. A cordoned server, or one the
autoscaler is removing, may be not ready for 30 minutes before it is reported,
so a planned restart opens no issue. Nothing has to be switched back on. A
server younger than 10 minutes is still joining and is left out. The number of
permanent servers follows `ksail.prod.yaml`, and a test keeps the two equal.

Replacing or resizing a permanent server removes it from the node list, and so
does raising the number of permanent servers until the new one has joined. Each
reports a failure at once, so expect one issue per server and close them afterwards.

GitHub sends a phone notification for a mention, not for an issue in a watched
repository. The `mention-on-outside-alert.yaml` workflow therefore comments on
each issue Healthchecks opens and mentions the maintainer. It runs on GitHub's
own runners, so it works when the cluster does not.

Component health (Coroot, Prometheus, …) is deliberately not read here: it is
alerted on in-cluster through the platform alert publisher.

The check is declared in Git, not in the Healthchecks UI. The
[`devantler-tech/healthchecks`](https://github.com/devantler-tech/healthchecks)
tenant publishes it as a Crossplane `Check` with the GitHub integration as its
channel, and the platform applies that release
into the `healthchecks` namespace (`k8s/bases/infrastructure/tenants/healthchecks/`).
The provider creates the check and writes its ping URL to the Check's
connection Secret, `cluster-heartbeat-ping`, which the Job mounts read-only. The
ping URL is the check's credential: it is never in Git, never substituted into
a spec, and the read-only identities cannot read Secrets or Checks. Local
clusters do not deploy the tenant, so they never heartbeat.

To change the check, change the tenant's `Check` and release it. Never edit the
check in the Healthchecks UI: the provider puts the declared settings back.

A second check, `alert-publisher`, follows the same pattern for the platform
alert publisher: its ping URL arrives in the `alert-publisher-heartbeat-ping`
Secret, and `alert-publisher-heartbeat` pings it only while the publisher keeps
succeeding (see [Alerting → GitHub issues](#alerting--github-issues)).

### Customer services check

A third check, `customer-services`, looks at what customers use from the
outside. `customer-services-heartbeat`
(`providers/hetzner/infrastructure/services/customer-services-heartbeat/`)
loads the website, the portal's status page, the customers' sign-in page and the
accounts service on their public addresses, and pings only when all of them
answer. It has no access to the API server.

When Healthchecks opens an issue for `customer-services`:

1. Read the recent pod termination messages.

   ```bash
   kubectl -n healthchecks get pods -l app=customer-services-heartbeat \
     --sort-by=.metadata.creationTimestamp \
     -o jsonpath='{.items[*].status.containerStatuses[*].state.terminated.message}'
   ```

   `pinged` means every service answered and the report reached Healthchecks. `ping-failed` means the
   service checks passed but the report failed. `not-configured` means the check has no ping URL yet.
   For `service-check-failed`, use
   `kubectl -n healthchecks logs -l app=customer-services-heartbeat --prefix --tail=10` to see which part
   did not answer. Coroot keeps older runs.
2. No Job, or no log: the job itself has stopped. Look at the CronJob and its
   events first, then at the [cluster heartbeat](#dead-mans-switch-off-cluster-heartbeat).
3. All four parts named: suspect what they share, such as DNS, Cloudflare, the
   gateway or the network, before any single app.
4. The portal alone: open `https://portal.devantler.tech/statusz`. After
   `not ok:` it names the part that fails, with one word. A website older than
   business-site#2456 says only `not ok`. Then the word is in its log:
   `kubectl -n business-site logs -l app.kubernetes.io/name=business-site --tail=500 | grep 'portal: status:'`
   `database` means the portal's database did not answer in time. `order-mail`
   means an order email is waiting: look at the operator's order page and the
   mail server. `customer-mail` means the same for a paid invoice, an offer or an
   invitation: the operator's request list and the workspace page say which one.
   `ok` covers these emails only, not every email we send. No answer and no such
   line usually means that the request never reached the portal: look at its Pods
   and its route.
5. The sign-in page or the accounts service: both run in `customer-identity`.
   Look at their Pods and at the database they use.

Healthchecks closes nothing by itself. Close the issue when the cause is fixed
and the pings are back.

## Off-cluster backup

There is no remote-write or SaaS mirror. The persistent Coroot and Prometheus
volumes live in the `observability` namespace, which Velero's `daily-full`
schedule backs up to R2 every day (`includedNamespaces: ["*"]`, Kopia
fs-backup). Restore is the standard Velero flow in [runbook.md](./runbook.md).

ClickHouse's volumes, and its Keeper's, are not backed up: they hold only
logs, traces and profiles, of which Coroot keeps less than a day, and reading
them while ClickHouse merges failed on most nights. After a restore ClickHouse
starts empty and fills again as telemetry arrives. See
[velero-cnpg.md](./velero-cnpg.md) for the decision.

## Per-environment setup

No alert route needs a per-environment value. The publisher's GitHub access
comes from the existing token broker, and it reads Alertmanager and Coroot
inside the cluster.

The Slack incoming-webhook every route used until #4683 is retired: the Slack
subscription is gone and nothing reads `alertmanager_webhook_url`. It is removed
from both the local and the prod `bootstrap/secret.enc.yaml`, and no OpenBao path
in this repository references it.

The heartbeat needs no SOPS value: its ping URL comes from the Healthchecks
provider (see [Dead-man's-switch](#dead-mans-switch-off-cluster-heartbeat)).
The provider reads its Healthchecks API key from OpenBao at
`infrastructure/healthchecks/api`.

## On-call: inspect

- **Everything, including cost** — Coroot UI at `https://observability.${domain}`: the service map,
  per-app SLOs, metrics, logs (full-text over ClickHouse), traces, continuous
  profiling, infrastructure and per-app cost allocation, and the active
  inspections/incidents.

It is behind GitHub SSO (oauth2-proxy, `devantler` only).

## Resource footprint (prod, approximate)

| Component | Notes |
| ----------- | ------------------------------------------------------------ |
| Coroot app | small web app; 2 Gi state PVC |
| Prometheus | bundled TSDB, 14 d retention, 20 Gi PVC |
| ClickHouse | logs/traces/profiles store, 15 Gi PVC (+ 2 Gi keeper) |
| node-agent | eBPF DaemonSet (×node), `platform-critical` |
| cluster-agent / operator | lightweight controllers |

ClickHouse is a new stateful component versus the old stack; on the
memory-constrained Hetzner cluster keep retention modest (`logsTTL` /
`tracesTTL` / `profilesTTL` = 2 d in prod, 3 d in base) and watch node memory
after rollout. VPA right-sizes requests at runtime.

## Related

- [DR runbook](./runbook.md) — what to do when an alert fires, and restore
- [Velero + CNPG](./velero-cnpg.md) — the systems whose health is checked
- [restore-drill.md](./restore-drill.md) — CI validation of backups
- [HA primitives](../../README.md) — cluster environments and topology
