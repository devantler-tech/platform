# Production lane

How to diagnose merge-queue evictions, cancel a deploy safely, hold production, and retire stateful resources and Crossplane providers. [AGENTS.md](../AGENTS.md#maintenance) keeps a one-line version of each rule.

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
means no result arrived within the queue's check-response timeout. That timeout is 120 minutes and is managed in
`devantler-tech/.github` (`deploy/repository-rulesets/require-merge-queue-on-platform.yaml`). For a timeout,
look for what kept the run waiting, such as the `prod-deploy` concurrency lock or a runner queue, rather than a
deploy fault. The [delivery-lane decision](adr/delivery-lane-throughput.md) records how the queue spends its
time and what a runner queue does to it. `manual` means someone removed the PR from the queue, and `merged` is a
normal merge.

**Green checks with `mergeStateStatus: BLOCKED` do not identify the blocker.** Rule out unresolved
threads, approvals and other branch rules first. A missing current-head run of an effective required
workflow can produce the same state, and workflow job names do not identify the workflow.
Read the [merge-queue diagnostic runbook](operations/merge-queue-blocked.md) on demand;
it derives workflow paths and source identities from the live effective rules for `main`.
A missing or failed read is UNKNOWN, and enqueueing is a production-deploying write.

The [GitHub Actions concurrency API](https://docs.github.com/en/rest/actions/concurrency-groups)
reports the live `prod-deploy` lease.

```sh
repo=devantler-tech/platform
gh api -H 'X-GitHub-Api-Version: 2026-03-10' \
  "repos/$repo/actions/concurrency_groups/prod-deploy" \
  --jq '.group_members[] | {run_id, job_id, status}'
```

The group's `in_progress` member holds the slot. Use its run ID and job ID to check runner
assignment and environment approvals separately. If the member has only a run ID, list the run's jobs.

```sh
gh api "repos/$repo/actions/jobs/$holder_job_id" --jq '{status, runner_id, steps: (.steps | length)}'
gh api "repos/$repo/actions/runs/$holder_run_id/pending_deployments" --jq 'map(.environment.name)'
```

A lock holder can have a `queued` job with no runner and no executed steps. An empty approval list
at that point means there is no environment approval to request. For a specific waiting job, add
`?ahead_of_job=<job-id>` to the group query. Use `ahead_of_run` for a workflow-level lease. A failed
group read leaves the holder unknown.

**Safe cancellation:** once a merge-group `deploy-prod` job enters the shared deploy composite, it
may already have pushed the speculative ref to the mutable `latest` tag. Use only a normal workflow
cancellation; the `always()` heal job treats the cancelled deploy as unsuccessful and restores the
current tip of `main` after the production lock is released. Never force-cancel this workflow:
GitHub's force-cancel endpoint bypasses conditions such as `always()` and can strand the speculative
artifact. If a legacy/cancelled run did not execute `🩹 Heal Prod`, dispatch `CD` on `main` and
verify that deployment before treating the production lane as clean.
The heal stays idle for one failed deploy: when the queue preflight refused an evicted or replaced
entry and the shared composite never started, production was not touched and there is nothing to
restore. `deploy-prod`'s last step reports exactly that pair; any other outcome, including a missing
report or any re-run attempt, still heals: a re-run is refused because the PR has already left
the queue, while its first attempt may have deployed.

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
