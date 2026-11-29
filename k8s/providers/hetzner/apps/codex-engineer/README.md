# The Codex engineer lane

One Codex run at a time in its own namespace, signed in with the ChatGPT plan and never billed per
token ([devantler-tech/monorepo#4941](https://github.com/devantler-tech/monorepo/issues/4941), ADR
0015). It is delivered suspended. For now a run does one bounded task that changes nothing: it has no
repository and no GitHub credential.

## What keeps it in

- **Network:** only the hosts in `cilium-network-policy.yaml`, by name, also inside the TLS handshake.
  No address, no local network, no cluster, and no lookup of any other name.
- **Billing:** `api.openai.com` is not reachable, no API key is in the pod, and Codex signs out and
  stops if it finds one.
- **Settings:** model, effort and disabled features are in a read-only file. A run ignores the settings
  the agent could write, and nothing but the sign-in outlives a run in Codex's own folder.
- **Sign-in:** made in the pod by device code and kept on its own volume, outside backups. Codex writes
  a refreshed sign-in back to the same file. Output and transcripts are redacted before they are
  printed or kept, and a text that cannot be checked is not printed.

The agent can read its own sign-in, so a run that sets out to leak it could still send it to a listed
host that takes text. No other credential is there to leak.

## Check without a sign-in

The Job `codex-engineer-probe` runs when this folder is deployed and prints what the pod can reach:
`kubectl -n codex-engineer logs job/codex-engineer-probe`. It also binds the two claims, which the
apps layer waits for.

## Sign in

Start a run. Without a sign-in it prints a link and a one-time code in its log and waits 15 minutes.
Open the link, check that it is OpenAI's, and enter the code. Nothing is copied from another machine.

## Revoke

1. Set `suspend: true` in `cron-job.yaml` and merge.
2. End the session: in ChatGPT's security settings, log out of all devices.
   This is what stops a copied sign-in from working. The maintainer's other sign-ins end too.
3. Remove the file: delete the `sign-in` claim through Git, as *Deleting a protected volume* in the
   repository's `AGENTS.md` says, or sign in again, which replaces it.

Do step 2 first when a leak is suspected.
