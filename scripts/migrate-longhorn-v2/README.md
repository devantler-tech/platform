# Prepare Longhorn V2 workers

First-attempt manual runs on main join the ordinary production queue before
validation and keep that turn through the selected operation. Other events, refs
and attempts use separate groups and keep their existing operation refusals.
All boundary tests still run before production credentials
are restored. The original dispatch source must remain current: the production
lock does not lock Git refs, and a stale source still refuses the operation.

Most of these operations read the two migration pools from `ksail.prod.yaml`. Those pools are gone, so an
operation that needs them, and every operation that runs after that check, now stops before it reaches
the cluster. Nothing on the cluster needs them any more: all volumes run on V2 (platform#5582).

## Elastic worker storage checks

Select `observe-elastic-v2-enrollment` with
`observe-elastic-v2-enrollment:<node>:<node UID>:<boot ID>:<numeric provider ID>:<Longhorn node UID>:<owner run>:<owner source>`.
The protected workflow verifies the worker's encrypted raw partition, provider
deletion protection, and empty Longhorn disk before any replica can be placed
there. The volume inventory must contain only V2 and have healthy redundancy.
The observation leaves storage scheduling disabled for the worker.

After blocking new Pod placements and before evicting any workloads, select
`record-elastic-v2-service-baseline` with
`record-elastic-v2-service-baseline:<node>:<node UID>:<boot ID>:<numeric provider ID>:<Longhorn node UID>:<owner run>:<owner source>`.
The protected workflow confirms that each affected Service has a ready backend
on a surviving worker and records those routes on the fenced Node. A retry
checks the original record and the surviving backends.

Select `observe-elastic-v2-evacuation` with
`observe-elastic-v2-evacuation:<node>:<node UID>:<boot ID>:<numeric provider ID>:<Longhorn node UID>:<owner run>:<owner source>`.
The protected workflow verifies an already-fenced worker's native provider
identity, empty storage, healthy replicas on surviving workers, and backends
for every route recorded before drain. It verifies the placement fences and provider protections while
they are still active. The observation leaves both protections in place.

## Archive released database volumes

Select `archive-released-wedding-v1` from reviewed main with
`archive-released-wedding-v1:pvc-<original claim UID>:<source digest>:<worker>`.
Use an `observe-detached-v1-source` receipt for the exact released 2 GiB Wedding
volume. The operation initializes a retained V2 destination and temporarily
binds the V1 volume inside an isolated namespace. The copy mounts the original
read-only and verifies both content and filesystem metadata.

Select `archive-released-database-v1` with
`archive-released-database-v1:pvc-<original claim UID>:<source digest>:<worker>`
for the other reviewed released claims. The workflow binds the exact claim
name, namespace, storage class and size to the observed historical source.
The scope covers the remaining Wedding, business-site development, Umami and
Coroot database originals.

After detachment, the operation restores the original PV's full claim reference
and preserves the V2 archive. A new confirmed dispatch can recover a terminal
attempt using the same volume, digest and worker. The protected journal records
the current binding and the copy pod's network isolation before release.
Verify an independent archive restore before changing the original volume retention.

For a historical recovery point, use
`observe-detached-v1-snapshot:pvc-<original claim UID>:snapshot-<snapshot UUID>`.
The receipt binds a ready snapshot to the stopped V1 engine and the retained
original. It holds a snapshot pending deletion and records whether the original
is encrypted. Copying the volume head cannot prove historical contents. Verify
an independent restore of the selected point before retiring it.

For a selected point that is pending deletion, use
`observe-detached-v1-replica-snapshot:pvc-<original claim UID>:snapshot-<snapshot UUID>`.
The receipt binds the stopped engine, the selected point's full snapshot chain,
and three stopped replicas on distinct Ready nodes and disks. One layer means
the point has no older snapshot parent. More layers require recovery of the
entire chain, including any removed snapshots on it. Points backed by a
separate image require a different recovery path. The observer reads
Kubernetes metadata only. Recover and compare the selected contents from
isolated replica copies, then verify an independent archive restore.

Use the **Verify Retained Longhorn V1 Snapshot** workflow for the pinned
unencrypted root snapshot. Its confirmation is
`verify-longhorn-v1-root-snapshot`. The workflow reads two stopped replicas
through Talos and emits a digest only when their complete logical images
agree. Verify an independent V2 archive restore before changing retention.

## Codex sign-in copy

Select `copy-codex-sign-in-v2` from reviewed main with
`copy-codex-sign-in-v2:<source claim digest>:<worker>`. Keep the Codex subscription
CronJob suspended. The operation verifies the retained V1 source and copies the
two sign-in files through an isolated pod to the owned `sign-in-v2` claim. The
source is mounted read-only. The target becomes available only after the copy
verifies both files and both volumes detach.

After a failure, a new first-attempt dispatch with the same confirmation
checks the prior workflow's terminal status and reuses the recorded source,
fence, and target identities. It reads back interrupted fence creation or
cleans up the owned transient copy resources before repeating verification.
It preserves both volumes. A verified copy resumes at detachment and fence
readback. A different source, credential generation, or resource owner blocks
recovery.

## Shared Agentic Engineer lane-store backup

Run `observe-lane-store-v2` on protected main with the node and database
inputs empty. The observation binds the running writer, reader and retained
V1 claim through their native controller, process and volume identities.

Use the confirmation in `backup-lane-store-v1:<digest>`. The backup selects
the lane-store Pod and its persistent claim. It uses Kopia through the
existing filesystem backup policy, which skips the Pod's scratch volume.
A verified run has one complete transfer for the exact claim and source Pod
and observes the original writer still serving. Independent V2 restore and
the writer handoff are separate migration steps.

## Back up one OpenBao audit member

Run the protected **Prepare Longhorn V2 Migration** workflow from `main`
with operation `observe-openbao-audit-backup` and confirmation
`observe-openbao-audit-backup:openbao-0`, selecting the member you intend
to back up. The read checks the serving audit claim and its current member
and returns a `confirmation` value on the `OPENBAO_AUDIT_BACKUP_SOURCE=OBSERVED`
line.

Run the workflow again with operation `backup-openbao-audit` and use that
entire confirmation value. If the member or its storage changed, obtain a
fresh observation. A successful backup verifies one audit transfer. An
isolated restore and data readback are required before retiring any source.

After the backup succeeds, run `observe-openbao-audit-replay` on protected
main with `observe-openbao-audit-replay:<member>:<backup-run-id>`. It checks
the exact backup and the detached original disk, then prints the full
`replay-openbao-audit` confirmation. Use that value for the isolated restore.

## Retire a completed database recovery copy

Select `customer-identity-db`, `umami-db` or `wedding-db` on protected
main and leave the node input empty. Run `observe-cnpg-proof-retirement`
with `observe-cnpg-proof-retirement:<database>`. It checks the completed
replay, the retained backup, the serving V2 database and the exact recovery
copy. If main advances while the observation waits for its production
turn, it can read the new signed revision when its workflow and observation
inputs are unchanged. The observation records both revisions and verifies
that the active production artifact corresponds to the selected revision.

Use the observation digest with `retire-cnpg-proof:<database>:<digest>`.
The workflow hibernates the isolated restore and checks that its Pod and
attachment are gone. It proves admission fences on every serving API
server, enables CSI reclaim on the exact retained PV and deletes the
isolated claim. It verifies removal of the V2 storage and the recovery
Cluster while preserving the original proof and offsite archive. The
namespace retains its isolation policy.

After an interrupted run, observe its phase before a new first-attempt
dispatch with the same digest. The new run verifies the previous owner is
terminal and rebinds the exact resources. If a fence create response was
lost before its UID reached the retirement journal, preserve the journal
and inspect the exact policy and binding before proceeding.

## RustFS source observation

Run `observe-rustfs-v2` on protected main with the node and database
inputs empty. The running RustFS Deployment must use its single retained
10 GiB V1 claim, and the Helm release must preserve that claim. The
confirmation binds the current controller, RustFS process and API endpoint
to the native Longhorn volume and CSI attachment. Observation makes no
Kubernetes writes. The workflow needs GitHub access to verify its revision
against main before and after the cluster reads.

Use the confirmation in `stage-rustfs-v2:<digest>`. The staging job
checks the same retained source and current three-domain capacity, then
mounts only the empty 10 GiB V2 claim in a short-lived probe. It verifies
the application UID can use the filesystem, removes the probe and reads
back the detached destination. The journal binds the stage identities
through interrupted attempts. After a RustFS restart, obtain a fresh
observation of the same original claim, PV and Longhorn volume before
resuming the stage.

## RustFS cutover and recovery

Use `migrate-rustfs-v2:<successful-stage-run>` on protected main with the
node and database fields empty. The workflow binds the exact source,
detached destination and completed Velero transfer. It records the
running process's shutdown marker, fences new Helm reconciliations, pauses
Helm and closes the RustFS Service before taking an authenticated
application sample. A successful container exit qualifies the original
for the rootless copy. Admission
prevents either Longhorn volume from acquiring an alternate PV binding.
The copier mounts the original read-only and verifies the final stopped
filesystem against the destination. It records that checksum in the copy
Pod's termination status so the workflow can recover it after log loss.

The workflow repoints the stopped Deployment only after the checksum is
recorded and both volumes have detached. Admission permits only the
expected ReplicaSet controller to start the destination writer. The
workflow verifies the new process, fresh disk registrations across three
V2 replica domains, and two matching authenticated object reads on the
copied backing before opening the Service. If the witnessed process
changes during opening, the workflow restores the hold and repeats the
proof. It verifies the ready API endpoint after reopening and retains the
original claim under its own admission guard. Helm stays paused until the
reviewed desired configuration names the V2 claim.

Use `resume-rustfs-v2:<stage-run>:<interrupted-run>` for a terminal,
interrupted attempt with known custody. Once a failed copier is retired
and both volumes have detached, the resume can clear only the exact
incomplete staged copy and restart the copy once. A verified copy is
preserved. Use `restore-rustfs-original:<stage-run>:<interrupted-run>`
before the journal reaches `v2-start-requested`. The workflow can resume
a healthy original writer on the retained claim. If scale-down was
recorded and the exact held Pod is still running, it can restore the
previous replica count before releasing the shutdown guard. After a
verified exit, including an unclean exit, it restores one writer on the
original claim and leaves the V2 destination detached. At and after
`v2-start-requested`, recover the V2 writer and keep the original
retained for independent recovery. A lost V2 ReplicaSet at zero replicas
can be replaced with a verified copy of its template while both volumes
stay detached and the Service stays held.

A fresh migration archives a proved rollback before starting another
cutover. The workflow can reuse an incomplete detached stage. A stage
containing a verified prior copy stays retained. After a completed
rollback, run `observe-rustfs-v2` and use the fresh digest for
`stage-rustfs-v2:<digest>`. The protected stage archives the copy receipt,
proves that the previous backend is detached, and releases only its
claim binding. The previous PV stays Retain with its original backend.
The stage then qualifies a new volume for the serving claim name.

## FleetDM MySQL staging

Run `observe-fleetdm-mysql-v2` on protected main after the original provider
PV is Retain. Use its confirmation for `stage-fleetdm-mysql-v2:<digest>` and
leave the node and database inputs empty. The stage operation rechecks the
running application schema and source binding, reserves an independent empty
20 GiB V2 volume, and verifies three replica domains. It retires its own
destination-only probe and proves the volume is detached.

The queued source observation may use a newer signed main revision when every
tested reader input, including `ksail.prod.yaml`, and the protected workflow
match the dispatch revision. Use the bound source reported by the workflow when
checking the observation receipt.

The stage record preserves the exact PVC, PV and Longhorn volume for the
later cold copy. A terminal attempt can be resumed with the same verified
source digest. Retain the original provider volume throughout the migration.

FleetDM requires readable MySQL logs before starting the cutover. It opens
another bounded stream for the exact MySQL process before scaling down. The
offline copy requires both the MySQL shutdown message and the matching
successful container exit. The journal preserves that proof before the held
Pod is released.

If a protected original-volume recovery completed before any copy started,
use `resume-fleetdm-mysql-v2:<successful-original-recovery-run>`. The new run
verifies the same serving database, original provider volume and detached V2
stage. It preserves the recovered journal in an immutable snapshot before
starting a new attempt. When MySQL recovered on a different node, the
copy still runs on the original staging node. The workflow rechecks that
its V2 runtime, CSI registrations, and original volume topology before
pausing MySQL.

After the protected cutover has verified Fleet on its V2 volume, use
`adopt-fleetdm-mysql-v2-template:<cutover-run>` to change the immutable
StatefulSet claim template. The operation retains the same serving MySQL Pod,
controller revision and V2 claim binding while replacing the StatefulSet.
It restores the normal rollout strategy after the replacement has adopted
the running Pod.

Use `resume-fleetdm-mysql-v2-template:<failed-adoption-run>` after a terminal
adoption failure. The resume reads the journal and rechecks the exact running
objects before continuing from the recorded phase.

Adoption resumes Helm with the V2 class and keeps the Flux reconciliation hold
in place. Once the V2 class is published, use
`release-fleetdm-mysql-v2-template:<successful-adoption-run>` to remove the
owned hold. The operation matches the signed GitOps source and the serving
Helm release, verifies the same MySQL Pod, claim, data identity and three
healthy V2 replicas, and checks Fleet after releasing the hold.

## Actual Budget backup restore

`restore-actual-budget-v2` restores the independently uploaded backup to an isolated
Longhorn V2 claim. It leaves the serving claim in place and retires the diagnostic
reader only after verifying the budget payload and three native replicas.

If a first attempt fails while preparing the namespace, use
`resume-unstarted-actual-budget-v2:<backup-run>:<backup-source>:<source-claim-digest>:<failed-restore-run>:<failed-restore-source>:<namespace-uid>`.
Leave `node` and `database` empty. The new run checks the original namespace,
backup, isolation policy and claim modifier and creates only missing preparation
objects. It refuses an existing Velero restore request, download, claim, bound
volume or reader. Preserve that scope and diagnose its exact Velero and storage
records before any further request.

If the interrupted attempt was itself a retry of a rejected restore, append
`:<rejected-restore-run>:<rejected-restore-source>:<rejected-namespace-uid>:<rejected-restore-uid>`
to the resume confirmation. The workflow verifies the original rejection and
checks that its scope has no allocation before reusing the newer namespace.

`inventory-v1-runtime` is a protected, target-free read-only inventory. Its exact
confirmation is `inventory-v1-runtime`, with empty `node` and `database`.
It observes the complete runtime inventory twice between current-main checks.
`declaredOverlap=FIT` means the observed CPU and memory requests fit one
additional V1 manager per storage node. CPU uses a conservative sum of init
requests and the actual per-node override or rounded global V1 percentage.
Memory uses the scheduler's peak init/sidecar accounting and observed namespace
default request. Complete LimitRange and ResourceQuota lists participate in the
same epoch. Unqualified defaults, quota or resource quantities leave the
calculation `UNVERIFIED`; an insufficient conservative budget reports `HOLD`.
Effective memory requests use exact Kubernetes quantities and whole-byte Pod
rounding. The budget also counts larger allocated or enacted Pod aggregate
requests, adding overhead once, and binds those values into the inventory epoch.
Container-level status must belong to its declared container and fit within its
declared request. A larger container allocation, active resize, malformed status
or node-resource claim leaves the calculation `UNVERIFIED`. The shared host-memory
admission uses the same conservative memory budget.
These are declared request budgets. Resident-memory measurements, reservations,
admission, serving health and rollout remain separate checks. The receipt keeps
`adoption=UNVERIFIED headroom=UNVERIFIED` and authorizes no storage operation.

The shared production publisher brackets KSail's unchanged source inputs before
staging and before promotion. Its separate read-only publication guard inspects
the effective production layers and refuses indirect or unknown runtime-image
selection. The first selection of the reviewed retirement image requires a fresh
stable native epoch with complete declared overlap capacity, and an isolated
protected-queue change adding only the reviewed image/rolling-strategy component
to the production controllers root and nothing else. The Longhorn release has no
authorization-ledger entry (#6270), so the activation changes no approval.
An unchanged already-selected image needs a stable native epoch rather than a
second stock-image overlap calculation. Initial selection from manual CD or a
recovery checkout is held because those checkouts do not prove an isolated
deployed baseline. A source rollback to the stock profile remains publishable.

Initialized disaster recovery may have complete empty Volume, Engine and Replica
lists. Those are valid observations; failed reads and missing or partial lists
remain held. Positive node, runtime and process inventories are still required.
The guard proves producer-input consistency, not an independent OCI layer readback
or runtime adoption. Serving-image adoption, resident memory, rollout health and
benchmark/scratch retirement remain separate acceptance checks.

`observe-database` is a protected, read-only PostgreSQL observation for
platform#5842. Select one of the seven fixed databases with `database`, leave
`node` empty, and confirm with `observe-longhorn-v2-database-<database>`.
It checks all expected healthy, owned instances, the stable primary, and the
operator health conditions.
Fixed SQL reads physical database identity, timeline and WAL positions. Each
standby must have replayed the primary's captured flush position. The
client uses the Pod's fixed local socket with a cleared connection environment
and fixed executable search path, rather than inheriting libpq overrides.
It qualifies PostgreSQL built-ins explicitly and fixes catalog lookup and
read-only transaction defaults for the connection. Persisted role or database
settings cannot redirect this physical-state query through a shadow function.
Complete namespace Pod inventories and process identities bracket the reads,
including a final whole-cluster read after the last SQL command. The operation
prints only a success summary, with no application rows, credentials or physical
identities. Changed source, cluster, process or replication evidence holds the
operation. This observation neither proves backup recovery nor authorizes
replacement, promotion, storage retirement or application cutover.

`observe-v2-database-stream-recovery` accepts only `substrate-db` and
`kagent-db`. Leave `node` empty and confirm with
`observe-v2-database-stream-recovery:<database>`. The protected reader requires
three healthy members and binds the sole V2 standby to its exact 5 GiB
claim, retained process identity and TLS replication connection. It checks
primary full-page writes, the absence of alternate tablespaces, and available
WAL senders and replication slots on the standby. The result qualifies only the
backup source. A completed backup and independent replay are separate checks.

`backup-v2-database-stream` uses that confirmation on the same live source.
Select the same database, leave `node` empty, and confirm with
`backup-v2-database-stream:<database>:<confirmation>:<worker>`. The worker
must be one of the three permanent production workers, with room to schedule the
Pods; without it the workflow stops before its first change. The workflow qualifies
one 5 GiB V2 claim for the streamed backup. It verifies the backup manifest and
WAL before removing the credentialed copy Pod. It then qualifies a second
5 GiB V2 claim for an isolated PostgreSQL replay and mounts the backup
read-only. Both claims are retained for the database recovery gate.

The workflow records each create before writing it and opens each Pod's
release gate only after proving its storage and realized network policy.
If a run stops at an ambiguous operation, preserve the recorded claims
and assets for recovery. A new run cannot overwrite the journal. Both
original claims and the database primary stay on the serving path.

`retire-unstarted-v2-database-stream` uses
`retire-unstarted-v2-database-stream:<database>:<failed-run>:<source>:<journal-digest>`.
Compute the lowercase SHA-256 digest privately from the journal's
`metadata.uid`, one newline, and the exact `data.record` string with no
added newline. Pass only the digest as the final field. The operation
recomputes it from the live journal before it checks for an unused
scratch claim and removes the recorded recovery assets.
It also takes a run whose copy Pod was made but never released, once that Pod
has ended: the journal is still qualified and the gate still closed, so nothing
was copied. It takes a run that stopped in any later stage, too, until its proof is
complete: the copy only reads the database. Each phase must have left its own gate
state, and both Pods must have ended. An object whose creation is uncertain is
still refused. It takes a Pod that no server ever took as well: that Pod cannot have run
and never ends by itself, and its claim has no volume. The Pods go first, then the claims once their volumes are detached.
The volumes are kept, empty or with data; removing them needs its own decision.
The standby's Pod may have been replaced since the failed run. Its cluster, name,
volume and database system must be the recorded ones, and the Pod fence must be the
recorded object at generation 1, which means nobody has changed it.

`replace-cnpg-v1-standby` rebuilds one standby on V2 and keeps its V1 volume. The
operator can give the released name to the new member at once, which then joins on
the old V1 claim. The run handles that itself: it fences the name, stops that member,
releases the claim and lets the operator make a fresh member on V2. If the run stops
in between, `recover-cnpg-v1-standby-name` continues it with
`recover-cnpg-v1-standby-name:<member>:<run>:<source>:<journal-uid>:<evicting-run>:<source>:<member-pod-or-join-job-uid>`,
followed by `:<previous-run>` when an earlier run already began the release.

`repair-v1-reservation` selects the fixed original worker and requires
`repair-longhorn-v1-reservation` on a first-attempt main dispatch. It admits the
two identified missing V1 copies only when both surviving copies, the complete
disk allocation ledger and the physical free-space floor agree. The only write
adjusts the filesystem disk reservation by the required logical capacity.
Success requires all volumes to regain three healthy copies with the original
affected volume and disk identities.

`reserve-v1-scratch` selects the same worker and requires
`reserve-longhorn-v1-scratch` on a first-attempt main dispatch. Run it after
the original volumes have three healthy copies. It qualifies one 4 GiB V1
scratch claim across the three permanent disks under the existing scheduling
settings and keeps an additional 4 GiB above the physical free-space floor.
It adjusts the limiting disk's reservation by only the remaining logical
shortfall and reads back the original disks, volume identities and available
capacity. An uncertain write stops
the run. Check the live reservation and storage health before a new dispatch.
Use the qualified capacity for one recovery or benchmark claim at a time.

`reserve-v1-backup-scratch` requires `reserve-longhorn-v1-backup-scratch` on a
first-attempt main dispatch with no worker or database selection. Run it after
the active backup and its staging claims have cleared. The operation qualifies
10 GiB for a temporary backup replica on each original V1 disk under the
existing physical free-space floor and a further 4 GiB margin. It changes only
the measured reservation shortfall and verifies the disks and original
allocations after each write. Backup acceptance requires a successful upload
and a representative restore.

`inventory-storage-layout` adds read-only native block metadata to the storage-root
observation for a fixed temporary worker. Confirm it with
`inventory-longhorn-storage-layout-<selection>`. Two complete, bounded native volume
status and physical-discovery collections must agree inside the unchanged node,
hardware and boot bracket. Its schema-2 observation-only receipt reports sizes,
phases, encryption properties and counts, while withholding device paths and
identities. It grants no reset clearance and never treats a failed read as absence.
The original root-only mode keeps its existing scope and schema.

`inventory-provider-volume-footprint` reads the current provider-backed claims
and native Talos filesystem usage from their running mounts. Confirm with
`inventory-provider-volume-footprint` on a first-attempt main dispatch.
It binds each running CSI mount to its provider disk and checks the claim,
volume, disk and worker identities on both sides of the read. The receipt reports aggregate GiB rounded up, with
unmounted claims accounted for at their full requested capacity. Use the result
as an input to capacity planning and validate each restore before cutover.

`inspect-host-memory` is a read-only diagnostic for a fixed permanent worker,
confirmed with `inspect-longhorn-v2-host-memory-<worker>`. It reads only the native
huge-page allocation and selected `/proc/meminfo` counters, bracketed by unchanged
Kubernetes, storage, hardware and kernel-boot identity and the current reviewed
source. Its observation-only receipt contains counters and commitments, never raw
host text or private identities. An allocation shortfall is reported as observed;
it grants no reset, reboot, restart or V2-activation clearance. Incomplete reads,
changing allocation, identity changes and close failures produce no success receipt.
Unassigned replacement replicas do not prevent this counter-only observation.
Replica inventories still require complete placement, and reboot recovery still
requires two intact peer copies before scheduling and full redundancy afterward.

For a confirmed allocation shortfall, `reboot-host-for-hugepages` selects exactly one
permanent worker with `reboot-longhorn-v2-host-<worker>`. It requires the loaded
reservation, unused native huge pages, disabled V2, the complete fixed migration roster, all V1
volumes fully redundant, and every reviewed database cluster healthy. It records the
original node, hardware, boot, encrypted EPHEMERAL partition, storage disks and
database identities before an owned cordon and an eviction-based application drain.
The live `block-if-contains-last-replica` policy and target V1 instance-manager
ownership are verified on each health read. Only that ready storage Pod is kept
running during drain; a workload impersonating its selector label fails admission.
Application evictions keep the normal disruption-budget checks. After
drain, known attachment transitions and the unchanged database quorum share up
to 20 minutes to settle. Attaching or detaching volumes must still retain three
healthy copies on ready disks with known engine and replica states. Peer ownership
is checked during this wait. Changed identities, lost quorum, failed runtime
states or other safety evidence stop the wait;
a timeout preserves the cordon without requesting a reboot. Two fresh checks of
complete redundancy, databases and original storage still precede durable
reboot intent. The single reboot request has no reset or disk-wipe selector.
An unfinished or unreadable peer journal, another worker's cordon, or lost proof
of a peer's recorded recovery prevents starting the next worker.

New version-6 journals bind all eight production PostgreSQL clusters, including the
Testkube database. Each must run the member count of a reviewed state: its steady
profile, its V2 standby transition, the Substrate and KAgent streaming standby
stage, or the portal database's documented one-member reduction. A test binds
that roster to the declared manifests, so a change that adds a database or moves
its member count updates this profile in the same pull request. Every cluster
must recover before a reboot. Version-1 to version-5 journals remain readable
with their original scopes. Versions 4 and 5 still require the retired database
identity in the record. While the protected practice Cluster remains, it must
appear only once and pass the same checks as a healthy singleton. Its identity
must still match any journal that recorded it. Its absence is allowed. No other
extra Cluster is accepted. Version 6 records only the eight active identities.
A record that has yet to request a reboot must freshly bind the current roster
before moving the worker, preserving each active identity. Post-request
recovery retains the original receipt's identities, but every read still requires
the complete current roster: an older record cannot recover while a reviewed
database is missing.

Recovery never repeats an uncertain reboot. It requires a changed boot with the
same node, hardware, OS, encrypted partition, registered disks and database system
identities, 1,024 native 2 MiB pages, matching 2 GiB Kubernetes capacity, clear node
pressure and two intact copies outside the target before restoring scheduling.
That intermediate check permits a degraded attached volume only with two live
read-write peer replicas; final acceptance still requires healthy volumes and all three copies.
The verified new boot is journaled as `returning`, and only the owned cordon is
released so Longhorn can recreate its instance manager. The maintenance marker
and unfinished journal remain until full V1 redundancy and database health return;
a timeout at this stage leaves the node schedulable under that retained marker.
Only then is the marker removed and recovery recorded. Both release steps are read back.
Each release PATCH uses a fresh Node identity and resource version after the
native safety checks. A failed write response is confirmed only by the exact
intended state on the same Node and journal identities; the write is never
repeated. A deleting journal cannot authorize recovery. Fixed stage diagnostics
identify the failed boundary without publishing private command replies.
Dispatch each worker separately and verify platform recovery before the next one.
An interrupted run keeps its journal and cordon; a new first-attempt main dispatch
may adopt it only after the previous run has ended. This operation enables no V2
storage and removes no iSCSI support.

The `Prepare Longhorn V2 Migration` workflow runs guarded steps towards
platform#5582. Application cutover, recovery probes, V1 retirement and iSCSI
removal have separate acceptance gates.

This tool lands in stages (platform#5655). It includes `refresh-clients`, `prepare-worker`,
`prepare-unused-temporary-worker`, read-only replica inventories and the benchmarks.
`refresh-clients` holds until the fixed migration workers are Ready and the host
huge-page settings are loaded. Host recovery and a cleaned V1 baseline precede
temporary-disk preparation. Permanent-worker preparation is a dormant fallback
(platform#5582); the chosen route keeps temporary V1 replica capacity disabled.
V2 activation requires completed preparation on the temporary workers.

## Temporary V2 activation

The activation manifests run both engines and default new unqualified claims
to the `longhorn-v2` Retain class. Existing claims retain their storage class.
Eight-CPU workers reserve two
cores for polling SPDK reactors with mask `0x3`, CPU isolation, and 2048 MiB of
huge pages. The CPU-only LimitRange rises to four cores so management and network
work have headroom above those reactors; it adds no memory limit. The reviewed
Longhorn 1.13.1 instance-manager image and the admitted client resources and
arguments must match before registration. Enabling the setting proves neither
raw-disk readiness nor application recovery.

After all three temporary workers have completed their independently confirmed
raw-layout preparation, select `register-temporary-v2-storage` and confirm
`register-longhorn-v2-temporary-storage`. This operation always selects all three
fixed temporary pool members. It requires intact original V1 replicas, healthy
database quorums, the cleaned baseline, reviewed storage capacity, no competing
maintenance, and ready V2 clients on all six workers before its first write.
Every selected worker must present its own 144 GiB encrypted raw partition. The
complete volume inventory must fit on each disk with the working reserves and
free-space margin available.

The journal `longhorn-v2-temporary-activation` binds each temporary selection to
the node, provider, hardware, boot, encrypted EPHEMERAL and raw GPT partition
identities. Complete native reads bracket the partition observations. Each rebuilt
worker also binds its completed preparation journal UID and the successful
first-attempt main workflow that produced it. The raw GPT identity must match
the one recorded during preparation. For older V1-worker preparation journals
that lack this field, supply `legacy_preparation_receipts` once during initial
registration. Use a comma-separated list of `selection:digest` values, with
each SHA-256 computed from five newline-separated fields with no final newline.
Use the selected profile, original preparation source SHA, successful run ID,
original native-empty digest, and lowercase raw GPT UUID from the independently
retained post-preparation readback. Re-reading the disk immediately before
activation cannot establish that historical identity. The registration journal
preserves the accepted binding for later verification. The third worker needs
a completed preservation receipt and a new
encrypted staging partition with a GPT identity distinct from its original raw
partition. Each conditional Longhorn Node update registers the selected worker's
reviewed mapper and adds the journal UID as its ownership annotation. Matching
unowned disks are refused.
An uncertain response stops the run. A new first-attempt main dispatch may resume
an owned partial registration only after the previous workflow is terminal, and
it revalidates all three native bindings and every remaining prerequisite.
Completion requires three independent ready raw disks and all qualified clients;
it grants no application cutover or original-disk reset authority.

The two rebuilt workers retain their original `migration-pool=v1` allocation
label. Production's replica-exclusion policy keeps other autoscaled workers
fenced. Before the V2 restore canary, the protected migration check verifies
the three raw disks against the completed activation journal, its ownership UID
and the current Kubernetes, provider, hardware and Longhorn node identities.

The journal retains the original boot and OS observations for audit. Later
registration recovery and acceptance compare its durable worker, partition and
preparation identities, while each native read still requires an unchanged live
boot bracket. A normal reboot does not adopt replacement hardware or storage.

### Replacing a lost temporary member

If the provider deletes one of the two V1-slot members after registration, select
`replace-lost-temporary-v2-member`, leave node and database unselected, and confirm
`replace-lost-longhorn-v2-member:<lost-node>:<replacement-node>`. The replacement
must be the new `migration-pool=v1` node. Autoscaler names end in 1 to 16
hexadecimal digits without padding. The retained V2 slot cannot be replaced.

Every run first proves the loss and the survivors. The lost node must be gone from
Kubernetes under its name and recorded identities, the provider must answer that its
server does not exist, and no Longhorn engine or replica may still run there. Each
survivor must match its recorded node, provider, hardware, partition and preparation
identities, keep its own registration and report a ready V2 disk. Degradation must be
exactly the lost copy: every V2 volume keeps a healthy copy on both survivors and none
is faulted or served from the lost node. V1 volumes keep the three-copy rule. The
survivors are only read.

The first run prepares the replacement with the unused-worker steps: capacity pins,
cordon and drain, the 144 GiB raw profile, EPHEMERAL reset and reboot. Its receipt,
`longhorn-v2-prepare-<selection>-<replacement suffix>`, records the lost member's
receipt UID as superseded; the old receipt is kept. The run then ends. Dispatch the
same confirmation again after it succeeds. The second run records the replacement in
the activation journal as version 2 and keeps the lost binding as history. It then
removes only the lost node's stopped replica records, its Longhorn node and its
stopped instance managers, each bound to its observed identity. Longhorn refuses to
delete a node record that still allows scheduling, so the run first switches the lost
node's scheduling off, bound to the same identity. An engine still on the
lost node holds the run. It registers the new raw disk with the activation UID, like
the original registration, and waits up to 60 minutes for every volume to have three
healthy copies. A timeout deletes nothing, and the same confirmation resumes from the
journals after revalidating everything. Later readers accept the repaired roster, but
still require each recorded disk's own registration and their own redundancy checks.
The Kyverno storage fence must already accept the replacement's name before the second
run, or it fences the registered disk again.

Use `observe-retained-v2-capacity:temporary-v2-1` to qualify the unused retained
extent on the first temporary V2 worker. After the production queue grants a
turn, this read can follow a signed descendant of the dispatch revision if the
reviewed storage and workflow inputs match. The workflow authenticates the
active production artifact and records both revisions with the read result.
Registration has its own confirmation, current-main gate and native checks.

After the paid reserve has been registered, the protected
`attach-v2-capacity` operation can acquire one 57 GB blank Hetzner disk on an
enrolled `temporary-v1-1` or `temporary-v1-2` worker in an approved temporary
capacity window. Select the worker and confirm `attach-v2-capacity:<worker>:57`.
The operation rechecks the approved monthly unit rate, the empty provider slot,
the enrolled worker and the signed deployment. It records an immutable intent
before its single provider request. An ambiguous response leaves the intent in
place. Inspect that run and provider state before replacing the intent or
attempting another allocation.

To qualify the attached raw disk, select `observe-attached-v2-capacity` and
the same worker. Use
`observe-attached-v2-capacity:<worker>:<completed run>:<source SHA>:<provider GB>`.
The provider volume's attachment-run and attachment-source labels must match
that run and source. An interrupted acquisition requires its original exact
immutable intent. The observer resolves the handle from a complete provider
page and the accepted worker, excludes current CSI sources and provider volumes
still bearing CSI custody labels, and checks the same native device before and
after the provider and Kubernetes reads. Its report contains
geometry and a digest. The read does not purchase, attach, format or register
any device.

Use the blank-device digest from that protected observation to confirm
`prepare-attached-v2-capacity:<worker>:<acquisition run>:<source SHA>:<observation digest>`.
The preparation operation brackets the exact provider slot and blank disk,
records its own immutable intent, and applies one Talos raw-volume
configuration with reboot disabled. The volume uses LUKS2 with the worker's
existing STATE salt. Readback requires the same worker boot, unchanged system
volumes, matching provider attachment, exact configuration and the unlocked
partition on the intended parent disk. If apply or readback ends without a
receipt, use
`observe-prepared-attached-v2-capacity:<worker>:<preparation run>:<source SHA>`.
The observer requires a terminal original attempt and reads the encrypted
device twice against the original immutable intent and its pre-write system
layout. It returns the preparation digest without repeating the Talos patch.

Register one prepared device with
`register-attached-v2-capacity:<worker>:<preparation run>:<source SHA>:<preparation digest>`.
The operation rechecks the original preparation, provider attachment and live
encrypted partition. An interrupted attempt also requires the original
pre-write layout to match. It registers the disk with scheduling disabled and seals
its identity after Longhorn reports the expected empty block disk and usable
capacity. Registration requires at least 56 GiB of usable space and reserves
room for filesystem initialization before the full 35 GiB copy. The disk stays
in its worker's original failure domain. Placement admission and application
performance require separate protected checks.

Enable one sealed disk with
`enable-attached-v2-capacity:<worker>:<registration run>:<source SHA>`.
Use `registrationRun` and `registrationSource` from the registration result.
A retry that verifies an existing seal reports the original registration identity.
The operation rechecks provider custody and all reviewed disks, then tests
whether the planned 35 GiB Coroot recovery can fit across the three existing
worker domains. It may include a second sealed disk in that calculation and
changes only the selected worker. The result reports whether the current
enabled disks can already place the recovery. The recovery itself rechecks
capacity immediately before allocation.
An interrupted enable leaves a pending scheduling marker. Recovery workflows
hold until a new protected enable run verifies that the earlier run ended and
disables the same disk before rechecking capacity. Disabling scheduling preserves
replicas already placed there. The disk qualifies as enabled only after the
protected check records verified scheduling on the same Longhorn Node.

Keep the attached-disk recovery readers deployed during a storage rollback.
Before reverting to a release whose readers require the original disk layout,
withdraw each sealed disk with
`withdraw-attached-v2-capacity:<worker>:<registration run>:<source SHA>`.
It disables scheduling first. If there are replicas, backing images or
unaccounted storage on the disk, leave the compatible release active, use a
reviewed evacuation, and retry after checking redundancy. The withdrawal
removes only the empty Longhorn registration and reads back the original
layout. It retains the registration receipt and encrypted provider disk.
Finish any interrupted registration under the compatible release so it can be
withdrawn using its verified seal.

Filesystem and CSI recovery probes follow separately under platform#5809.
They must verify restored bytes, persistence after reattachment and owned scratch
cleanup before any application cutover. This activation operation has no data
movement or probe entrypoint. All original application volumes and historical
recovery states remain protected.

For the unused temporary-worker route (platform#5787), finish the client refresh and the
cleaned V1 baseline first. Select `prepare-unused-temporary-worker`, `temporary-v1-1` or
`temporary-v1-2`, and the matching confirmation `prepare-unused-longhorn-v2-temporary-v1-1`
or `prepare-unused-longhorn-v2-temporary-v1-2`. Each selection is resolved from the complete,
reviewed two-member V1 pool and one-member V2 pool. This preparation operation
admits only the two V1-born workers.

This operation wipes **only the selected temporary worker's EPHEMERAL partition** and reboots
it. Its separate journal binds the original node UID, provider and hardware identities, boot,
encrypted partition UUID, and native storage commitments. It requires unregistered, fenced
Longhorn storage with no placed replicas, complete native parent-directory and block-resource
inventories, and no allocated raw partition. Only the recognized engine, metadata, log and
socket cache directories, and the V2 instance manager's `instance-manager` state directory
(its SPDK CPU-isolation mask), may remain; a replica entry, backing images, any file, unknown
entry, incomplete read or changed identity holds the run. The original encrypted partition is checked
before each parent listing. A missing replica-path error is never interpreted as empty storage.
An allocation in `failed` state qualifies only when its previous phase was `waiting` or
`missing`, its type is a partition, every allocation size, location and identity field is
empty, and complete physical discovery contains no raw or other user partition. A failure
after locating, provisioning or opening a device holds the run. Provider error messages do
not establish absence. These checks accompany both parent reads and the unchanged API,
hardware, boot and original-partition bindings; observation-only receipts grant no reset clearance.
All three temporary workers receive owned scale-down protection before the selected worker is
cordoned. Drain uses eviction and respects disruption budgets. Two fresh storage observations
after drain precede the recorded reset intent.

For new preparations, the native original partition must show at least 200 GiB. After drain
and a fresh empty-storage read, the workflow applies the 144 GiB raw profile without rebooting
the selected worker. It checks the loaded configuration and repeats the native empty-storage
read before recording reset intent. The profile retains a 40 GiB minimum for EPHEMERAL and
keeps both encryption keys locked to STATE. Existing journals retain their recorded geometry.

A replacement with a verified, already provisioned 144 GiB raw partition uses a fixed
149 GiB EPHEMERAL maximum. The preparation journal records this profile before the machine
configuration changes. A workflow revision predating the fixed-profile reader refuses the
journal before taking ownership. If main is rolled back while that record exists, keep the
owned cordon and capacity pins. Restore a reviewed revision that reads the fixed profile
through the ordinary merge path. Use the existing read-only recovery observation for a
recorded reset, then resume with the original preparation confirmation. Leave the journal
and partition configuration intact while restoring the compatible workflow.

An uncertain reset response never causes a second reset. A new boot and encrypted EPHEMERAL UUID,
the exact encrypted raw size bound by the journal, loaded configuration and huge-page readiness
must be observed before releasing the owned cordon. If a deployment reapplied the standard
configuration, recovery can restore the staging profile in place only after verifying the
rebuilt disk, the owned cordon and capacity pin, and current storage safety. Recovery reads
the restored configuration before releasing the worker. CPX42 workers use a separate profile
with more space for the root filesystem. The raw disk remains unregistered and fenced;
storage activation and volume migration follow separately. Original storage replicas remain on
the permanent workers throughout this preparation route.

For the V2-born worker, use `prepare-retained-temporary-worker`,
`temporary-v2-1` and `prepare-retained-longhorn-v2-temporary-v2-1`.
The protected operation verifies the original 96 GiB raw partition and STATE
extents before draining. It accepts either the original profile with no
staging declaration or the complete distinct 144 GiB staging profile and a
40–44 GiB EPHEMERAL range. After the owned drain, it loads the reviewed
staging profile without a reboot if needed. A partial profile or an
unconfirmed write stops before the original mapper is closed. On resumption
it reads back the layout and retained extents before proceeding.
It records reset intent only after complete native reads show the old raw
configuration, volume status and partition holders cleared while the physical
extents remain.

After the EPHEMERAL-only reset, the worker must report a new boot, a replaced
encrypted EPHEMERAL partition and a separate encrypted staging partition.
The workflow reopens the original mapper only after rechecking the retained
extents. It requires the same extents and an open original mapper before
recording preparation complete. A lost reset response permits observation
of recovery only. The original mapper remains outside Longhorn scheduling.

When a replica-directory observation holds, `inventory-storage-root` inspects the fixed
parent `/var/lib/longhorn` directory. Use the same fixed node selections with the matching
confirmation `inventory-longhorn-storage-root-<selection>`. It brackets two complete native
metadata listings with the same node, hardware, boot, API-inventory and source checks.
The receipt reports counts, known directory-presence flags and a metadata digest; it grants
no reset clearance. A file named `replicas` remains distinguishable from a directory with that
name. Closed native failure categories identify transport, metadata or entry-validation holds
without printing provider errors, file names or file contents. A failed replica listing never
becomes an empty listing, and parent observations do not establish historical recoverability.

Dispatch only the merged workflow on `main`. Run `refresh-clients` promptly after
`talos/workers/enable-longhorn-v2.yaml` deploys. That configuration requests the pages;
the refresh must prove the actual allocation before changing kubelet capacity. Until
capacity is refreshed, kubelet can still count reserved pages as free memory, so an
unrelated kubelet restart could reject Pods.
Select `refresh-clients` with
`refresh-longhorn-v2-clients`. It verifies the live host allocation and that each kernel module is usable, loaded or built in,
restarts only kubelet where capacity is stale, and requires every worker to report
2 GiB of 2 MiB huge pages. Containers and disks are preserved. Kubelet would reject
any Pod that no longer fits once huge pages count, so when a permanent worker's Pods
request too much, it first moves the fewest Pods that make them fit, largest first. Only a
Deployment Pod with another Ready replica qualifies, so its workload keeps serving. It
also needs no data of its own (no claim, scratch or host volume), no node pinning or
required placement rule, and to be outside the cluster, storage and Flux namespaces. When those
Pods are not enough, the vulnerability scanner `kubescape/kubevuln` moves too, even as a single
replica: it serves no traffic and its next scheduled scan repeats the work. The worker
stays cordoned, under a `longhorn-v2-refresh-<worker>` ownership annotation, until kubelet
reports the smaller allocatable; otherwise moved Pods could return. Each move is an
eviction, so disruption budgets decide, and the next Pod leaves only once the workload is
back at its Ready count. It holds before cordoning when the qualifying Pods cannot cover
the difference, no other schedulable worker has the memory, or the worker is a
migration-pool node, which never moves Pods; such a hold stops the run before any later
worker, so reduce requests or move those workloads by a reviewed change first. A move refused after retries, a replacement
that never turns Ready, or a Pod that came back releases the cordon with no restart. An
unproven restart keeps the cordon, and so does an interrupted run, which fails the next
deployment's node readback: dispatch `refresh-clients` again. It adopts only that worker's
own cordon. Once kubelet reports the smaller allocatable it releases that cordon before the
roster and volume checks; otherwise that worker goes first, after those checks, so unhealthy
storage leaves the cordon in place until it recovers. A later run that holds before restarting
releases the earlier cordon.

The restart holds under node pressure, and when Pods that landed since the first measurement
no longer fit. For two minutes after kubelet reports its new capacity, a rejected Pod or a Pod
that was running and has gone fails the run and keeps any cordon. Ordinary Pod churn can trip
this too; check the worker, then dispatch again.

Dispatch a refresh while the platform merge queue is empty, and hold the agent lanes' own
platform enqueues until the run ends. Prefer 00:00–06:00 UTC outside the 02:17 UTC backup.
The refresh checks current main before cordoning, every eviction attempt and the kubelet
restart. If main moves before a restart attempt, the refresh releases only its own cordon.
An unproven restart keeps the cordon for a new first-attempt main run to adopt after the
earlier run finishes. A proven restart follows the normal release path.

Next select `benchmark-v1` with `benchmark-longhorn-storage`, before enabling any
temporary replica storage. It holds until every permanent worker reports its huge pages,
so run `refresh-clients` first. The pinned fio 3.41 image runs eighteen 4 KiB direct
I/O trials on a disposable volume with three permanent CX43 replicas and client
worker 3: random read, random write and 70:30 mixed I/O, queue depths 1 and 32,
three 30-second trials after a 10-second ramp each. CPU limits, throttling, IOPS
and p99 latency are recorded. The receipt also captures the admitted client CPU
allocation and each permanent worker's actual instance-manager image, CPU
request and limit. Storage health is read every minute during the trials, and a scratch
replica rebuilt at any point is detected from its identity. Three unproven reads in a row,
from failed reads or a volume staying unhealthy, hold the comparison, so a shorter fault on
another volume can go unseen. Other changes during the trials hold it too. fio keeps running
until it finishes or reaches its deadline.

A receipt records these checks, and it does not prove nothing else disturbed the trials: only
rebuilds, volume health and the recorded configuration are observed. Scratch objects are excluded
from backups. Compare receipts knowing that, and avoid dispatching around the 02:17 UTC backup,
whose load on the same disks is not measured. V2's necessary CPU reservation is reported alongside the V1 context;
the comparison does not assume the engines have identical CPU costs.
A completed receipt requires healthy storage and explicit cleanup of the recorded
scratch Pod, network policy, claim, retained PV, backend and class. Both phases use
the GitOps-managed `longhorn-benchmark` namespace. The workflow records its UID and
leaves the namespace in place. An incomplete run, including one that reaches the
Pod's 25-minute deadline, holds with its journal and resources preserved for explicit recovery.

Run `benchmark-v2` after every volume uses V2. The scratch volume needs one
replica on each of the three baseline workers for the entire run. Production
volumes can use any of their qualified storage workers. The run requires the
baseline's hardware, OS, huge-page allocation and fio workload. Compare the
three-trial medians and latency alongside CPU throttling, backing disk types
and concurrent platform load. Report the measured change for that configuration.

Each Kubernetes patch tests the observed UID and resource version, and Pod evictions
carry a UID precondition. Talos reads must report the same hardware UUID as the selected
Kubernetes worker before host configuration can be trusted or a host command can run.

## Benchmark retirement safeguards

The V1 benchmark requires the exact reviewed retirement image, including its
release tag and immutable digest. The default setting and each selected manager
declaration must agree with that image; a matching tag shape, older publication
or digest-only declaration does not qualify. Containerd may report the approved
running image by repository and digest without its tag. Publication and admission
rules alone do not prove that this runtime has been adopted.

Recovery builds per-run admission policies from all seven original resource UID receipts. One
protects the retained PV's original claim and backend handle; one keeps the original backend
detached after its Kubernetes status clears naturally; and one keeps the recorded engines,
replicas, frontends and attachment objects stopped under a fresh recovery checkpoint. These
policies permit normal stopped-state and finalizer updates, and reject replacement identities,
new attachments, restarts and changes to the original ownership chain.

The builders return unbound policies. A recovery workflow still needs complete dependency
inventories, activation proof on every serving API server, UID/resource-version checkpoint
writes, and direct instance-manager observations under stable controller and process identities.
The instance-manager registry is an observation of native runtime state, not an independent
disk or kernel audit. The builders and stopped-state checks alone do not authorize backend
retirement. Complete that recovery path before dispatching a benchmark.

`recover-unstarted-v1-benchmark` recovers a stopped workflow whose fio Pod
never scheduled and whose claim never bound. Leave `node` and `database`
empty and confirm `recover-unstarted-longhorn-v1-benchmark`. The procedure
verifies the latest original workflow attempt is terminal, reads back the
original objects and refuses any PV, backend or attachment. It uses the
observed resource versions to remove only the recorded scratch assets.
The original journal is archived in an immutable ConfigMap. The protected
workspace remains available for a fresh benchmark.

`recover-bound-v1-benchmark` handles an unmeasured V1 run whose original
fio Pod failed after its retained scratch claim bound. Leave `node` and
`database` empty and confirm `recover-bound-longhorn-v1-benchmark:<run-id>`.
The workflow verifies the original workflow is terminal, archives its
unchanged run evidence, and removes only its recorded scratch objects. It
waits for native detach and PV release and uses the same per-API admission
fences and instance-manager seals as normal V1 cleanup. A missing asset
requires a matching deletion intent. An ambiguous fence creation or a changed
runtime epoch holds recovery. A cleaned failure is never a usable baseline.

Protected runs verified both recovery paths and established a fresh V1 baseline.
[Unstarted recovery](https://github.com/devantler-tech/platform/actions/runs/45200043233),
[bound recovery](https://github.com/devantler-tech/platform/actions/runs/45247772394),
and [fresh benchmark](https://github.com/devantler-tech/platform/actions/runs/45260798550).

New V1 benchmarks use the first permanent worker and check its free requested
memory before creating scratch resources. The V2 comparison uses the worker
recorded in its completed V1 baseline. Existing baselines retain their original
third-worker placement.

## Disposable recovery source

`prepare-native-v1-seed`, confirmed with `prepare-longhorn-native-v1-seed`,
prepares only the source half of a filesystem recovery canary. Leave `node` and
`database` empty. It requires the cleaned V1 baseline, three healthy copies of
every Longhorn volume, the original approved retirement-manager epochs, and an
already available four-GiB scratch budget. The source Pod's memory request must
fit on the first permanent worker before scratch creation. The procedure changes
no reservation.

The fixed `longhorn-benchmark` workspace must be empty. The daily Velero schedule
explicitly excludes it. Other schedules may instead select only named, unrelated
namespaces with cluster-scoped resources disabled and no resource policy. The source Pod and
claim opt in only their `data` filesystem volume for this run's separately
selected Backup. The procedure writes and verifies a 128-MiB payload, sentinel
and checksum. It refuses restored, cloned, encrypted or differently bound
source storage.

The existing default Velero destination must be Available, ReadWrite and recently
validated. No Longhorn backup target or credentials are added. A seven-day Backup
selects only this run's Pod and claim, with CSI snapshots, data movement and
cluster resources disabled. Native completion, exactly one complete Kopia
transfer, its source Pod UID, snapshot ID and the original Ready repository UID
and spec are required. A completed Backup by itself does not establish data
transfer. The same evidence is checked again before source retirement and after
local cleanup.

`longhorn-v2-native-seed` retains the original resource identities and each
conditional phase transition. Uncertain creates or journal writes stop without
retrying or adopting objects by name. Cleanup uses the V1 benchmark's original
runtime, serving-API fences and physical retirement proof, then removes the run's
replica tags. It leaves the remote backup and workspace intact. An interrupted
run preserves its journal and assets for a separately reviewed recovery path.

`SOURCE_CLEANED` confirms the retained V1 backup and retirement of its source.
After temporary V2 registration completes, run `restore-native-v2-seed` with
the confirmation `restore-longhorn-native-v2-seed`. Leave `node` and
`database` empty. The first-attempt main workflow binds the three registered
raw disks to their original preparation and activation records and provisions
a fresh V2 claim.

Velero restores the original Kopia filesystem snapshot to that claim. The
workflow verifies the original payload checksum, writes a fresh token, and
detaches the first consumer. It reattaches the same claim on a second qualified
worker and verifies both payloads. It retains the backup, journal and canary
resources for readback. An uncertain write holds the run for explicit recovery.
Application cutover and performance measurement have their own acceptance steps.

When a restore stops at `restore-owned` after a complete Velero transfer, use
`resume-native-v2-seed-restore` with `resume-longhorn-native-v2-seed:<original run ID>`
and leave `node` and `database` empty. The protected main workflow requires the
original failed first attempt, the retained backup, and the same healthy V2 claim
and first consumer. It records one continuation on the original journal, then
verifies the payload and reattachment. Preserve both journals and the canary
if the continuation stops.

If the original Pod reached its deadline after the completed transfer, the
same continuation can replace that disposable Pod after proving the original
V2 volume is detached. It retains the original Velero transfer and Pod
identities and verifies the recovered bytes on the replacement before moving
the same claim to a different worker.

The workflow checks memory headroom when choosing the reattachment worker.
If the recorded second Pod remains unassigned because of insufficient memory
and its first workflow attempt fails, use `resume-native-v2-reattach` with
`resume-longhorn-native-v2-reattach:<original run ID>:<failed continuation run ID>`.
Leave `node` and `database` empty. The protected operation verifies the failed
executor and the never-started Pod, replaces that test Pod and checks the
original payload and previously written marker on the remaining qualified worker.

After independently verifying the successful restore and reattachment, select
`reclaim-native-v2-seed` and confirm it with
`reclaim-longhorn-native-v2-seed:<original restore run ID>`. Leave the node and
database fields empty. The operation binds the original off-cluster seed and
the successful first attempt of the restore or its recorded continuation. It
waits for the canary consumer to leave and for the backend to detach. It verifies
admission on every serving API before changing the bound disposable PV's reclaim
policy.

The original claim is removed only after the CSI provisioner has installed its
deletion finalizer. Verify the PV, backend, replicas and attachment references
have retired. The operation removes the canary's policies, class and workload
tags and verifies the seed backup again. The restore and reclaim journals and
the object-store restore logs provide the audit record. If any action cannot be
confirmed, inspect the reclaim journal and the exact recorded resources before
recovering it.

If cleanup stopped after binding both admission policies, confirm the previous
run failed on its first attempt and the original claim remains detached and
Retain-protected. Select `resume-native-v2-reclaim` with
`resume-longhorn-native-v2-reclaim:<original restore run ID>:<failed cleanup run ID>`.
The continuation retains the two recorded policies and bindings. It verifies
fresh admission on each serving API before taking ownership of the existing
journal. It can proceed only from the recorded two-fence checkpoint.

## Prepare a permanent worker

`prepare-worker` rebuilds one permanent worker's local disk so it can hold V2 replicas. It wipes
that worker's `EPHEMERAL` partition and requires the separate permanent-worker safeguards. It is the
fallback route (platform#5582) and nothing on the cluster enables it: it holds with no write until the temporary V1 pool accepts replicas, the worker layout is loaded by Talos, the raw-disk defaults are
on the Node, huge pages are ready and Longhorn's V2 engine is on. The chosen route reuses the unused
temporary workers instead (platform#5787, platform#5809) and never enables V1 replicas on them.

This step no longer starts: it requires the fixed partition sizes that the workers had before, and the
workers now leave 70 % of a new disk to Longhorn. It refuses before it writes anything. A larger
permanent worker gets that room when it is created, so nothing has to be wiped.

Select `prepare-worker`, the worker, and `prepare-longhorn-v2-<worker>`, for example
`prepare-longhorn-v2-prod-worker-1`. The workflow shares the production deployment lock. It writes
a durable journal before requesting evacuation, waits for replica removal, drains through
Kubernetes disruption protections, and makes two complete observations before requesting the reset.
Both attached and retained detached volumes must have three healthy copies on distinct other nodes,
and no unregistered Longhorn data may remain on the worker.

Before the reset, the hardware identity, original `EPHEMERAL` UUID, storage fence and loaded layout
must still match. The only reset selector is `EPHEMERAL`; there is no disk-name wipe and no forced
drain. Recovery requires a changed `EPHEMERAL` UUID and separate, unlocked, state-locked encrypted
partitions of the reviewed sizes.

Every disk-removal retry rereads the owned storage node and requires the same disabled original
disk map and evacuation fence. A changed map or fence stops the procedure; an already empty map
needs no further write. Readiness callbacks and their host/API requests share the recovery
deadline, and a callback cannot establish readiness after that deadline expires.

A held preparation's own cordon does not fail the production deployment's node readback while its
journal names that exact worker and Node UID. The worker must still be Ready and on the desired
image, and any other cordon fails the deployment, so a deploy that may carry the recovery fix is not
evicted.

If a run fails, preserve its `longhorn-v2-prepare-<worker>` ConfigMap in `longhorn-system` and any
owned cordon. Diagnose the hold before dispatching a new first-attempt main run. A new run may adopt
the journal only after GitHub proves its previous workflow attempt is terminal. `reset-requested`
never replays the reset: an uncertain request must produce positive rebuilt state or remain held. If
the reset was never accepted, review a specific recovery rather than deleting the journal or trying
a rerun. A prepared receipt is revalidated against live state.

Prepared means the worker and its encrypted disk layout passed these checks. V2 activation, a
canary, backup and restore, and application acceptance remain separate gates.

Run the local checks with:

```sh
go test -race ./scripts/migrate-longhorn-v2 ./internal/longhornmigration ./internal/longhorninventory ./internal/namespaceinventory
actionlint .github/workflows/prepare-longhorn-v2-node.yaml
zizmor --offline .github/workflows/prepare-longhorn-v2-node.yaml
```

The Go checks make no cluster calls. A clean cache needs network access to the
configured Go module proxy and checksum database. Both native Longhorn admission
proofs share `scripts/testdata/longhorn-admission`. Before running offline,
populate dependencies for this test module and the root module. The retirement
proof builds with a separate deadline before it evaluates decisions.

The workflow's read-only test job runs on PRs that change this tool, and before every manual
dispatch. It does not run in the merge queue. Production credentials are
restored only for a confirmed manual dispatch from main. Host configuration and provider
responses are not printed into public logs.

## Read native replica directories

Select `inventory-replicas`, a permanent worker, and
`inventory-longhorn-replicas-<worker>`. This operation reads the fixed historical
V1 path `/var/lib/longhorn/replicas` through Talos's native List API. It does not
create a workload, execute a command on the node, change a storage record or reset
a partition. It shares the protected workflow's source, first-attempt and
production-lock boundaries.

Complete Kubernetes and Longhorn lists bind the selected worker's UID, hardware,
boot identity, address and filesystem disk registration to every placed replica,
including failed, inactive, stopped and terminating replicas. An unresolved
placement fails the observation. Every native directory is retained even when it
has no Replica or Orphan record. Missing expected directories are counted
separately. The historical fixed path is still inspected when its registration is
gone and no remaining API owner can be resolved there.

The operation requires two identical complete native listings, an unchanged API
projection, independently checked hardware and the actual kernel boot ID on both
sides. Transport errors, error envelopes, partial data, duplicate identities,
symlinks, unexpected file types, path escapes and exceeded response bounds fail
closed. The configured TLS context and one explicitly selected endpoint come only
from the workflow's protected in-memory Talos configuration; there is no default
configuration fallback.

Public output contains counts and SHA-256 commitments, with source and workflow
run identity. Directory names, replica identities and host addresses are not
printed. A failed observation reports a fixed stage name, including source,
identity, listing, consistency and close checks; provider error text is withheld.
This is a pair of consistent observations, not an atomic filesystem
snapshot, backup, proof of historical recoverability or permission to wipe. An
unmatched directory must be investigated and preserved before any rebuild. The
existing preparation operation still requires its separate preservation and
recovery gates; this inventory operation does not authorize it.

To inspect unused temporary capacity, select `temporary-v1-1`,
`temporary-v1-2` or `temporary-v2-1` with the same `inventory-replicas`
operation and `inventory-longhorn-replicas-<selection>` confirmation. These
are ordinal selections from the sorted, complete pool roster in the reviewed
`ksail.prod.yaml`, not hostnames. Both observations must retain every pool
member's identity and boot state. A changed roster holds the observation.

Temporary storage must still be fenced, unregistered and without placed
replicas. Its native listing must be empty and accounted for; unexpected
directories hold the observation. This can inform a later reviewed decision
to reuse capacity for V2. It changes no disk, pool, host setting or volume,
and does not authorize preparing a temporary worker through `prepare-worker`.

## Retain one V1 source before replacing its claim

Use `retain-v1-source` with no worker selection as part of an application
migration. Read the bound application PVC, its PV and the V1 Longhorn volume.
Compute a SHA-256 digest, with no trailing newline, over the colon-separated
values `namespace/claim:claim-uid:pv-name:pv-uid:volume-name:volume-uid`. Supply
`retain-longhorn-v1-source:<namespace>/<claim>:<digest>` as the confirmation.
The digest lets the protected workflow recheck the same identities without
passing UIDs to GitHub Actions.

The workflow changes only the confirmed PV's reclaim policy from `Delete` to
`Retain` and reads the three original identities back. It excludes backup movers,
migration scratch and unbound claims. A lost write response is checked without
repeating the patch. This operation neither replaces claims nor changes storage
classes. Keep the original PV and backend until the application's recovery and
cutover checks pass.

## Retain one Hetzner source before replacing its claim

Select `retain-provider-source` with no worker. Read the original bound
Filesystem PVC and PV plus their `hcloud` StorageClass. Compute a SHA-256
digest without a trailing newline over
`csi.hetzner.cloud:namespace/claim:claim-uid:pv-name:pv-uid:volume-handle:pv-capacity-bytes`.
Supply `retain-hetzner-source:<namespace>/<claim>:<digest>` as confirmation.

The fixed migration namespaces are `kube-system`, `observability`, `openbao`,
`customer-identity` and `business-site`. The provider footprint reader uses the
same namespace set, including the identity and portal databases. Each retention
request still binds one original claim, PV and provider handle; a digest from a
different namespace cannot authorize it.

The workflow verifies the original binding and provider handle, changes
only that PV's reclaim policy, and reads the same binding back. Keep the
retained provider volume until the workload has passed its V2 recovery and
application checks.

## Retire metadata for a missing Hetzner disk

The two fixed scopes are `spire` for the disabled SPIRE datastore and
`openbao` for the superseded snapshot claim. Run
`observe-absent-provider-metadata:<scope>` on current reviewed main. The
observation checks the retained claim and PV, checks for consumers and
attachments, and requires Hetzner to confirm the exact disk is absent.
The OpenBao scope also checks the active V2 snapshot archive and its latest
successful scheduled job.

Use the observation digest with `retire-absent-provider-metadata:<scope>:<digest>`.
The workflow preserves a checkpoint with the original identities, removes the
unused claim, and confirms that the same PV is released with the Retain policy
before removing its metadata. Each Kubernetes deletion uses a dry run and exact
UID and resource version preconditions. Success requires provider absence, both
metadata records gone and the original checkpoint still present.

## Verify a retained Keeper staging disk

Select `observe-coroot-keeper-stage-retirement` with
`observe-coroot-keeper-stage-retirement:<ordinal>:<failed run ID>:<failed source commit>:<archive commitment>`.
Compute the lowercase SHA-256 commitment privately from two newline-terminated
lines. The first is `observe-coroot-keeper-stage-retirement`. The second is
the exact archive ConfigMap UID. For example, with the UID in `archive_uid`,
use `printf '%s\n' observe-coroot-keeper-stage-retirement "$archive_uid" | sha256sum`
and use the first field of the output. Submit the commitment alone as the final
field.

The protected workflow verifies the failed first attempt, its immutable pre-copy
record, the exact retained V2 claim and volume, and two detached observations
with no consumer, attachment ticket, or running engine or frontend. The scope
digest identifies the observed stage. A separate retirement workflow must
recheck the serving Keeper members and protect the disk from reattachment
before reclaiming it.

## Move Coroot ClickHouse members to V2

1. Run `observe-coroot-v2-clickhouse` for the two serving members. Use a
   provider-backed ordinal and its confirmation digest to run
   `stage-coroot-clickhouse-v2:<ordinal>:<digest>`.
2. After `COROOT_CLICKHOUSE_STAGE=VERIFIED`, dispatch
   `migrate-coroot-clickhouse-v2:<ordinal>:<digest>` on current reviewed main.
   The workflow keeps the other replica serving while it verifies clean
   shutdown, copies the filesystem through an isolated pod, and binds the
   retained V2 volume. It checks both SQL catalogs and all three V2 replicas
   before releasing its last fence.
3. Keep the original Hetzner PV and backend until application and backup
   verification accepts the recovered member. The workflow records their
   exact identities and verifies the provider backend is detached.
4. Repeat for the remaining provider-backed ordinal after the first cutover
   succeeds. Do not stage it earlier: a stage taken while both members are
   provider-backed no longer matches and cannot be used. The observation checks the existing V2 member against its
   completed cutover receipt and three healthy replicas, then returns a
   confirmation only for the remaining provider-backed member.

For an interrupted attempt, use
`resume-coroot-clickhouse-v2:<ordinal>:<digest>:<prior-run>` with the exact
terminal run ID. Once the workflow holds the production lock, it authenticates
the current production artifact and verifies the native roots before binding
the next attempt. It can follow a newer signed main only when the reviewed
recovery and storage inputs match. The journal separately records the workflow
revision when the selected runtime revision differs.

When the original claim still has its exact bound provider
PV, `rollback-coroot-clickhouse-v2:<ordinal>:<digest>:<prior-run>` can reopen
that member on the preserved disk. The rollback keeps the staged volume for
inspection. A later cutover requires a newly verified destination.

If the detached stage needs replacement before any shutdown or copy, wait
for the protected rollback to succeed and verify capacity for a new 35 GiB
claim with the old claim still bound. Run
`archive-unused-coroot-clickhouse-stage:<ordinal>:<rollback-run>:<stage-journal-uid>:<cutover-journal-uid>`
on current reviewed main. This writes an immutable record of both journals,
releases their active names, and preserves the bound staged claim and both
serving sources. Retry a partial archive with the same confirmation. After
`COROOT_CLICKHOUSE_UNUSED_STAGE=ARCHIVED`, get a fresh ClickHouse observation
and stage a new volume using its digest.

## Coroot Prometheus staging

Use the evaluation timestamp and confirmation from a protected
`observe-coroot-v2-prometheus` run to confirm
`stage-coroot-prometheus-v2:<timestamp>:<confirmation>`. Leave the node and
database inputs empty. The stage operation rereads the same sample matrix and
serving storage identity, then qualifies an empty 20 GiB V2 volume across three
replica domains. Only its probe mounts the destination. The operation retains
the original serving claim and verifies the destination is detached before
reporting success.

The stage record preserves the exact PVC, PV and Longhorn volume. A new
first-attempt dispatch with the same timestamp and confirmation can continue
a terminal attempt. A changed source, claim or volume holds the operation.
