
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
