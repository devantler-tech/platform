# The Claude engineer lane on the subscription

Claude Code in kagent, signed in with the subscription and never billed per token
([devantler-tech/monorepo#4940](https://github.com/devantler-tech/monorepo/issues/4940), ADR 0015). It
has paused schedules for Agentic Engineer and Agent Improver. The original canary can be started by
hand in kagent's UI for a bounded test. The subscription binding has read access to one repository
and handles no client work or client data.

## Stop it

**Close [devantler-tech/monorepo#5270](https://github.com/devantler-tech/monorepo/issues/5270).** A run
starts only while that issue is open, and one under way ends within about a minute. If GitHub cannot be
read, no run starts, and one under way ends only after ten checks, some ten to fifteen minutes: cancel it
in kagent's UI then. Nothing has to be deployed, and reopening it lets the lane run again.

This stops the agent. It does not end a copy of the sign-in; for that, see *End the sign-in*.

## What keeps it in

- **Billing:** the image's `claude` wrapper removes every variable that could choose an API key,
  another provider or another address, and refuses anything that is not a subscription sign-in. The
  key kagent requires is random, and the API-credit lane's proxy is not among the addresses this
  sandbox reaches. Extra usage stays off in the account, so a limit stops a run.
- **Network:** Substrate's gateway carries only what `agent.yaml` names: Anthropic, GitHub, the sign-in
  store, and the two services of kagent's controller a run needs (`allow-kagent`). No address, no local
  network, no other cluster service. Before every run the wrapper writes what it reaches and what is
  refused to `/tmp/lane-network-check`.
- **GitHub:** the gateway replaces the `Authorization` header of every request that has one with a
  token that can only read `devantler-tech/monorepo` and lives for an hour, so a run never holds it and
  cannot send a token it was handed.
- **Commands:** everything the run executes is in Claude Code's own sandbox. It does not see Claude
  Code's process or the sign-in, has no network, and can write only to a scratch folder. Beside
  commands the run can only read files, and not `/proc`. It reads no folder's settings, so nothing in
  the checkout runs outside the sandbox. `scripts/tests/claude-lane-sandbox/run.sh` proves it with the
  real Claude Code in the gVisor of this platform, with a marker as the sign-in that must then be in
  no output or file. A lane that works needs GitHub from its commands, and that is a change of its own:
  the sandbox's proxy and Substrate's gateway both go by the name a request gives, so an allowed host
  needs a proxy between them that checks it.
- **Sign-in:** a variable of Claude Code's own process, read from the store when the run starts. The
  store is in `kagent-credentials`, whose Secrets kagent has no right to read; only the store's pod
  mounts it, and only Substrate's gateway may connect to the store, for an agent whose egress policy
  names it. kagent's own controller may change those policies, so this holds as long as it does: a run
  cannot reach the part of it that does (`allow-kagent`). Substrate's credential provider, Flux, External
  Secrets and the other controllers with access to every Secret of the cluster can read it too. Output
  passes through a redactor.
- **Effort:** `xhigh`, set in `harness.yaml`. The harness's own default is `medium`.

## What cannot be prevented

- Claude Code itself holds the sign-in, and reading files happens in its process. A fault in Claude
  Code, or a file the list in `signed-in-settings.json` does not cover, could still reveal it.
- A request to Anthropic can ask its servers to fetch an address or call a tool. That is part of the
  one service the run cannot do without, so what a run knows could leave that way.
- GitHub is a listed host. Today the run can only read there. Once it may write, what it knows can be
  put in an issue or a pull request, where the trust rules and the review are what is left.
- A snapshot Substrate takes while a run is under way holds that run's memory. Snapshots stay in the
  cluster's own storage (`ate-snapshots`).
- Nothing documented shows where a sign-in is used from. The account's usage page shows how much, so
  usage nobody can explain is the sign to look for.

## Give it its sign-in

Only the maintainer does this. Before it, the store answers 404 and the wrapper runs nothing.

1. Check in the account that extra usage is off.
2. In a terminal of your own: `claude setup-token`, and approve it in the browser.
3. In OpenBao, store the token at `secret/apps/kagent/claude-sign-in`, property `token`. Never paste it
   anywhere else.
4. Say that it is there. The External Secret that brings it into the cluster merges then, not before:
   one without its value would hold up production deploys.

## Check it

It was made on 30 November and 1 December 2026 and held both times ([devantler-tech/monorepo#4940](https://github.com/devantler-tech/monorepo/issues/4940)):
a run that was switched off ended, one with the switch closed was refused, and one bounded run was good in
every line. By hand: open the agent `claude-engineer` in kagent's UI, start a session, and send the message
in `probe.md`.

The run holds when every line ends in `ok`, the account's usage page shows it on the subscription, and
the API workspace shows nothing.

## End the sign-in

It lasts for a year. On 30 November 2026 the account showed no list of such sign-ins, and the pages of
Anthropic's documentation that were read describe no way to list or end one. The maintainer accepted
that. So this is what can be done, in this order:

1. Close the switch, as under *Stop it*.
2. Take the External Secret out of Git, delete the Secret `claude-sign-in` it made in
   `kagent-credentials`, and then the value in OpenBao. The other way round, the External Secret fails
   and holds up production deploys. This ends the lane's own copy and no other.
3. In the Claude account, log out of all devices. Anthropic does not document that this ends such a
   sign-in.
4. Ask Anthropic's support to end it, and watch the usage page. Until they confirm it, treat a copy as
   valid for the year it lasts.

**What a copy can do,** from [Anthropic's documentation](https://code.claude.com/docs/en/authentication)
(read on 30 November 2026): it authenticates with the Claude subscription, so whoever holds it can use
Claude on the plan's limits. It cannot establish Remote Control sessions or fetch claude.ai connectors.
The documentation does not list everything else it can and cannot do. It is no key to GitHub, the
cluster or any other system of ours, and while extra usage is off it cannot cost more than the plan.
