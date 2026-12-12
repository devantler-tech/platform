# Observe an Email startup

## A failed start

An init container that fails ends its Pod. The StatefulSet deletes that Pod and makes
the next one at once, without a growing delay, and the Pod's status and log go with it.
Its last words are fixed sentences that name the refused step and no private value:

- while it goes on, the status of the current Pod holds them
  (`status.initContainerStatuses[].state.terminated.message`), and so does its log;
- afterwards only what collected them while the Pod lived can have them. Coroot keeps
  container logs, but it can miss a container that lives for a second. An event
  (`RecreatingFailedPod`) says only that the Pod failed.

So read the status during the deploy, or make the same start in the rehearsal.

## Serving self-checks

Startup, readiness and liveness execute the existing health endpoints over
`127.0.0.1`. Each command starts with an empty environment, uses the image's
Bash and curl, requires HTTP 200 and gives the HTTP request one second. Kubernetes
allows two seconds for process execution, including that request deadline. The
startup period and failure budget remain five seconds and 24 failures.

This binds application self-checks to the serving process while its client-address
security state remains effective. Deployment acceptance also requires sustained
readiness, external reachability and authenticated administration. Native checks
exercise the rendered commands and verify that initialization replay retains
permanent client rules and existing application data.

## Replacing the obsolete probe Pod

An unready Pod can hold an `OrderedReady` StatefulSet on its old revision after
the template changes, as described in the [Kubernetes rollout guidance](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/#forced-rollback).
The protected merge-group deployment handles only the transition from this
service's old HTTP probes to its reviewed local self-checks. It runs inside the
existing production deployment lock after a failed reconciliation.

The recovery requires the newly published digest to be adopted and verified,
one unchanged-image serving replica, an old unready revision with repeated
restarts, and the existing bound claim with retained storage and no Pod owner.
It re-reads those observations before requesting one graceful Pod deletion with
both [Kubernetes identity preconditions](https://kubernetes.io/docs/reference/kubernetes-api/definitions/delete-options-v1-meta/).
It neither changes storage nor relaxes the client access rules.

The replacement must have a new identity, the intended revision and probes,
and report ready while the same claim remains bound to the same volume. The
StatefulSet must finish observing that revision, and the application layer must
report both ready and healthy for the same published artifact with no active
reconciliation. Pod readiness alone does not establish that Flux has evaluated
the recovered application layer. Recovery allows up to six minutes for storage
attachment, startup and controller acknowledgement; the probe failure budget is
unchanged.
Unreadable or changed observations, conflicting deletion and timeout fail closed.
Only verified recovery permits one further full reconciliation; any remaining
failure still fails the deployment. Ordinary delivery, recovery and DR receive
no general Pod-replacement permission from this path.

A failed rollback can leave the StatefulSet's last successful revision pointing
at the intended probes while its actual Pod runs the obsolete HTTP checks.
Eligibility therefore binds the actual owned Pod revision and probe contract;
the last successful revision alone does not identify what is currently running.

The tests exercise refusal and retained-identity cases, the actual kubectl
request body, and both conflicting and matching deletion requests against the
existing isolated Kubernetes 1.36.2 API-server fixture. That fixture runs no
scheduler, kubelet or mail process. Sustained production readiness and external,
authenticated administration remain separate deployment acceptance criteria.

## Identity-provider connectivity

Run **Read Email OIDC State** from reviewed `main`, using a first attempt and
one of its two confirmation values. `read-email-oidc-provider` checks the
declared provider from the serving pod. `read-email-oidc-egress` inspects the
bounded network evidence for that connection. Both require a reviewed serving
image and stable workload identity. A newer image outside the reviewed list
makes the observation inconclusive before it executes in the serving pod.

The [scheduled drift check](https://github.com/devantler-tech/platform/issues/6802)
validates declared configuration separately from startup and sign-in.

The earlier rollout receipts cover the previous serving profile.
[Startup sample](https://github.com/devantler-tech/platform/actions/runs/45919586551) ·
[Ingress observation](https://github.com/devantler-tech/platform/actions/runs/40785023834) ·
[Client identity and Gateway evidence](gateway-receiver-boundary.md)
