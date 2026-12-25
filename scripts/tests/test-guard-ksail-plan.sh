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
queue_event() { printf '{"merge_group":{"base_sha":"%s"}}' "$1" >"${tmp_dir}/event"; }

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
talos="ℹ distribution upgrade capped at pinned version v1.14.0 (current: v1.13.12)\nℹ Dry run complete. Would upgrade distribution to pinned version v1.14.0.\n"
kubernetes="ℹ Kubernetes upgrade capped at pinned version v1.37.0 (current: v1.36.4)\nℹ Dry run complete. Would upgrade Kubernetes to pinned version v1.37.0.\n"
image="ℹ Would reconcile distribution image at v1.13.12.\n"
none="$(plan)"

printf '# nothing planned\n' >"${planned}"
goes 'an empty plan' "${none}"
goes 'settings applied in place' "$(plan inPlaceChanges machine.config aa bb inPlaceChanges autoscalerWorkerTemplate cc dd)" "${config}${diff_text}${diff_text}"
goes 'a missing worker' "$(plan inPlaceChanges workers 2 3 inPlaceChanges cluster.workers 2 3)"
goes 'a skipped downgrade' "${none}" "${config}ℹ cluster is at v1.14.0 which is newer than pinned version v1.13.12; skipping downgrade\n"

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
FAKE_HANG=1 KSAIL_PLAN_SECONDS=1 stops 'a plan that takes too long' "${none}"
KSAIL_PLAN_SECONDS=never stops 'a time limit that is no number' "${none}"

# Named changes. Each name permits its own change at its own version only.
printf '%s talos v1.14.0\n' "$(day 0)" >"${planned}"
goes 'a named Talos upgrade' "$(plan inPlaceChanges cluster.talos.version v1.13.12 v1.14.0)" "${config}${talos}"
stops 'a Talos upgrade to another version' "${none}" "${config}${talos//v1.14.0/v1.15.0}"
stops 'a Kubernetes upgrade when Talos is named' "${none}" "${config}${talos}${kubernetes}"
stops 'a replacement when an upgrade is named' "$(plan rollingRecreate cluster.talos.version v1.13.12 v1.14.0)" "${config}${talos}"
printf '%s kubernetes v1.37.0\n%s image v1.13.12' "$(day 14)" "$(day 1)" >"${planned}"
goes 'a named Kubernetes upgrade' "$(plan inPlaceChanges cluster.kubernetesVersion 1.36.4 1.37.0)" "${config}${kubernetes}"
goes 'a named boot image, on a last line without an end' "${none}" "${config}${image}"

printf '%s setting cluster.autoscaler.node.chartValues\n%s setting controlPlanes\n' "$(day 1)" "$(day 1)" >"${planned}"
goes 'a named setting' "$(plan inPlaceChanges cluster.autoscaler.node.chartValues aa bb)"
stops 'a setting that is not named' "$(plan inPlaceChanges cluster.csi.chartValues aa bb)"
stops 'a named setting that needs a replacement' "$(plan rollingRecreate cluster.autoscaler.node.chartValues aa bb)"
stops 'a control-plane count, even when named' "$(plan inPlaceChanges controlPlanes 3 2)"

printf '%s talos v1.14.0\n' "$(day -1)" >"${planned}"
stops 'a name that has ended' "${none}" "${config}${talos}"
goes 'an empty plan beside a name that has ended' "${none}"
printf '%s talos v1.14.0\n' "$(day 16)" >"${planned}"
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
stops 'a skipped downgrade with a new KSail version' "${none}" "${config}ℹ cluster is at v1.14.0 which is newer than pinned version v1.13.12; skipping downgrade\n"
printf '%s setting machine.config\n' "$(day 1)" >"${planned}"
goes 'named settings with a new KSail version' "${settings}" "${config}${diff_text}"
stops 'a named setting that needs a replacement with a new KSail version' "$(plan rollingRecreate machine.config aa bb)"
printf '# nothing planned\n' >"${planned}"
queue_event 0000000000000000000000000000000000000000
stops 'settings when the queue base cannot be read' "${settings}"
queue_event "$(git_test rev-parse HEAD)"
goes 'settings with the same KSail version' "${settings}" "${config}${diff_text}"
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
