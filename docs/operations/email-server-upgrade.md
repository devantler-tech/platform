# Upgrade the mail server to Stalwart 1.2.1

**Done.** 1.2.1 has served since 30 November 2026, 21:30:34 UTC (#6918). The migration,
the setup and the retirement each ended at their first try. The old claim is kept, and
[the way back](#the-way-back) stays. Since then the Pod holds only the new claim: `migrate` and
`retire` are gone from it, and the old claim is kept without a Pod. What this page says
about them is how the switch was made. It says too what a rebuild needs, and what to retire
later.

A 1.x server cannot use a 0.16 store, and damages one by opening it. So production
moves to a new claim in one start (#5387), and the old claim is kept. The overlay
`k8s/providers/hetzner/apps/private-mail-1x` is that start.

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

- **1.2.1** sees the new claim alone. It starts on a finished copy that was served, or that
  has the record of its migration. It refuses an empty claim, an unfinished copy, and one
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
   server is ready, is a whole one.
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
- The spam rules are those of 0.16 until the [rules task](email-secure-defaults.md#spam-filter-rules) ran.
- The rehearsal is over: it needs a 0.16 server and refuses now (`candidate-image`).

### Check the first backup

The daily backup starts at 02:17 UTC. Afterwards, read-only:

```bash
uid=$(kubectl --context oidc@prod -n private-mail get pvc email-data-encrypted-1x -o jsonpath='{.metadata.uid}')
kubectl --context oidc@prod -n velero get podvolumebackups -l "velero.io/pvc-uid=$uid" \
  --sort-by=.metadata.creationTimestamp \
  -o custom-columns='VOLUME:.spec.volume,PHASE:.status.phase,DONE:.status.completionTimestamp,BYTES:.status.progress.bytesDone,TOTAL:.status.progress.totalBytes' | tail -n 2
```

The night needs one receipt, of volume `data-1x`, that is `Completed`, with `BYTES` equal
to `TOTAL` and not zero. There is none of `v2-data`, and the recovery proof needs none.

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

After that the live claims, retained and protected from pruning, are the only copies of the
earlier stores. If a live claim or its volume is lost, so is that copy.

### After a rebuild

**A rebuild does not bring mail back by itself.** The rebuild waits for `apps` before it
restores anything. The new claim is then empty, and 1.2.1 refuses it: that is meant, or an
empty server would take mail. A restore changes nothing about a claim or a Pod that exists.
And the key of the volume is in OpenBao, which is restored after that.

**These steps have not been tried.** They are written from the manifests and the sources of
Velero and Kubernetes.

1. While the rebuild waits for `apps`, stop the server, and suspend `apps` as soon as it is
   Ready, or Flux starts it again. If `apps` does not become Ready, the rebuild ends there,
   and the restores of Velero and OpenBao are done by hand first.

   ```bash
   kubectl -n private-mail scale statefulset private-mail --replicas=0
   flux suspend kustomization apps
   ```

2. Wait until OpenBao is restored and the Secret with the volume's key exists
   ([the key](email-storage-encryption.md#the-operational-key)). A key that was made anew is
   not a problem for the data: the backup holds files, and writes them to a new volume.
3. Delete the StatefulSet. At zero replicas it would adopt the restored Pod and delete it
   in the middle of the restore. Then delete the empty claim, after checking that it holds
   no store: it must be the one this rebuild made, and no server ever ran on it.

   ```bash
   kubectl -n private-mail delete statefulset private-mail
   kubectl -n private-mail delete pvc email-data-encrypted-1x
   ```

4. Create a Velero `Restore` of the newest complete backup from before the loss, with
   `includedNamespaces: [private-mail]` and `includedResources: [pods, persistentvolumeclaims,
   persistentvolumes]`. Choose a backup whose receipt for `data-1x` is
   [whole](#check-the-first-backup). It writes the claim through the restored Pod, so the
   claim and the Pod are restored together. Wait until it is `Completed`, and its
   `PodVolumeRestore` of `data-1x` too.
5. Resume `apps`. Flux makes the StatefulSet again, and the setup checks the store.

   ```bash
   flux resume kustomization apps
   ```

**A backup from before `migrate` and `retire` left the Pod** also holds a Pod that mounts
`v2-data`, and the object of that claim's volume. That volume does not exist on the rebuilt
cluster, and with `Retain` Velero restores the object as it was. So add a resource modifier
to that Restore which removes the volume `v2-data` and the init containers from the Pod, and
afterwards delete the restored volume object, after checking that it names no volume that
exists. Prefer a later backup.

### Prove a restore on 1.2.1

The restore proof reads the 1.2.1 store: it selects the claim, its size and the reader
from the declared image. It has not run in production on 1.2.1 yet. It needs an app
password, which the maintainer makes for it and deletes afterwards:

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
   containers back, and they keep the copy that served and copy nothing.
2. Later the migration's state, which holds settings and credentials, and the backups that
   hold it expire by themselves. It may only go when no copy back to 0.16 is wanted, and
   only after someone saw the served mark (`.private-mail-served`) on the claim: without
   it, this state is all by which the setup accepts the store.
3. 30 days after the switch: `email-data-encrypted` and `private-mail-data`, which is not
   encrypted, and after them `email-data-encrypted-v2`.
4. Then the 0.16.27 profile, image, tests and `select-mail-store`. The 1.x pins move to the
   Dockerfile, and Renovate's bounds change with them. The image can lose `-candidate` from
   its name in a change that also moves its signature and admission rules.

## The way back

There is no automatic one, and after a rebuild none at all: the old claim is then gone. Nothing copies a store any more, and nothing compares the two
claims. The old claim still holds the store of 0.16.27 as it was at the switch, with a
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
