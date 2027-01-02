# Retire a registry sign-in

Finds a retired sign-in for `ghcr.io` in the Talos configuration of the servers,
removes it from one worker and restarts that worker. It prints only `yes`, `no`
or `unknown` about a setting, never a value.

Run the **Retire Registry Sign-In** workflow from `main`, choose the operation and
type it again as the confirmation. The output is encrypted; read it with
[`read-prod-operation-output`](../read-prod-operation-output/README.md).

## Check

`check-registry-sign-in` changes nothing. Each server gets two lines: `active` is
the configuration in use and `persistent` the one saved on disk.

- `machine`: the older block `machine.registries.config`, which this program removes;
- `document`: a separate `RegistryAuthConfig` document, which it leaves alone;
- `mirror`: `machine.registries.mirrors` names `ghcr.io`;
- `other`: a sign-in for another registry, or a file (`machine.files`) that is
  written for containerd or names `ghcr.io`.

Exit 0 means that every server was read, whatever was found.

## Remove

`remove-registry-sign-in-worker-<n>` removes the older block from that worker, and
only if nothing else changes and Talos accepts it without a restart. It does not
cover a control plane.

| Exit code | Meaning |
| --- | --- |
| 0 | Removed, or there was nothing to remove |
| 1 | Nothing changed |
| Any other, or a cancelled run | The worker may have changed: check again before anything else |

The worker keeps using the sign-in until it is restarted. Use the operation below, not
a hard power reset: Talos may still be writing the change to disk.

## Restart

`restart-worker-<n>` restarts one worker that no longer has the older block. It holds
the deploy lock, so no deploy runs meanwhile.

1. It waits for a gap between agent runs, for up to 20 minutes. A run is active when one of
   the agent workers uses 128 MiB or more. Three minutes without one count as a gap.
2. It starts only if every server is ready and open, every database has all its
   members on different servers, every StatefulSet is complete, every attached volume
   has all its copies, and the database backup plugin runs.
3. It closes the worker and evicts its pods with `kubectl drain`, so every disruption
   budget counts. Longhorn's instance managers stay until the restart.
4. It waits until no disk is attached there and every database serves from another
   server. If that takes too long, it opens the worker again and restarts nothing.
5. It restarts the worker once, waits for a new start and opens it.
6. It waits up to 20 minutes until everything from step 2 is true again and no
   Deployment has fewer pods than before. Otherwise it exits 3 and names the first
   problem, for example two members of one database on the same server.

It also refuses to start while a disruption budget would keep a pod on the worker, and
names that pod. A database with one member and no such budget is down while its pod
moves.

| Exit code | Meaning |
| --- | --- |
| 0 | Restarted, open and everything is healthy |
| 1 | Not restarted, and open. Pods may have moved |
| Any other, or a cancelled run | Look at the worker first, and restart no other one |

## After a lost restart run

A cancelled run opens the worker itself if the restart was not sent. A run that dies
without that chance, for example because its runner was lost, can leave the worker
closed:

1. Wait until GitHub shows the run as ended, because it holds the deploy lock.
2. If the worker is ready, run `open-worker-<n>`. It opens the worker, restarts
   nothing and names the first thing that is not healthy yet. Exit 0 means open.
   It cannot tell which Deployments ran before, so compare them yourself.
3. If it was not restarted, run `restart-worker-<n>` again once all is healthy.

A worker that is not ready stays closed: `open-worker-<n>` refuses it.

## Prove the repair

Prove the repair with the download of an image that the worker does not have yet.

```sh
go test ./scripts/retire-registry-sign-in
```
