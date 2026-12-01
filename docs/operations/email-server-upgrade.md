# Upgrade the mail server to Stalwart 1.2.1

**Done.** 1.2.1 has served since 30 November 2026, 21:30:34 UTC (#6918). The migration,
the setup and the retirement each ended at their first try. The old claim is kept, and
[the way back](#the-way-back) stays. The rest of this page says how the switch works,
because every start still runs its containers, and what to retire later.

A 1.x server cannot use a 0.16 store, and damages one by opening it. So production
moves to a new claim in one start (#5387), and the old claim is kept. The overlay
`k8s/providers/hetzner/apps/private-mail-1x` is that start.

## What one start does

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
the template that is deployed by then, so a revert or a heal takes effect by itself.

## Which store may start

Files beside the stores decide, before a server opens one.

| Old claim | New claim | 0.16.27 | 1.2.1 |
| --- | --- | --- | --- |
| no mark | empty, unfinished or finished | starts | copies again, then starts |
| retired | finished, or finished and served | refuses | starts, and copies nothing |
| no mark | served | starts | refuses: two histories ([a person decides](#no-mark-and-served)) |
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

This is what was checked before the switch, and before any later attempt.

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
- The daily backup covers the new claim only. Velero 1.18.4 skips a volume that no
  ordinary container mounts (`pkg/podvolume/backupper.go`, lines 302-370), and only
  containers that run before the server mount the old one. The last nightly copy of the
  old store is that of 30 November, 02:17 UTC, kept for 14 days. It is older than the
  switch. The old claim itself stays the only complete copy. The migration's state
  in `.private-mail-migration` holds what the old store held, settings and credentials
  included, and is in the backups too. It stays while a way back may need it.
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

### After a loss of the old claim

A rebuilt cluster, or any loss of the old claim, has no old store to restore, and then no
server starts: `migrate` refuses, because the old store's mark is gone beside a served
copy. Nothing is lost. Restore the new claim, and make step 1 of the retirement below in
the same change: without `migrate`, `retire` and the old mount, the setup accepts the
restored store by its served mark. Never make up an empty old claim to make a start pass.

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

1. When the restore proof passed on 1.2.1, and at the latest when 14 days went by: the way
   back, the mount of the old claim and the containers `migrate` and `retire`. Until then
   a rebuild needs this change first (above). The setup keeps
   `--migrated-store`, which then relies on the served mark. One restart.
2. Then the migration's state, which holds settings and credentials, and the backups that
   hold it expire by themselves. It may only go when no copy back to 0.16 is wanted.
3. 30 days after the switch: `email-data-encrypted` and `private-mail-data`, which is not
   encrypted, and after them `email-data-encrypted-v2`.
4. Then the 0.16.27 profile, image, tests and `select-mail-store`. The 1.x pins move to the
   Dockerfile, and Renovate's bounds change with them. The image can lose `-candidate` from
   its name in a change that also moves its signature and admission rules.

## The way back

Until `retire` ran, a revert is enough.

After it, going back is a decision: 0.16.27 then shows its store as it was at the
cutover, and everything since stays on the new claim. The reviewed revert of the
activation must also remove the retired mark from the old claim. `select-mail-store` then
removes the mark of that one activation, which is named after its claim, and no other. A
later attempt needs a new claim, because 1.2.1 refuses the one it served, so it has
another name and its mark stays. Copy what arrived since to another mail account first,
with a mail app or over IMAP. Upstream's tool can also copy a 1.x store back into a new 0.16
store; no reviewed change does that here.

**The revert takes effect before it is merged.** Its deploy in the merge queue starts
0.16.27, which removes the mark and may receive mail. When that deploy then fails, the
heal publishes the activation again, and 1.2.1 refuses (`no mark` and `served`): mail is
down, and nothing is lost or mixed. Queue the revert again. Do not return to 1.2.1 then,
unless 0.16.27 received nothing.

### No mark and served

Both stores may have received mail that the other does not have. Decide which one goes on,
and copy what only the other has with a mail app or over IMAP:

- **0.16.27:** queue the revert (again).
- **1.2.1, only when 0.16.27 received nothing since.** In this order:
  1. If the revert was ever merged, a change of its own deletes the lines of
     `select-mail-store` that remove the mark. It must be merged **and deployed** before
     the next step. A single change that does both is wrong although its tests pass: they
     read that change alone, and a heal publishes the `main` before it, which would
     remove the mark that was just written and serve the old store.
  2. A reviewed change activates 1.2.1 again and adds, for one deploy, an init container
     before `migrate` that writes the line `retired email-data-encrypted-1x` to
     `.private-mail-store-generation` on the old claim and syncs it. The start then keeps
     the served copy.
  3. The next change removes that init container.
- **Both matter:** go on with one, keep both claims, and copy the rest. Never empty a
  claim to make a start pass.

The old claim is retained. Removing it, its mount and the migration's state is a later
change in two stages.
