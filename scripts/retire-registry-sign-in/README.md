# Retire a registry sign-in

Finds a retired sign-in for `ghcr.io` in the Talos configuration of the servers
and removes it from one worker. It prints only `yes`, `no` or `unknown`, never a
value.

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

The worker keeps using the sign-in until it is restarted. Restart it normally
afterwards, not with a hard power reset: Talos may still be writing the change to
disk. Then prove it with the download of an image that it does not have yet.

```sh
go test ./scripts/retire-registry-sign-in
```
