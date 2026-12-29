# The OpenAI subscription

Codex in kagent, signed in with the ChatGPT plan and never billed per token (devantler-tech/monorepo#4853,
ADR 0015). Four Agents, the Engineers `agentic-engineer-openai-subscription`, `-2` and `-3` and
`agent-improver-openai-subscription`, share one template. They use the OpenAI providers' harness, `openai`
([harness.yaml](../harness-openai/harness.yaml)); the second and third Engineer use the same one with
[a store table of their own](../harness-openai-2/kustomization.yaml). They run
on their [kagent schedules](../../services/agent-schedules/). The maintainer chose to run it on
the public repositories too (6 December 2026), although OpenAI's guide for unattended Codex sign-ins is written
for private automation.

Each Engineer is offered a start every 30 minutes, all day: the first at `:10` and `:40`, the second at `:25` and
`:55`, the third at `:15` and `:45`. Each has a memory of its own, so all three can work at the same time. The Improver runs at 03:05 and 15:05 (Europe/Copenhagen). An Engineer ends at once while the
plan's week is used too fast (`LANE_PACE_LEAD`); a share of the week stays free for code reviews
(`LANE_PACE_RESERVE`). While the plan's limits are spent, the plan refuses
the runs and each ends at once.

## Change how many Engineers work

Each Engineer has its own line in
[job-schedule-agents.yaml](../../services/agent-schedules/job-schedule-agents.yaml). Its last value, `paused`, is the
switch: `true` leaves the Engineer and its memory in place and starts no more runs, and `false` starts them again.
Pause the highest number first. The third is paused until the workers are spread over their servers (#8969). A fourth Engineer needs an Agent, a store and a line in
[the store table](../harness-openai-2/kustomization.yaml) like the third.

## Stop it

Set all these schedules' `paused` to `true` in
[job-schedule-agents.yaml](../../services/agent-schedules/job-schedule-agents.yaml), and cancel a run under way
in kagent's UI. A run cannot start without the sign-in, so ending the sign-in (*End the sign-in*) stops the
lane too.

## How it runs

- **Codex release:** the harness image installs its own (`CODEX_VERSION` in its
  [Dockerfile](../../../../../../scripts/kagent-harness/Dockerfile)), because a release that does not know the
  model runs it on general settings. The image build fails when the release does not know the model of a
  `model-config.yaml` here, so update the release before naming a newer model.
- **Fast tier:** a paced Engineer run asks for the model's fast tier, which is quicker and uses more of the plan,
  only while the week is far enough behind its pace (`LANE_PACE_FAST` in
  [harness.yaml](../harness-openai/harness.yaml)). Every other run gets the ordinary tier, also when the week
  cannot be read or the setting is missing. The API lane never asks for it.
- **Room for code reviews:** they use the same plan, so paced runs leave them a share of the week
  (`LANE_PACE_RESERVE`) until the line ends (`LANE_PACE_LEAD`). From then on runs may use that too.
- **A week planned as one day, for now:** the line ends 144 hours before the reset, a run may be up to 15 points
  ahead of it when the week starts, and one a single point behind it asks for the fast tier. OpenAI often starts a
  new week early, over these holidays about every day, and what such a week leaves unused is lost. Using a week
  early loses nothing. It only leaves less at the end of a week that does last seven days. Once a week has lasted
  three days again, go back to four days: `LANE_PACE_LEAD` `72h` and `LANE_PACE_FAST` `5`.
  The lead also ends the reserve for code reviews, so for now watch the used share in the runs' reports.

## What keeps it in

- **Billing:** the ModelConfig names no address, and its key is random and never valid, so a request that
  reached OpenAI's per-token API would be refused. A subscription run uses OpenAI's own provider with the
  plan's sign-in in place of the one kagent names ([lane-state](../../../../../../scripts/kagent-harness/cmd/lane-state/signin.go)).
  The API's model proxy is not among the addresses its Agents reach.
- **Network:** Substrate's gateway carries only what the Agents' egress policies name: the plan's sign-in and
  Codex service (`chatgpt.com`, `auth.openai.com`), the sign-in store, GitHub, the read-only cluster view and
  the role's memory store.
- **Sign-in:** one copy, in the store `openai-sign-in` in `kagent-credentials`, whose Secrets kagent has no
  right to read. Only Substrate's gateway may connect to the store, for an agent whose egress policy names it.
  A run takes the store's lease for the whole run, before the role's memory lease, unless it can use a copy (below). Codex refreshes the sign-in in place, and the refresh token it
  replaces can never be used again, so the run saves the refreshed one back under its lease within seconds,
  checks once more at its end on every outcome, and removes it from the run's files.
- **A copy for runs at the same time:** with `LANE_SIGN_IN_SHARE`, such as `5h`, a run whose sign-in still
  lasts longer than that gets a copy without its refresh token and gives the lease back at once. Nothing
  changes the stored one, and no copy can renew it. A run that finds less time left holds the sign-in for the
  whole run, as above, and Codex renews it. The value has to be longer than a run and its waiting. Each run's report says until when the sign-in lasts and how the run used it.
- **Seed:** the store takes a new sign-in from OpenBao only when it differs from the last one it took. It
  records which one in a file the runs cannot reach, so a restart never puts back a copy a run has already
  spent. Reloader restarts the store when the sign-in changes; a new Secret needs a restart by hand
  (*Give it its sign-in*). The store keeps the sign-in out of backups, which would hold the live refresh
  token and could only ever put back a spent one.

## When a run ends

As with the Claude subscription (*End of a run* in [its README](../claude-subscription/README.md)), a scheduled
run of the Engineer goes on while the board has work it can start, `LANE_SEND_BACK` times at most
([harness.yaml](../harness-openai/harness.yaml)). The API's Agents share the harness, but their runs are never sent on.

## Helpers

With `LANE_HELPERS` in [harness.yaml](../harness-openai/harness.yaml), a scheduled run of an Engineer may have that
many helpers (Codex's subagents) at work at the same time, from 1 to 3. Without it, or with another value, there are none.
The API's Agents and the Agent Improver never have any.

- **What the harness enforces:** no more helpers than the number, none from a helper, and none more than three hours into a
  run. A helper's commands that start `gh`, `curl`, `wget` or `agent-claim.sh`, that push with Git, or that name the
  role's memory are refused. The Engineer keeps every claim, push and merge.
- **What it cannot enforce:** a helper has the same shell, files and network as its run, because Codex reads files with the
  shell. A helper that hides a command gets past the check, and reaches nothing the run itself does not reach. Which folder
  a helper changes is an instruction, not a limit.
- **What it costs:** a helper uses the plan at the run's own model, effort and speed, and shares the run's memory limit.
  So the run is told to let one full build or test suite run at a time, and its report names the memory at its peak.

Both rules, for the run and for its helpers, are in `scripts/kagent-harness/cmd/lane-state/helpers.go`.

## What cannot be prevented

- The sign-in is in the run's files while the run is under way, so a command the run is talked into can read
  it and send it to a host the gateway allows. End it as under *End the sign-in* if that is ever suspected.
- If something kills a run outright in the few seconds between Codex's refresh and the save, or while the store
  takes no save, the only valid copy stays in that run's files, and the next run restores the spent one. The
  plan then needs a new sign-in (*Give it its sign-in*).
- A store restart while a run is under way releases that run's lease, and the run cannot save its refreshed
  sign-in. Restart it only for a new sign-in.
- If OpenAI ends an access token before its time, a run with a copy stops and says that it cannot renew the
  sign-in. So does every later run until the token is close to its end. Remove `LANE_SIGN_IN_SHARE`, and the
  next run renews the sign-in.
- GitHub is a listed host, and the plan's service can fetch addresses for a run, so what a run knows could
  leave that way, as with every provider.

## Give it its sign-in

Only the maintainer does this, on his own machine. Without it the store holds no sign-in and every run of
these Agents fails before Codex starts. The first sign-in was stored on 7 December 2026.

1. Check in the ChatGPT account that no paid Codex credits can be bought automatically.
2. In a terminal: `export CODEX_HOME="$(mktemp -d)"` and `codex login`, and approve it in the browser.
3. In OpenBao, store the contents of `$CODEX_HOME/auth.json` at `secret/apps/kagent/openai-sign-in`, property
   `auth.json`. Never paste it anywhere else.
4. Delete the folder (`rm -rf "$CODEX_HOME"`), and never use that copy again: the store's copy is the only one,
   and two copies that refresh apart end each other.

The External Secret ([external-secret-sign-in.yaml](external-secret-sign-in.yaml)) brings a new sign-in into the
Secret `openai-sign-in` in `kagent-credentials` within ten minutes. Reloader then restarts the store, which takes
it. Reloader restarts the store when the Secret changes, but not when it is created, so when the Secret is new
(the first sign-in, or the first after *End the sign-in*), restart the store by hand once the Secret is there:
`kubectl -n kagent-credentials rollout restart deployment openai-sign-in`.

After *End the sign-in*, the External Secret goes back into [kustomization.yaml](kustomization.yaml) only after
step 4: one without its value would hold up production deploys.

## End the sign-in

1. In the ChatGPT account, sign out of all sessions. This alone makes every copy useless, so do it first,
   above all when the sign-in may have leaked.
2. Pause the schedules, as under *Stop it*.
3. Take the External Secret out of [kustomization.yaml](kustomization.yaml), and out of the object list and the
   prune check in [test-openai-subscription-lane.sh](../../../../../../scripts/tests/test-openai-subscription-lane.sh):
   while it is in Git, Flux puts back one that is deleted. Once that is deployed, delete the External Secret
   `openai-sign-in` in `kagent-credentials`, which Flux keeps when it leaves Git and which would make the Secret
   again. Then delete the Secret `openai-sign-in` if it is still there, the store's copy (`sign-in/auth.json` on
   its volume) and the value in OpenBao.
