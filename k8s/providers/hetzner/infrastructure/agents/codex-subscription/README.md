# The Codex engineer lane

One Codex run at a time in its own namespace, signed in with the ChatGPT plan and never billed per
token ([devantler-tech/monorepo#4941](https://github.com/devantler-tech/monorepo/issues/4941), ADR
0015). It is suspended, and the maintainer starts its first run by hand. For now a run does one bounded
task that changes nothing: it has no repository and no GitHub credential, and nothing of it is kept but
the sign-in and the log.

## What keeps it in

- **Network:** a run reaches the lane's own egress proxy, and may look up no name. The
  proxy reads the name in the TLS handshake and connects to that name's own address, for the hosts in
  `config-map-egress.yaml` only. No address, no local network and no cluster. The name is checked, not
  what is asked for inside the connection: a listed host that serves other sites under the same
  certificate can serve those too. That a listed name cannot lead to the per-token API by its request, or
  behind a name hidden from the proxy (ECH), rests on the host in front of it: the probe checks the first.
  Cilium also takes connections to the platform's own gateway before it applies a pod's policy, so a run
  could reach the platform's public sites, as anyone can.
- **Billing:** `api.openai.com` is not reachable, also not on another host's address, no API key is in
  the pod, and Codex signs out and stops if it finds one. The network cannot see plan credits: buying
  or reloading them stays off in the account.
- **Settings:** model, effort and disabled features are in a read-only file. A run ignores the settings
  the agent could write, and its home and working folders are gone with the pod.
- **Sign-in:** made in the pod by device code and kept on its own volume, outside backups. Codex writes
  a refreshed sign-in back to the same file. Output is redacted before it is printed, and a text that
  cannot be checked is not printed.

The agent can read its own sign-in, so a run that sets out to leak it could still send it to a listed
host that takes text. No other credential is there to leak.

## Check without a sign-in

The Job `codex-engineer-probe-v2` checks what the pod can reach and binds the Longhorn V2 sign-in
claim. Read the result with `kubectl -n codex-engineer logs job/codex-engineer-probe-v2`.
Raise its `probe-revision` to run it again.

**Resume the lane only when its log ends in `every check holds`.** When an allowed host is not
reachable, keep it suspended and find out why.

## Sign in

For a normal canary, clone the suspended CronJob and follow its log:

```bash
run="codex-$(date +%s)"
kubectl -n codex-engineer create job --from=cronjob/codex-engineer "$run"
until kubectl -n codex-engineer logs -f "job/$run" -c run; do sleep 5; done
```

For the first sign-in or to replace the saved one, create a Job with device sign-in enabled:

```bash
set -o pipefail
run="codex-sign-in-$(date +%s)"
kubectl -n codex-engineer create job --from=cronjob/codex-engineer "$run" --dry-run=client -o yaml |
  kubectl set env --local -f - --containers=run ALLOW_DEVICE_SIGN_IN=true -o yaml |
  kubectl -n codex-engineer create -f - &&
  until kubectl -n codex-engineer logs -f "job/$run" -c run; do sleep 5; done
```

The sign-in Job prints an OpenAI link and a one-time code when sign-in is needed. Enter the code
within 15 minutes. Normal runs require a valid saved sign-in and report a failure if it is unavailable.

To replace a sign-in, for example a revoked one, set `SIGN_IN_GENERATION` in `cron-job.yaml` to a new
random text (`openssl rand -hex 16`), and publish it only when no run is at work. A run that knew the
text could write it beside the sign-in, and the sign-in would be kept.

## Revoke

1. In `cron-job.yaml`, set `suspend: true`, merge, and wait until no run is at work (25 minutes at most).
   Then merge a new `SIGN_IN_GENERATION` and start the sign-in Job above. The first thing it does is
   `codex logout`, which asks OpenAI to revoke the refresh token and deletes the file (read in the source
   of the pinned Codex, not tried). Its log says that this was asked, never that it worked: Codex reports
   success also when OpenAI refused or did not answer. A complete log without the line `codex logout
   ended` means that nothing was asked, whatever else it says. When the run was stopped during it, whether
   it was asked is unknown, and the next run asks again. A run that changed the file before has made the
   logout ask about something else. Then the run asks for a new sign-in; leave its code unused to keep
   the lane signed out.
2. In ChatGPT, log out of all devices, change the password if there is one, and tell OpenAI Support.
   OpenAI does not document that any of these ends a Codex sign-in: its help page on active sessions
   leaves them out (read on 30 November 2026).
3. Until one of them is confirmed, treat a copied sign-in as valid until its tokens expire. Suspending
   the lane, or deleting the file or the claim, does not end a copy.

To remove the file without a next run, delete the claim in two stages, as the repository's
[production-lane guide](../../../../../../docs/production-lane.md) says under *Persistence retirement
is always two-stage*.
