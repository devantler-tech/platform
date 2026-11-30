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
| no mark | served | starts | refuses: two histories, a person decides |
| anything else | | refuses a marked store | refuses |

A copy that no server served is discarded and made again at each start, because the old
server may have received mail since. A copy that may have been served is never discarded.

- **The migration refuses** (it names its step, such as `outbound queue`): neither store
  changed. The heal starts 0.16.27 again. Repair the cause there and queue the change again.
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
3. A backup of the serving claim completed today.
4. The main branch deploys cleanly.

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
activation must also remove the retired mark from the old claim, which
`select-mail-store` then does once. A later attempt needs a new claim, because 1.2.1
refuses the one it served. Copy what arrived since to another mail account first, with a
mail app or over IMAP. Upstream's tool can also copy a 1.x store back into a new 0.16
store; no reviewed change does that here.

The old claim is retained. Removing it, its mount and the migration's state is a later
change in two stages.
