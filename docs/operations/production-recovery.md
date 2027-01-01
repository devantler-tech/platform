# Recover production from current main

The merge-group heal records the exact `main` checkout before validation. Manual CD and disaster recovery use the workflow dispatch revision. Recovery requires that validated revision to be the current tip of `main`, with unchanged tracked source files.

The shared deployment checks freshness before changing production. Disaster recovery checks it before creating
infrastructure. The publisher repeats the check immediately before moving the production artifact's `latest`
tag, after signature, attestation and matcher verification. Each check reads the main ref through the existing
read-only workflow token, with a 30-second request bound. Speculative merge-group deployment retains its
candidate revision and does not use the recovery check.

`PROD_RECOVERY_SOURCE=STALE` means the checkout or main tip changed. Start a fresh recovery on `main` and run all validation again. Do not switch the existing job's checkout after validation or promote its staged artifact manually. `PROD_RECOVERY_SOURCE=UNKNOWN` means freshness could not be established; repair the failed read before retrying.

The production lock, artifact evidence checks, rollout guards and orphaned-object check remain required. Freshness is checked at each boundary; the GitHub ref read and registry promotion are separate operations. A passing freshness check does not replace the exact published-revision convergence receipt or prove cleanup succeeded.

After the heal, the orphan check warns about objects outside Flux inventories that are still
waiting for finalizers. The warning records the deletion request time and does not attribute the
request to the failed deployment. If the object remains, identify the controller responsible for
the finalizer and complete the recovery through a reviewed change.

A deployment that moves the agents or the infrastructure tenants to another Flux Kustomization switches on their
handoff check (`scripts/verify-flux-handoff.sh before-publish`). Both are off now, because those moves are complete.
The next four paragraphs apply only while one is on.

Before it publishes, that check reads the Flux inventories. When the stranded revision keeps `apps` failing its health check,
the check accepts `apps` in two states at the source revision: while it reports `HealthCheckFailed`, and while
it retries that health check, because Flux records the inventory before either. It still refuses while a retry
is applying, and at another revision or a stale generation. A recovery that reaches the check during the few
seconds of a retry's apply stops before publishing, and the next attempt proceeds (#7347).

The same holds one layer earlier. When the stranded revision keeps `infrastructure` failing its health check,
`apps` waits for it and never attempts that revision. The check accepts this state when
`infrastructure-controllers` is ready at the source revision, `infrastructure` reports either health-check state
at that revision, and `apps` still reports `DependencyNotReady` on `infrastructure` at the revision both last
applied. It refuses when `apps` has attempted the stranded revision, when `infrastructure` and `apps` name
different prior revisions, when the source is not verified, and when the object is still listed by both layers.
It covers only objects that are already live, unprotected and owned by `infrastructure`: a recovery that adds or
restores an agent object, or releases protection, is still refused in this state.

A stranded revision can also fail before Flux has applied all of its manifests: they fail to build
(`BuildFailed`, for example a Flux variable the layer does not define), or a dry-run is refused. A build failure
applies nothing. A refused dry-run can follow stages Flux has already applied, such as CRDs, Namespaces and
ClusterRoles. Neither records a new inventory, but the inventory need not describe the prior revision either: an
earlier attempt, at this revision or at one the source has since moved past, may have applied and then failed
its health check. The check does not rely on it. For each object whose ownership it settles, it compares the
live owner with the inventories Flux diffs against next. The check accepts `infrastructure-controllers` or
`infrastructure` in either state at the source revision, while the layers after it report `DependencyNotReady`
at the revision they last applied. While a failing layer retries its build, its `Ready` is briefly `Unknown`,
and a recovery that reaches the check in that moment stops before publishing; the next attempt proceeds.

When `infrastructure-controllers` is retrying its health check, the handoff guard can proceed once the current
`Healthy` condition reports checks running for the verified source revision. Both dependent layers must still be
waiting at their common previous revision, and each guarded resource must have the same live identity and
exclusive inventory owner on the before-publish reads. The guard stops recovery while the controller retry is
applying resources.

Kustomize-controller cancels a running health check when a new revision arrives, because the
`CancelHealthCheckOnNewRevision` feature gate is on. Each layer then applies the recovery without waiting for
the old check to end. The cancelled layer briefly reports `Ready` as `False` with the reason
`HealthCheckCanceled`, and starts on the new revision at once. A layer still applies a recovery only after the
layers it depends on are ready at that revision.

## Restore the gateway's TCP health checks

Before a rollout that changes the gateway load balancer's health checks, run
[Restore Gateway Health Checks](../../.github/workflows/restore-gateway-health-checks.yaml)
from `main` in `inspect` mode. Check that the run read both listener protocols.
During the rollout, check target health in the provider console and verify the
public sites from outside the cluster.

If the HTTP checks leave the gateway without healthy targets, keep other
changes out of the production queue and follow [Safe cancellation](../production-lane.md#when-a-change-leaves-the-queue-or-a-deploy-fails)
for the failed rollout. The workflow takes the production lock. The maintainer
dispatches it from `main` in `restore` mode with the confirmation
`restore-gateway-health-checks`. A passing restore reports TCP for both
listeners. If the run stops after changing one listener, inspect the state and
start a fresh restore dispatch for the remaining listener.

Confirm target health in the provider console and check that the public sites
answer. Set `load-balancer.hetzner.cloud/health-check-protocol: tcp` explicitly in
the Gateway configuration and deploy that change, then check both listeners
again. Removing the annotation can leave a provider setting in place.

## Hold production without wedging the deploy lane

Never hold production with a required reviewer, or any other approval, on the `prod` environment.
Every production job takes the shared `prod-deploy` lock before it waits for the environment's
approval: the merge-group deploy and its heal, CD, the Validate Main convergence observer and the
recovery and migration workflows. With an approval nobody gives, the first waiting job holds the lock
indefinitely, and the lane cannot drain:

- the merge-group deploy's first step, which refuses an evicted or replaced entry so a stale run ends
  in seconds, never runs;
- rejecting the waiting deployment counts as a failed deploy that never reported stopping before
  production, so its Heal Prod job starts and waits in turn;
- runs queued behind the lock cannot be cancelled, and a normal cancellation of them has no effect;
- the merge queue times its entries out, and Renovate re-enqueues them behind the lock.

A temporary reviewer hold (#6433) wedged the lane this way from 16 to 22 November 2026.

To hold production during an incident, make speculative production entry **fail** instead of wait:

1. Set the `prod` environment's deployment branches to a custom rule that admits only `main`.
   Merge-group deploys and heals run on `gh-readonly-queue/main/…`, so they fail when the job starts,
   the queue drains, and nothing speculative reaches production.
2. Disable **Restore Stranded Prod**.

A run dispatched on `main` for the recovery itself, such as CD or a migration or expansion step, still
deploys and needs no approval. To lift the hold, restore the protected-branches deployment policy and
re-enable Restore Stranded Prod, then dispatch CD on `main` and verify the deployment.
