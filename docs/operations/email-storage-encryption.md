# Email storage encryption

Production serves the mail store from one encrypted volume, the claim
`email-data-encrypted-1x` on Longhorn's V2 engine with three replicas. The server
starts only on a copy that the migration finished, and never on an empty claim
([the upgrade to 1.2.1](email-server-upgrade.md#which-store-may-start)).

## What is protected, and what is not

| What | Protected by |
| --- | --- |
| The stored volume: every replica on every disk, and a disk that leaves the cluster | dm-crypt/LUKS beneath the filesystem, with the operational key |
| Mail on the way to and from other servers and mail apps | TLS, not this volume |
| The daily backup | The backup repository's password and the object storage's access control. The volume's key protects nothing there |
| The three earlier copies below | Two by the same operational key, one by nothing but access to the cluster's disks |

- **Not protected:** a running server. Whoever administers the cluster, reads its
  memory or signs in to the mailbox reads the mail.
- **Messages themselves are not encrypted.** The server and ordinary mail apps read
  ordinary messages, so no mail app needs a certificate or key of its own (S/MIME or
  OpenPGP). The server can encrypt stored mail per account; that is not used here.
- **The backup is file level.** Velero's node agent reads the mounted, already
  decrypted store, and Kopia encrypts what it uploads. Restoring it needs the backup
  repository's password and read access to the backup storage, and writes to a new
  volume with a new key ([what the restore proof shows](../../scripts/verify-email-data-recovery/README.md)).

## The operational key

The operational passphrase resolves from the declared Email record in OpenBao
through a namespaced store and a dedicated role. That role is bound only to the
existing Email service identity and reads only this key record, with no account
credential access, writes, metadata enumeration or default policy. Without the
default policy, the role's policy itself grants the token lookup that External
Secrets uses to validate the store, and the token's own revocation. The shared
External Secrets role gains no permission.
The bundle never generates a replacement when that record is missing. External
Secrets materializes the CSI-required Kubernetes Secret, retained independently
of its controller object and immutable once created. A changed source value
therefore reports an error instead of replacing the in-use key. The Email
container receives no key mount. The three
node-side references cover initial staging, publishing and filesystem expansion;
the class adds no controller-side secret reference. A missing or wrong key can
prevent a detached volume from mounting again. Retention is not a backup, and
changing the stored passphrase is not a supported rotation procedure.

OpenBao recovery must work independently of this cluster. The approved recovery
credential in synchronized iCloud Keychain protects that independent recovery
path; a key stored only in OpenBao would not resolve an OpenBao bootstrap loss.
The key record was restored from an independent backup of OpenBao and compared
privately (#5540; runs 40868827752 and 41732028996).

## How it got here

1. The key was established without overwriting anything, then recovered from
   independent custody (#5540).
2. An isolated canary showed the mechanism on the deployed versions: V1 in run
   40874287889, V2 in run 45860093178. Each read its data back after a remount and
   refused a missing or a wrong key.
3. The maintainer chose a verified copy over a full restore test before the cutover
   (14 November 2026, which closed #5578 as a gate). The store was copied while the
   server was stopped, and every entry's type, mode, path and checksum was compared
   with the original before the copy could serve (#5387).
4. The store was copied to the V2 engine in the same way and serves from there
   (#6690). #6713 detached the V1 copy.
5. A backup of the encrypted store was restored into an isolated, encrypted copy and
   compared (#6256, run 46271434127).
6. The server moved to Stalwart 1.2.1, whose store is another format: it was copied to a
   new claim with the same key and compared, and serves from there since 30 November 2026
   ([how](email-server-upgrade.md), #6918).

## The earlier copies, and going back

Three earlier copies are kept with `Retain`. No pod mounts them, and the daily backup
leaves them out ([what older backups hold](email-server-upgrade.md#what-the-backups-hold)).

- `email-data-encrypted-v2`: the store of 0.16.27 until the switch, on the V2 engine, with
  the same key. A mark beside it keeps every server from starting on it.
- `email-data-encrypted`: the first encrypted copy, on the V1 engine, with the same key.
- `private-mail-data`: the original store. **It is not encrypted** and holds the mail
  up to the first cutover.

Neither holds anything that arrived after it was left. Going back to one loses every
change the serving store has seen since: new, edited and deleted messages, calendar
entries and contacts. No supported tool merges two stores, so a return is a last
resort and needs its own reviewed change. A damaged serving store is recovered from
the daily backup instead.

Removing a copy needs its own decision and a verified removal. The `private-mail`
namespace and all four claims are retained if their configuration is removed.

References: [Longhorn 1.13 volume encryption](https://longhorn.io/docs/1.13.0/advanced-resources/security/volume-encryption/),
[Longhorn storage-class parameters](https://longhorn.io/docs/1.13.0/references/storage-class-parameters/).

## Recovery verification

The protected production check on 26 October 2026 returned
`MAIL_STORAGE_RECOVERY=PASS` for ownership of the retained mail storage after
the failed deployment. [Recovery run](https://github.com/devantler-tech/platform/actions/runs/40363885703/job/121716241757)

After a failed rollout, the production pipeline runs the
[shared Flux orphan check](../../scripts/check-flux-orphaned-objects.sh) to
verify that recovery left no objects from that rollout outside Flux inventory.
Use the [Email data recovery procedure](../../scripts/verify-email-data-recovery/README.md)
to verify backup and restore, and the canary below to verify storage encryption.

## Isolated native storage canary

`Verify Email Storage Canary` is a manual, first-attempt, explicitly confirmed
workflow on reviewed `main`, protected by the production environment and the
production mutation lock. Its driver refuses other dispatch contexts before
reading the cluster. It checks Longhorn 1.13.0 and Talos 1.13.12; a version change
requires reviewing that binding before another run.

The workflow creates one invocation-owned namespace, a default-deny network
policy, a separate StorageClass, one 1 GiB test claim with three replicas, and a
random test-only key. It uses the production encryption parameters with its own
node-side key references. Its test class deliberately uses `Delete`, so cleanup
can remove the synthetic volume. The retained Email class remains `Retain`.
No serving claim, OpenBao record or operational encryption key is selected.

Use `verify-email-storage-canary` for the V1 canary or
`verify-email-storage-v2-canary` for the V2 canary. Before the V2 run, verify
three registered raw disks have capacity for the disposable claim. The V2 proof
requires the enabled data engine and three running replicas of the same
encrypted volume on distinct nodes and disks.

The test writes ordinary synthetic content, proves the actual CSI claim and
Longhorn encrypted-volume identities, and reads the same content after detach
and remount. It then removes the test key and requires a specific missing-key
mount error on the current pod. A different random key must produce the native
incorrect-passphrase error. A generic pending pod is insufficient evidence, and
the pod must remain unstarted throughout a 30-second refusal observation.
Restoring the original test key must recover the original content.

All resources are created with unique run names, without adopting existing
objects. Deletion uses a server-side UID precondition and must be followed by
observed absence. Cleanup waits for the test PV and Longhorn volume to disappear
before removing the key and namespace. An uncertain creation, replaced resource
or failed cleanup produces `UNVERIFIED`, retaining identity rather than guessing.
Do not rerun the same invocation to clean up: investigate its reported run ID
through a separately reviewed, ownership-bound cleanup when necessary.

A `PASS` receipt requires all native phases and verified cleanup. It proves the
storage mechanism on this deployed stack. It does not prove recovery of the
operational Email key or restore a company mailbox; those are covered above
(#5540) and by #6256.
