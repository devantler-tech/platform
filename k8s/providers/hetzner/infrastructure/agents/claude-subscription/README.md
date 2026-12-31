# The Claude engineer lane on the subscription

Claude Code in kagent, signed in with the subscription and never billed per token
([devantler-tech/monorepo#4940](https://github.com/devantler-tech/monorepo/issues/4940), ADR 0015). Three
Agents, `agentic-engineer-claude-subscription`, `agentic-engineer-claude-subscription-2` and
`agent-improver-claude-subscription`, share one template and one harness and run on
their [kagent schedules](../../services/agent-schedules/).
The first Engineer is offered a start every 30 minutes at `:20` and `:50` and the second at `:00` and
`:30`, both except from 08:00 to 11:59 and from 19:00 to 21:59. Each has a memory of its own, so both can work at the same time.
A start that finds its memory held ends after ten minutes. An Engineer ends at once
while the week is used too fast (`LANE_PACE_LEAD`, `LANE_PACE_SLACK`). The Improver runs at 06:00 and 18:00
(Europe/Copenhagen).

## Stop it

**Close [devantler-tech/monorepo#5270](https://github.com/devantler-tech/monorepo/issues/5270).** A run
starts only while that issue is open, and one under way ends within about a minute. If GitHub cannot be
read, no run starts, and one under way ends only after ten checks, some ten to fifteen minutes: cancel it
in kagent's UI then. Nothing has to be deployed, and reopening it lets the lane run again.

An Agent bound without a role asks only every five minutes, because it has no GitHub token and GitHub allows
few questions without one. Its run ends within five to six minutes, or after three checks without an answer.

This stops the agent, unless a run's command stopped the watch first: for a run you suspect, cancel it in
kagent's UI too. It does not end a copy of the sign-in, nor a process that a run's command started
apart from the run (*What cannot be prevented*); for those, see *End the sign-in*.

## What keeps it in

- **Billing:** the image's `claude` wrapper removes every variable that could choose an API key,
  another provider or another address, and refuses anything that is not a subscription sign-in. Of
  kagent's own settings file it passes on only the hooks and permissions, so no variable or key
  helper there can bring one back. The project's settings are checked the same way when a run
  starts (*What cannot be prevented*). The key kagent requires is random, and the API-credit lane's
  proxy is not among the addresses the agent's sandbox reaches. Extra usage stays off in the
  account, so a limit stops a run.
- **Network:** Substrate's gateway carries only what the Agent's egress policies name: Anthropic,
  GitHub, the sign-in store, the role's memory store, and the two services of kagent's controller a run
  needs (`allow-kagent`). No address, no local network, no other cluster service. Commands go out
  through the same gateway.
- **GitHub:** the gateway replaces the `Authorization` header of every request that has one with a
  token that can only read `devantler-tech/monorepo` and lives for an hour, so a run never holds it and
  cannot send a token it was handed.
- **Commands:** a run works like the API-credit lane: Claude Code with its normal tools, the
  monorepo's project settings, and the hooks and permissions of kagent's own settings file. Its
  commands can read the sign-in; the maintainer chose that on 6 December 2026, as the form Anthropic
  documents for unattended runs. What they reach is what the gateway allows.
- **Sign-in:** a variable of Claude Code's own process, read from the store when the run starts. The
  store is in `kagent-credentials`, whose Secrets kagent has no right to read; only the store's pod
  mounts it, and only Substrate's gateway may connect to the store, for an agent whose egress policy
  names it. kagent's own controller may change those policies, so this holds as long as it does: a run
  cannot reach the part of it that does (`allow-kagent`). Substrate's credential provider, Flux, External
  Secrets and the other controllers with access to every Secret of the cluster can read it too. Output
  passes through a redactor.
- **An Agent without a role:** an entry in `LANE_MEMORY_STORE_BINDINGS` with only `agent` and `signIn`, where
  `signIn` is the address of this lane's sign-in store. Its run gets the sign-in and nothing else of the lane:
  no plugin, no portfolio checkout, no memory, no record, no GitHub token, no cluster view and no web search.
  It reads the switch at `LANE_SWITCH_URL_WITHOUT_ROLE`, and does not start without it. That address must
  answer with the switch and nothing else, so that such an Agent needs no way to GitHub.
- **Model:** Claude Opus 5.6 (`model-config.yaml`) at `medium` effort, with Claude Opus 5.5 at the
  same effort as its fallback. The effort and the fallback are variables of the harness
  (`kustomization.yaml`). The subscription has an allowance for each model family, and Claude Code
  ends a run when one is used up instead of changing model. So before every turn the wrapper puts a
  one-word question to Opus 5.6: if the answer names a limit, the turn runs on Opus 5.5. Otherwise it
  runs on Opus 5.6, and Claude Code moves it to Opus 5.5 only while Opus 5.6 is overloaded or unavailable
  (`--fallback-model`). An allowance that runs out in the middle of a turn ends that turn; the next
  one runs on Opus 5.5. Both models are Opus, so a limit on the family can stop both. When the whole
  subscription's limit is spent, neither model runs.
  Each turn's transcript says which model serves it: a `[lane]` line where the turn starts, with
  the answer to the one-word question, and another before a reply that comes from another model.
  Two more lines name the effort and, when every figure is known, the tokens of the turn. One Agent can have
  an effort of its own: `LANE_MODEL_EFFORTS` on the harness, for example
  `{"agentic-engineer/some-agent":"low"}`.
- **End of a run:** a scheduled run of the Engineer that stops while the board still has work it can start
  goes on with it, `LANE_SEND_BACK` times at most. When the list of ready work is too short, it fills the list
  first. It does not go on when it finished nothing since the last time,
  after two hours, or when the plan is used faster than planned. Its report says how often it went on and why
  it ended. The Improver and a person's message are never sent on. Without the variable no run is.

## What cannot be prevented

- The sign-in is a variable of the run, so a command the run is talked into can read it and send it to
  a host the gateway allows. End it as under *End the sign-in* if that is ever suspected.
- Such a command can also start a process apart from the run, without the run's mark. Closing the switch
  and kagent's cancel do not end it: it keeps the sign-in and what the gateway allows, and a snapshot
  keeps it. *End the sign-in* takes the subscription from it; the rest lasts as long as its sandbox.
- Such a command can also stop the watch that ends a run when the switch closes, so closing the switch
  may not end that run. Cancel it in kagent's UI too.
- The project's settings are checked when a run starts. A process an earlier run left behind can
  change them before Claude Code reads them, and a command can change them during a run: Claude Code
  applies such a change, a variable or key helper included, to the running session (its settings
  documentation says so). So a run can point itself at another key or address. No key of ours is in
  the sandbox, and the sign-in can already leave as the first point says.
- A request to Anthropic can ask its servers to fetch an address or call a tool. That is part of the
  one service the run cannot do without, so what a run knows could leave that way.
- GitHub is a listed host. Today the run can only read there. Once it may write, what it knows can be
  put in an issue or a pull request, where the trust rules and the review are what is left.
- A command can also write the role's memory store directly, past the lease, and every later run of
  that role restores what it finds there. The restore refuses links, paths outside the memory folder
  and a `.claude` folder, which Claude Code would load as configuration; a note is still data a later
  run reads.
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
4. Record the new sign-in's UTC issue date in [`sign-in-issued-on.txt`](sign-in-issued-on.txt) as
   `YYYY-MM-DD`. The weekly check warns when 60 days or fewer remain.
5. Say that it is there. The External Secret that brings it into the cluster merges then, not before:
   one without its value would hold up production deploys.

## Check it

It was made on 30 November and 1 December 2026 and held both times ([devantler-tech/monorepo#4940](https://github.com/devantler-tech/monorepo/issues/4940)):
a run that was switched off ended, one with the switch closed was refused, and one bounded run was good in
every line. Now each scheduled run is the check: it ends with the outcome of the role's normal work,
the account's usage page shows it on the subscription, and the API workspace shows nothing.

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
