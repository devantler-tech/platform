# RWX Storage with Longhorn

Longhorn provides ReadWriteMany (RWX) storage on Hetzner clusters (prod). Its volumes run on Longhorn's V2 engine, which keeps the copies on a disk partition of its own on each storage worker. The `longhorn-v2` StorageClass is the cluster default.

> **Local Docker clusters do not support Longhorn** — the iSCSI kernel modules required by Longhorn are not available in Docker-based Talos containers.

## Architecture

The Longhorn dashboard is available at `https://longhorn.<platform-domain>`
and through the Homepage Kubernetes group. It uses the existing Dex OIDC
login and requires membership in the platform maintainer team. This browser
access is read-only: the authentication proxy and network policies allow only
audited GET/HEAD paths and the snapshot/backup listing and retrieval actions that
Longhorn implements with POST. Administrative actions are denied, including
changes made by sending API requests directly. Longhorn may still display
administrative controls; using them does not grant write access. Operational
changes continue through reviewed configuration and protected workflows.
Diagnostic-bundle and backing-image downloads are unavailable in this view;
Longhorn can delete a diagnostic bundle as a side effect of downloading it.

The route exists only in the Hetzner deployment. Local Docker deployments
continue without a Longhorn dashboard. Recheck the read-action list against
Longhorn's API when upgrading it; new POST actions remain denied by default.
Both Longhorn HTTP inspection boundaries restore the HTTPS scheme within their
existing read rules, so the manager generates secure browser API links. This
does not change the manager URL used by internal storage clients.

After deployment, the manual **Prove Longhorn UI Read Only** workflow checks
successful API reads and JavaScript response types, plus denial of writes,
duplicate-action bypasses, diagnostic downloads and unknown API paths. Dispatch
it from reviewed `main` with the confirmation `prove-longhorn-ui-readonly`. It
uses fixed requests from the existing auth proxy and changes no cluster or
storage objects. The production
workflow logs the exit status and encrypts the sanitized verdict. Read it with
`go run ./scripts/read-prod-operation-output <run-id>`. The verdict includes
validated HTTP status codes for mismatches and omits response headers and bodies.
Negative probes name an impossible resource and an unknown action, so a missing
filter cannot change real data. This network proof is separate from observing
sign-in and the dashboard in a browser.

```text
Encrypted disk partition for Longhorn on each storage worker
  └── Longhorn V2 engine
        ├── longhorn-v2 StorageClass (default — RWO + RWX, WaitForFirstConsumer)
        ├── email-encrypted-v2 StorageClass (the mail store — RWO, encrypted per volume)
        └── longhorn-backup-v2 StorageClass (throwaway copies — one copy, deleted with the claim)
hcloud StorageClass (non-default — Hetzner block only)
```

## Prerequisites

### 1. Custom Talos installer image with Longhorn extensions

Longhorn requires two Talos system extensions baked into the installer image.
The installer image also includes one additional recommended extension:

- `siderolabs/iscsi-tools` — **required** by Longhorn for the iSCSI initiator/target data plane
- `siderolabs/util-linux-tools` — **required** by Longhorn for `fstrim` volume trimming
- `siderolabs/qemu-guest-agent` — **recommended** for Hetzner Cloud VM integration (not required by Longhorn)

The extensions are configured declaratively in `ksail.prod.yaml` as
`spec.cluster.talos.extensions`. KSail computes the [Talos Image
Factory](https://factory.talos.dev) schematic ID from that list during config
generation and sets `machine.install.image` automatically (the same schematic
also backs the Hetzner snapshot the Cluster Autoscaler boots new nodes from) —
there is no hand-maintained installer-image patch. Nodes boot from the standard
Hetzner Talos ISO but install the custom image (with extensions) to disk during
first boot or upgrade.

The **extension set** comes from `spec.cluster.talos.extensions` in
`ksail.prod.yaml`. Changing it, or the Talos version, gives every node a new boot
image, so it waits for now: see
[runbook scenario 2](dr/runbook.md#scenario-2--planned-rolling-talos--kubernetes-upgrade)
first. Once possible, the deployment rolls the image out and KSail recomputes the
schematic. You never derive or paste a schematic ID by hand.

To **apply the image to a single node manually** (e.g. recovering a node that
fell behind a roll), read the derived installer image off a healthy node and
reuse it:

```bash
# The installer image KSail derived for the cluster
IMAGE=$(talosctl --nodes <healthy-IP> get machineconfig -o jsonpath='{.spec.machine.install.image}')

talosctl upgrade --nodes <IP> --image "$IMAGE" --preserve
```

### 2. Longhorn disk on workers

Longhorn needs no extra disk. Talos sets aside an encrypted partition of the worker's own disk for it
(`talos/workers/reserve-longhorn-data.yaml`), and Longhorn uses that partition as a raw block device
(`talos/workers/label-nodes.yaml`). `/var/lib/longhorn` on the root filesystem is only for Longhorn's own
files. `talos/workers/mount-longhorn-data.yaml` makes it reachable for the CSI driver. Do not partition
`/dev/sdb` for Longhorn: hcloud-csi attaches its Cloud Volumes at `/dev/sdb`, `/dev/sdc` and so on, and
partitioning would destroy them.

## Storage consumers on compute-only workers

Compute-only workers run the Longhorn volume client, so a pod can mount a Longhorn
volume there, but they hold no replicas: replica storage stays on the storage
workers. Autoscaled servers are compute-only except those in the
`autoscale-longhorn-*` pools, which are storage workers. A volume consumer such as Kubescape's result store can
therefore run on any Linux worker. Kyverno gives the store the soft
`prefer-baseline-nodes` preference at admission, so it lands on a baseline worker
whenever one has room.

The production regression `scripts/tests/test-kubescape-storage-placement.sh`
renders the pinned Kubescape chart for install and upgrade and checks that its
store is not pinned to the storage workers by a node selector, a required node
affinity or a node name, that no post-renderer changes any component's
placement, and that the store keeps its single-writer strategy, claim, security
settings and health probes.

## StorageClasses

| StorageClass | Default | Access Modes | Backing |
| --- | --- | --- | --- |
| `longhorn-v2` | ✅ Yes | RWO, RWX | Longhorn's V2 engine with three copies; binds when the consuming pod is scheduled (WaitForFirstConsumer), and keeps the volume when its claim is deleted |
| `longhorn-backup-v2` | ❌ No | RWO | The same engine with one copy, for throwaway data; deletes the volume with its claim |
| `hcloud` | ❌ No | RWO only | Hetzner Cloud Block Storage |

### Using RWX volumes

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: shared-data
spec:
  accessModes:
    - ReadWriteMany
  resources:
    requests:
      storage: 5Gi
  # storageClassName: longhorn-v2  # optional — it's the default
```

### Using Hetzner block storage explicitly

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: fast-block
spec:
  accessModes:
    - ReadWriteOnce
  storageClassName: hcloud
  resources:
    requests:
      storage: 10Gi
```

## Tunable variables

These variables can be overridden per environment in `k8s/clusters/<env>/bootstrap/config-map.yaml`:

| Variable | Default | Description |
| --- | --- | --- |
| `longhorn_replica_count` | `3` | Number of volume replicas (matches the storage-worker count) |
| `longhorn_csi_attacher_replicas` | `1` | CSI attacher replica count |
| `longhorn_csi_provisioner_replicas` | `1` | CSI provisioner replica count |
| `longhorn_csi_resizer_replicas` | `1` | CSI resizer replica count |
| `longhorn_csi_snapshotter_replicas` | `1` | CSI snapshotter replica count |
| `longhorn_ui_replicas` | `1` | Longhorn UI replica count |

## Talos upgrades

When upgrading Talos nodes, **always use `--preserve`** to avoid wiping `/var/lib/longhorn`:

```bash
talosctl upgrade --nodes <IP> --image <IMAGE> --preserve
```

See [Longhorn Talos Linux Support](https://longhorn.io/docs/1.13.0/advanced-resources/os-distro-specific/talos-linux-support/#recovering-from-an-upgraded-node-without-preserving-data) for recovery steps if data is accidentally wiped.

## Scaling

Longhorn's capacity on a storage worker is the size of its Longhorn partition, not the free space on the
root filesystem. Talos creates the partition when it installs the worker and does not grow it later. More
capacity therefore comes from another storage worker, or from replacing one with a larger type.
