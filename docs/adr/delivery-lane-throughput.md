# ADR: Keep one production proof per production change, and stop the delivery lane waiting

- **Status:** Accepted on 2026-11-13. Decision step 2 is in progress under
  [#5077](https://github.com/devantler-tech/platform/issues/5077) and the first part of step 5 under
  [#6205](https://github.com/devantler-tech/platform/issues/6205); nothing here is deployed yet.
- **Decision:** Every change that alters a production input is still deployed to production and
  verified, alone and in queue order, before it merges. A change that alters no production input no
  longer takes the production lane. The organisation's pull-request checks are trimmed where that
  costs no proof, so the lane's jobs find a free runner.
- **Tracks:** [#6203](https://github.com/devantler-tech/platform/issues/6203).

## Context

### How a change reaches `main`

`main` is gated by a merge queue. Its ruleset is managed in `devantler-tech/.github`
(`deploy/repository-rulesets/require-merge-queue-on-platform.yaml`) and read back live on
2026-11-13:

| Setting | Value |
| --- | --- |
| Merge method | Squash |
| Only merge non-failing pull requests | On: every queued change must pass its own checks |
| Build concurrency | 2 |
| Group size | 1 minimum, 1 maximum |
| Wait for the minimum group size | 5 minutes (never reached with a minimum of 1) |
| Status check timeout | 120 minutes |

A queued change runs the `merge_group` event of `ci.yaml`: about 23 jobs. When the change matches
the `k8s` path filter the run also deploys the candidate to production, before it merges. A change
that touches no production input takes the same steps and skips only the publishing in step 3:

1. Validation jobs run in parallel.
2. `Wait for the production deployment turn` holds the candidate until every change ahead of it is
   on `main`.
3. `Deploy to Prod` publishes and reconciles the candidate, then runs the Talos update and the
   production checks. One deploy runs at a time, under the `prod-deploy` lock.
4. `CI - Required Checks` reports the result, and the queue merges the change.

A failed deploy evicts the change, and `Heal Prod` redeploys `main` under the same lock. Since
2026-11-11 the second queued change validates while the first deploys: the queue builds two
changes at once ([.github#893](https://github.com/devantler-tech/.github/pull/893)), and
[#6036](https://github.com/devantler-tech/platform/pull/6036) keeps their deploys in queue order.

### What was measured

All 930 `merge_group` runs of `ci.yaml` created from 2026-10-17 to 2026-11-13, the 800 pull
requests behind them, and every workflow job in nine organisation repositories from 2026-11-12
00:00 UTC to 2026-11-13 11:00 UTC. Job start and end times come from GitHub's own check-run
records. A job's wait is its start time minus the end of the last job it depends on. For a job
that takes the `prod-deploy` lock, that wait is split into the time another job held the lock and
the time after it.

### Where a queued change spends its time

Successful runs that deployed (633 over the 27 days):

| Stage | Median | 90th percentile |
| --- | ---: | ---: |
| Run created → validation finished | 10.8 min | 21.8 min |
| Deploy job | 14.6 min | 19.4 min |
| Run created → required check reported | 28.0 min | 45.7 min |

Runs that did not deploy (162) reported in 11.3 minutes at the median. Eight in ten merges deploy.

How fast the queue moves while it is backlogged, measured from one merge to the next:

| Period | Median time per merge | What changed |
| --- | ---: | --- |
| 2026-10-17 to 2026-11-02 | 27.2 min | Validation and deploy ran one after the other |
| 2026-11-12 | 13.5 min | Validation overlaps the deploy ahead (since 2026-11-11) |
| 2026-11-13 | 38.8 min | Jobs waited for runners |

Time from queueing to merging followed: 25 minutes at the median on 2026-11-12 across 45 merges,
and 286 minutes on 2026-11-13 across the 17 merges up to 10:40 UTC.

### The binding constraint is runners, not the queue

Between two production deploys three jobs each need a fresh runner, one after the other:

1. The required check of the change that just deployed. It holds no lock and needs no approval, so
   its wait is runner time only.
2. `Observe Production Convergence` in `validate-main.yaml`. It starts on every push to `main`,
   takes the `prod-deploy` lock and keeps it while it waits for a runner. Its work takes 0.6
   minutes.
3. The deploy job of the next change. It waits for that lock, and then for a runner of its own.

| | 2026-11-12 | 2026-11-13 |
| --- | ---: | ---: |
| Required check, wait for a runner | 0.1 min | 8.1 min |
| Observer, wait for a runner while holding the lock | 0.1 min | 10.6 min |
| Next deploy job, total wait | 0.1 min | 13.7 min |
| of which while another job held the lock | 0 min | 9.2 min |
| of which with the lock free, waiting for its own runner | 0.1 min | 6.7 min |
| Deploys queued behind the observer | 17 of 38 | 13 of 14 |
| Deploys queued behind another lock holder | 1 of 38 | 2 of 14 |
| Hand-off: one deploy ending to the next starting | 1.6 min | 29.5 min |
| Cycle: one deploy ending to the next ending | 13.7 min | 39.8 min |

Every figure is a median, so the two parts of the deploy wait do not add up to its total. The
last two rows are medians over consecutive deploys where the next change had already finished
validating when the deploy ahead of it ended: 11 such pairs on 2026-11-12 and 7 on 2026-11-13. In
those 7, the next deploy spent 10.1 minutes behind the lock. The `prod`
environment has a branch rule only, with no reviewers and no wait timer, so no part of these waits
is an approval.

The deploy itself did not change: 12.6 minutes at the median on 2026-11-13. In one run of 118
minutes, jobs on the critical path waited 68 minutes before they started, and the deploy took 14.

The organisation's plan allows 60 standard hosted jobs at once. From 2026-11-12 17:00 UTC to
2026-11-13 10:40 UTC the organisation averaged 57.7 running jobs and ran 55 or more for three
quarters of that time. Job time by repository over those 17.7 hours:

| Repository | Share of job time | Largest part |
| --- | ---: | --- |
| `ksail` | 54% | System tests on pull requests: 246 runner hours, 23% of all capacity |
| `platform` | 32% | Pull-request CI: 195 runner hours. Queue runs: 52 |
| Seven others | 14% | |

Two smaller facts from all 35 hours of job records (from 2026-11-12 00:00 UTC), and one from
history:

- About 20% of pull-request runner time in `ksail` and `platform` went to runs that the next push
  cancelled.
- Every `platform` pull request ran the shared Go validation twice, once as the organisation's
  required workflow and once inside `ci.yaml`: about 39 runner hours in 35 hours.
- The same starvation was recorded on 2026-10-05 and 2026-10-06
  ([ksail#7579](https://github.com/devantler-tech/ksail/issues/7579),
  [.github#475](https://github.com/devantler-tech/.github/issues/475)) and is why the queue's
  status check timeout was raised to 120 minutes.

### Four in ten deploys come from a change that touches no manifest

Of the 633 deploys, 244 came from a change that touched no manifest, Talos or cluster
configuration file. That is judged by the pull request's file list; the published artifacts were
not compared. They came from 243 pull requests:

| What the pull request touched | Pull requests |
| --- | ---: |
| Only tests, documentation or fixtures | 38 |
| Only scripts the deploy never references | 71 |
| The CI or CD workflow file, plus such scripts | 75 |
| Go module files or shared Go packages | 33 |
| A file the deploy action references directly | 26 |

They deployed because one path filter, `k8s`, selects both the validation jobs and the production
deploy, and that filter deliberately lists tests and their fixtures so a change to a test runs the
test. Such a deploy still takes 13.7 minutes at the median, against 15.4 for a change to the
manifests: Flux reconciles to a new revision with the same content, and the Talos update, the
credential bridge and the production checks all run. A static trace from the deploy action reaches
56 of about 450 files under `scripts/` that are not tests or test data.

The arithmetic on a starved day: at 39.8 minutes per cycle the lane handles 36 deploys a day.
The busiest measured days brought 45 to 56 merges, and eight in ten merges deploy: 36 to 45
deploys. On such a day the queue does not drain.

| What stops deploying | Share of deploying pull requests | Deploys on a busy day |
| --- | ---: | ---: |
| Nothing (today) | 0% | 36 to 45 |
| The first list in [#5077](https://github.com/devantler-tech/platform/issues/5077), replayed over 629 pull requests | 12% (74) | 32 to 40 |
| At most: every pull request that touched no manifest and left the deploy action's own files alone | about 34% (217) | 24 to 30 at best |

The 633 deploys came from 631 pull requests, and the replay could match 629 of them to a merged
commit. The first list keeps every workflow file and the Go module files as production inputs, so
on its own it does not let a starved lane keep up with the busiest days. The last row is an upper
bound: the 243 pull requests that touched no manifest, less the 26 that touched a file the deploy
action references directly. It still counts the 75 changes to a workflow file and the 33 to Go
module files or shared Go packages, and some of those do change what a deploy does, so the real
figure is lower. Reaching it needs the later narrowing steps.

Removing the observer's lock from the hand-off is the other half. Without the 10.1 minutes the
next deploy spent behind the lock, the cycle on 2026-11-13 is 29.7 minutes: about 48 deploys a
day.

### Half of the evictions were not the change's fault

Of 984 queue entries, 98 ended in an eviction by a failed or timed-out check. In 49 of those
evictions, across 37 pull requests, the same commit later merged unchanged. Of 66 failed deploys,
the recovery deploy of `main` also failed in 35. Failed deploys and recoveries held the production
lock for 36 of 198 hours, 18%.
[#4979](https://github.com/devantler-tech/platform/issues/4979) owns this.

## Decision

1. **The proof stays as it is.** One production deploy per production-changing change, in queue
   order, group size 1, every queued change passing its own checks, and a recovery deploy after any
   failure. No change merges with less proof than today for the risk it carries.
2. **A change that alters no production input does not deploy**
   ([#5077](https://github.com/devantler-tech/platform/issues/5077)). The production inputs are
   declared in one list. A deploy runs from a working tree that contains only that list, so a file
   outside it cannot influence the deploy. A script or file the deploy runs but the list misses
   fails the deploy. A step that only scans a directory, or that skips its work when a file is
   absent, would do less without failing, so each step is audited for both when the list is
   introduced. The merge-queue, recovery, manual and rebuild deploys all run from it. Otherwise a file outside
   the list could still reach production through one of them, without the proof its own change
   would have carried. A recovery runs `main`'s copy
   of the list, so a script it needs must be on that list before a recovery step starts to call it. A queued change that matches the `k8s` filter deploys when anything on the list differs from
   its base, and also whenever the comparison cannot be made. A listed file the filter does not
   match still deploys with the next change that does, as it did before. The deploy
   job of a change that does not deploy still runs: it waits behind every validator and takes the
   production lock, so nothing merges during a deploy or a recovery, and skips only publishing. Every workflow
   file and the Go module files stay on the list at first. The post-merge observer
   (`scripts/resolve-prod-convergence`) judges each merged change by the same rule. By the filter
   alone it would read production as behind after every change that did not deploy and redeploy
   `main`, and the saving would be gone.
3. **Pull-request checks do less runner work where that costs no proof**: run the Go validation
   once ([#6204](https://github.com/devantler-tech/platform/issues/6204)), push a change once per
   round ([monorepo#5009](https://github.com/devantler-tech/monorepo/issues/5009)), and reduce the
   work per pull request in the two repositories that fill the allowance ([ksail#7579](https://github.com/devantler-tech/ksail/issues/7579),
   [.github#475](https://github.com/devantler-tech/.github/issues/475)).
4. **The lane is measured** ([#6206](https://github.com/devantler-tech/platform/issues/6206)), with
   two targets: under 45 minutes at the median from queueing to merging on a day with up to 60
   merges (the busiest measured day had 56), and under 5 minutes at the 90th percentile for the
   hand-off from one deploy ending to the next starting.
5. **The wait between two deploys is shortened**
   ([#6205](https://github.com/devantler-tech/platform/issues/6205)). First the observer stops
   holding the production lock while a deploy is waiting. It still takes the lock before it reads
   production, so its decision stays in line with every deploy and recovery; only its wait for an
   empty queue moves outside the lock, and no merge proof changes. The deploy and required-check
   jobs are changed only after step 2, because they are the most
   carefully guarded part of the workflow.

## Alternatives considered

- **One deploy for several queued changes.** GitHub's queue runs one CI run per queued change, each
  on its own commit, whatever the group size. Sharing one deploy means a run must wait for, and
  trust, another run's result, and a failed deploy no longer says which change broke production.
  Of 984 queue entries, 98 ended in an eviction by a failed or timed-out check, and every failure
  of a shared deploy would evict or re-test each change in its group. Revisit if, after step 2,
  the lane report ([#6206](https://github.com/devantler-tech/platform/issues/6206)) shows a deploy
  or recovery holding the production lock for more than 70% of a week.
- **Building more queued changes at once.** On 2026-11-13, 9 of 14 deploys had finished
  validating before their turn came; the other 5 were late by 5.4 minutes at the median. (The 7
  pairs counted earlier are fewer: they count only changes that had finished validating when the
  deploy ahead ended, not when their turn came.) A third
  candidate would remove that wait. It would also add about 23 jobs to a full pool, and a candidate
  that starts earlier waits longer for its turn, against that job's 90-minute limit. Revisit after
  step 2: a change that does not deploy takes a build slot without taking the lane.
- **Proving a change on a separate cluster.** There is no production-like cluster, and the local
  cluster is a manual test-bed by design. A deploy there is weaker proof than today's.
- **Capping how many runners `ksail` system tests may take.** Replaying the measured window with a
  cap of 16 jobs leaves the organisation at 55 or more running jobs for 62% of the time, against
  75% without it, and holds back up to 3.4 system-test runs of `ksail` work. A cap of 12 gives 53%,
  with a `ksail` backlog that grows through the window. The relief is small and the wait moves to
  `ksail`'s pull requests, so a cap is not part of this decision; it stays an option under
  [ksail#7579](https://github.com/devantler-tech/ksail/issues/7579).
- **Self-hosted runners for the deploy.** The organisation pool is prepared but inactive and allows
  one job at a time ([arc-runners.md](../operations/arc-runners.md)). A deploy that restarts
  cluster nodes should not run on that cluster. The required check runs no repository code and
  needs no secrets, so it is the first candidate once the pool is active
  ([#6205](https://github.com/devantler-tech/platform/issues/6205)).
- **A larger runner allowance.** GitHub's documented limits are 60 concurrent standard jobs on the
  current plan and 500 on the next, and larger runners have a separate pool. Either would remove
  the constraint this record works around. Both are purchases, which the maintainer decides; this
  record makes no purchase and does not depend on one.
- **Making the deploy itself faster.** One sampled deploy of unchanged manifests took 10.7
  minutes: about two in the Flux reconcile, two in the Talos update, one and a half in the
  credential bridge and under a minute each in the API stability wait, the gateway check and the
  Coroot check. Those are about 8.5 minutes; the rest is about thirty short steps. A real change
  needs all of them. For a change with nothing to deploy, the fix is not to deploy.

## Consequences

- Production runs the revision of the last change that deployed. After a change that does not
  deploy, that revision is older than the tip of `main` while the content is the same. This is
  already true for the two in ten merges that do not match the `k8s` filter. The convergence report
  has to read that state as converged, which is why it judges by the same list (decision 2).
- A change that adds a new file for the deploy to read must add it to the list. When the deploy
  runs or opens that file, a missing entry fails the change's own queue run. That is the intended
  failure: it lands on the change that introduced the dependency.
- A deploy from the list no longer sees the whole repository. A deploy step that scans a directory
  outside the list, or skips its work when a file is absent, would silently do less and fail
  nothing, so each step is audited for both when the list is introduced.
- A change that does not deploy still occupies one of the two build slots. If that leaves the lane
  idle while the next production change validates, raise build concurrency then, with numbers.
- Runner starvation remains possible. Steps 2 and 3 make the lane keep up through it and make it
  rarer; they do not reserve runners for production.

## Method

- Runs: `GET /repos/devantler-tech/platform/actions/workflows/ci.yaml/runs?event=merge_group`, in
  windows of at most 1,000 results.
- Jobs: GraphQL `checkRuns` on each run's check suite. `startedAt` equals the REST job's
  `started_at`, the moment a runner picked the job up.
- Time in queue: the last `AddedToMergeQueueEvent` before `mergedAt`, to `mergedAt`.
- Backlogged: the next pull request was already queued when the previous one merged.
- Hand-off and cycle: consecutive successful deploys where the next change had finished validating
  before the previous deploy ended.
- Step timings inside a deploy: one job log (run 43387049195), not a population.
- Lock time: the part of a deploy job's wait during which another job held `prod-deploy`, taken
  over the union of every such job's interval. 66 jobs across the workflows take this lock. The
  observer holds it from the creation of its push run until its job completes. Any other holder
  is counted from the moment its job started, because its own time in the queue is not in these
  records; for the three deploy waits that overlapped one (a recovery deploy and two short
  dispatched reads), the lock-free part is therefore an upper bound. Counting them moved neither
  median.
- False eviction: the pull request merged later, and neither its last commit nor a force-push is
  newer than the eviction. The event's `beforeCommit` is not the pull request's head and must not
  be used for this.
- Unchanged manifests: the pull request's file list has nothing under `k8s/` (outside the local
  cluster's overlays), `talos/`, `ksail.prod.yaml` or `.sops.yaml`. Three pull requests with more
  than 100 files were counted as changing manifests.
- Concurrency: an exact sweep over job start and end times, weighted by time.
