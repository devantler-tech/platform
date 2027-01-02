# Production lane

How to choose the next change, diagnose merge-queue evictions, cancel a deploy safely, hold production, and retire stateful resources and Crossplane providers. [AGENTS.md](../AGENTS.md#maintenance) keeps a one-line version of each rule.

## Choosing and queueing the next change

Nobody keeps this queue. Any run that is about to queue a change follows these steps.

1. **Check that production is free and healthy.** [The switch #9008](https://github.com/devantler-tech/platform/issues/9008) is closed: while it is open, production is reserved and nothing is queued without its owner. The merge queue is empty or holds only changes that may go together (step 3), no deploy or heal is running, and the monorepo's `.claude/scripts/platform-live-health.sh` exits `0`.
2. **Leave the website its gap.** A release of `business-site` rolls out to the same cluster.
   If one is running or announced, wait until it is verified. Run `bash scripts/website-release-wait.sh`
   to check the current scheduled run and its wait signal. A running release can reserve its turn
   for up to 20 minutes from its start, including while its tests run. Failed tests or a commit that
   is already released clear that reservation. `WAIT` gives the website commit, workflow run and expiry.
   Give it the next free turn after live repairs. For `UNKNOWN`, verify running releases and existing
   announcements directly.

   After a stable tag appears, check its runtime publication even if the scheduler reports `CLEAR`.
   Look up the publication runs for the tag and its source commit.

   ```sh
   website_repo=devantler-tech/business-site
   website_tag=$(gh release view --repo "$website_repo" --json tagName --jq .tagName)
   website_source=$(gh api "repos/$website_repo/commits/$website_tag" --jq .sha)
   gh run list --repo "$website_repo" --workflow publish-runtime.yaml --event release \
     --branch "$website_tag" --commit "$website_source" --limit 5 \
     --json databaseId,status,conclusion
   ```

   Open the publication run or use its `databaseId` to read the `verify` job.

   ```sh
   publication_run=123456789 # Replace with the matching databaseId.
   gh api --paginate "repos/$website_repo/actions/runs/$publication_run/jobs" \
     --jq '.jobs[] | select(.name == "verify") | {status, conclusion}'
   ```

   Wait while runtime verification is pending. A successful `verify` job confirms the signed
   runtime publication. If it fails, inspect the publication before treating the rollout as verified.
   Before starting a website release, wait until this queue is empty and no deploy or heal is running.
3. **Queue one change at a time if it restarts a program, changes a database or touches the servers.** Changes that do none of these and don't affect each other may be queued together. For changes to the same workflow or Go package, first run that package's tests on the combined tree: a clean merge does not prove that they work together.
4. **Give a change that cannot be undone its own deploy, and follow it until it is live.** Examples are growing a disk, a storage or database upgrade and removing a provider.
5. **Take the first ready change, at any hour.** Repairs go first, then changes that must be live before a fixed date, then alerting, backup and recovery, then everything else. If the next one is not ready, the first ready one behind it goes. Nobody holds a place.
6. **Check production after each deploy, before queueing the next change.** All servers are ready, Flux is ready, every database has all its copies, and no pod waits for an image or for memory. If one of these fails, queue nothing except the repair.

Three more rules hold for every change that deploys:

- **Work goes on during the nightly backup.** Its start is `schedules.daily-full.schedule` in
  `k8s/bases/infrastructure/controllers/velero/helm-release.yaml` (UTC). It copies each volume by itself,
  most of them in less than half a minute and the largest in about seven minutes. A pod that restarts in just that
  moment costs only its own volume's copy for that night. So queue changes as at any other hour. Two kinds wait until
  the newest `velero-daily-full-*` backup is `Completed`: a change to stored data that cannot be undone (step 4),
  because that backup is its way back, and a change that restarts Velero, because that ends the whole backup.
  If you cannot read Backup objects directly, dispatch
  [Verify Nightly Backup Read Only](../.github/workflows/verify-nightly-backup.yaml) from `main` with confirmation
  `observe-runtime-health`. Its success verifies that the latest scheduled backup is complete.
  After a deploy during the backup, read its result too. If a volume's copy failed, find out why the same day, as for
  [the alert](dr/alerting.md).
- **Before raising Velero's restore memory limit, verify its autoscaler mode.** Dispatch
  [Verify Velero VPA Mode](../.github/workflows/verify-velero-vpa.yaml) from `main` with confirmation
  `observe-runtime-health`. Proceed after `velero_vpa_mode=REQUESTS_ONLY` confirms the mode on the VPA
  owned by the current Velero deployment.
- **Before a change that adds or grows a volume, check that Longhorn can reserve it.** Free disk space is not enough:
  Longhorn also limits how much all volumes together may reserve. On each server that takes a copy,
  `storageScheduled` plus the new size must stay below
  `(storageMaximum - storageReserved) x storage-over-provisioning-percentage / 100`. Without that room the change
  deploys, but its volume never attaches and its pod stays `Pending`.
- **Do not lower a database's `instances` while one of its copies is not ready.** The operator can remove a healthy
  copy and keep the broken one. Make the broken copy start first.

When changes are stacked, queue only the last one if it contains the others, and close those once it has merged.

**A change waits for a condition, not for a day.** Write the condition in the hold, for example "after #8626 is live" or "after the launch".

A change that must wait keeps the `blocked` label and one note that names the open issue it waits for, as the [merge policy](https://github.com/devantler-tech/monorepo/blob/main/.claude/guides/merge-policy.md) describes. Only a date that somebody else sets, such as a customer, a provider or the law, is a real date; use a `Wait for:` issue for it.

A finished change without a hold may be queued by any agent at any hour.

## Measuring queue timing

Read completed merge-group CI jobs over a UTC window that covers the backlog you want to examine.

```bash
./scripts/production-queue-timing.sh 2026-12-21T06:00:00Z 2026-12-21T08:00:00Z
```

The report shows the median and 90th percentile for successful deployment and final-check runner waits,
successful deployment duration, and the gap from one successful deployment ending to the next starting.
Runner wait uses the job timestamps from GitHub Actions. A gap can also contain time spent on a failed
deployment, recovery, or an empty queue. The report counts unsuccessful deployment jobs separately.

The command exits `0` when the observed 90th percentile deployment gap is under five minutes, `1` when
it meets or exceeds five minutes, and `2` when evidence is unavailable or there are too few timings.
The window selects runs by creation time, includes retries and excludes the ending timestamp. If GitHub
cannot return the full window, use a smaller one. The command only reads Actions metadata.

## When a change leaves the queue or a deploy fails

**Merge queue — `main` IS gated by a GitHub merge queue** (`Require merge queue` ruleset). Use the monorepo
[merge policy's author-specific commands and queue
rules](https://github.com/devantler-tech/monorepo/blob/main/.claude/guides/merge-policy.md); the queue does not
widen permission to use `--auto`. The queue sets the strategy, so omit `--squash` and retain the repository and
exact-head pins. Confirm queue membership with `isInMergeQueue` or `mergeQueueEntry`: `autoMergeRequest` can
stay `null` while a PR is queued. A queued PR runs the **`merge_group`** event of `ci.yaml`, whose `deploy-prod`
job **deploys to the real prod cluster** — so a `merge_group` failure **evicts the PR from the
queue**. **Root-cause a stall/kick-out before re-queuing** (per the monorepo contract *Merge policy →
Merge-queue repos*): a PR that "was queued" but didn't merge has usually failed its `merge_group` run — pull
it (`gh run list --repo devantler-tech/platform --event merge_group --json headBranch,conclusion` → `pr-<n>`
→ `gh run view --repo devantler-tech/platform --log-failed`) and diagnose. The `deploy-prod` step's inline
tenant provisioning can still expose a real platform fault during the gating verify; when that happens,
re-queuing just re-hits it — advance the root-cause fix rather than looping the PR. Only a genuine one-off
transient (runner OOM, network) warrants a clean re-queue.

**Tell a timeout eviction from a failed-check eviction before diagnosing the run.** They look the same on the PR, and a timeout can follow a `merge_group` run that later ends `success`. The PR timeline records which one it was:

```sh
gh api graphql -f query='{repository(owner:"devantler-tech",name:"platform"){pullRequest(number:<n>){timelineItems(itemTypes:[REMOVED_FROM_MERGE_QUEUE_EVENT],last:10){nodes{... on RemovedFromMergeQueueEvent{createdAt reason}}}}}}'
```

`failed_checks` means a required check failed, so diagnose the `merge_group` run as above. `checks_timed_out`
means no result arrived within the queue's check-response timeout. The [Platform merge-queue ruleset]
sets the timeout in minutes with `checkResponseTimeoutMinutes`. For a timeout,
look for what kept the run waiting, such as the `prod-deploy` concurrency lock or a runner queue, rather than a
deploy fault. The [delivery-lane decision](adr/delivery-lane-throughput.md) records how the queue spends its
time and what a runner queue does to it. `manual` means someone removed the PR from the queue, and `merged` is a
normal merge.

[Platform merge-queue ruleset]: https://github.com/devantler-tech/.github/blob/main/deploy/repository-rulesets/require-merge-queue-on-platform.yaml

**Green checks with `mergeStateStatus: BLOCKED` do not identify the blocker.** Rule out unresolved
threads, approvals and other branch rules first. A missing current-head run of an effective required
workflow can produce the same state, and workflow job names do not identify the workflow.
Read the [merge-queue diagnostic runbook](operations/merge-queue-blocked.md) on demand;
it derives workflow paths and source identities from the live effective rules for `main`.
A missing or failed read is UNKNOWN, and enqueueing is a production-deploying write.

**Safe cancellation:** once a merge-group `deploy-prod` job enters the shared deploy composite, it
may already have pushed the speculative ref to the mutable `latest` tag. Use only a normal workflow
cancellation; the `always()` heal job treats the cancelled deploy as unsuccessful and restores the
current tip of `main` after the production lock is released. Never force-cancel this workflow.
GitHub's force-cancel endpoint bypasses conditions such as `always()` and can strand the speculative
artifact. If a legacy/cancelled run did not execute `🩹 Heal Prod`, dispatch `CD` on `main` and
verify that deployment before treating the production lane as clean.

**Some runs are never cancelled:** a running heal, and a deploy that changes storage or a database. Let it finish, then
repair forward.

**Leaving the queue does not stop a deploy that has passed its last queue check.** A run whose pull
request leaves the queue earlier ends by itself: at the next read of its turn wait, or at the check
`deploy-prod` makes under the lock before it deploys. After that check it finishes its deploy and
keeps the lock, so the next change waits for it. The wait for Flux is usually the longest step, and
`connection.timeout` in `ksail.prod.yaml` limits each attempt. When a deploy looks stuck, read which
step of `deploy-prod` is running before you call it a stale turn. After a deploy that failed or was cancelled,
the heal queues for the same lock, behind any deploy already waiting. After one that succeeded, it first
waits until the merge queue is empty. It refuses if `main` moves after it checked `main` out. If
production still runs an artifact that `main` does not contain, the hourly
`restore-stranded-prod.yaml` starts `CD` on `main` once the queue is empty. Production is restored
when that `CD` run has finished, not when it was started.

On a first attempt, the heal stays idle when the deploy reports that the queue preflight refused
the entry before the shared composite started. For a cancelled first attempt, a separate read-only
job can prove the same by finding the exact deployment in GitHub's complete job list for that run
and attempt. The record must show a cancelled job with no steps and consistent evidence that
neither a runner nor a runner group was assigned. The read uses no production lock. Missing or
conflicting evidence leaves recovery eligible. A rerun also stays
eligible because its first attempt may have changed production.

The heal also stops, without touching production, when the change that is first in the queue has already
deployed but not merged yet. That change replaced the failed artifact, and its own run restores `main`
if it leaves the queue. The heal stops as well when GitHub gives no complete answer about the queue.
The job then fails with **Heal not needed** or **Heal stopped**. After **Heal stopped**, the hourly
`restore-stranded-prod.yaml` restores `main` once the queue is empty. To restore it sooner, first check that
the merge queue is empty, then dispatch `CD` on `main`.

**A deploy does not start during server maintenance.** It stops before its first change while a permanent
server is not ready, closed for new programs or missing, and no heal starts (#8689). Finish the maintenance and
queue the change again. A heal still restores the manifests of `main` but leaves out the cluster update. See
[deploys during server maintenance](deploys-during-server-maintenance.md) for the one reviewed exception.

**Never hold production with an approval on the `prod` environment.** Every production job takes the
`prod-deploy` lock before it waits for approval, so one unapproved job wedges the whole lane: stale
merge-group runs cannot reach the step that refuses them, a rejected deploy starts a heal that waits
too, and queued runs cannot be cancelled (#6433). Hold production with the fail-fast rule in
[the recovery runbook](operations/production-recovery.md#hold-production-without-wedging-the-deploy-lane)
instead.

**Persistence retirement is always two-stage.** A merge-group artifact is speculative, but
Kubernetes PVC deletion is irreversible once `deletionTimestamp` is set: queue eviction and the
heal job cannot un-delete it. The production persistence-safety component therefore disables Flux
pruning on every PVC, HelmRelease, and Namespace. Platform and generated tenant Flux layers set
`spec.force: false`; only individual Jobs that need recreation carry `force: enabled`.
`force: disabled` on a resource cannot override a forcing layer. The replacement-safety guard
checks layer defaults, both tenant template branches, and rendered patches before publication.
HelmRelease protection prevents chart uninstall from deleting chart-owned claims; Namespace
protection prevents cascading deletion from bypassing a claim's own annotation. To retire any of
these objects, first merge and deploy that protection in its own revision; only a later PR may
remove the manifest. After the second PR lands and no workload depends on the orphan, delete it
explicitly. The `observability/prune-protected-orphan-alert` CronJob is the proof that this last
step is done: it lists every prune-protected PVC, HelmRelease, Namespace and CloudNativePG Cluster
that is missing from its Kustomization's inventory, logs it while it is younger than seven days and
fails its Job after that, which the platform alert publisher turns into a GitHub issue. Run it on
demand with `kubectl -n observability create job --from=cronjob/prune-protected-orphan-alert
"prune-protected-orphan-check-$(date +%s)"`; step 3 is complete when that Job **Succeeded** and its
log does not name the object (a failed Job either found an old orphan or could not judge, and its
log says which; an object still Terminating is not listed). The heal's orphan check includes older
objects written by Flux during the speculative deployment and trusts an inventory only after its
Kustomization and Source report Ready for their current generations at the same revision. Active
reconciles, Unknown readiness and attempts at another source revision must settle even when the
existing inventory contains only older objects. When a
protected object is instead handed to another controller on purpose, annotate it
`platform.devantler.tech/prune-orphan: adopted` in
the PR that protects it, so the check does not report it; an owner reference alone is not that handoff.
`scripts/tests/test-pvc-prune-safety.sh` checks every production reconciliation root,
rejects an unprotected current or base resource, and compares a deploy candidate with the actual
live Flux-owned objects before the mutable production artifact moves. Do not collapse the two
revisions or use Flux force replacement for a PVC migration.

**A new Crossplane provider deploys alone.** Merge a new `Provider` in its own revision. Add
objects of its kinds, its ProviderConfig included, only in a later PR, and queue that PR only after
the first has deployed. If one merge group adds both and its deploy fails, the heal restores
`main`, which uninstalls the provider while its objects exist. Removing the provider deletes its
CRDs, which marks every object of those kinds for deletion, and only the provider removes their
finalizers. A reinstalled provider does not: it starts no controller for a CRD that is being
deleted. The objects and the CRDs then stay until someone removes the finalizers by hand, and no
object of those kinds can be created (#7332). In separate revisions a failed deploy leaves nothing
behind: a provider removed alone has no objects, and objects removed alone are released by the
provider that is still running.

**Retained controller-created claims are not Flux manifest retirement.** Flux
never owns the claims a controller creates, such as CloudNativePG instance
claims, so removing a manifest leaves them in place, and a `Retain` volume and
its storage-backend volume outlive the claim. Retiring that data is an explicit,
reviewed deletion of the owning resource, its claims, their volumes and the
backend volumes. A one-off `Retire Unused App Leftovers` workflow did this for
the retired Backstage database on the maintainer's decision of 26 October 2026
(#4266), together with the Crossview and Headlamp leftovers (#2496), and was
removed once its run proved nothing remained (#5391). No required opt-out is
removed from a managed manifest or an existing protected object.

This is the rule in force today, and it is being replaced.
[`docs/adr/storage-retention.md`](adr/storage-retention.md) records the decision
to keep data at the storage layer (`Retain` on every StorageClass and PersistentVolume) and to
remove every prune opt-out, and the order that happens in. Until the step that removes the opt-outs
(#4444) has merged and deployed, everything above still applies unchanged, including the protection
on new stateful resources.
