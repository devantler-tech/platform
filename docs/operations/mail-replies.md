# Answers to mail nobody answered

A program answers mail in the maintainer's company mailbox that has waited seven days, and flags what looks
like fraud. **It is not deployed yet**: [what is left](#before-it-runs) comes first. Tracked in [#9178](https://github.com/devantler-tech/platform/issues/9178).

Anybody can write a mail, so every mail is treated as an attack. The work is split in two:

| Part | Holds | Cannot |
| --- | --- | --- |
| [`private-mail-bootstrap answer`](../../internal/mailreplies/) follows fixed rules | The mailbox sign-in | Be told anything by a mail: it takes one of three verdicts and at most two short texts |
| A kagent agent, `mail-reader`, reads one mail at a time and gives the verdict | Nothing but that one mail | Use a tool, search the web, or see another mail, a secret, GitHub or the cluster |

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

## Before it runs

1. Pin the new harness image, then add the Agent `mail-reader` without a role, name it in
   `LANE_AGENTS_WITHOUT_TOOLS`, and let only this program call it.
2. Make an app password of the maintainer's account that can read and mark mail, and send it, and store it in
   OpenBao.
3. Set how long kagent keeps the sessions, because they hold the mail. The maintainer decided on 31 December 2026
   that customers' mail may go through the model provider: he asks customers not to send sensitive content.
4. Add the daily CronJob without `--send`. It then judges real mail, changes nothing and logs the counts.
5. Send test mails, among them an attack on the agent and a forged sender. Then add `--send`.

To stop it, suspend the CronJob, delete its running Job if there is one, and check that the pod is gone.
