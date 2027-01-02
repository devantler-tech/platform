# Upgrade the mail server to Stalwart 1.2.1

**Done.** 1.2.1 has served since 30 November 2026, 21:30:34 UTC (#6918). The migration,
the setup and the retirement each ended at their first try. Image `acbac312` has served
since 1 December 2026, 05:18 UTC (#6941). The old claim is kept, and
[the way back](#the-way-back) stays. In a later change the Pod lost `migrate` and `retire`
and holds only the new claim, and the old claim is kept without a Pod. What this page says
about them is how the switch was made. It says too what a plan for a rebuild must
respect, and what to retire later.

A 1.x server cannot use a 0.16 store, and damages one by opening it. So production
moves to a new claim in one start (#5387), and the old claim is kept. The overlay
`k8s/providers/hetzner/infrastructure/stalwart` is that start.

## Release notices

Stalwart release to review: `v1.4.0`

Renovate proposes an update to this line when a newer stable 1.x release appears.
Use the proposal to review the release notes and confirm the candidate's publisher
pins, schema and recovery plan. The production upgrade follows the prerequisites
recorded in [#7376](https://github.com/devantler-tech/platform/issues/7376).

## Moving the existing store to 1.3.2

Use the signed 1.3.2 bootstrap from [the candidate publication](https://github.com/devantler-tech/platform/actions/runs/52191691808).
The candidate test opened a copy created on 1.2.1 and checked the reconfigured relay. The
production rollout retains the existing claim and switches the relay to the authentication
object that 1.3 expects. The Web UI is the 2.3.0 asset packaged in that image.

Before queueing, verify the production lane is clear and the latest nightly backup is
complete. Verify a fresh recovery point for the serving mail store, and check sign-in and
the permissions used by the existing accounts in the candidate. Confirm the serving
version, authenticated relay and recovery checks after deployment.

Stalwart rewrites settings on its first start on 1.3.2. Reverting the image can leave the
rewritten store unreadable by 1.2.1. Repair forward, or restore the pre-upgrade recovery point
to a separate claim and verify it before any switch back.

## What the one start did

This is history. Today the Pod has `configure` and the server alone, on the new claim.

| Container | What it does | What it may touch |
| --- | --- | --- |
| `migrate` | copies the stopped old store to the new claim and compares everything | reads the old claim, writes the new one |
| `configure` | the normal setup of 1.2.1; refuses a store that the migration did not finish | the new claim |
| `retire` | writes one file beside the old store, and one beside the new | one file on each claim |
| the server | serves | the new claim |

The rehearsal on a restored backup took 273 seconds to copy, 41 to set up and 35 to
start, with 1,028 MiB that the kernel could not take back. Mail is down meanwhile, and
other servers try again later. The deployment waits 30 minutes for the server.

An init container that fails ends its Pod. The StatefulSet then makes the next Pod from
the template that is deployed by then, so a heal takes effect by itself. This still holds.

## Which store may start

Files beside the stores decide, before a server opens one. Today:

- **1.2.1** sees the new claim alone. It starts on a finished copy that
  has the served mark or the record of its migration. It refuses an empty claim, an unfinished copy, and one
  that someone [went back](#the-way-back) from. It no longer looks at the old claim.
- **0.16.27** refuses the old claim, because it is marked as retired.

### During the switch

This is history, and needs `migrate` and `retire` in the Pod.

| Old claim | New claim | 0.16.27 | 1.2.1 |
| --- | --- | --- | --- |
| no mark | empty, unfinished or finished | starts | copies again, then starts |
| retired | finished, or finished and served | refuses | starts, and copies nothing |
| no mark | served | starts | refuses: two histories ([a person decides](#the-way-back)) |
| retired by another attempt | any | refuses | refuses |
| anything else | | refuses a marked store | refuses |

A copy that no server served is discarded and made again at each start, because the old
server may have received mail since. A copy that may have been served is never discarded.

- **The migration refuses** (it names its step, such as `outbound queue`): neither store
  changed, but 0.16.27 is stopped, so mail is down and a queued message cannot drain. The
  Pod is made again and refuses again until the deployment gives up after 30 minutes, and
  then the heal needs its own minutes. **To end it earlier, cancel the run normally**
  (`gh run cancel <run>`, never a force-cancel, which skips the heal). The heal then
  publishes `main`, and the next Pod that the StatefulSet makes is 0.16.27's: within
  seconds of Flux applying it. Flux may first end the wait it is in, so it is at worst as
  slow as without the cancel. The heal also removes the change from the queue. Let the
  queue drain, or finish what the step names, and queue the change again.
- **The deployment fails after `retire`:** the heal's 0.16.27 Pod refuses to start, so
  mail is down rather than split between two stores. Queue the change again: the new
  server starts on its own store with everything it received. Other servers keep their
  mail for days.
- **A Pod that is neither ready nor failed** (it fits on no node, its image cannot be
  pulled, its volume cannot be attached, its server does not become ready) is not replaced
  by a revert, and mail stays down. It must be deleted by hand.

## Before the change

This is what was checked before the switch. It is history too.

1. No vacation reply is on. The migration does not keep it, and 1.x sends it with an
   empty envelope sender, which is not proven through the relay.
2. The outgoing queue is empty. The migration refuses a queued message, because both
   servers could send it. It also refuses a conversation merge that a stop left behind;
   the old server finishes it at its next start.
   A daily DMARC report of the server's own waits there for up to three hours after it is
   written, so look right before queueing, and wait until it has left.
3. A backup of the serving claim completed today, also the one made by hand: none may be
   running or due. The daily one starts at 02:17 UTC, so do not start between 01:00 and
   04:00 UTC. A backup that runs through the cutover holds the two claims at different
   moments: an old store without its mark beside a served copy, or a copy that is not
   finished. Such a backup restores neither server safely. The next one, made after the
   server is ready, is a whole one. Never restore both volumes from a backup taken before
   the switch finished: with the old store's mark and the served mark both lost while the
   migration's state is still there, a start makes a new copy and discards the new store.
4. The main branch deploys cleanly.
5. The rehearsal of the same image passed on a backup of the same day. It refuses what the
   cutover would refuse, except what arrives afterwards. Its Pod had the same request and
   limit that day.
6. Right before queueing, a node that can attach the volumes has room. Those are the nodes
   that run a Longhorn V2 instance manager:

   ```bash
   for node in $(kubectl --context oidc@prod -n longhorn-system get pods \
     -l longhorn.io/component=instance-manager,longhorn.io/data-engine=v2 \
     --field-selector status.phase=Running -o jsonpath='{.items[*].spec.nodeName}'); do
     echo "$node"
     kubectl --context oidc@prod describe node "$node" |
       grep -E '^Taints:|^Unschedulable:|MemoryPressure|^  (cpu|memory) '
   done
   ```

   At least one node must be schedulable, without `MemoryPressure`, and have more than
   256 MiB of memory and 60m of CPU that are not requested (the two lines with
   percentages, against `Allocatable`). Its memory in use matters too
   (`kubectl --context oidc@prod top node`): the migration grows to about 1.1 GiB, and up
   to 2 GiB.

The request is low on purpose. The migration grows past it, so the node may evict it when
it is short of memory. That Pod has then failed: the next one copies again, and the old
store is as it was. A higher request would make that less likely, and a Pod that fits
nowhere more likely, which nothing repairs by itself.

Nothing checks the live queue by itself. A check that a change could wait for would need
its own way to run in the cluster at that moment, and the queue can still change after
it. Looking at the queue in `/admin` right before queueing is the simpler half.

## After it

- Mail apps keep their passwords. The webmail asks for its sign-in once.
- Calendar and contact apps fetch everything once.
- The daily backup covers the new claim, and no other claim of the server. Its volume is
  copied from the running Pod. See [what the backups hold](#what-the-backups-hold). The
  migration's state in `.private-mail-migration` holds what the old store held, settings
  and credentials included, and is in the backups too.
- The drift check and the recovery proof follow the server by themselves.
- The spam rules are those of 0.16 until the [rules task](email-secure-defaults.md#spam-filter-rules)
  ran. The setup of the image that serves since 1 December plans it.
- The rehearsal is over: it needs a 0.16 server and refuses now (`candidate-image`).

### Check the first backup

The daily backup starts at 02:17 UTC. Afterwards, read-only, with the name of the backup to
check, as `kubectl -n velero get backups.velero.io` lists it:

```bash
backup=<backup name>
uid=$(kubectl --context oidc@prod -n private-mail get pvc email-data-encrypted-1x -o jsonpath='{.metadata.uid}')
backup_uid=$(kubectl --context oidc@prod -n velero get backups.velero.io "$backup" -o jsonpath='{.metadata.uid}')
kubectl --context oidc@prod -n velero get backups.velero.io "$backup" \
  -o custom-columns='BACKUP:.metadata.name,LOCATION:.spec.storageLocation,PHASE:.status.phase,ERRORS:.status.errors'
kubectl --context oidc@prod -n velero get podvolumebackups.velero.io \
  -l "velero.io/pvc-uid=$uid,velero.io/backup-uid=$backup_uid" \
  -o custom-columns='BACKUP:.spec.tags.backup,LOCATION:.spec.backupStorageLocation,VOLUME:.spec.volume,PHASE:.status.phase,DONE:.status.completionTimestamp,BYTES:.status.progress.bytesDone,TOTAL:.status.progress.totalBytes'
```

The backup itself must be at location `default` and `Completed`, with `ERRORS` `<none>` or
`0`: a backup that only partly failed can still hold a completed receipt, and a rebuild
does not use it. It then needs one receipt, of volume `data-1x` at location `default`, that is
`Completed`, with `BYTES` equal to `TOTAL` and not zero. There is none of `v2-data`, and the
recovery proof needs none.

### What the backups hold

The three earlier claims carry `velero.io/exclude-from-backup: "true"`. Without it, Velero
1.18.4 copies a claim that no Pod uses by a CSI snapshot each night, and reports an error
for one that is not bound. With it, neither happens (`pkg/backup/item_backupper.go`, the
label is checked before any action runs). The volume objects are left out too: the daily
backup excludes some namespaces, so it takes a volume object only through its claim.

Every backup expires 14 days after it was made:

- `email-data-encrypted-v2`: no backup after the switch holds its data. The last that does
  is that of 30 November, made before the switch, until 14 December 2026, 02:17 UTC.
- `email-data-encrypted` and `private-mail-data`: in every night's backup up to the last one
  before this label was deployed, for 14 days from that one.

On 8 December 2026 Velero's backups moved to a new location. The nightly backups made before
24 December, all of the above included, have been removed
([#7762](https://github.com/devantler-tech/platform/issues/7762),
[#8304](https://github.com/devantler-tech/platform/issues/8304)). A restore uses a later nightly backup, or one
made by hand, such as the backup the recovery proof below makes. Before relying on one, check its [whole receipt](#check-the-first-backup).

The live claims, retained and protected from pruning, are the only copies of the earlier stores. If a live claim or its volume is lost, so is that
copy.

### After a rebuild

**A rebuild does not bring mail back by itself. It needs a reviewed plan first.** Until then
1.2.1 refuses the new, empty claim, so that no empty server takes mail. No restore of the
production store has been tried this way. Such a plan must respect these facts:

- The rebuild waits for `apps` before it restores anything, and its own full restore runs
  after that wait.
- Velero skips a claim or a Pod that already exists.
- The restored Pod must keep all its init containers. Velero's own (`restore-wait`) holds
  the server back until the files are there, and `configure` refuses an empty claim.
  A store directory that is there but empty, or without its `CURRENT`, as a restore that
  ended early may leave it, is refused only by an image published from this change or
  later. `acbac312` itself starts an empty server on it.
- A StatefulSet at zero replicas adopts a restored Pod and deletes it.
- The volume's key comes from OpenBao, which is restored after Velero's restore.
- The backup must be from after the switch, and hold a [whole receipt](#check-the-first-backup)
  of `data-1x`, with the served mark or the migration's state in it.
- A restored Pod serves as soon as `configure` accepts the store.
- A backup from before `migrate` and `retire` left the Pod also holds a Pod that needs
  `v2-data`, and the object of that claim's volume, which no rebuilt cluster has.

### Prove a restore on 1.2.1

If the nightly backup misses the serving volume, dispatch **Verify Email Mailbox Data Recovery**
on `main` with `verify-email-data-backup`, outside the 02:17 UTC backup window. A pass records
a completed capture of the serving encrypted mailbox volume. Velero retains that backup for 24 hours.

The December 2 protected drill restored the production 1.2.1 store to separate encrypted
storage. It verified messages, mailboxes, calendars, tasks and settings, then verified removal
of the restored copy. [Protected recovery drill](https://github.com/devantler-tech/platform/actions/runs/46935386500)

The December 14 independent restore used read-only access to the offsite archive and
post-quantum recovery material held outside the running cluster. The isolated copy
preserved the existing account identities and data counts after replaying the signed
mail configuration. The temporary encrypted volume was detached and removed.
[Independent restore acceptance](https://github.com/devantler-tech/platform/issues/6256)

The protected workflow selects the claim, its size and the reader from the declared image.

1. Make an app password at `https://stalwart.platform.devantler.tech/account`.
2. Save it as the `prod` environment's secret `EMAIL_RECOVERY_APP_PASSWORD`.
3. Dispatch **Verify Email Mailbox Data Recovery** on `main` with
   `verify-email-data-recovery-preflight`. It writes nothing.
4. When it passed, dispatch it with `verify-email-data-recovery`, away from 02:17 UTC.
5. Delete the app password in the account page, and the secret.

### What to retire, and in which order

Each is a change of its own, and each removal of a claim takes two.

1. Done: the old claim's mount and the containers `migrate` and `retire`. The old claim,
   its mark and its manifest stay. This was safe before a restore proof and before the
   backups of the old store expired, because it deletes no data: reverting it brings the
   containers back. With both marks in place they copy nothing. With one lost they keep the
   served copy or refuse, and never discard it.
2. Later the migration's state, which holds settings and credentials. It may only go when no
   copy back to 0.16 is wanted, and only after someone saw the served mark
   (`.private-mail-served`) on the claim: without it, this state is all by which the setup
   accepts the store. Backups that hold it expire by themselves.
3. Done: `email-data-encrypted` and `private-mail-data`, which was not encrypted, are deleted
   with their volumes (#5582). Later `email-data-encrypted-v2`.
4. Then the 0.16.27 profile, image, tests and `select-mail-store`. The 1.x pins move to the
   Dockerfile, and Renovate's bounds change with them. The image can lose `-candidate` from
   its name in a change that also moves its signature and admission rules.

## The way back

There is no automatic one, and after a rebuild none at all: the old claim is then gone.
Nothing copies a store any more, and nothing compares the two claims. The old claim still holds the store of 0.16.27 as it was at the switch, with a
mark that every 0.16 setup refuses, so a revert of the selection alone starts no server.
Going back is a decision, and loses sight of everything since: that stays on the new claim.

A reviewed change would do it by hand, in this order, once, with each step synced before
the next. Its first container does it, before `select-mail-store`, and mounts both claims
writable, the old one included:

1. Replace `.private-mail-store-generation` on the new claim by the line `gone back`. From
   here on 1.2.1 refuses its own store, so a heal cannot serve both.
2. Remove `.private-mail-store-generation` from the old claim, if it holds
   `retired email-data-encrypted-1x` and nothing else.

The change also selects `../private-mail` and the 0.16.27 image again. Its deploy takes
effect before it is merged; when it then fails, the heal's 1.2.1 refuses, mail is down and
nothing is mixed: queue it again. Copy what arrived since to another mail account first,
with a mail app or over IMAP, while 1.2.1 runs. Going forward again later means a new
claim, and `migrate` and `retire` back in the Pod. Upstream's tool can also copy a 1.x
store back into a new 0.16 store; that was tried on a synthetic store only.

The old claim is retained. Removing it and the migration's state is a later change in two
stages.
