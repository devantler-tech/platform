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
      del(.pre[0].exec.command[2]) == {
        name: "coroot-clickhouse-keep-replaced-parts",
        includedNamespaces: ["observability"],
        includedResources: ["pods"],
        labelSelector: {matchLabels: {
          "app.kubernetes.io/component": "clickhouse",
          "app.kubernetes.io/managed-by": "coroot-operator",
          "app.kubernetes.io/part-of": "coroot"
        }},
        pre: [{exec: {container: "clickhouse-server", command: ["/bin/sh", "-c"], onError: "Continue", timeout: "1m"}}],
        post: [{exec: {
          container: "clickhouse-server",
          command: ["/usr/bin/clickhouse", "client", "--host=127.0.0.1", "--port=9000", "--user=default",
            "--query", "SYSTEM START CLEANUP"],
          onError: "Continue", timeout: "1m"
        }}]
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
  '.["daily-full"].template.hooks.resources[0].post[0].exec.command[6] = "SYSTEM START MERGES"' \
  '.["daily-full"].template.hooks.resources[0].labelSelector.matchLabels["app.kubernetes.io/component"] = "clickhouse-keeper"' \
  '.["openbao-recovery-keys"].template.hooks = .["daily-full"].template.hooks'; do
  jq -c "${mutation}" "${scratch}/schedules.json" >"${scratch}/mutated.json"
  if hooks_are_exact "${scratch}/mutated.json"; then
    fail "the hook contract accepted mutation: ${mutation}"
  fi
done

pre_script="$(jq -er '.["daily-full"].template.hooks.resources[0].pre[0].exec.command[2]' "${scratch}/schedules.json")"
readonly pre_script
sh -n -c "${pre_script}" || fail 'the pre hook is not valid POSIX sh'

# Run the pre hook against a stub client. Velero's exec ends when the hook's
# output streams close, so the resume timer must not hold them open, and it
# must resume cleanup once the timer runs out.
stub="${scratch}/clickhouse"
cat >"${stub}" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == client && "$2" == --host=127.0.0.1 && "$3" == --port=9000 && "$4" == --user=default && "$5" == --query ]] ||
  exit 64
if [[ "${CLICKHOUSE_STUB_FAIL_STOP:-}" == 1 && "$6" == "SYSTEM STOP CLEANUP" ]]; then
  exit 1
fi
printf '%s\n' "$6" >>"${CLICKHOUSE_STUB_LOG}"
EOF
chmod +x "${stub}"
test_script="${pre_script//\/usr\/bin\/clickhouse/${stub}}"
test_script="${test_script//sleep 14400/sleep 2}"
[[ "${test_script}" != "${pre_script}" && "${pre_script}" == *'sleep 14400;'* ]] ||
  fail 'the pre hook must call the pinned client and resume cleanup after four hours'

export CLICKHOUSE_STUB_LOG="${scratch}/queries.log"
: >"${CLICKHOUSE_STUB_LOG}"
start="${SECONDS}"
output="$(sh -c "${test_script}" 2>&1)" || fail "the pre hook failed: ${output}"
(( SECONDS - start < 2 )) || fail 'the pre hook waited for its resume timer; Velero would time out the exec'
[[ -z "${output}" ]] || fail "the pre hook printed output: ${output}"
[[ "$(cat "${CLICKHOUSE_STUB_LOG}")" == 'SYSTEM STOP CLEANUP' ]] ||
  fail 'the pre hook must stop part cleanup before Velero reads the volume'

for _ in 1 2 3 4 5 6 7 8 9 10; do
  [[ "$(wc -l <"${CLICKHOUSE_STUB_LOG}")" -ge 2 ]] && break
  sleep 1
done
[[ "$(cat "${CLICKHOUSE_STUB_LOG}")" == $'SYSTEM STOP CLEANUP\nSYSTEM START CLEANUP' ]] ||
  fail 'the pre hook timer must resume part cleanup if the post hook never runs'

# A failed stop must fail the hook and start no timer.
: >"${CLICKHOUSE_STUB_LOG}"
if CLICKHOUSE_STUB_FAIL_STOP=1 sh -c "${test_script}" >/dev/null 2>&1; then
  fail 'the pre hook must report a failed stop to Velero'
fi
sleep 3
[[ ! -s "${CLICKHOUSE_STUB_LOG}" ]] || fail 'a failed stop must not start the resume timer'

printf 'PASS: the nightly backup pauses ClickHouse part cleanup per replica and always resumes it\n'
