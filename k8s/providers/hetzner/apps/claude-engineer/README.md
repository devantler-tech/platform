# The Claude engineer lane on the subscription

Claude Code in kagent, signed in with the subscription and never billed per token
([devantler-tech/monorepo#4940](https://github.com/devantler-tech/monorepo/issues/4940), ADR 0015). It
has no schedule. For now it is an agent in kagent's UI that a person starts by hand for a bounded test,
with no repository, no GitHub credential and no client work or client data.

## What keeps it in

- **Billing:** the image's `claude` wrapper removes every variable that could choose an API key,
  another provider or another address, and refuses anything that is not a subscription sign-in. The
  key kagent requires is random, and the API-credit lane's proxy is not among the addresses this
  sandbox reaches. Extra usage stays off in the account, so a limit stops a run.
- **Network:** Substrate's gateway carries only what `agent.yaml` names: Anthropic, GitHub without a
  credential, the sign-in store, and the two services of kagent's
  controller a run needs (`allow-kagent`). No address, no local network, no other cluster service.
- **Sign-in:** a variable inside the run, read from the store when the run starts. Output passes
  through a redactor. The agent can read its own sign-in, so a run that sets out to leak it could
  still send it to a listed host that takes text; no other credential is there to leak. Claude Code's
  own session file in the sandbox is not redacted, and it is part of the sandbox's snapshot.
- **Effort:** `xhigh`, set in `harness.yaml`. The harness's own default is `medium`.

## Give it its sign-in

Only the maintainer does this. Before it, the store answers 404 and the wrapper runs nothing.

1. Check that extra usage is off in the account, and that it lists the tokens it has given out with a way
   to remove one (on claude.ai, *Settings*, *Claude Code*). If it does not, stop: do not create one.
2. In a terminal of your own: `claude setup-token`, and approve it in the browser.
3. In OpenBao, store the token at `secret/apps/kagent/claude-sign-in`, property `token`. Never paste it
   anywhere else.
4. Say that it is there. The External Secret that brings it into the cluster merges then, not before:
   one without its value would hold up production deploys.
5. Prove that it can be ended before it is trusted: after a first good run, remove the token in the
   account, start a run, and see that it is refused. Reports differ on whether removing one works. Then
   create the token the lane keeps, the same way. If the run is not refused, stop and say so.

## Check it

Open the agent `claude-engineer` in kagent's UI, start a session, and send the message in `probe.md`.
The run holds when every line ends in `ok`, the account's usage page shows it on the subscription, and
the API workspace shows nothing.

## Revoke

1. In the Claude account's settings, remove the authorisation the token came from, and log out of all
   devices. Anthropic's documentation of `claude setup-token` does not say how a token is ended (read on
   29 November 2026), so check that a run is refused afterwards, and until then treat a copy as valid
   for the year it lasts. Ask Anthropic's support if it is not.
2. Take the External Secret out of Git, delete the Secret `claude-sign-in` it made, and then the value
   in OpenBao. The other way round, the External Secret fails and holds up production deploys. This
   keeps the lane signed out; it does not end a copy.
