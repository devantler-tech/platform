# Application & volume backups — Velero + CloudNativePG → R2

The application/PV backup tier. With Omni retired, etcd is a cattle
resource recreated by `ksail cluster create` on demand (see
[runbook.md](./runbook.md) scenario 4). This layer covers everything that
needs to survive a full cluster rebuild — Kubernetes objects, PVC
contents, and Postgres data.

## Architecture

```text
 ┌─────────────────────────────┐   ┌─────────────────────────────┐
 │ R2 recovery bucket          │   │ R2 shared bucket            │
 │ (r2_recovery_bucket)        │   │ (r2_bucket)                 │
 │   velero-recovery/          │   │   velero/<env>/             │
 │     Velero `default`        │   │     Velero `previous`,      │
 │                             │   │     read-only               │
 │                             │   │   cnpg/<env>/               │
 └─────────────────────────────┘   └─────────────────────────────┘
              ▲                          ▲              ▲
              │ writes                   │ reads        │ writes
         ┌────┴─────┐                    │     ┌────────┴───────────┐
         │ Velero   ├────────────────────┘     │ CloudNativePG      │
         │ Kopia    │                          │ Cluster + Barman   │
         │ uploader │                          │ (per-Cluster)      │
         └──────────┘                          └────────────────────┘
```

The shared `platform-backups` credential is SOPS-encrypted per environment in
`k8s/clusters/<env>/bootstrap/secret.enc.yaml`, seeded into OpenBao at
`infrastructure/backup/r2` by the `seed-r2-credentials` PushSecret, and
materialised into the Velero and participating CNPG namespaces by
ExternalSecrets.

Velero's `default` backup location is the recovery bucket
(`r2_recovery_bucket`, under the `r2_recovery_prefix_velero` prefix), reached
with that bucket's own credential. The `recovery` SecretStore in the `velero`
namespace (`k8s/bases/infrastructure/velero/`) logs in as the
`velero-recovery-reader` ServiceAccount, whose OpenBao role reads only the
recovery bucket credential (`recovery/r2-credential`) and the location's
generated repository password (`infrastructure/velero/repository`). The
`velero-repo-credentials` ExternalSecret writes both into Velero's repository
Secret in one update: the password as `repository-password` and the credential
as `cloud`, which the location reads. Until it has, the location fails
validation and Velero opens or creates no repository there. Velero reads the
password and the credential separately, so a repository prepared in the same
instant as that update could still be created with the earlier password. The
window is a fraction of a millisecond. Such a repository cannot be opened with
the generated password, so every volume backup in its namespace fails. After the
switch, check that each BackupRepository of `default` (its `volumeNamespace`)
has a Completed PodVolumeBackup or DataUpload from a later backup. One that no
backup has used yet stays unproven until one does; if it fails then, the
`velero-daily-full` backup is not Completed and the daily backup result alert
reports it ([alerting.md](./alerting.md)). That alert reports any failure, so
it does not show that a repository is affected. Repair one only when all of
these hold: its PodVolumeBackups or DataUploads failed because the repository
could not be opened with its password; no PodVolumeBackup or DataUpload in that
namespace has ever Completed at `default`, so it holds no backup data; and the
maintainer has approved the deletion, which cannot be undone. Then delete that
namespace's objects under `<r2_recovery_prefix_velero>/kopia/<namespace>/` in
the recovery bucket, then its BackupRepository. The next backup creates it
again with the generated password. Other backups at the location stay listed.
The rebuild workflow writes the
current recovery bucket credential into the restored OpenBao before Velero
reads it (`scripts/seed-openbao-recovery-credential.sh`).

The location every backup went to before, the shared bucket under
`r2_prefix_velero`, stays as the read-only `previous` location with the shared
credential (`velero-r2-credentials`). Its backups stay listed and their
Kubernetes objects can still be restored, but Velero no longer holds the password
their volume data was written with, so a volume from there restores by hand, with
the Kopia CLI, using the shared credential and the password at
`infrastructure/velero/repo` against `<r2_prefix_velero>/kopia/<namespace>/`.
Velero deletes nothing in a read-only location: once their retention has passed,
those backups and the location are removed explicitly. A rebuild restores only
from `default`, so until the first full backup there has completed, a rebuild
finds no backup to restore: its Velero step fails, after OpenBao is restored,
the deploy credentials are refreshed and the keys are locked. A rebuild that
does not restore OpenBao starts with a
new generated password, which cannot open the repositories already in the
recovery bucket: point `r2_recovery_prefix_velero` at a new prefix for that
cluster (the rebuild's summary says so). A rebuild that restores writes the
credential into the fresh vault first, to fetch the snapshot, so until its
Velero step resyncs from the restored vault, `default` is reachable with the
fresh vault's password. A backup in that window fails in a namespace that
already has a repository, and in one that has none creates a repository the
restored password cannot open. The only schedule runs at 02:17 UTC, so after a
restoring rebuild that spanned it, run the repository check above.

The `Remove Previous Velero Location Data` workflow
(`.github/workflows/remove-previous-velero-location.yaml`, #7762) removes that
data once its retention has passed. A confirmed first-attempt main dispatch,
outside 01:30–05:45 UTC, removes the objects under `<r2_prefix_velero>/` and the
earlier OpenBao snapshot copies under `openbao-snapshots/` in the shared bucket,
then deletes the Backup records at `previous`. It refuses while any Velero
operation is in progress, until every record at `previous` is past its
expiration, and unless the newest daily backup at `default` and the OpenBao
snapshot mirror to the recovery bucket both succeeded within 26 hours. Every
other prefix of the shared bucket is listed before and after the removal and
must keep every object. If the bucket refuses a removal, the run reports what
remains, keeps the records and can be rerun. The `previous` location itself is
removed in a later change.

Reverting the location change is not a quick switch back. Removing the
ExternalSecret deletes Velero's repository Secret with it, and Velero recreates
that Secret only when its server starts, so restart the Velero server after the
revert. Backup records that moved to `previous` stay there once that location is
gone: delete those records (only the records, with `kubectl delete`, not
`velero backup delete`), and the `default` sync lists them again from the bucket.

That password stays at `infrastructure/velero/repo`, where Velero's
former PushSecret left it. No manifest writes or deletes that path any more:
the running OpenBao keeps the value, a restore brings it back from any
snapshot taken while it was there, and a re-initialised OpenBao has none.
A snapshot taken before the password moved holds it only at the older
`infrastructure/backup/velero-repo` path, and `infrastructure/velero/repo` stays
empty after restoring one. The `vault-config` Job then keeps the older copy
and logs a warning on each run: copy its `repository-password` field to
`infrastructure/velero/repo` as `vault-admin`, without printing it, and the
Job's next run removes the older copy.

Wedding's tenant-isolated destination uses a separate
`wedding-db-backups` bucket and credential, with
`secret-wedding-db-backup-r2.enc.yaml`, the `seed-wedding-db-backup-r2`
PushSecret, and the dedicated `apps/wedding-app/backup/r2` OpenBao path. The shared
and Wedding credentials rotate independently. The tenant source selects
`wedding-db-dedicated` for the live Wedding Cluster; the platform's production
tenant patch preserves its `wedding-db-20260909` archive identity. That dedicated
credential is the only backup credential in the `wedding-app` namespace: the shared `wedding-db`
ObjectStore and its projection of the shared credential were retired (#3253)
once the predecessor catalogue had been mirrored into the dedicated bucket, a
restore from the dedicated bucket alone had succeeded, and the shared
destination had been observed refusing the dedicated credential (protected
`main` run 37234932425; see restore-drill.md). The shared credential can read
every shared consumer's backups, so it must not return to a tenant namespace.
`Verify Wedding Backup Denial` runs in the platform's observability namespace,
using its existing shared credential and a run-owned copy of only the dedicated
keys. It can be rerun after a rotation without restoring shared tenant access.
Wedding recovery uses the dedicated bucket. The predecessor catalogue was
removed from the shared bucket on 26 October 2026 (#4481).
Dispatch `Verify Wedding Shared Backup Coverage` on `main` with
`confirm=verify-wedding-shared-backup-coverage`. The workflow lists the retired
prefix using the shared credential in `umami` and reports `EMPTY` after a
complete listing with zero objects. If objects reappear, a second pod in
`wedding-app` lists the dedicated catalogue. The read-only comparison reports
`COVERED` only when each shared object matches the dedicated copy or was
provably removed there by the 30-day retention.
`Verify Wedding Backup Cutover`
is a main-only, protected production dispatch: confirm
`verify-wedding-backup-cutover` to request a fresh online primary backup. It
refuses a shared archive, unhealthy database, changed database identity, or
incomplete backup receipt. Record its backup ID and WAL segment, then confirm
that the dedicated catalogue contains that completed backup and advancing WAL.
Backup completion alone does not prove an isolated restore.

The approved `Remove Retired Wedding Shared Backups` dispatch completed on
protected `main` at `f45da03f04531fc2b12f64f14248d02738f22193`:
[run 40344934152, attempt 1](https://github.com/devantler-tech/platform/actions/runs/40344934152).
It accepted the dedicated-only restore proof from run 40104288165, repeated
coverage, required the complete shared object set to stay unchanged, and removed
812 proven objects under only the retired Wedding prefix. The same proof then
listed zero shared objects. Existing Umami, Coroot and Velero backup records
remained present, and all three consumers completed a fresh backup before the
run succeeded. Independent readback found neither run-owned proof Pod nor
ConfigMap in either namespace. The completed deletion workflow has been retired.
Use **Verify Wedding Shared Backup Coverage** to confirm the prefix is still empty.

## Velero

- Chart: `vmware-tanzu/velero` (HelmRepository at
  `https://vmware-tanzu.github.io/helm-charts`), Velero 1.18.
- Namespace: `velero`.
- BackupStorageLocations: `default` → the recovery bucket
  (`r2_recovery_bucket`), prefix `r2_recovery_prefix_velero`
  (`velero-recovery`); `previous` → the shared bucket, prefix
  `r2_prefix_velero` (`velero/<env>`), read-only.
- Daily schedule `daily-full` at 02:17, 14-day TTL, all namespaces except
  `kube-system`, `velero`, `flux-system` and the disposable `longhorn-benchmark`.
  A rebuild creates `flux-system` from Git and the cluster bootstrap, so no
  restore uses an archived copy. Long-term retention is enforced by R2 object
  lock + lifecycle rules (configured on the bucket) so even a misconfigured
  Velero cannot delete history beyond the 30-day governance window.
- HA: `velero_replicas` (prod = 1, leader-elected), hostname topologySpread,
  `Recreate` strategy — **no PDB** (a single leader-elected pod with a PDB
  would deadlock rolling upgrades). The node-agent runs as a DaemonSet on
  every node (required for both Kopia FSB and the CSI data mover).
- **prod only: file-system backup transfer pods wait for room.** For each
  Kopia FSB volume, the node-agent starts a short-lived transfer pod on the
  source pod's node. Velero binds it with `spec.nodeName`, which skips the
  scheduler: if the node's memory is fully requested at that moment, the
  kubelet refuses the pod and the volume backup is canceled (#4723). The
  scheduler packs pods onto the busiest nodes on purpose, so this happens.
  The `velero-pod-volume-backup-scheduling` MutatingAdmissionPolicy moves the
  binding into a required node affinity on the same node's name. The pod then
  waits in the scheduler queue until the node has room, and Velero's prepare
  timeout (`--data-mover-prepare-timeout`) still ends a wait that never
  succeeds. The pod keeps its requests and default priority, so it never
  preempts an application. It tolerates `NoSchedule` taints, as `nodeName`
  did. The policy also sets the source folder's host-path type to
  `Directory`. If the source pod goes away while its transfer pod waits, the
  mount then fails and the volume backup fails at the prepare timeout. With
  no type, the container runtime would create an empty folder and Kopia
  would back it up as a success. A source Velero already typed `Directory`
  is handled the same way; any other type leaves the pod as Velero made it.
  If the policy cannot run, the pod is created exactly as Velero made it.
  Restore pods are unchanged. Test: `scripts/tests/velero-transfer-admission`,
  run against both the newest Kubernetes libraries and the minor release
  production runs (Kubernetes before 1.36.5 fails a pod's creation when a
  patch value holds a list of `Object` initializers).

### Backup method: per-StorageClass (prod) vs uniform FSB (local)

Backups always land in R2 as a Kopia repository, so they are portable for
cross-provider/cross-distribution restore regardless of how the volume was
captured. *How* each volume is captured depends on its storage backend:

| Storage backend | Method | Why |
| ---------------------------------- | ------------------------------------ | ------------------------------------------------------------------------------------ |
| Longhorn (`longhorn` SC) | CSI snapshot → Kopia data mover → R2 | Crash-consistent; also backs up PVCs of scaled-to-zero apps (no running pod needed). |
| hcloud + `backup.platform.devantler.tech/volume-data=independently-mirrored` (`openbao/vault-snapshots` only) | Skipped by Velero; the OpenBao CronJob mirrors raft snapshots directly to R2 | The PVC is unmounted during Velero's window, so FSB cannot read it, and Hetzner block storage has no CSI snapshot support. |
| Coroot ClickHouse data and Keeper claims (any class, matched by the Coroot operator's labels) | Skipped by Velero; the claim objects are still backed up | They hold only logs, traces and profiles, of which Coroot keeps less than a day. A file-level read of these busy disks failed on most nights, so the maintainer chose to leave them out (2026-12-07). After a restore ClickHouse starts empty. |
| other hcloud claims (OpenBao data/audit, Coroot's Prometheus) | File-system backup (Kopia) → R2 | hcloud-csi has no snapshot support; mounted controller-created claims use the fail-safe FSB path. |
| Pending (unbound) claims of any class (prod) | Data skipped; the claim object is still backed up | A Pending claim has no volume and holds no data. Without the rule, the CSI action fails on it and the nightly backup ends `PartiallyFailed`. The rule does not match Lost claims; the other rules still apply to them. |
| anything else / new PVCs | File-system backup (Kopia) → R2 | Fail-safe default. |

The routing is declarative through storage attributes, not per-pod annotations:

- `defaultVolumesToFsBackup: true` everywhere is the **fail-safe default** — any
  volume not otherwise routed is Kopia-FSB'd, so nothing is ever silently
  skipped.
- **prod only:** a Velero **Volume Policy** ConfigMap (`velero-volume-policies`,
  referenced by the schedule's `spec.resourcePolicy`) routes `storageClass:
  [longhorn]` to `snapshot`. It skips an hcloud claim only when that PVC also
  carries `backup.platform.devantler.tech/volume-data=independently-mirrored`.
  Only `openbao/vault-snapshots` carries the marker; its CronJob mirrors every
  raft snapshot directly to R2, and no pod mounts it during Velero's window.
  OpenBao data/audit storage, Coroot's Prometheus, future hcloud claims,
  and unknown storage classes retain the fail-safe FSB fallback.
  `snapshotMoveData: true` makes the Longhorn data mover upload CSI snapshots to
  R2 (so they are not tied to Longhorn at restore time).
- **prod only: Coroot's ClickHouse telemetry is not backed up.** The nightly
  policy skips the Coroot ClickHouse data and Keeper claims by the labels the
  Coroot operator sets. Kopia stops a volume backup at the first file that
  vanishes mid-read (Velero always sets fail-fast), and ClickHouse deletes
  data parts while it merges, so that read was canceled on most nights
  (#4869). Pausing ClickHouse's cleanup during the read was tried and is not
  enough: Coroot writes about 40 GB a day into each 35 GiB disk, so a paused
  disk fills before a long read ends. The disks hold only logs, traces and
  profiles, of which Coroot keeps less than a day, so the maintainer chose on
  2026-12-07 to leave them out. Coroot's metrics (Prometheus) and settings
  (`coroot-db`) are still backed up. After a restore ClickHouse starts empty
  and fills again as telemetry arrives. Keeper is skipped together with the
  data: its replication records without the matching data would stop
  ClickHouse from creating its replicated tables again. Test:
  `scripts/tests/test-velero-data-mover-resources.sh`.
- **local/CI:** no Volume Policy and no CSI (the docker `local-path` provider
  cannot snapshot) → every mounted volume uses FSB, so the CI restore drill
  still regression-tests the production fallback path.

### CSI snapshot prerequisites (prod/hetzner)

CSI snapshots need cluster-wide plumbing that the hetzner overlay adds:

- **snapshot-controller + the `snapshot.storage.k8s.io` CRDs** — the piraeus
  `snapshot-controller` chart (appVersion = kubernetes-csi external-snapshotter
  v8.5.0, the version Longhorn 1.11 targets), in `kube-system`. The conversion
  webhook is disabled (only the v1 API is used).
- **Longhorn CSI snapshotter sidecar** — enabled via
  `longhorn_csi_snapshotter_replicas: "2"`: a leader-elected active plus a
  warm standby, so snapshot orchestration survives one storage-node failure.
  Do not lower it back to `"1"` during recovery. Longhorn `dependsOn`
  snapshot-controller so the CRDs exist before the sidecar starts.
- **`VolumeSnapshotClass` `longhorn-snapshot-vsc`** (`type: snap`, labelled
  `velero.io/csi-volumesnapshot-class`) — a plain in-cluster Longhorn snapshot
  (NOT a billed cloud snapshot, and NOT Longhorn's own `bak` backup target)
  which the data mover reads and then deletes. It lives in the `infrastructure`
  Flux layer so the CRDs (installed in `infrastructure-controllers`) are
  established first.
- Velero `features: EnableCSI` (the CSI plugin is built into Velero 1.18 core,
  so no extra plugin beyond `velero-plugin-for-aws` for the R2 BSL).

> **Transient disk during the backup window.** For each Longhorn PVC the data
> mover provisions a short-lived PVC from the snapshot, then a node-agent pod
> copies it to R2 and deletes the staging resources. The production
> [backupPVC mapping](https://velero.io/docs/v1.18/data-movement-backup-pvc-configuration/)
> sends `longhorn` copies to `longhorn-backup` and both Longhorn V2 source
> classes to `longhorn-backup-v2`. The `longhorn-wffc` source class retains its
> own staging class. The disposable classes use one replica, immediate binding,
> and a `Delete` reclaim policy. Source volumes and restore destinations keep
> their own durable classes. Each intermediate copy still needs one
> source-volume-sized replica of schedulable space. Verify upload completion,
> intermediate volume removal, and a representative restore before counting
> the backup toward recovery.

## CloudNativePG

- CNPG backup credentials are projected **per-namespace** from OpenBao: each
  CNPG `Cluster` gets an ExternalSecret next to it because the Barman plugin's
  `ObjectStore` can only reference a Secret in the Cluster's own namespace.
  Shared consumers read `infrastructure/backup/r2`. Wedding's active
  `wedding-db-dedicated` ObjectStore reads `apps/wedding-app/backup/r2` and
  points at `wedding-db-backups`. It is the namespace's only backup store: the
  earlier `wedding-db` ObjectStore on the shared path is retired (#3253).
  The earlier reusable `cnpg-r2-credentials` Secret in `cnpg-system` was
  removed because no `Cluster` could reference it across namespaces.
- Live example: `umami-db` — `k8s/bases/infrastructure/umami/external-secret-db-backup.yaml`
  projects `umami-db-backup-r2`, which the `Cluster` in
  `k8s/bases/infrastructure/umami/cluster.yaml` references (with a
  `ScheduledBackup` in `scheduled-backup.yaml`).
  The restoring rebuild records a server name for the new archive and
  chooses a backup completed before the rebuild from the retained Umami
  archives. It verifies both Umami teams, a completed backup and its WAL in the new
  archive before it waits for `apps` to become Ready.
- When the next CNPG-backed app lands, choose its isolation boundary explicitly.
  A shared platform consumer can copy the Umami projection and use a distinct
  `s3://${r2_bucket}/cnpg/<app>` prefix. A tenant-isolated database needs the
  complete Wedding pattern: a dedicated bucket and Object Read & Write identity,
  encrypted bootstrap Secret, PushSecret, dedicated OpenBao path, namespace
  ExternalSecret, and hosted manifest plus live backup and restore proof.
- Give each CNPG Barman plugin an explicit `parameters.serverName` that
  identifies the current logical Cluster incarnation. The plugin admission
  webhook forbids this field on the `ObjectStore`; it belongs on the Cluster's
  `spec.plugins` entry. Barman requires an empty archive for a new PostgreSQL
  system ID, so reusing an implicit Cluster-name server after a restore or
  replacement makes continuous WAL archiving fail with `Expected empty
  archive`, even when base backups still report success. Keep the ObjectStore
  destination path stable so retained recovery data remains available, and
  advance the server name in the same reviewed recovery change that creates the
  new Cluster. Do not change it for an ordinary rollout of a healthy Cluster.

## Local clusters: disposable S3 storage replaces R2

The optional local backup components use a pinned **SeaweedFS** Deployment
with one replica and ephemeral storage. The existing `minio` resource names
and S3 endpoint remain compatible with Velero and CNPG configuration. Enable
the components explicitly for a manual restore drill; ordinary CI validates
manifests without creating a cluster. Flux variable overrides in
`k8s/clusters/local/bootstrap/` select the local backend:

| Variable               | Local value                                       |
| ---------------------- | ------------------------------------------------- |
| `r2_endpoint`          | `http://minio.minio.svc.cluster.local:9000`       |
| `r2_region`            | `us-east-1`                                       |
| `r2_bucket`            | `platform-backups`                                |
| `r2_access_key_id`     | `minio` (SOPS-encrypted)                          |
| `r2_secret_access_key` | `minio-local-development-only` (SOPS-encrypted)   |

Velero uses the same backup and restore commands with these endpoint overrides.
The server starts as UID/GID 65532 with a read-only root filesystem and no
capabilities or ServiceAccount token. Its launcher requires valid mounted
credential files and creates one private S3 identity; missing, empty or
malformed credentials stop startup. Internal HTTP APIs bind loopback, and the
network policy permits only S3 HTTP ingress from Pod peers, blocking their access
to the additional management gRPC listener. This does not claim isolation from
trusted node processes. See [restore-drill.md](./restore-drill.md) for the full manual drill.
Fixture S3 operations and the protected Wedding bootstrap verification do not
establish a real Velero/CNPG restore or production R2 compatibility.

Wedding is deliberately absent from the Docker apps overlay because its tenant
deployment depends on production-only GHCR, CNPG, and Longhorn resources. The
local cluster therefore prunes Wedding's PushSecret and carries neither a
dedicated Wedding bootstrap credential nor an unused `wedding-db-backups`
bucket. Dedicated ObjectStore acceptance uses the hosted manifest checks and a
live production backup, WAL archive, and isolated restore instead.

The S3 credentials are hard-coded local-only secrets. They are
SOPS-encrypted at rest per the platform-wide rule, but they are not
sensitive — the bucket is in-cluster and ephemeral, accessible only from
inside the local Docker cluster, and is wiped on every
`ksail cluster delete`.

## Operator commands (post-install)

```bash
# List backup storage locations
kubectl -n velero get backupstoragelocations.velero.io

# Trigger an ad-hoc backup. NOTE: unlike the daily-full schedule, a manual
# Backup does NOT inherit the volume policy. Add resourcePolicy (prod) if you
# want Longhorn PVCs captured via CSI snapshot; without it every volume is
# FSB'd (safe, just not crash-consistent for Longhorn). Omit it on local.
kubectl -n velero create -f - <<EOF
apiVersion: velero.io/v1
kind: Backup
metadata:
  name: manual-$(date +%s)
  namespace: velero
spec:
  ttl: 720h
  defaultVolumesToFsBackup: true
  resourcePolicy:
    kind: configmap
    name: velero-volume-policies
EOF

# Restore (e.g. into a fresh cluster after etcd restore)
kubectl -n velero create -f - <<EOF
apiVersion: velero.io/v1
kind: Restore
metadata:
  name: full-restore-$(date +%s)
  namespace: velero
spec:
  backupName: <backup-name>
EOF
```

For the full DR procedure (which order to restore in, expected RTO breakdown,
etc.) see [`runbook.md`](./runbook.md).

## Credential rotation

The shared `platform-backups` credential and Wedding's `wedding-db-backups`
credential rotate independently. The shared credential lives in
`k8s/clusters/<env>/bootstrap/secret.enc.yaml`; the Wedding credential lives in
`k8s/clusters/prod/bootstrap/secret-wedding-db-backup-r2.enc.yaml`. Rotating
one does not refresh the other.

Use the repository's non-printing `sops set --value-stdin` procedure in
runbook.md Scenario 7. It reads each value without terminal echo and passes it
to SOPS on stdin, keeping plaintext out of the editor, shell history, process
arguments, and command output. For the Wedding file, recompute the SHA-256
receipts for that encrypted file and the prod bootstrap `kustomization.yaml`, then replace
`WEDDING_BACKUP_CIPHER_SHA256` and `WEDDING_BACKUP_BOOTSTRAP_SHA256` in
`.github/actions/deploy-prod/action.yml`. These hashes cover encrypted public
bytes and resource membership; calculating them does not decrypt or print the
credential.

After the rotation merges, let Flux reconcile. For Wedding, run `cd.yaml`
manually with `verify-wedding-backup-staging=true`; the verifier checks the
bootstrap Secret, OpenBao projection, the dedicated ObjectStore, the dedicated
live Cluster reference, and live source stability without printing the
credential. It also refuses unless the retired shared ObjectStore, its
ExternalSecret and its Secret are observed absent from `wedding-app`. The
owned Secret is removed just after its ExternalSecret, so a refusal on the first
run after the retiring deploy calls for a fresh dispatch, not a re-run. Use
`Verify Wedding Backup Cutover` to take and verify a fresh
backup after a Wedding credential rotation. The catalogue and WAL checks must
also pass before retiring the replaced dedicated token. `Verify Wedding Backup
Denial` proves that `platform-backups` refuses the new token from the platform's
observability namespace, using its existing shared credential as a positive
control. A successful current-source proof is required to establish denial. The
shared platform identity still serves other databases and
Velero. See runbook.md Scenario 7.

## Related

- [DR runbook](./runbook.md) — restore-from-zero procedure
- [Alerting](./alerting.md) — alarms on missed backups / failures
- [CI restore drill](./restore-drill.md) — automated proof
