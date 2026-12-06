#!/usr/bin/env bash
# The nightly backup must pause ClickHouse's removal of replaced data parts
# while Velero reads each replica's volume, and must always resume it (#4869).
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly ci_workflow="${root_dir}/.github/workflows/ci.yaml"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

command -v yq >/dev/null 2>&1 || fail 'yq v4 is required to read the rendered Velero schedule'
command -v jq >/dev/null 2>&1 || fail 'jq is required to compare the rendered hooks'
command -v kubectl >/dev/null 2>&1 || fail 'kubectl is required to render the production overlay'

if ! grep -Fq "'scripts/tests/test-velero-clickhouse-cleanup-hooks.sh'" "${ci_workflow}" ||
  ! grep -Fq 'bash scripts/tests/test-velero-clickhouse-cleanup-hooks.sh' "${ci_workflow}"; then
  fail 'CI must detect and execute the ClickHouse backup hook contract'
fi

scratch="$(mktemp -d "${TMPDIR:-/tmp}/velero-clickhouse-hooks.XXXXXX")"
readonly scratch
trap 'rm -rf -- "${scratch}"' EXIT

kubectl kustomize "${root_dir}/k8s/providers/hetzner/infrastructure/controllers" >"${scratch}/rendered.yaml" ||
  fail 'the production infrastructure controllers overlay did not render'
yq -N -o=json -I0 '
  select(.kind == "HelmRelease" and .metadata.namespace == "velero" and .metadata.name == "velero") |
  .spec.values.schedules
' "${scratch}/rendered.yaml" >"${scratch}/schedules.json"

hooks_are_exact() {
  jq -e -s '
    length == 1 and
    (.[0]["daily-full"].template.hooks.resources | length) == 1 and
    (.[0]["daily-full"].template.hooks.resources[0] |
      del(.pre[0].exec.command[2], .post[0].exec.command[2]) == {
        name: "coroot-clickhouse-keep-replaced-parts",
        includedNamespaces: ["observability"],
        includedResources: ["pods"],
        labelSelector: {matchLabels: {
          "app.kubernetes.io/component": "clickhouse",
          "app.kubernetes.io/managed-by": "coroot-operator",
          "app.kubernetes.io/part-of": "coroot"
        }},
        pre: [{exec: {container: "clickhouse-server", command: ["/bin/sh", "-c"], onError: "Continue", timeout: "1m"}}],
        post: [{exec: {container: "clickhouse-server", command: ["/bin/sh", "-c"], onError: "Continue", timeout: "1m"}}]
      }) and
    # Only the nightly full backup pauses cleanup; the Secrets-only schedule
    # reads no volume.
    ([.[0][] | select(.template.hooks != null)] | length) == 1
  ' "$1" >/dev/null
}

hooks_are_exact "${scratch}/schedules.json" ||
  fail 'the nightly backup must pause and resume ClickHouse part cleanup on exactly the Coroot ClickHouse pods, with failures continuing'

for mutation in \
  '.["daily-full"].template.hooks.resources[0].post = []' \
  '.["daily-full"].template.hooks.resources[0].pre[0].exec.onError = "Fail"' \
  '.["daily-full"].template.hooks.resources[0].post[0].exec.onError = "Fail"' \
  '.["daily-full"].template.hooks.resources[0].labelSelector.matchLabels["app.kubernetes.io/component"] = "clickhouse-keeper"' \
  '.["openbao-recovery-keys"].template.hooks = .["daily-full"].template.hooks'; do
  jq -c "${mutation}" "${scratch}/schedules.json" >"${scratch}/mutated.json"
  if hooks_are_exact "${scratch}/mutated.json"; then
    fail "the hook contract accepted mutation: ${mutation}"
  fi
done

pre_script="$(jq -er '.["daily-full"].template.hooks.resources[0].pre[0].exec.command[2]' "${scratch}/schedules.json")"
post_script="$(jq -er '.["daily-full"].template.hooks.resources[0].post[0].exec.command[2]' "${scratch}/schedules.json")"
readonly pre_script post_script
sh -n -c "${pre_script}" || fail 'the pre hook is not valid POSIX sh'
sh -n -c "${post_script}" || fail 'the post hook is not valid POSIX sh'

# Run both hooks against a stub client. Velero's exec ends when the hook's
# output streams close, so the watchdog must not hold them open. The watchdog
# must resume cleanup when unreserved space runs low, when it cannot read it,
# and when its four hours run out, and must stop once the post hook has
# resumed cleanup.
stub="${scratch}/clickhouse"
cat >"${stub}" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "$#" -eq 6 && "$1" == client && "$2" == --host=127.0.0.1 && "$3" == --port=9000 && "$4" == --user=default &&
  "$5" == --query ]] || exit 64
# fails <kind>: whether this call fails. CLICKHOUSE_STUB_FAIL_<kind> fails the
# first that many calls of that kind.
fails() {
  local limit="CLICKHOUSE_STUB_FAIL_$1" calls_file="${CLICKHOUSE_STUB_DIR}/$1.calls" calls=0
  [[ ! -f "${calls_file}" ]] || calls="$(<"${calls_file}")"
  calls=$((calls + 1))
  printf '%s\n' "${calls}" >"${calls_file}"
  ((calls <= ${!limit:-0}))
}
case "$6" in
"SELECT intDiv(unreserved_space * 100, total_space) FROM system.disks WHERE name = 'default'")
  printf 'SELECT\n' >>"${CLICKHOUSE_STUB_DIR}/selects.log"
  ! fails SELECT || exit 1
  cat "${CLICKHOUSE_STUB_DIR}/unreserved"
  ;;
"SYSTEM STOP CLEANUP")
  ! fails STOP || exit 1
  printf '%s\n' "$6" >>"${CLICKHOUSE_STUB_DIR}/queries.log"
  ;;
"SYSTEM START CLEANUP")
  ! fails START || exit 1
  printf '%s\n' "$6" >>"${CLICKHOUSE_STUB_DIR}/queries.log"
  ;;
*) exit 65 ;;
esac
EOF
chmod +x "${stub}"

# The marker must sit in the pod's config emptyDir, which the daily volume
# policy skips, so the backup never reads it while it changes.
readonly marker=/config/velero-cleanup-resumed
for script in "${pre_script}" "${post_script}"; do
  [[ "${script}" == *"marker=${marker}"$'\n'* && "${script}" == *'sleep 5'* ]] ||
    fail "both hooks must use the marker ${marker} and wait 5 seconds between query attempts"
done
[[ "${pre_script}" == *'checks=960'* && "${pre_script}" == *'sleep 15'* ]] ||
  fail 'the pre hook must check unreserved space every 15 seconds for four hours'

export CLICKHOUSE_STUB_DIR="${scratch}/stub"
mkdir "${CLICKHOUSE_STUB_DIR}"
readonly queries="${CLICKHOUSE_STUB_DIR}/queries.log" selects="${CLICKHOUSE_STUB_DIR}/selects.log"
readonly unreserved="${CLICKHOUSE_STUB_DIR}/unreserved" offline_marker="${scratch}/velero-cleanup-resumed"

# offline <script> [checks]: the hook with the stub client, one-second checks,
# no wait between query attempts and the marker in the scratch directory.
offline() {
  local script="${1//\/usr\/bin\/clickhouse/${stub}}"
  script="${script//sleep 15/sleep 1}"
  script="${script//sleep 5/sleep 0}"
  script="${script//"marker=${marker}"/marker=${offline_marker}}"
  printf '%s' "${script//checks=960/checks=${2:-960}}"
}

# reset <unreserved percent>: forgets earlier queries and failures.
reset() {
  rm -f -- "${CLICKHOUSE_STUB_DIR:?}"/*
  : >"${queries}"
  : >"${selects}"
  printf '%s\n' "$1" >"${unreserved}"
}

# run_hook <checks>: runs the pre hook and requires it to stop cleanup and
# return at once, without output.
run_hook() {
  local start="${SECONDS}" output
  output="$(sh -c "$(offline "${pre_script}" "$1")" 2>&1)" || fail "the pre hook failed: ${output}"
  ((SECONDS - start < 2)) || fail 'the pre hook waited for its watchdog; Velero would time out the exec'
  [[ -z "${output}" ]] || fail "the pre hook printed output: ${output}"
  [[ "$(head -n 1 "${queries}")" == 'SYSTEM STOP CLEANUP' ]] ||
    fail 'the pre hook must stop part cleanup before Velero reads the volume'
}

# run_post: runs the post hook; its status is the hook's.
run_post() {
  sh -c "$(offline "${post_script}")" >/dev/null 2>&1
}

# resumed_within <seconds>: whether cleanup was resumed exactly once in time.
resumed_within() {
  local attempt
  for ((attempt = 0; attempt < $1; attempt++)); do
    [[ "$(cat "${queries}")" == $'SYSTEM STOP CLEANUP\nSYSTEM START CLEANUP' ]] && return 0
    sleep 1
  done
  return 1
}

# still_stopped: whether cleanup is still stopped.
still_stopped() {
  [[ "$(cat "${queries}")" == 'SYSTEM STOP CLEANUP' ]]
}

# Exactly 15% unreserved is enough: cleanup stays stopped until the checks
# run out. Each first query fails once and is tried again.
reset 15
CLICKHOUSE_STUB_FAIL_STOP=1 CLICKHOUSE_STUB_FAIL_SELECT=1 run_hook 4
sleep 2
still_stopped || fail 'the watchdog resumed part cleanup at 15% unreserved, or after one failed read'
resumed_within 8 || fail 'the watchdog must resume part cleanup when its time runs out, if the post hook never runs'

# Unreserved space falls below 15% long before the checks run out. A marker
# left by an earlier night must not stop the watchdog first.
reset 40
touch "${offline_marker}"
run_hook 60
printf '14\n' >"${unreserved}"
resumed_within 5 ||
  fail 'the watchdog must resume part cleanup once less than 15% of the disk is unreserved, whatever an earlier night left'

# Unreserved space cannot be read.
reset 40
CLICKHOUSE_STUB_FAIL_SELECT=100 run_hook 60
resumed_within 5 || fail 'the watchdog must resume part cleanup when it cannot read unreserved space'

# The post hook resumes cleanup, retrying a failed attempt, and the watchdog
# then stops without resuming it again.
reset 40
run_hook 60
sleep 1
CLICKHOUSE_STUB_FAIL_START=1 run_post || fail 'the post hook must resume part cleanup after one failed attempt'
resumed_within 1 || fail 'the post hook must resume part cleanup once'
sleep 3
checked="$(wc -l <"${selects}")"
sleep 3
[[ "$(wc -l <"${selects}")" -eq "${checked}" ]] || fail 'the watchdog kept checking after the post hook resumed part cleanup'
resumed_within 1 || fail 'the watchdog resumed part cleanup again after the post hook'

# A post hook that cannot resume cleanup reports it to Velero and leaves the
# watchdog running, which then resumes cleanup when its time runs out.
reset 40
run_hook 4
if CLICKHOUSE_STUB_FAIL_START=3 run_post; then
  fail 'the post hook must report a failed resume to Velero'
fi
still_stopped || fail 'the stub resumed part cleanup despite failing'
resumed_within 8 || fail 'the watchdog must still resume part cleanup when the post hook fails'

# A failed stop must fail the hook and start no watchdog.
reset 40
if CLICKHOUSE_STUB_FAIL_STOP=100 sh -c "$(offline "${pre_script}" 2)" >/dev/null 2>&1; then
  fail 'the pre hook must report a failed stop to Velero'
fi
sleep 3
[[ ! -s "${queries}" && ! -s "${selects}" ]] || fail 'a failed stop must not start the watchdog'

printf 'PASS: the nightly backup pauses ClickHouse part cleanup per replica and always resumes it\n'
