# Platform Longhorn runtime

These components select the signed Platform manager and chart, and run Longhorn with its V2
engine only, without iSCSI. Production uses `longhorn-v2-only/`. The move from V1 to V2 is
finished (#5582), and there is no way back to V1 with these components: the manager
refuses to start while a V1 volume exists, and V1 needs iSCSI on the servers.

The chart and manager are pinned to the verified publication of
`1.13.1-platform.50`. Flux accepts only the dedicated main-branch publisher.
They use public artifacts and require no additional registry credential.

| Component | What it adds |
| --- | --- |
| `longhorn-platform-runtime/` | The patched manager image and chart |
| `longhorn-v2-engine-settings/` | V1 off, V2 on, and no StorageClass from the chart |
| `longhorn-v2-only/` | The V2-only mode of the manager |

Each one includes the one above it. Reference only `longhorn-v2-only/`.

The image defaults to non-root. The host-facing manager DaemonSet and pre-upgrade
Job explicitly run as root. `postRenderStrategy: combined` includes the hook in those
scoped patches. The global manager and UI retain their existing non-root security contexts.

The StorageClasses are manifests beside the HelmRelease. The chart must not own one: a
changed definition would make the manager delete and create that class again.

A new release rolls the managers one Pod at a time. Check the chart's SourceVerified
condition, the manager's image and rollout, the volumes' health and the read-only UI.

The workaround and its removal are tracked in
[platform#5781](https://github.com/devantler-tech/platform/issues/5781).
Adopt an upstream replacement through ordinary review and native qualification
when one supports the required behavior; publication alone is not that proof.
