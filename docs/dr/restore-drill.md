# DR restore drill

## Stage rebuild preflight

Dispatch **Stage Infrastructure Rehearsal** once the Stage project inventory is
clear. The workflow provisions one Talos control plane and three Stage workers.
It installs the pinned Flux and storage controllers and verifies
that each worker has a distinct, schedulable encrypted Longhorn V2 disk.
The `stage-infrastructure` artifact records the source commit, cluster identity,
and storage result after the workflow verifies that the Stage project is empty
again.

Dispatch **Stage Application Recovery Rehearsal** from protected `main`.
The retirement candidate must include the Kubernetes tree from that revision
of `main`. The receipt records the protected and candidate Kubernetes trees.
It seeds a private Stalwart draft and two Umami teams using run-scoped R2
sessions. It applies the signed retirement candidate to the source cluster,
checks the serving resource UIDs, and creates a fresh cluster. The candidate
Flux graph installs the storage controllers and classes before the rehearsal
restores either app. The graph must converge again, keep the same infrastructure
object UIDs, and serve the restored data. The `stage-applications` artifact
records both fresh graph digests, ownership, application results, WAL written
under the new archive, and cleanup of the temporary clusters and fixture prefixes.

The Stage graph uses resources prepared for the rehearsal. The receipt counts
health checks that require production resources. The protected production
rollout verifies those checks, the live ownership handoff, the Testkube run and
the kagent schedule Job.

## Dedicated Wedding credential bootstrap proof

Dispatch **Verify Wedding Backup Bootstrap** from `main` with
`confirm=verify-wedding-backup-bootstrap`. This manual workflow uses the protected
production environment and deployment lock. It creates no cluster, cloud resource
or persistent storage. It reads no production backup Secret or application data.

The proof starts an empty, non-dev OpenBao server and an ephemeral MinIO server
in a restricted namespace. It generates new credentials in memory, initializes
OpenBao, installs a token policy limited to the dedicated fixture path, and revokes
the initialization root token. It adapts the repository's dedicated PushSecret and
ExternalSecret to a namespaced fixture SecretStore and a five-second refresh.
The production mappings and one-hour refresh are validated before adaptation.
The existing External Secrets controller seeds the empty KV and projects the
credentials. A temporary network policy permits that controller to reach only
this run's OpenBao endpoint and is owned by the fixture namespace.

The program deletes only the fixture KV metadata and the controller-owned projected
Secret, using a Kubernetes UID precondition. It requires a new projected Secret UID,
an advanced PushSecret refresh time and the unchanged bootstrap source UID, without
forcing synchronization. A probe mounts only the projected Secret and writes and
reads a unique sentinel at the dedicated ObjectStore's bucket and prefix in MinIO.

Success requires `emptyOpenBaoSeedVerified`, `periodicReseedVerified`,
`projectedCredentialStorageVerified` and `cleanupVerified`, bound to the source SHA.
Both the program and a separate `always()` step remove the owned controller policy
and namespace; cleanup failure fails the proof. Never force-delete a stuck fixture
or reuse its run ID. Inspect finalizers and dispatch a fresh run after resolving it.

This proves credential delivery and repair against empty storage. The fixture
adapts the endpoint, token authentication, namespace and refresh period; it does
not prove production Kubernetes authentication, a full platform rebuild, Cloudflare
permissions, or a CNPG backup and restore against MinIO. Those remain separate
bootstrap and archive-retirement acceptance gates.

## Dedicated Wedding database proof

Dispatch **Verify Wedding Dedicated Restore** from `main` with
`confirm=verify-wedding-dedicated-restore`. It shares the production deployment
lock and first takes a fresh online backup through the active dedicated archive.
The database keeps serving guests throughout the proof.

The job creates a separate temporary namespace with a one-instance CloudNativePG
Cluster. It copies only the dedicated backup credential without printing it,
restores the exact fresh backup through the Barman Cloud plugin, and enables no
WAL archiver on the restored Cluster. A Cilium deny rule excludes the application
namespace; a live probe proves local database access works, DNS resolves the
production database, and that database does not answer from the restore pod.
The recovery configuration follows the plugin's documented
[object-store recovery](https://cloudnative-pg.io/plugin-barman-cloud/docs/usage/#restoring-a-cluster).

The comparison reads aggregate pair, guest, answer and room-booking counts plus
the newest data timestamp. Pair and guest counts must match both live snapshots.
Answer and booking counts must fall within the two observed live snapshots, and
the recovered timestamp may lag the first snapshot by at most five minutes for
recent writes. No guest names, codes, answers or notes appear in the receipt.
If writes change the comparison outside these bounds, dispatch a fresh run.

Both the program and an `always()` workflow step remove the run-owned namespace.
Deletion is fenced by its UID, and success requires the namespace and all its
backing PersistentVolumes to disappear. A cleanup failure fails the proof. Never
force-cancel the job or force-delete a stuck namespace; investigate its finalizers.

Require `dedicatedRestoreVerified`, `productionClusterStable` and
`cleanupVerified` to be true in a successful production run, bound to its source
SHA. This demonstrates dedicated archive recovery. Shared access was retired
(#3253) only after this proof, the shared-destination denial proof below and the
bootstrap proof above had all passed.

## Shared-destination denial proof

Dispatch **Verify Wedding Backup Denial** from `main` with
`confirm=verify-wedding-backup-denial`. It shares the production deployment lock
and touches neither database. It shows what the shared `platform-backups`
destination enforces against the deployed dedicated credential, rather than how
that credential's token was configured.

The job first checks that the Wedding Cluster archives through
`wedding-db-dedicated`, so the credential under test is the one in use, and that
the Wedding dedicated ObjectStore and the platform's shared ObjectStore name their reviewed bucket, prefix and Secret at the R2
endpoint committed in the bootstrap ConfigMap. It then starts a short-lived pod
in `observability`, where the platform's shared credential already exists. Only
the two dedicated credential keys are copied into a temporary Secret owned by
this run. The tenant never regains shared access. The proof uses digest-pinned
images and a labelled R2 egress rule. The pod never prints a credential or
the endpoint host. Inside it:

1. The dedicated credential lists its own catalogue. A refusal observed later
   therefore cannot come from a broken key, endpoint or network path.
2. The shared credential lists an existing platform backup catalogue and names
   one object in it, so the refused targets exist and a mistyped bucket cannot
   pass. This control is independent of Wedding's retired shared catalogue.
3. With the dedicated credential, the pod lists the shared catalogue, reads that
   object, and writes a run-owned object under `wedding-backup-denial-probe/` in
   `platform-backups`. Each must be refused with `AccessDenied`, which the
   client reports either as the S3 error code or as its own
   insufficient-permissions error for the shared path.

All three accesses are attempted and reported. An access counts as refused only
when the client exits with an error, reports `AccessDenied`, and leaves no trace:
no listed entry, no local copy of the object, and no probe object when the
shared credential lists the bucket after the write (it must also be absent
before it). A trace or a successful exit is reported as broken isolation, and a
probe object that landed is removed with the shared credential before the run
fails. Any other error, such as a timeout or `NoSuchBucket`, is reported as
unproven rather than counted as a refusal.

Require the receipt with `dedicatedCatalogueReachable`,
`sharedCatalogueReferenced`, `listDenied`, `readDenied` and `writeDenied` all
true, followed by `DENIAL OBSERVED`, in a successful production run bound to its
source SHA. A new dedicated token must be refused exactly as the one it
replaces, so this proof belongs after every rotation. The job deletes its probe
pod, script ConfigMap and dedicated credential copy. Secret deletion binds to
the UID returned by creation, so it cannot delete a replacement with the same
name. A failed credential cleanup fails the job and needs operator attention;
the denial receipt alone is insufficient when the workflow did not succeed.

## Business-site portal database proof

Dispatch **Verify Portal DB Restore** from `main` with
`confirm=verify-portal-db-restore`. It shares the production deployment lock and
uses the same stable API endpoint step as the Wedding proof. The portal database
(`business-site-portal-db` in `business-site`) keeps serving throughout and is
never restored over.

One program, `scripts/verify-portal-db-restore`, runs every step:

1. It checks that the Cluster is healthy and archiving through the
   `business-site-portal-db` ObjectStore, then creates a run-owned online
   `Backup` through the Barman Cloud plugin and waits up to twenty minutes for it.
   It accepts only that Backup, completed for this Cluster's UID after it was
   requested. The Backup object stays in `business-site` as the receipt.
2. It reads the live aggregates (step 5), completes the WAL segment that holds
   them and waits up to five minutes for the archiver to report that segment, so
   the restore replays at least that far. It then creates a separate restricted
   namespace, `portal-db-restore-<run>`, with a one-instance CloudNativePG
   Cluster, and copies only the backup credential into it without printing it.
3. It restores that exact backup ID through the plugin. The restore's own
   ObjectStore sets no retention policy and the restored Cluster has no WAL
   archiver, so nothing is written to the live archive. Like the live Cluster,
   it uses an `hcloud` claim pinned to a baseline worker.
4. A Cilium deny rule excludes the `business-site` namespace. The proof depends
   on a positive control: right before the restore's probe, a live standby (or
   the primary when there is none) must reach the production database through
   its `-rw` service. Only then does the restored pod's probe count. It proves
   local database access works, DNS resolves the production database, and that
   database does not answer.
5. It compares aggregates only, read in read-only transactions on the live
   primary before and after the restore and on the restored copy: the owner of
   the `portal` database, the `portal_schema_version` ledger's applied-migration
   count and highest version, and the row count of every table in the `public`
   schema. The ledger must match exactly, with contiguous versions. Each
   recovered row count must lie between the two live counts, since the portal
   may write while the proof runs. No row content appears in the receipt. If
   writes move a count outside these bounds, dispatch a fresh run.
6. It deletes the namespace, fenced by its UID, and waits for the namespace and
   every backing PersistentVolume to disappear. A separate `always()` step runs
   the same cleanup, so cancellation and timeout are covered. A cleanup failure
   fails the proof. Never force-cancel the job or force-delete a stuck
   namespace; investigate its finalizers.

Require `backupTaken`, `restoreCompleted`, `isolationProven`,
`aggregatesMatched` and `cleanupVerified` to be true in a successful production
run, with `sourceSHA` naming the commit the run checked out. A refusal names
only the phase it stopped in.

Until the business-site migration Job has run (it ships with the v3.9.0 Tenant
re-pin), the ledger is empty. The proof still passes on matching aggregates, and
its receipt then sets `ledgerEmpty` and says that no migrated schema was
compared, only the database owner and an empty table set. Without a ledger,
any table refuses the proof, and the owner check still rules out an empty
database that was never restored. Dispatch it again after the first migration
to prove the migrated schema.

## Paired fictional portal restore

Dispatch **Verify Paired Portal Restore Fixture** from `main` with
`confirm=verify-paired-portal-restore-fixture`, the numeric release version
such as `3.47.0`, and its full signed source commit. The protected workflow
uses the production deployment lock and requires a first-attempt run.

The runner verifies the published portal image and manifests before starting
an isolated source with two fictional customers. It seeds their workspace
memberships with the signed portal release. It verifies the provider's
guard registration with that same release, using a temporary read-only
credential. A separate writer can act only in the fictional organization.
The source retires its bootstrap credential before creating the two logical archives.

The workflow imports the archives into the exact CloudNativePG primaries
bound to the run's restricted namespace and isolation policy. Before import,
it checks the archived broker credential and guard authorities against the
source receipt, the run's private callbacks and the fictional customer roster.
It reserves the guard's private Service and checks its exact address and
revision before import and before the identity provider starts. It checks
the restored workspace memberships using the portal runtime role.
The identity provider starts on its separate private Service with its
verified TLS certificate and master key. The hold stays active through its
readiness check. The provider trusts the callback's per-run CA and can
reach only its database and the exact callback service. The callback
listener mounts its own serving key and forwards to the signed guard on
loopback. The guard verifies the provider's registration using its reader
credential. The replay writer stays out of these workloads.

The private sign-in broker starts with a per-run certificate, connects only
to the restored provider, and verifies readiness under the same hold. It
provides the restored portal with a separate trust root and client secret.
The fixture creates no external sign-in route.

The signed portal starts with the restored database runtime role, the
database certificate authority and the broker's separate trust root. The
backend reaches only the restored database, the broker and scoped DNS.
The fixture verifies backend readiness and the complete namespace policy
inventory before starting a private HTTPS gateway. The gateway holds only
its own server certificate and connects only to the restored backend.
The fixture checks the gateway health endpoint and checks the policy
inventory again before testing denied ingress.
The probe-specific policy allows traffic to the three private listeners.
The namespace baseline also allows TCP and UDP port 53 to cluster DNS.
Each probe requires a matching Cilium ingress-denial event. The event
window allows up to two seconds of clock offset in either direction
between the runner and receiving node. The probe carries no customer
credentials. After observing the denials, the fixture removes that exact probe
by UID and confirms its absence before the same check can run again.
Require successful cleanup of the namespace, backing volumes, and runner files
before accepting the fixture result.

`--replay-paired-fixture-removal` takes the held entry and guard verification
results, the original ingress probe policy UID, and the independently registered
journal scope digest. It checks the complete held policy inventory before
projecting credentials. The replay job binds the immutable input Secret's UID and
exact file contents and rechecks the hold before network setup, before starting
the job, while it runs, and after receipt verification.

The command returns bound replay evidence only after reading the exact archived
subject's confirmed removal and the control customer's surviving membership under
the runtime role, observing fresh ingress denials at all three listeners, and
verifying the replay receipt again. Both sign-in paths stay closed.

`--plan-paired-fixture-sign-in` rechecks the replay and observes another denied
connection at each listener. It returns a service account with token mounting
disabled and policies scoped to a dedicated sign-in probe in the restore
namespace. Those policies cover only the fixture gateway, broker, and identity
listener. The existing denial probe retains its separate identity and access.

When the rehearsal journal record is uncertain, run **Verify Portal Removal
Rehearsal Journal Presence** on protected main with the confirmation
`verify-portal-removal-journal-presence`. Read the encrypted operation result to
distinguish a missing record from an unverified response. This preflight reads
only metadata. The replay still verifies the credentials and bucket scope.

The protected paired restore workflow can include removal replay when supplied
with a signed portal release containing the fixture seeder and both approved
bucket digests. Each digest is the SHA-256 of the account ID, a slash, and the
bucket name. Confirm in the storage provider's inventory that the control
bucket exists, is in the same EU account, is separate from the rehearsal
journal, and is approved for the probe. Record its name as `controlBucket`
in the private rehearsal custody before dispatch.

Before creating the fixture namespace, the protected workflow checks that the
eligible baseline workers have room for both database pods. It uses their CPU
and memory requests and available pod slots. A refusal marked
`capacity-insufficient` means the current snapshot has fewer than two slots.
`capacity-evidence` means the workflow could not verify the snapshot. Repeat
the protected run once worker capacity or access has recovered. Kubernetes
still checks placement and volume binding when the fixture starts.

When the grant guard or the sign-in broker is refused, the last part of the phase
names the check that stopped it, such as `identity-service-changed`. A name that
ends in `-read` means that object could not be read, which says nothing about the
object itself. A name that ends in `-changed` means it was read, but is no longer
the object the earlier step recorded. A name with neither ending, such as
`identity-policy`, can mean either.

An authorized operator or agent can run
`bash scripts/dispatch-portal-removal-rehearsal.sh --run <request-id> <release-version> <release-source>`.
Use the same request ID and release on each invocation. On the first call the
helper creates a private receipt identity and starts the [protected Cloudflare scope check](https://github.com/devantler-tech/cloudflare/blob/main/docs/runbooks/bootstrap-and-recovery.md#verify-the-rehearsal-scopes).
Once the check succeeds, the same command validates the encrypted receipt
and dispatches the protected restore with short-lived journal sessions.
The restore checks the signed Platform revision selected at dispatch before
loading credentials. The command returns the existing Platform run on later calls. The host's private
state survives separate sessions, and the helper deletes the temporary
identity after dispatch.

Use `--verify-only` before dispatch if needed. For a scope check that already
exists, supply its run ID and receipt identity file in place of
`--run <request-id>`. If a dispatch response is uncertain, look up the
existing run before making another request.

The workflow records the fictional removal and discards the writer projection.
With the same reader credential it will use for replay, it reads and
authenticates the fictional registration, then requires explicit access
denials for a conditional write to that registration and a zero-result list
request against the control bucket. The write condition cannot match the
record that was read. Replay proceeds only after these checks pass. The
workflow checks both fictional customers' sign-in outcomes and reseals the
isolated routes before cleanup.

Account removal activation requires the protected replay, registered deletion
journal and verified sign-in after the hold is lifted.

## Databases in the nightly file copy

`Prove Database Backups` restores the kagent and Agent Substrate databases from the newest nightly
backup. Start it from `main` and type `prove-database-backups`. It refuses while the nightly backups
run, or while any backup or restore is unfinished.

For each database it copies the files of one member to a new volume in a closed namespace and starts
PostgreSQL on them. The run passes only when:

- PostgreSQL recovers and starts on the copy;
- every table and every B-tree index is intact, in both directions between them;
- every value can be read, and at least one table holds data.

If one member does not pass, it tries the next. The running databases are not touched, and everything
it made is removed. The log names the step that stopped the check by its exit code; the codes are in
`scripts/prove-backup-unpacks/check-database.sh`.

The files are copied while PostgreSQL writes. So the newest changes may be missing from some or
all tables of the copy, and this check cannot see that. It also does not show that kagent or Agent
Substrate work with the restored data.

If a volume of the proof stays behind, the run fails and names it. Remove that volume through a
reviewed change before the next run, which refuses to start otherwise.

## Full restore measurement

`measure-full-restore.yaml` answers two questions about a full Velero restore: how much memory
Velero needs, and whether everything comes back. It is started by hand, and runs on a pull request
that changes it. It uses two throwaway clusters inside the runner, made-up data only, and no secret.

The first cluster is filled, listed and backed up. The second starts empty and is restored from that
backup. Objects and files are compared with the list, not with what Velero reports. More restores
then run over applications that already exist.

It does **not** show how long a restore of real volumes takes, because its volumes are small. It also
leaves out volume snapshots, admission policies, Jobs, links between objects, databases, and objects
that an extra API server stores, such as scan results.

## Velero namespace drill

> **No longer runs in CI.** CI no longer boots a cluster — the local Docker
> cluster is a thin manual test-bed, not a prod stand-in — so this drill is now
> a **manual** procedure. Run it locally (after opting Velero + MinIO into the
> local overlay), and as the periodic prod drill in
> [`runbook.md`](./runbook.md). The copy-paste version is in [Local manual
> run](#local-manual-run) below; the steps here explain what it exercises.

The drill validates the full backup → data-loss → restore cycle end-to-end
against **MinIO** (the local R2 stand-in), so the Velero code path can be
checked **before** changes reach `prod`.

> **Opt-in prerequisite (local):** Velero and MinIO are not in the thin core
> set. Enable them first: in
> `k8s/providers/docker/infrastructure/controllers/kustomization.yaml`
> uncomment `velero/` + `minio/`, and in `…/infrastructure/kustomization.yaml`
> uncomment `velero/` + `openbao/backup/`, and drop the `velero-r2-credentials`
> delete-patch and the three for the generated repository password
> (`velero-repository`, `generated-velero-repository`,
> `push-velero-repository`). `default` is reached with the credential and
> password the `velero/` ExternalSecret writes, so it stays unavailable without
> them.
> Then `ksail workload push && ksail workload reconcile`.

## What it does

1. Bring up a local cluster with Velero + MinIO opted in (above).
2. Wait for `BackupStorageLocation/default` to report `Available`
   (Velero validates against **MinIO**, the local R2 stand-in).
3. Create a marker `Namespace`/`ConfigMap` carrying the GitHub
   `run-id` and `sha` (so identity can be proved later).
4. Create a `Backup` CR scoped to the marker namespace and wait for
   phase `Completed` (failing fast on `Failed`/`PartiallyFailed`).
5. **Simulate data loss**: delete the marker namespace (`kubectl delete
   namespace`).
6. Assert the marker namespace does **not** exist after deletion.
7. Create a `Restore` CR from the backup and wait for `Completed`.
8. Assert the marker `ConfigMap` is back and its `data` matches what you
   wrote before the simulated loss.
9. Tear the cluster down (`ksail cluster delete`) when finished.

> The Velero CRs can be created with `kubectl` rather than the `velero` CLI so
> the drill needs no extra tool install and can never drift from the deployed
> Velero version (the in-CI variant used this; the manual run below uses the
> `velero` CLI for brevity).
>
> **Why namespace deletion instead of full cluster rebuild?** MinIO runs
> in-cluster with ephemeral storage, so destroying the cluster would also
> destroy the backup target. Namespace deletion simulates data loss while
> keeping MinIO (and thus the backup data) intact, exercising the same
> Velero → S3 → Velero code path end-to-end.

## Wall-clock budget

The drill itself is bounded: 10 min for the `BackupStorageLocation` to
go `Available`, then 5 min each for the backup and the restore to reach
`Completed` (terminal failure phases abort immediately). In practice the
whole sequence takes ~2-3 minutes once the cluster is up. The **4 h
RTO** in [`runbook.md`](./runbook.md) is the operator promise for the
manual prod path; running this drill periodically keeps that promise honest by
surfacing a broken local round trip early.

## What this catches

- A regression in the Velero install (chart version bump, RBAC drift,
  missing AWS plugin).
- A regression in the MinIO install or its credential wiring (Velero
  `BackupStorageLocation` going `Unavailable`).
- Backup format incompatibility introduced by a Velero version bump.
- A reconciliation regression that makes `velero` or `minio` never
  become Ready inside the 10-minute rollout window.

## What this does **not** catch

- Cloudflare R2 specifics (CRC checksum quirk, bucket policy, IAM key
  rotation). That's `prod`-only and needs a periodic manual drill
  documented in [`runbook.md`](./runbook.md#scenario-3-restore-an-app-namespace-from-velero).
- Omni etcd backup/restore — no longer part of the platform; etcd is a
  cattle resource recreated by `ksail cluster create`. Full-cluster
  recovery is covered by [`runbook.md`](./runbook.md#scenario-4-full-cluster-rebuild-from-zero).
- CNPG PITR — covered by the CNPG operator's own e2e; we only verify
  that the `ScheduledBackup` reconciles. A future extension could write
  a row, backup, delete, restore, and read the row back.
- Full cluster rebuild with R2 — in prod the backup survives cluster
  destruction (it lives in R2). That scenario is covered by the manual
  procedure in the runbook.

## Why no etcd encryption verification step

Talos `cluster.secretboxEncryptionSecret` is verified at install time by
Talos itself (it refuses to bootstrap with a malformed key). A separate
"read raw etcd, grep for plaintext" step adds CI complexity for a
property that is structurally enforced. If a future regression suggests
the encryption is silently disabled, add a `talosctl etcd snapshot` +
`etcdctl get --print-value-only ... | grep -aq SECRET && exit 1` step.

## Local manual run

```bash
# First opt Velero + MinIO into the local overlay (see the prerequisite above).
ksail cluster create
ksail workload push && ksail workload reconcile

# Create marker
kubectl create ns dr-drill
kubectl -n dr-drill create configmap dr-marker --from-literal=t=$(date -u +%FT%TZ)

# Backup
velero backup create dr-drill --include-namespaces dr-drill --wait

# Simulate data loss
kubectl delete namespace dr-drill --wait=true --timeout=2m
until ! kubectl get namespace dr-drill >/dev/null 2>&1; do sleep 2; done

# Restore
velero restore create dr-drill-restore --from-backup dr-drill --wait
kubectl -n dr-drill get configmap dr-marker -o yaml
```
