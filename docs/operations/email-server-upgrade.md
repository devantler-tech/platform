# Upgrade the mail server to Stalwart 1.2.1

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
- **A Pod that is neither ready nor failed** (its image cannot be pulled, its volume
  cannot be attached, its server does not become ready) is not replaced by a revert.
  It must be deleted by hand.

## Before the change

1. No vacation reply is on. The migration does not keep it, and 1.x sends it with an
   empty envelope sender, which is not proven through the relay.
2. The outgoing queue is empty. The migration refuses a queued message, because both
   servers could send it. It also refuses a conversation merge that a stop left behind;
   the old server finishes it at its next start.
3. A backup of the serving claim completed today, also the one made by hand: none may be
   running or due. The daily one starts at 02:17 UTC, so do not start between 01:00 and
   04:00 UTC. A backup that runs through the cutover holds the two claims at different
   moments: an old store without its mark beside a served copy, or a copy that is not
   finished. Such a backup restores neither server safely. The next one, made after the
   server is ready, is a whole one.
4. The main branch deploys cleanly.
5. The rehearsal of the same image passed on a backup of the same day. It refuses what the
   cutover would refuse, except what arrives afterwards.

Nothing checks the live queue by itself. A check that a change could wait for would need
its own way to run in the cluster at that moment, and the queue can still change after
it. Looking at the queue in `/admin` right before queueing is the simpler half.

## After it

- Mail apps keep their passwords. The webmail asks for its sign-in once.
- Calendar and contact apps fetch everything once.
- The daily backup covers both claims while the Pod mounts both. The migration's state
  in `.private-mail-migration` holds what the old store held, settings and credentials
  included, and is in the backups too. It stays while a way back may need it.
- The drift check and the recovery proof follow the server by themselves.

## The way back

Until `retire` ran, a revert is enough.

After it, going back is a decision: 0.16.27 then shows its store as it was at the
cutover, and everything since stays on the new claim. The reviewed revert of the
activation must also remove the retired mark from the old claim. `select-mail-store` then
removes the mark of that one activation, which is named after its claim, and no other. A
later attempt needs a new claim, because 1.2.1 refuses the one it served, so it has
another name and its mark stays.
 Copy what arrived since to another mail account first, with a
mail app or over IMAP. Upstream's tool can also copy a 1.x store back into a new 0.16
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
- **1.2.1, only when 0.16.27 received nothing since:** a reviewed change adds, for one
  deploy, an init container before `migrate` that writes the line
  `retired email-data-encrypted-1x` to `.private-mail-store-generation` on the old claim
  and syncs it. The next start then keeps the served copy. Remove it in the next change.
- **Both matter:** go on with one, keep both claims, and copy the rest. Never empty a
  claim to make a start pass.

The old claim is retained. Removing it, its mount and the migration's state is a later
change in two stages.
