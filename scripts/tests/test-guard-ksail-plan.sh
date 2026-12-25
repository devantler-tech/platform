#!/usr/bin/env bash
# The production cluster update runs only when KSail's plan holds nothing that was
# not named in advance. A fake KSail prints each plan; no cluster is used.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT
mkdir -p "${tmp_dir}/repo/scripts" "${tmp_dir}/bin"
cp "${repo_root}/scripts/run-ksail-prod.sh" "${repo_root}/scripts/guard-ksail-plan.sh" "${tmp_dir}/repo/scripts/"
planned="${tmp_dir}/repo/scripts/planned-server-changes.txt"

cat >"${tmp_dir}/bin/ksail" <<'FAKE'
#!/usr/bin/env bash
if [[ "$*" == '--version' ]]; then
  printf 'ksail version %s (Built on 2026-12-25T00:00:00Z from Git SHA 0)\n' "${FAKE_VERSION-7.1.0}"
  exit
fi
if [[ "$*" == '--config ksail.prod.yaml cluster update --dry-run --output json' ]]; then
  [[ -z "${FAKE_HANG:-}" ]] || exec sleep 60
  printf '%s' "${FAKE_PLAN}"
  printf '%b' "${FAKE_MESSAGES}" >&2
  exit "${FAKE_PLAN_EXIT:-0}"
fi
printf '%s\n' "$*" >>"${FAKE_UPDATES}"
FAKE
chmod +x "${tmp_dir}/bin/ksail"
export PATH="${tmp_dir}/bin:${PATH}" FAKE_UPDATES="${tmp_dir}/updates"
unset KSAIL_PROD_TRACES GITHUB_OUTPUT GITHUB_EVENT_PATH

# Two commits: main pinned KSail 7.0.0 and then 7.1.0.
git_test() { git -C "${tmp_dir}/repo" -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false "$@"; }
git_test init -q
mkdir -p "${tmp_dir}/repo/.github/actions/deploy-prod"
for version in 7.0.0 7.1.0; do
  printf '        KSAIL_VERSION: "%s"\n' "${version}" >"${tmp_dir}/repo/.github/actions/deploy-prod/action.yml"
  git_test add .github/actions/deploy-prod/action.yml
  git_test commit -qm "${version}"
done
# queue_event <base> [<head>]
queue_event() { printf '{"merge_group":{"base_sha":"%s","head_sha":"%s"}}' "$1" "${2-$(git_test rev-parse HEAD)}" >"${tmp_dir}/event"; }
pin() { printf 'spec:\n  cluster:\n    kubernetesVersion: %s\n    talos:\n      version: %s\n' "$1" "$2" >"${tmp_dir}/repo/ksail.prod.yaml"; }
pin v1.36.4 v0.1.0

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  cat "${tmp_dir}/output" >&2
  exit 1
}

config="⏳ Load config...\n► loading ksail config\n► '/work/ksail.prod.yaml' found\n\033[32m✔ config loaded\033[0m\n"
# plan [<list> <field> <old> <new>]...
plan() {
  local out='{"inPlaceChanges":[],"rebootRequired":[],"recreateRequired":[],"rollingRecreate":[],"wipeRequired":[],"unknownBaseline":[]}'
  while (($#)); do
    out="$(jq -c --arg l "$1" --arg f "$2" --arg o "$3" --arg n "$4" \
      '.[$l] += [{field: $f, oldValue: $o, newValue: $n, category: $l, reason: "r"}]' <<<"${out}")"
    shift 4
  done
  jq -c '. + {totalChanges: ([.inPlaceChanges, .rebootRequired, .recreateRequired, .rollingRecreate, .wipeRequired] | map(length) | add), requiresConfirmation: false}' <<<"${out}"
}
day() { jq -nr --argjson d "$1" 'now + $d * 86400 | strftime("%Y-%m-%d")'; }
update() {
  : >"${FAKE_UPDATES}"
  code=0
  (cd "${tmp_dir}/repo" && ./scripts/run-ksail-prod.sh cluster update) >"${tmp_dir}/output" 2>&1 || code=$?
}
# goes|stops <what> <plan> [<messages>]
goes() {
  FAKE_PLAN="$2" FAKE_MESSAGES="${3-${config}}" update
  [[ "${code}" == 0 && "$(cat "${FAKE_UPDATES}")" == '--config ksail.prod.yaml cluster update' ]] || fail "stopped: $1"
}
stops() {
  FAKE_PLAN="$2" FAKE_MESSAGES="${3-${config}}" update
  [[ "${code}" != 0 && ! -s "${FAKE_UPDATES}" ]] || fail "went on: $1"
  grep -Fq '::error::Stopped before cluster update' "${tmp_dir}/output" || fail "stopped without saying why: $1"
}

diff_text="  Machine config drift (secrets redacted):\n--- a\n+++ b\n@@ -1,2 +1,3 @@\n name: rule\n ports:\n+    - 2112\n\n"
talos="ℹ distribution upgrade capped at pinned version v0.2.0 (current: v0.1.0)\nℹ Dry run complete. Would upgrade distribution to pinned version v0.2.0.\n"
kubernetes="ℹ Kubernetes upgrade capped at pinned version v1.37.0 (current: v1.36.4)\nℹ Dry run complete. Would upgrade Kubernetes to pinned version v1.37.0.\n"
image="ℹ Would reconcile distribution image at v0.1.0.\n"
none="$(plan)"

printf '# nothing planned\n' >"${planned}"
goes 'an empty plan' "${none}"
goes 'settings applied in place' "$(plan inPlaceChanges machine.config aa bb inPlaceChanges autoscalerWorkerTemplate cc dd)" "${config}${diff_text}${diff_text}"
# Recorded from KSail 7.225.12 on a local Talos cluster that had lost one of two workers.
lost_worker='{"totalChanges":1,"inPlaceChanges":[{"field":"cluster.workers","oldValue":"1","newValue":"2","category":"in-place","reason":"Talos supports adding/removing worker nodes via provider"}],"rebootRequired":[],"recreateRequired":[],"rollingRecreate":[],"wipeRequired":[],"unknownBaseline":[],"requiresConfirmation":false}'
goes 'a missing worker, as KSail reports it' "${lost_worker}"
goes 'a missing worker' "$(plan inPlaceChanges workers 2 3 inPlaceChanges cluster.workers 2 3)"
goes 'a skipped downgrade' "${none}" "${config}ℹ cluster is at v0.2.0 which is newer than pinned version v0.1.0; skipping downgrade\n"
retry='  Machine config fetch attempt 1/3 failed on 192.0.2.1 (retrying in 5s): failed to fetch: rpc error: code = Unavailable'
goes 'a read that worked on a second attempt' "${none}" "${config}${retry}\n"
goes 'a retried image check of a named server' "${none}" "${config}${retry/Machine config fetch attempt 1\/3 failed on 192.0.2.1/schematic check attempt 1/3 failed on worker-1}\n"
goes 'a retried read of a hidden address' "${none}" "${config}${retry/192.0.2.1/<address hidden>}\n"
goes 'a retried read after a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text}${retry}\n"
stops 'a read whose last attempt is not known' "${none}" "${config}${retry}\n${retry/1\/3/2/3}\n"
stops 'the same read right after a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text%\\n}${retry/1\/3/2/3}\n"
stops 'an indented message after a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text}  Would replace server worker-1\n"

# KSail counts no changes here, but the real update upgraded the servers. The first
# output is from a trial on Hetzner, the second from Docker (ksail#8542).
stops 'a Talos upgrade that KSail does not count' "${none}" "${config}ℹ distribution upgrade path: v1.12.4 → v1.14.6 (28 step(s))\nℹ Dry run complete. No distribution upgrades applied.\nℹ No changes detected\n"
stops 'a Kubernetes upgrade that KSail does not count' "${none}" "${config}ℹ Kubernetes upgrade path: v1.36.0 → v1.36.8 (1 step(s))\nℹ No changes detected\n"
stops 'only the line that announces an upgrade path' "${none}" "${config}ℹ distribution upgrade path: v1.12.4 → v1.14.6 (28 step(s))\n"
stops 'a search for newer versions' "${none}" "${config}► discovering available distribution versions from ghcr.io/siderolabs/installer\n"
stops 'the sentence that nothing changed' "${none}" "${config}ℹ No changes detected\n"

goes 'a long settings diff that KSail cut off' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text%\\n}... (12 more diff lines)\n"
stops 'an upgrade after a diff that was cut off' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text%\\n}... (12 more diff lines)\n${image}"
stops 'a Talos upgrade' "${none}" "${config}${talos}"
stops 'a Kubernetes upgrade' "${none}" "${config}${kubernetes}"
stops 'a new boot image' "${none}" "${config}${image}"
stops 'an upgrade right after a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text}${image}"
stops 'an unknown message' "${none}" "${config}something new\n"
stops 'a warning' "${none}" "${config}⚠ something\n"
stops 'a warning inside a settings diff' "$(plan inPlaceChanges machine.config aa bb)" "${config}${diff_text}  ⚠ Failed to detect machine config drift\n"
for list in rebootRequired recreateRequired rollingRecreate wipeRequired unknownBaseline; do
  stops "a change in ${list}" "$(plan "${list}" machine.config aa bb)"
done
stops 'two missing workers' "$(plan inPlaceChanges workers 1 3)"
grep -Fq 'More than one worker is missing, or the count was changed. Ask a maintainer.' "${tmp_dir}/output" || fail 'two missing workers did not lead to a maintainer'
if grep -Fq 'scenario 1' "${tmp_dir}/output"; then fail 'two missing workers led to the steps for one'; fi
if grep -Fq 'setting workers' "${tmp_dir}/output"; then fail 'the stop offered to name missing workers'; fi
stops 'one missing worker and a raised count' "$(plan inPlaceChanges workers 2 4)"
goes 'a refreshed registry login' "$(plan inPlaceChanges cluster.localRegistry.credentials old new)"
stops 'fewer workers' "$(plan inPlaceChanges workers 3 2)"
stops 'a worker count that is no number' "$(plan inPlaceChanges workers '' 3)"
stops 'one more control plane' "$(plan inPlaceChanges controlPlanes 3 4)"
stops 'another component' "$(plan inPlaceChanges cluster.cni Cilium None)"
stops 'one refused change among allowed ones' "$(plan inPlaceChanges machine.config aa bb inPlaceChanges cluster.csi a b)"

stops 'no output' '' ''
stops 'a plan that is not JSON' 'No changes detected'
stops 'two plans' "${none}${none}"
stops 'a plan without its lists' '{"totalChanges":0}'
stops 'a total that does not match' "$(jq -c '.totalChanges = 1' <<<"${none}")"
FAKE_PLAN_EXIT=3 stops 'a failed plan' "${none}"
grep -Fq 'does not respond, see docs/dr/runbook.md, scenario 1' "${tmp_dir}/output" || fail 'a failed plan did not lead to the runbook'
FAKE_HANG=1 KSAIL_PLAN_SECONDS=1 stops 'a plan that takes too long' "${none}"
grep -Fq 'does not respond, see docs/dr/runbook.md, scenario 1' "${tmp_dir}/output" || fail 'a slow plan did not lead to the runbook'
KSAIL_PLAN_SECONDS=never stops 'a time limit that is no number' "${none}"

# A stop prints the lines that would name the changes, and nothing for a removal.
stops 'new chart values and two upgrades' "$(plan inPlaceChanges cluster.csi.chartValues aa bb rollingRecreate cluster.cni a b)" "${config}${talos}${image}"
for line in 'setting cluster.csi.chartValues' 'talos v0.2.0' 'image v0.1.0'; do
  [[ "$(grep -Fxc "$(day 7)  ${line}" "${tmp_dir}/output")" == 1 ]] || fail "the stop did not print the line once: ${line}"
done
if grep -Fq 'setting cluster.cni' "${tmp_dir}/output"; then fail 'the stop offered to name a replacement'; fi
stops 'one more control plane' "$(plan inPlaceChanges controlPlanes 2 3)"
if grep -Fq 'If these changes are planned' "${tmp_dir}/output"; then fail 'the stop offered to name a control plane'; fi

# Without a pin KSail upgrades to the newest version.
for pins in null:v0.1.0 latest:v0.1.0 v1.36.4: v1.36.4:latest; do
  pin "${pins%%:*}" "${pins#*:}"
  stops "a missing pin: ${pins}" "${none}"
  grep -Fq 'pins no version' "${tmp_dir}/output" || fail "the missing pin was not named: ${pins}"
done
pin v1.36.4 v0.1.0

# The printed lines work as they are, whatever KSail calls the setting.
pools="$(plan inPlaceChanges 'cluster.autoscaler.node.pools[autoscale-longhorn-v2].max' 1 2 \
  inPlaceChanges 'cluster.autoscaler.node.pools[autoscale-cx33]' '' Added inPlaceChanges cluster.csi.chartValues aa bb)"
stops 'changed autoscaler pools' "${pools}" "${config}${talos}${kubernetes}${image}"
grep -E '^[0-9]{4}-[0-9]{2}-[0-9]{2}  ' "${tmp_dir}/output" >"${planned}"
[[ "$(wc -l <"${planned}")" -eq 6 ]] || fail 'the stop did not print one line for each change'
goes 'the changes that a stop printed' "${pools}" "${config}${talos}${kubernetes}${image}"
stops 'the same change to another pool' "$(plan inPlaceChanges 'cluster.autoscaler.node.pools[autoscale-longhorn-v1].max' 1 2)"

# Named changes. Each name permits its own change at its own version only.
printf '%s talos v0.2.0\n' "$(day 0)" >"${planned}"
goes 'a named Talos upgrade' "$(plan inPlaceChanges cluster.talos.version v0.1.0 v0.2.0)" "${config}${talos}"
stops 'a named Talos upgrade that recreates the cluster' "$(plan inPlaceChanges cluster.talos.version v0.1.0 v0.2.0)" "${config}ℹ This distribution upgrade deletes and recreates the cluster.\n${talos}"
stops 'a Talos upgrade to another version' "${none}" "${config}${talos//v0.2.0/v0.3.0}"
stops 'a Kubernetes upgrade when Talos is named' "${none}" "${config}${talos}${kubernetes}"
stops 'a replacement when an upgrade is named' "$(plan rollingRecreate cluster.talos.version v0.1.0 v0.2.0)" "${config}${talos}"
printf '%s kubernetes v1.37.0\n%s image v0.1.0' "$(day 14)" "$(day 1)" >"${planned}"
goes 'a named Kubernetes upgrade' "$(plan inPlaceChanges cluster.kubernetesVersion 1.36.4 1.37.0)" "${config}${kubernetes}"
goes 'a named boot image, on a last line without an end' "${none}" "${config}${image}"

printf '%s setting cluster.autoscaler.node.chartValues\n%s setting controlPlanes\n' "$(day 1)" "$(day 1)" >"${planned}"
goes 'a named setting' "$(plan inPlaceChanges cluster.autoscaler.node.chartValues aa bb)"
stops 'a setting that is not named' "$(plan inPlaceChanges cluster.csi.chartValues aa bb)"
stops 'a named setting that needs a replacement' "$(plan rollingRecreate cluster.autoscaler.node.chartValues aa bb)"
printf '%s setting workers\n' "$(day 1)" >"${planned}"
goes 'a named increase by two workers' "$(plan inPlaceChanges workers 3 5)"
stops 'fewer workers, even when named' "$(plan inPlaceChanges workers 3 2)"
printf '%s setting controlPlanes\n' "$(day 1)" >"${planned}"
stops 'a control-plane count, even when named' "$(plan inPlaceChanges controlPlanes 3 2)"

printf '%s talos v0.2.0\n' "$(day -1)" >"${planned}"
stops 'a name that has ended' "${none}" "${config}${talos}"
goes 'an empty plan beside a name that has ended' "${none}"
printf '%s talos v0.2.0\n' "$(day 16)" >"${planned}"
stops 'a name that ends too far ahead' "${none}" "${config}${talos}"
printf '%s talos everything\n' "$(day 1)" >"${planned}"
stops 'a line that cannot be read' "${none}"
rm "${planned}"
stops 'a missing list' "${none}"

# Another KSail version than main had: only an empty plan or named changes pass.
printf '# nothing planned\n' >"${planned}"
settings="$(plan inPlaceChanges machine.config aa bb)"
queue_event "$(git_test rev-parse HEAD^)"
export GITHUB_EVENT_PATH="${tmp_dir}/event"
goes 'an empty plan with a new KSail version' "${none}"
stops 'settings with a new KSail version' "${settings}" "${config}${diff_text}"
grep -Fq 'KSail is 7.1.0 and main had 7.0.0' "${tmp_dir}/output" || fail 'the version change was not explained'
stops 'a missing worker with a new KSail version' "$(plan inPlaceChanges workers 2 3)"
grep -Fq 'Replace it first: docs/dr/runbook.md, scenario 1' "${tmp_dir}/output" || fail 'the stop did not point to the runbook'
stops 'a skipped downgrade with a new KSail version' "${none}" "${config}ℹ cluster is at v0.2.0 which is newer than pinned version v0.1.0; skipping downgrade\n"
printf '%s setting machine.config\n' "$(day 1)" >"${planned}"
goes 'named settings with a new KSail version' "${settings}" "${config}${diff_text}"
stops 'a named setting that needs a replacement with a new KSail version' "$(plan rollingRecreate machine.config aa bb)"
printf '# nothing planned\n' >"${planned}"
queue_event 0000000000000000000000000000000000000000
stops 'settings when the queue base cannot be read' "${settings}"
queue_event "$(git_test rev-parse HEAD)"
goes 'settings with the same KSail version' "${settings}" "${config}${diff_text}"
# The heal runs in the same event, but has checked out main.
queue_event "$(git_test rev-parse HEAD^)" 1111111111111111111111111111111111111111
goes 'settings in the heal after main moved to another KSail version' "${settings}" "${config}${diff_text}"
goes 'a skipped downgrade in the heal' "${none}" "${config}ℹ cluster is at v0.2.0 which is newer than pinned version v0.1.0; skipping downgrade\n"
queue_event "$(git_test rev-parse HEAD)"
FAKE_VERSION='' stops 'settings when the KSail version cannot be read' "${settings}"
unset GITHUB_EVENT_PATH
FAKE_VERSION=7.0.0 stops 'settings from an older KSail on a workstation' "${settings}"

# The list in the repository can be read as it is.
cp "${repo_root}/scripts/planned-server-changes.txt" "${planned}"
goes 'an empty plan with the list in the repository' "${none}"

# No other command reads a plan.
: >"${FAKE_UPDATES}"
(cd "${tmp_dir}/repo" && FAKE_PLAN='' FAKE_MESSAGES='' ./scripts/run-ksail-prod.sh workload reconcile) >"${tmp_dir}/output" 2>&1 || fail 'workload reconcile was stopped'
[[ "$(cat "${FAKE_UPDATES}")" == '--config ksail.prod.yaml workload reconcile' ]] || fail 'workload reconcile changed'

printf 'PASS: the cluster update runs only for a plan that is empty, harmless or named in advance\n'
