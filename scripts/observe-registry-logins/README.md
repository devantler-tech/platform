# Observe registry logins

Reports, for each node, whether its Talos configuration holds a login for
`ghcr.io`. It prints only `yes`, `no` or `unknown`, never a value, and changes
nothing.

Talos can hold such a login in two places:

- `machine`: the older block `machine.registries.config`;
- `document`: a separate `RegistryAuthConfig` document.

Each node gets two lines: `active` is the configuration in use and `persistent`
the one saved on disk. `mirror` says whether `machine.registries.mirrors` names
`ghcr.io`, and `other` whether there is a login for another registry or a file
(`machine.files`) that is written for containerd or names `ghcr.io`. Talos lists
the saved copy only after a change since the node started; without one, the
active configuration is the saved one. Lines are padded to one width, because
the length of the encrypted output is public.

Run the **Observe Registry Logins** workflow from `main` with the confirmation
`observe-registry-logins`. The output is encrypted; read it with
[`read-prod-operation-output`](../read-prod-operation-output/README.md). The
exit status is 0 when every node was read, whatever was found, and 3 when any
line is `unknown`.

```sh
go test ./scripts/observe-registry-logins
```
