#!/usr/bin/env bash

# Contract for the cnpg-degraded-alert CronJob (#2787).
#
# This CronJob is the ONLY signal for a CloudNativePG cluster that is degraded
# without crashlooping — either a pod that stays Running but never Ready, or a
# Ready database whose continuous WAL archive is failing. It had no test at
# all, so every behaviour its own manifest comment calls load-bearing was
# pinned by nothing.
#
# Two classes are asserted here, and they fail in opposite directions:
#
#   SILENT-ZERO. A broken check and a healthy fleet both print "none degraded".
#   The script guards that with an HTTP-code check and a response-shape check.
#   Each of those is a line someone could remove while every schema validation
#   stayed green, so each is pinned by a scenario that removes it and expects
#   the run to FAIL.
#
#   REPORTING. A finding fails the Job with the fixed `ALERT_STATE=firing` line,
#   which the platform alert publisher reads from the CronJob's last run
#   (#4683). The detector posts nothing and mounts no Secret, so a finding that
#   exits zero and a run that attempts any delivery both fail this contract.
#
# The script is extracted from the rendered manifest rather than copied here, so
# this cannot drift into testing a stale transcription of it.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly coroot_dir="${root_dir}/k8s/bases/infrastructure/controllers/coroot"
readonly manifest="${coroot_dir}/cron-job-cnpg-degraded-alert.yaml"
readonly ci_workflow="${root_dir}/.github/workflows/ci.yaml"
readonly replica_runbook='docs/dr/cnpg-replica-recovery.md'

# shellcheck source=scripts/tests/lib/alert-contract.shlib
. "${root_dir}/scripts/tests/lib/alert-contract.shlib"
require_alert_contract_tools
[ -f "${manifest}" ] || fail "manifest not found: ${manifest} (run from the repository root)"

# ---------------------------------------------------------------------------
# Structural assertions on the rendered container.
# ---------------------------------------------------------------------------

container_path='.spec.jobTemplate.spec.template.spec.containers[0]'
pod_path='.spec.jobTemplate.spec.template.spec'

env_block="$(yq eval "${container_path}.env" "${manifest}")"
script_body="$(yq eval "${container_path}.command[2]" "${manifest}")"

[ -n "${script_body}" ] && [ "${script_body}" != "null" ] ||
  fail "could not extract the container script from ${manifest}"

# The detector reports through its Job result (#4683), so it reads no
# credential at all: no Secret volume, no secretKeyRef, and no Secret manifest
# left behind for the kustomization to deploy.
if [ "$(yq eval "[${pod_path}.volumes[] | select(.secret != null)] | length" "${manifest}")" != 0 ]; then
  fail "the detector must mount no Secret: it reports through its Job result (#4683)"
fi
if grep -q 'secretKeyRef' <<<"${env_block}"; then
  fail "the detector must read no Secret through its environment (#4683)"
fi
[ ! -e "${coroot_dir}/secret-cnpg-degraded-alert.yaml" ] ||
  fail "the detector must not ship a chat webhook Secret (#4683)"
if grep -Eiq 'webhook|slack|--config -|--data @|payload' <<<"${script_body}"; then
  fail "the detector must not post to a chat webhook (#4683)"
fi
grep -Fq 'echo "ALERT_STATE=firing"' <<<"${script_body}" ||
  fail "a finding must print the fixed ALERT_STATE=firing line"
[ "$(yq eval '.spec.jobTemplate.spec.backoffLimit' "${manifest}")" = 0 ] ||
  fail "a finding must fail the Job on its first run, not be retried away"
pass "the detector reports through its Job result, with no webhook Secret or delivery"

# ---------------------------------------------------------------------------
# Behavioural scenarios. The extracted script runs against a stubbed kube API
# and a stubbed curl, so what is asserted is what the container would really do.
# ---------------------------------------------------------------------------

# Anchored under /tmp deliberately, rather than a bare `mktemp -d`.
#
# The patched script below rewrites `/tmp/` to point inside this sandbox, so the
# sandbox's OWN path has to be able to collide with that rule — otherwise the
# collision, and the guard that detects it, are both inert. A bare `mktemp -d`
# returns /var/folders/… on macOS and /tmp/… on Linux, so the ordering bug this
# guards against passed every local run and failed only in CI. Anchoring here
# makes the local run reproduce the CI condition.
work_root="$(mktemp -d /tmp/tmp.XXXXXXXXXX)"
trap 'rm -rf "${work_root}"' EXIT

# A Prometheus answer giving every database in these scenarios the same disk use.
disk_answer() {
  jq -n --arg used "$1" '{status: "success", data: {resultType: "vector", result: [
    ("/k8s/umami/umami-db-1/postgres", "/k8s/umami/umami-db-2/postgres", "/k8s/umami/umami-db-3/postgres",
     "/k8s/wedding-app/wedding-db-1/postgres", "/k8s/wedding-app/wedding-db-2/postgres", "/k8s/wedding-app/wedding-db-3/plugin-barman-cloud")
    | {metric: {container_id: .}, value: [0, $used]}]}}'
}

# Build one scenario sandbox: a fake serviceaccount dir and a stubbed curl that
# serves a canned kube API response and records any other request.
#
# The stub recognises the API read the same way curl itself does — it asks for
# an output file with -o — so it does not have to be matched on its URL. Any
# other request is a delivery attempt, which the detector must never make.
setup_scenario() {
  local name="$1" api_code="$2" api_body="$3"
  local dir="${work_root}/${name}"

  mkdir -p "${dir}/bin" "${dir}/sa" "${dir}/tmp"
  printf 'fake-ca' >"${dir}/sa/ca.crt"
  printf 'fake-token' >"${dir}/sa/token"
  printf '%s' "${api_body}" >"${dir}/api-body.json"
  printf '%s' "${api_code}" >"${dir}/api-code"
  disk_answer 0.2 >"${dir}/disk-body.json"
  printf 200 >"${dir}/disk-code"

  cat >"${dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
# Stub curl. Serves the kube API read (-o <file>), records any other call as a
# delivery attempt, and never touches the network.
set -uo pipefail
dir="${SCENARIO_DIR}"

out_file=""
prev=""
for arg in "$@"; do
  [ "${prev}" = "-o" ] && out_file="${arg}"
  prev="${arg}"
done

if [ -n "${out_file}" ] && [[ "$*" == *"/api/v1/query"* ]]; then
  cat "${dir}/disk-body.json" >"${out_file}"
  cat "${dir}/disk-code"
  exit 0
fi

if [ -n "${out_file}" ]; then
  cat "${dir}/api-body.json" >"${out_file}"
  printf '%s' "$(cat "${dir}/api-code")"
  code="$(cat "${dir}/api-code")"
  # -f is not in play for the API read; the script inspects the printed code.
  exit 0
fi

# Anything else is a delivery attempt.
printf '%s\n' "$*" >>"${dir}/deliveries.log"
exit 0
STUB
  chmod +x "${dir}/bin/curl"
  printf '%s' "${dir}"
}

# Run the extracted script inside a scenario sandbox.
#
# The script hard-codes the in-cluster serviceaccount path and the kube API
# host, so both are redirected here rather than edited into a copy: a test that
# rewrites the script is no longer testing the script.
run_scenario() {
  local dir="$1" grace="${2:-900}"
  local patched="${dir}/script.sh"

  {
    printf '%s\n' 'set -eu'
    printf 'GRACE_SECONDS=%s\n' "${grace}"
    printf 'DISK_USED_PERCENT=60\n'
    printf 'export SCENARIO_DIR=%q\n' "${dir}"
    # Redirect the two in-cluster absolute paths at the top, so the body below
    # is byte-identical to what the container runs.
    printf 'SA_OVERRIDE=%q\n' "${dir}/sa"
    # `${dir}` is itself under `/tmp/` (mktemp -d), so any redirection rule that
    # ran AFTER the `/tmp/` rewrite and emitted a sandbox path would have it
    # rewritten again and doubled. That ordering bug once reached CI: it
    # reproduces only where mktemp returns a path under /tmp — Linux CI, not
    # macOS, where it returns /var/folders/… — so it passed locally.
    # shellcheck disable=SC2016  # `$SA_OVERRIDE` is emitted INTO the patched script; the shell here must not expand it.
    printf '%s\n' "${script_body}" |
      sed -e 's#^\( *\)SA=/var/run/secrets/kubernetes.io/serviceaccount$#\1SA="$SA_OVERRIDE"#' \
        -e 's#/tmp/#'"${dir}"'/tmp/#g'
  } >"${patched}"

  # Prove the redirection actually applied. Without this the sed could silently
  # match nothing and every scenario would exercise real in-cluster paths,
  # failing identically for the wrong reason.
  # shellcheck disable=SC2016  # matching the LITERAL `$SA_OVERRIDE` the sed above wrote into the file.
  grep -q 'SA="\$SA_OVERRIDE"' "${patched}" ||
    fail "serviceaccount path redirection did not apply; the script's SA line changed shape"
  # Assert the sandbox root appears at most once per line to catch any future
  # rule that rewrites another rule's output.
  ! grep -q -- "${dir}.*${dir}" "${patched}" ||
    fail "a redirection rewrote another rule's output; the sandbox path is doubled in the patched script"

  (
    cd "${dir}"
    PATH="${dir}/bin:${PATH}" SCENARIO_DIR="${dir}" bash "${patched}" >"${dir}/stdout.log" 2>"${dir}/stderr.log"
  )
}

deliveries() {
  local dir="$1"
  [ -f "${dir}/deliveries.log" ] && wc -l <"${dir}/deliveries.log" | tr -d ' ' || printf '0'
}

# A finding fails the Job with the fixed firing line, which the platform alert
# publisher reads from the CronJob's last run. Nothing is posted anywhere.
expect_firing() {
  local dir="$1" what="$2"
  if run_scenario "${dir}"; then
    fail "${what} exited zero, so the publisher would read it as healthy"
  fi
  grep -Fxq 'ALERT_STATE=firing' "${dir}/stdout.log" ||
    fail "${what} did not print ALERT_STATE=firing: $(cat "${dir}/stderr.log")"
  [ "$(deliveries "${dir}")" = "0" ] || fail "${what} attempted a webhook delivery"
}

expect_no_replica_runbook() {
  local dir="$1" what="$2"
  if grep -Fq "${replica_runbook}" "${dir}/stdout.log" "${dir}/stderr.log"; then
    fail "${what} logged the replica runbook without a replica finding"
  fi
}

expect_quiet() {
  local dir="$1" what="$2"
  run_scenario "${dir}" || fail "${what}: script exited non-zero: $(cat "${dir}/stderr.log")"
  if grep -Fq 'ALERT_STATE=' "${dir}/stdout.log"; then fail "${what} reported a finding"; fi
  [ "$(deliveries "${dir}")" = "0" ] || fail "${what} attempted a webhook delivery"
  expect_no_replica_runbook "${dir}" "${what}"
}

# A cluster degraded well past any grace period.
old_stamp="$(date -u -r 0 +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d @0 +%Y-%m-%dT%H:%M:%SZ)"
degraded_body="$(
  jq -n --arg ts "${old_stamp}" '{
    items: [{
      metadata: { namespace: "umami", name: "umami-db" },
      spec: { instances: 3 },
      status: {
        readyInstances: 2,
        conditions: [{ type: "Ready", status: "True", lastTransitionTime: $ts }]
      }
    }]
  }'
)"
readonly degraded_body
healthy_body="$(
  jq -n --arg ts "${old_stamp}" '{
    items: [{
      metadata: { namespace: "umami", name: "umami-db" },
      spec: { instances: 3 },
      status: {
        readyInstances: 3,
        conditions: [{ type: "Ready", status: "True", lastTransitionTime: $ts }]
      }
    }]
  }'
)"
readonly healthy_body
archive_failed_body="$(
  jq -n --arg ts "${old_stamp}" '{
    items: [{
      metadata: { namespace: "wedding-app", name: "wedding-db", creationTimestamp: $ts },
      spec: {
        instances: 3,
        plugins: [{
          name: "barman-cloud.cloudnative-pg.io",
          isWALArchiver: true
        }]
      },
      status: {
        readyInstances: 3,
        conditions: [
          { type: "Ready", status: "True", lastTransitionTime: $ts },
          { type: "ContinuousArchiving", status: "False", lastTransitionTime: $ts }
        ]
      }
    }]
  }'
)"
readonly archive_failed_body
archive_missing_body="$(
  jq '.items[0].status.conditions |= map(select(.type != "ContinuousArchiving"))' \
    <<<"${archive_failed_body}"
)"
readonly archive_missing_body
archive_disabled_body="$(
  jq '.items[0].spec.plugins[0].enabled = false' <<<"${archive_failed_body}"
)"
readonly archive_disabled_body

# Scenario 1 — a degraded cluster fails the Job with the firing line, names the
# cluster, its ready/desired counts and the replica runbook in the Job log.
dir="$(setup_scenario degraded 200 "${degraded_body}")"
expect_firing "${dir}" "scenario 'degraded'"
grep -Fq 'umami/umami-db' "${dir}/stdout.log" ||
  fail "scenario 'degraded': the Job log does not name the degraded cluster"
grep -Fq '2/3 instances ready' "${dir}/stdout.log" ||
  fail "scenario 'degraded': the Job log does not carry the ready/desired counts"
replica_finding="$(grep -F '2/3 instances ready' "${dir}/stdout.log")"
[[ "${replica_finding}" == *"since ${old_stamp}"*"${replica_runbook}"* ]] ||
  fail "scenario 'degraded': the Job log does not append the runbook to the replica finding"
[ "$(grep -hFo "${replica_runbook}" "${dir}/stdout.log" "${dir}/stderr.log" | wc -l)" -eq 1 ] ||
  fail "scenario 'degraded': the Job log must include the replica runbook exactly once"
pass "a degraded cluster fails the Job and logs the cluster and replica runbook"

# Scenario 1b — INCIDENT REGRESSION. A database can be fully Ready while every
# WAL upload is rejected. That happened to wedding-db after its 2026-09-09
# replacement reused the predecessor's Barman server name: all three instances
# were healthy, so the replica-only check stayed silent for roughly three days.
dir="$(setup_scenario archive_failed 200 "${archive_failed_body}")"
expect_firing "${dir}" "scenario 'archive_failed'"
grep -Fq 'wedding-app/wedding-db' "${dir}/stdout.log" ||
  fail "scenario 'archive_failed': the Job log does not name the affected cluster"
grep -Fq 'WAL archiving' "${dir}/stdout.log" ||
  fail "scenario 'archive_failed': the Job log does not identify the failed archival condition"
grep -Fq 'ContinuousArchiving=False' "${dir}/stdout.log" ||
  fail "scenario 'archive_failed': the Job log does not identify the failed archival condition"
expect_no_replica_runbook "${dir}" "scenario 'archive_failed'"
pass "a Ready cluster with sustained WAL archival failure fails the Job"

# Scenario 1c — a configured archiver that never publishes its condition must
# not disappear from monitoring. Use Cluster creation as the fallback grace
# clock, then report the missing condition as Unknown.
dir="$(setup_scenario archive_missing 200 "${archive_missing_body}")"
expect_firing "${dir}" "scenario 'archive_missing'"
grep -Fq 'ContinuousArchiving=Unknown' "${dir}/stdout.log" ||
  fail "scenario 'archive_missing': the Job log does not identify the missing archival condition"
expect_no_replica_runbook "${dir}" "scenario 'archive_missing'"
pass "a configured archiver with no condition alerts after the grace period"

# Scenario 1d — an explicitly disabled plugin is retained configuration, not an
# active archiver. Its stale condition must not page until it is enabled again.
dir="$(setup_scenario archive_disabled 200 "${archive_disabled_body}")"
expect_quiet "${dir}" "scenario 'archive_disabled'"
pass "an explicitly disabled WAL archiver stays quiet"

# Scenario 3 — a healthy fleet is quiet, and says how many it checked.
dir="$(setup_scenario healthy 200 "${healthy_body}")"
expect_quiet "${dir}" "scenario 'healthy'"
grep -q 'Checked 1 CNPG cluster' "${dir}/stdout.log" ||
  fail "scenario 'healthy': the checked count was not reported"
pass "a healthy fleet is quiet and reports what it checked"

# Scenario 4 — SILENT-ZERO. A 500 from the kube API must fail the Job, never
# read as "nothing degraded".
dir="$(setup_scenario api_error 500 '{}')"
if run_scenario "${dir}"; then
  fail "scenario 'api_error': a 500 from the kube API was reported as success"
fi
[ "$(deliveries "${dir}")" = "0" ] ||
  fail "scenario 'api_error': attempted a delivery despite a failed API read"
grep -q 'kube API returned HTTP 500' "${dir}/stderr.log" ||
  fail "scenario 'api_error': the failure was not reported to stderr"
pass "a failing kube API read fails the Job instead of reading as healthy"

# Scenario 5 — SILENT-ZERO, second shape. A 200 whose body is not the expected
# list shape must also fail rather than count zero items.
dir="$(setup_scenario bad_shape 200 '{"unexpected":true}')"
if run_scenario "${dir}"; then
  fail "scenario 'bad_shape': an unparseable API response was reported as success"
fi
grep -q 'unexpected response shape' "${dir}/stderr.log" ||
  fail "scenario 'bad_shape': the shape guard did not report"
pass "an unexpected API response shape fails the Job"

# Scenario 5b — SILENT-ZERO, third shape. `has("items")` is satisfied by a
# non-array `items`, which then counts zero clusters and reports a malformed
# response as a healthy one. The guard must require the ARRAY, not the key.
dir="$(setup_scenario items_not_array 200 '{"items":{}}')"
if run_scenario "${dir}"; then
  fail "scenario 'items_not_array': a non-array items was reported as success"
fi
[ "$(deliveries "${dir}")" = "0" ] ||
  fail "scenario 'items_not_array': attempted a delivery on a malformed response"
grep -q 'unexpected response shape' "${dir}/stderr.log" ||
  fail "scenario 'items_not_array': the shape guard did not report"
pass "an items value that is not an array fails the Job"

# Scenario 6 — a CRD-less cluster is a supported state, not a failure.
dir="$(setup_scenario no_crd 404 '{}')"
expect_quiet "${dir}" "scenario 'no_crd'"
pass "a cluster without the CNPG CRD exits cleanly"

# Scenario 8 — a cluster degraded only INSIDE the grace period stays quiet, so
# a rolling restart or a scale-up does not page.
dir="$(setup_scenario within_grace 200 "$(
  jq -n --arg ts "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '{
    items: [{
      metadata: { namespace: "umami", name: "umami-db" },
      spec: { instances: 3 },
      status: {
        readyInstances: 2,
        conditions: [{ type: "Ready", status: "True", lastTransitionTime: $ts }]
      }
    }]
  }'
)")"
expect_quiet "${dir}" "scenario 'within_grace'"
pass "a cluster still inside the grace period does not page"

# A cluster that has never reported Ready uses its creation time for the
# grace period. A fresh bootstrap stays quiet, but a stalled one alerts.
dir="$(setup_scenario missing_ready_old 200 "$(
  jq --arg ts "${old_stamp}" \
    '.items[0] |= (.metadata.creationTimestamp = $ts | del(.status))' <<<"${degraded_body}"
)")"
expect_firing "${dir}" "scenario 'missing_ready_old'"
grep -Fq "Ready=Unknown since ${old_stamp}" "${dir}/stdout.log" ||
  fail "scenario 'missing_ready_old': the Job log does not report the missing readiness and its age"

dir="$(setup_scenario missing_ready_fresh 200 "$(
  jq --arg ts "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    '.items[0] |= (.metadata.creationTimestamp = $ts | del(.status))' <<<"${degraded_body}"
)")"
expect_quiet "${dir}" "scenario 'missing_ready_fresh'"
pass "missing readiness alerts only after the creation grace period"

# Scenario 8b — the archive condition gets its own grace clock. A new Cluster
# may report ContinuousArchiving=False while its sidecar starts; that ordinary
# transition must stay quiet even though every database instance is Ready.
dir="$(setup_scenario archive_within_grace 200 "$(
  jq --arg ts "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    '.items[0].metadata.creationTimestamp = $ts
     | (.items[0].status.conditions[] | select(.type == "ContinuousArchiving").lastTransitionTime) = $ts' \
    <<<"${archive_failed_body}"
)")"
expect_quiet "${dir}" "scenario 'archive_within_grace'"
pass "a WAL archiver still inside the grace period does not page"

# Scenario 9 — disk space. A full disk stops a database that is otherwise healthy.
dir="$(setup_scenario disk_full 200 "${healthy_body}")"
disk_answer 0.61 >"${dir}/disk-body.json"
expect_firing "${dir}" "scenario 'disk_full'"
grep -Fq 'umami-db-2 has used 61% of its disk' "${dir}/stdout.log" ||
  fail "scenario 'disk_full': the Job log does not name the instance and its disk use"
dir="$(setup_scenario disk_below 200 "${healthy_body}")"
disk_answer 0.59 >"${dir}/disk-body.json"
expect_quiet "${dir}" "scenario 'disk_below'"
pass "a database disk alerts at the limit and stays quiet below it"

backed_up_body="$(jq '(.items[0].status.conditions[] | select(.type == "ContinuousArchiving")).status = "True"' <<<"${archive_failed_body}")"
dir="$(setup_scenario disk_backup_container 200 "${backed_up_body}")"
disk_answer 0.2 | jq '.data.result[5].value[1] = "0.61"' >"${dir}/disk-body.json"
expect_firing "${dir}" "scenario 'disk_backup_container'"
dir="$(setup_scenario disk_not_backed_up 200 "${healthy_body}")"
printf '{"status":"success","data":{"result":[]}}' >"${dir}/disk-body.json"
expect_quiet "${dir}" "scenario 'disk_not_backed_up'"
grep -Fq 'umami-db (0 of 3 instances)' "${dir}/stdout.log" ||
  fail "scenario 'disk_not_backed_up': the Job log does not name the gap"
pass "any container of an instance counts, and only backed-up databases need figures"

# Missing or broken disk figures are a fault, never "enough space". They must
# not hide a degraded cluster either.
for broken in error no_figures one_missing bad_answer; do
  dir="$(setup_scenario "disk_${broken}" 200 "${backed_up_body}")"
  case "${broken}" in
    error) printf 503 >"${dir}/disk-code" ;;
    no_figures) printf '{"status":"success","data":{"result":[]}}' >"${dir}/disk-body.json" ;;
    one_missing) disk_answer 0.2 | jq 'del(.data.result[5])' >"${dir}/disk-body.json" ;;
    bad_answer) printf '{"status":"error"}' >"${dir}/disk-body.json" ;;
  esac
  if run_scenario "${dir}"; then
    fail "scenario 'disk_${broken}': a failed disk read was reported as success"
  fi
  grep -q 'disk space' "${dir}/stderr.log" ||
    fail "scenario 'disk_${broken}': the failed disk read was not reported"
done
dir="$(setup_scenario disk_error_degraded 200 "${degraded_body}")"
printf 503 >"${dir}/disk-code"
expect_firing "${dir}" "scenario 'disk_error_degraded'"
pass "a failed disk read fails the Job and hides no other finding"

# ---------------------------------------------------------------------------
# Wiring. A contract nothing runs protects nothing.
# ---------------------------------------------------------------------------

grep -Fq "scripts/tests/test-cnpg-degraded-alert.sh" "${ci_workflow}" ||
  fail "this test is not referenced from ${ci_workflow}"
grep -Fq "bash scripts/tests/test-cnpg-degraded-alert.sh" "${ci_workflow}" ||
  fail "this test is listed in the paths filter but never executed by a CI step"
yq -r '.jobs.changes.steps[] | select(.id == "filter") | .with.filters' "${ci_workflow}" |
  yq -e '.k8s[] | select(. == "scripts/tests/lib/alert-contract.shlib")' >/dev/null ||
  fail "a change to the shared alert helper must run the alert contracts"
pass "the contract is wired into CI and executed"

printf '\nAll cnpg-degraded-alert contract assertions passed.\n'
