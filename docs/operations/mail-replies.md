# Answers to mail nobody answered

A program answers mail in the maintainer's company mailbox that has waited seven days, and flags what looks
like fraud. **It is suspended**: [what is left](#before-it-runs) comes first. Tracked in [#9178](https://github.com/devantler-tech/platform/issues/9178).

Anybody can write a mail, so every mail is treated as an attack. The work is split in two:

| Part | Holds | Cannot |
| --- | --- | --- |
| [`private-mail-bootstrap answer`](../../internal/mailreplies/) follows fixed rules | The mailbox sign-in | Be told anything by a mail: it takes one of three verdicts and at most two short texts |
| A kagent agent, [`mail-reader`](../../k8s/providers/hetzner/infrastructure/agents/mail-reader/), reads one mail at a time and gives the verdict | Nothing but that one mail | Use a tool, search the web, or see another mail, a secret, GitHub or the cluster |

The Agentic Engineer and the Agent Improver have no part in it and never get the mailbox.

## What happens to a mail

- **Which mail:** in the inbox for 7 to 21 days, the last one in its conversation, with no answer and no draft.
- **Reply:** only when the server proved the sender's domain (DMARC), answers go back to that same address, the
  mail was sent to the maintainer directly, and no program sent it. It goes to that sender alone.
- **To block:** the mail also shows up in the folder `To block`. Nothing is sent, and nobody is blocked
  automatically. Blocking is the maintainer's decision.
- **Left alone:** every doubt, and law, contracts, complaints, money and private matters.

A mail always stays in the inbox. An answered one also shows up in `Answered by agent`, and the reply is in Sent.
A reply the server refuses stays a draft. When not even the draft could be written, the next run tries again.

## What a reply says

It opens by saying that the maintainer is away and that an autonomous AI agent is trying to help, because the
sender still deserves an answer, and that the maintainer will read it and get back when needed. The agent words
this itself. The program puts a standard opening in its place when the name or the word AI is missing, and
always adds a last line saying that an AI agent wrote it and cannot make agreements.

A reply with a digit, a link, a dot inside a word, an address, a currency sign or markup is not sent. So it cannot carry a price, a
date, a phone number or an account number.

## Limits

At most 20 mails are judged and 5 answered in a run, one reply per conversation, and one per sender in 30 days.
A run stops at once if the agent used a tool. The log holds counts only.

**What stays possible:** a mail can still talk the agent into an odd or impolite sentence to its own sender, or
into leaving a fraud unflagged. It cannot reach anything else.

## How long a mail is kept elsewhere

kagent stores what its agents are told. [`forget-mail`](../../k8s/providers/hetzner/infrastructure/agents/mail-reader/cron-job-forget-mail.yaml)
deletes that every hour, from kagent, its snapshots and its database, once the agent has been done with a mail
for ten minutes. It fails, and so raises an alert, when a mail is still there after three hours. kagent removes a
session itself after a week, and then the job can no longer find its text: fix a failing run before that. The
database has no copy outside the cluster.

The model provider sees each mail under the terms of the subscription. The maintainer decided on 31 December 2026
that customers' mail may go through it: he asks customers not to send sensitive content.

## Before it runs

The agent, its network rules, the daily CronJob [`mail-replies`](../../k8s/bases/infrastructure/stalwart/replies/)
and its access to one record in OpenBao are deployed. The CronJob is suspended and has no `--send`.

1. The maintainer makes an app password for his mailbox on the mail server's
   [account page](https://stalwart.platform.devantler.tech/account), named `mail-replies`. When the page offers
   limited permissions, it needs only: sign in; read, change and create mail; read and create mailboxes; read
   threads and identities; create submissions; send mail.
2. He stores it in OpenBao at `secret/infrastructure/email/replies`, with the properties `username` (the mailbox's
   address) and `password`. Never paste it anywhere else.
3. Then one change pins the harness image that has room for a fifth Agent without a role and binds the mail reader
   to its sign-in in `LANE_MEMORY_STORE_BINDINGS`. With an older image, that entry stops every Claude Agent; without
   the entry, the mail reader refuses to start. The same change adds the External Secret `mail-replies`, pins the
   image with this program and resumes the CronJob. An External Secret without a value holds up deploys. The job now
   judges real mail, changes nothing and logs the counts.
4. Send test mails, among them an attack on the agent and a forged sender. Then add `--send`.

To stop it, suspend the CronJob, delete its running Job if there is one, and check that the pod is gone.
