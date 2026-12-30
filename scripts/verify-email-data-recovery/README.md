# Verify Email mailbox-data recovery

The confirmed `Verify Email Mailbox Data Recovery` workflow runs only from an
immutable main revision, on its first attempt, in the protected production
environment. It shares the production deployment lock. It does not move the
serving claim.

Use `verify-email-data-recovery-preflight` to verify the serving claim, backup
configuration, private inventory credential, read-only mailbox session and store
census. This confirmation cannot create a mailbox marker or a restore. A failed
check reports its named stage without request details or credentials.

The declared image decides the serving claim: `email-data-encrypted-1x` (4 GiB) for the
deployed 1.2.1, and `email-data-encrypted-v2` (2 GiB) for 0.16.27, both of the storage
class `email-encrypted-v2`. The previous claim is retained separately
from the serving pod.
The driver verifies the serving pod, claim and backend identity, then imports one
uniquely identified diagnostic message into an unsubscribed test mailbox. JMAP
import does not submit an outgoing message. The account has two-factor sign-in,
so the proof signs in with an app password that the maintainer makes for it,
saves as the production environment's `EMAIL_RECOVERY_APP_PASSWORD` secret and
deletes after the proof. The server stores app passwords with the account, so the
same one opens the restored copy. It stays in runner memory, in no process
environment, and is never installed in the restored pod. It must not come from
OpenBao through an ExternalSecret: deleting an entry that one still reads fails
every production deploy.

The driver also takes a census of the account's store before and after the
backup and again from the restored copy: mailboxes, messages, calendars with
their events, tasks, and account settings (sending identities, Sieve filter
scripts and the vacation response). It reads identities, counts and object
types only, never content, and keeps the counts in memory. An unchanged source
requires equal restored counts; a source that changed while the backup ran
bounds each restored count by its two readings. The receipt names each category
`VERIFIED`, or `EMPTY` where the source held none (for example, no tasks), and
never a count.

Both modes take the first census before anything is written. On the serving
account a census sends no write, and no read that could make the server create
something:

- Calendars are listed only when their change feed names one, and the feed must
  be in the same state before and after the listing. The state the listing
  itself reports is not compared: after a restart it is the collection's last
  change of any kind, so it differs from the feed once an event has changed.
- Sending identities are counted from their change feed. Listing them makes the
  server store what it derives from the account's addresses, so only the
  restored copy also reads each one back.
- An account that never had a mailbox is refused, because querying it creates
  its folders.

A refused census names its part: `source-census-` or `reader-census-` followed
by `mailboxes`, `messages`, `calendars`, `calendar-objects`, `identities`,
`filters` or `vacation`. `reader-census-comparison` means the restored counts
differ from the source's.

A fresh Velero filesystem backup selects the Email pod and includes its related
claim, which the controller needs to capture persistent data. The drill uses the
daily backup's volume policy to skip temporary volumes and checks that the
policy is available before writing a marker. Acceptance requires the exact
data-volume receipt and a completed backup. Velero reads explicitly select its API
group so another installed Backup resource cannot shadow the recovery object.
The restore uses the completed, source-bound Kopia snapshot as bytes;
backed-up pods, hooks, routes and credentials are not replayed. A fixed recovery
server reads a separate encrypted Longhorn V2 volume with a new diagnostic
key. The proof checks the volume's live key binding and three running replicas
on separate nodes and disks.
A single reviewed administration declaration supplies the exact runtime digest
for both source validation and the recovery reader. The declared binary base must
remain compatible with the native datastore proof; missing or changed facts stop
preflight before the diagnostic message is created. The declaration may select the
1.2.1 image by its repository; the publisher must then build that image from the
server proved here. The reader opens only a store of its image's generation: a 1.x
store carries the file `.private-mail-store-generation`, a 0.16 store has none.
Source validation accepts the administration profile and its optional named
client proxy only when every component uses that reviewed bundle. Each component
must be ready with a runtime image identity and a valid restart count. Both are
bound across source-retention reads; API list ordering does not change identity.
A namespace policy denies external ingress and egress. The API client uses only
private Kubernetes port forwarding to IPv4 loopback and never follows redirects.

A successful run reads the exact message identity and content from both stores,
removes only its own source test message and folder with state/identity fences,
and verifies that the serving claim and backend remain unchanged. It then removes
the restored pod and claim, observes both its PV and storage backend absent, and
only afterward removes the diagnostic key and namespace. Created resource UIDs
fence each destructive request; unknown namespace workloads or claims block
namespace disposal. The completed backup deliberately retains its normal
24-hour expiry as a fresh recovery point.

Cleanup recognizes only the four platform-generated network policies whose
specs match this checkout and whose Kyverno labels name the created namespace
UID and expected rule. Standard and Cilium policies are both inventoried;
unknown policies or changed specs retain the namespace and recovery key.
It also recognizes what the platform adds to every namespace: Kyverno's
`default-limitrange` and `default-resourcequota`, bound by their generate
labels to the created namespace UID and to the `add-default-limitrange` and
`add-ns-quota` rules.

Before every disposal step that could remove the namespace, the driver also
reads its complete inventory: every namespaced, deletable resource of every
served API version, metadata only, through the dispatch's private credential.
Each object must be one this invocation created, with its created UID, or one
of the platform objects above. Runtime records about those objects are
accepted by exact kind and served resource: Events, Kyverno policy and
ephemeral reports named after a known object's UID, and Cilium's endpoint for
the created reader. Kubescape's storage is a remote aggregated API; only its
exact `v1beta1.spdx.softwarecomposition.kubescape.io` registration, backed by
`kubescape/storage`, and its workload scan-record kinds are accepted, and only
for this invocation's namespace. Any other object, kind, registration or failed
read retains the namespace and its key. Without the private credential no
recovery starts.

Any failed, ambiguous or interrupted operation is unverified. The driver retains
uncertain resources and keys for inspection instead of retrying, adopting a
replacement or deleting by name. A failure before the backup is requested removes
the invocation's own test message and folder again, also when the run is
cancelled, and reports `cleanup=NOT_STARTED` only when that removal was verified.
Source markers can remain after any later failure, or where the server's answer
to their creation or removal was lost; the receipt then says `cleanup=RETAINED`.
Use the workflow run ID to identify that invocation's diagnostic namespace and
backup, inspect controller completion and resource UIDs, and establish safe
cleanup before removing retained resources. Do not delete storage keys while a
restore operation or encrypted backend may still need them. A workflow rerun is
refused; diagnose before a new confirmed dispatch.

The pass receipt covers message recovery, the store census, encrypted disposable
storage, source retention and disposal of the restored copy. It does not
establish an independent cluster rebuild, archive migration, transport delivery
or OIDC. Those retain their separate acceptance gates.

The backup is file level: Velero's node agent reads the mounted, already
decrypted store and Kopia encrypts it into the backup bucket under the Velero
repository password. Restoring it needs that password and read access to the
bucket, not the serving volume's Longhorn key (`email-storage-key`); the copy is
written to a new volume encrypted with a new diagnostic key. The in-cluster
restore uses the running cluster's repository credential, so this workflow does
not show that an independently held copy of that password opens the backup.

## Check the nightly copy

`verify-email-nightly-copy` needs no app password. It restores the newest copy that the
normal schedule made of the serving claim, at most 36 hours old, into the same isolation,
on a volume with a single replica, and opens it with the server that production runs. It signs in to no serving account: it
reads the company mailbox as the copy's own recovery administrator. Every message's
identity, folders, flags and size must be readable, and the bytes of the newest 50 of at
most 4 MiB each. The census must read every category and agree with the number of messages.

It writes no message, makes no backup and only reads the serving objects. It shows that
the nightly copy restores, opens and is readable, not that it equals the serving store:
only the proof above, with its app password, compares the two. It prints one line with the
copy's age and the durations, and never a count:
`EMAIL_NIGHTLY_COPY=<PASS|FAILED|UNVERIFIED> stage=<step> ... cleanup=<...>`.

## Rehearse the migration to 1.2.1

Production runs 1.2.1 since 30 November 2026, so the rehearsal refuses now at
`candidate-image`: it migrates a copy of a 0.16 store. The proof and its preflight work on
the 1.2.1 store. This section says what the rehearsal did.

`rehearse-email-store-migration` restores the newest production backup into the same
isolation and migrates that copy to a second temporary volume. It only reads the
serving objects. It makes no backup, signs in to no serving account, and is not given
the app password: it reads the copy as the copy's own recovery administrator, and
takes the names that the setup declares from the copy. The setup gets generated
credentials.

1. Select the newest complete receipt of the serving claim, at most 36 hours old.
2. Start the 0.16 reader on the copy, put one diagnostic folder on it, and count it
   and digest its messages. Then remove the reader.
3. `migrate`: with the arguments, paths and 2 GiB of production's activation, the copy
   mounted read-only and, for its scratch copy, 256 MiB of it as
   `/tmp`. Its exit 4 is followed by the setup, which mounts the volume anew and decides;
   the verdict then says `marker_unsynced=1`.
4. `setup`: the candidate's setup with production's arguments and its readback. Only they
   select the version, and they refuse a volume without a finished migration.
5. `retire`: marks both copies as production does. A test compares the arguments, paths
   and limits of setup and the serving container with the
   [production mail overlay](../../k8s/providers/hetzner/infrastructure/stalwart).
6. `server`: the candidate, started as it would serve. The folder, the counts, every
   message's identity and flags and the bytes of the newest 50 of at most 4 MiB each must be unchanged, the
   outgoing queue may hold only reports that this server wrote itself, and the update-rules task must import the pinned rules.

Every step has no egress. The candidate is the digest in `candidate-image.txt`; while
that file is empty the rehearsal refuses. The workflow verifies the publisher's
signature of it before the cluster credential exists, and the cluster verifies it again.

The one line it prints holds counts, sizes and durations:
`EMAIL_STORE_REHEARSAL=<PASS|REFUSED|FAILED|UNVERIFIED> stage=<step> ... cleanup=<...>`.
`REFUSED` (exit 3) is the migration's own refusal before it wrote anything, such as
`migration-outbound-queue`; `FAILED` names a later step.
`refused_rows` counts the lines of the tool's report that were not accepted, as severity,
category, object, scope and reason. Each is a word of `migration-words.txt` or `other`.
The reason `value` is a reviewed loss with another value, and `merge` a conversation
merge that was pending. After either the copies are
removed like after a pass. `UNVERIFIED` comes before there is a migration to judge, or
when the copies of a migration that passed could not all be removed. Cleanup stays subject to the rules above: what
cannot be identified is retained. `server-contents-differ` adds counts of the messages that are
missing, added or differ in each field; `-contents-read-<step>-<kind>` says that the
messages could not be read: `timeout`, `transport`, `limit`, `status`, `method` or `shape`.
Keywords are compared in ASCII lower case, as 1.x stores them. `copy_held_mib` is the
memory that the kernel cannot take back. `target_peak_mib` is what the file system reported at
most, sampled each second, and sizes the new serving claim.

Every object of a proof or a rehearsal is excluded from backups by label, and each
Pod's volumes also by annotation, because the daily backup covers almost every
namespace. A run does not start while a backup that could hold its namespace is not
over (`backup-in-progress`), or when one of the live schedules is due before the
longest run would be over, or cannot be read (`backup-scheduled`).

Local validation is `go test -race ./scripts/verify-email-data-recovery`, `go vet`
and the package's normal lint check. The native Email configuration fixture also
runs the real driver client against the pinned server to exercise message
import, content validation, the store census and safe cleanup. It takes the
census of an account that holds events and tasks, with an app password, from a
restarted server and from the copy in the reader's recovery mode. Production
recovery remains unverified until the confirmed protected workflow itself passes.
The native restored server also uses the reader's generated capability settings,
proving that the pinned executable can start with its required file capability.

To evaluate only the source guard with an existing read-only Kubernetes context,
set `EMAIL_RECOVERY_READONLY_SOURCE_CONTEXT` and run
`go test -run '^TestServingSourceLiveReadOnly$' -count=1 ./scripts/verify-email-data-recovery`
from the repository root. This opt-in reads only the fixed serving Pod, claim
and volume twice. It does not invoke recovery, import a message or create any
resources, and is skipped during normal tests.

To check native backup-resource selection after a retained trial, also set
`EMAIL_RECOVERY_READONLY_BACKUP_NAME` to that trial's
`email-data-recovery-<run>-backup` name and run
`go test -run '^TestReadOnlyVeleroBackupAPISelection$' -count=1 -v ./scripts/verify-email-data-recovery`.
It reads only the selected Velero backup and its volume receipts. It does not
establish a complete datastore backup or restore result.
