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

The worker keeps using the sign-in until it is restarted.

## Restart

`restart-worker-<n>` restarts one worker that no longer has the older block. It holds
the deploy lock, so no deploy runs meanwhile.

1. It starts only if every server is ready and open, every database has all its
   members on different servers, every StatefulSet is complete, every attached volume
   has all its copies, and the database backup plugin runs.
2. It closes the worker and evicts its pods with `kubectl drain`, so every disruption
   budget counts. Longhorn's instance managers stay until the restart.
3. It waits until no disk is attached there and every database serves from another
   server. If that takes too long, it opens the worker again and restarts nothing.
4. It restarts the worker once, waits for a new start and opens it.
5. It waits until everything from step 1 is true again.

A database with one member is down while its pod moves. A disruption budget that
allows no eviction stops the restart at step 2.

| Exit code | Meaning |
| --- | --- |
| 0 | Restarted, open and everything is healthy |
| 1 | Not restarted, and open. Pods may have moved |
| Any other, or a cancelled run | Look at the worker first, and restart no other one |

Then prove the repair with the download of an image that the worker does not have yet.

```sh
go test ./scripts/retire-registry-sign-in
```
