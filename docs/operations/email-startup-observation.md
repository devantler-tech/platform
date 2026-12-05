
## What it does not know

The observer accepts only the image and the storage selector in its source, which are
older than the deployed ones, so it refuses the current Pod. It does not know the Pod
of Stalwart 1.2.1 in the [production mail overlay](../../k8s/providers/hetzner/infrastructure/stalwart) either: that Pod has no storage selector, serves
from `email-data-encrypted-1x` and has another image. Teaching it that Pod means
approving a digest that is not published yet, so it is done once the server runs, if it
is still needed. Until then the Pod's status and the drift check are the evidence.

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
