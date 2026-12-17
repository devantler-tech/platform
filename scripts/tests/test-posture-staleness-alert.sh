#!/usr/bin/env bash
# Contract for the posture-staleness-alert CronJob.
#
# The detector exists for one failure shape: Kubescape's posture scan aborting
# without persisting anything, so every consumer reads "no new findings" — which
# is exactly what a compliant cluster looks like. On prod that went unnoticed for
# fifty-three days. The scenarios below replay it against a stubbed kube API, so
# what is asserted is what the container would really do. The script runs under
# dash when it is installed (the container's /bin/sh is busybox, not bash).
#
#   STAYS QUIET while the newest stored configuration scan is younger than the
#   threshold — including when that newest scan sits on a LATER page, which only
#   a reader that follows `continue` to exhaustion can see.
#
#   FIRES — fails the Job with the fixed `ALERT_STATE=firing` line and names the
#   cause in the Job log — when the newest scan is older than the threshold
#   (the 53-day RED), when the collection is empty, and when the scan API is not
#   served at all (HTTP 404). An empty or vanished collection is the silent zero
#   this check exists to catch, never a clean cluster.
#
#   FAILS LOUDLY without the firing line on a non-200 read, a malformed body, a
#   failed later page, pagination that never terminates, and a blank or zero
#   threshold, rather than reporting a partial or invented answer.
#
#   NEVER WRITES OR POSTS: the ClusterRole is list-only on the one scan kind, the
#   script carries no method override, and it reports only through its Job
#   result — no webhook Secret and no delivery (#4683).
#
# The script is extracted from the manifest rather than copied here, so this
# cannot drift into testing a stale transcription of it.
set -euo pipefail
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly coroot_dir="${root_dir}/k8s/bases/infrastructure/controllers/coroot"
readonly manifest="${coroot_dir}/cron-job-posture-staleness-alert.yaml"
readonly cluster_role="${coroot_dir}/cluster-role-posture-staleness-alert.yaml"
readonly binding="${coroot_dir}/cluster-role-binding-posture-staleness-alert.yaml"
readonly retired_secret="${coroot_dir}/secret-posture-staleness-alert.yaml"
readonly SCANS_URL='https://kubernetes.default.svc/apis/spdx.softwarecomposition.kubescape.io/v1beta1/workloadconfigurationscans'
# An opaque continuation token carrying the characters a query string would
# corrupt (`+` decodes as a space), as the real aggregated API's tokens do.
readonly TOKEN='eyJ2IjoibWV0YS5rOHMuaW8vdjEiLCJydiI6MTIzfQ+/=='
# shellcheck source=scripts/tests/lib/alert-contract.shlib
. "${root_dir}/scripts/tests/lib/alert-contract.shlib"
require_alert_contract_tools
for file in "${manifest}" "${cluster_role}" "${binding}"; do
  [ -f "${file}" ] || fail "not found: ${file} (run from the repository root)"
done
# The container's /bin/sh is busybox; dash is the closest POSIX shell a runner
# usually has, and it rejects the bashisms bash would silently accept.
if command -v dash >/dev/null 2>&1; then
  script_shell="dash"
else
  script_shell="bash"
fi
printf 'running the extracted script under %s\n' "${script_shell}"

# ---------------------------------------------------------------------------
# Structural assertions.
# ---------------------------------------------------------------------------
container_path='.spec.jobTemplate.spec.template.spec.containers[0]'
pod_path='.spec.jobTemplate.spec.template.spec'
script_body="$(yq eval "${container_path}.command[2]" "${manifest}")"
if [ -z "${script_body}" ] || [ "${script_body}" = "null" ]; then
  fail "could not extract the container script from ${manifest}"
fi

# Read-only: list on the one stored scan kind, bound to this CronJob's
# ServiceAccount only, and no HTTP method override in the script.
rules="$(yq eval -o=json '.rules' "${cluster_role}" | jq -cS .)"
[ "${rules}" = '[{"apiGroups":["spdx.softwarecomposition.kubescape.io"],"resources":["workloadconfigurationscans"],"verbs":["list"]}]' ] ||
  fail "ClusterRole must be exactly list on workloadconfigurationscans; found: ${rules}"
[ "$(yq eval '.roleRef.name' "${binding}")" = posture-staleness-alert ] ||
  fail "the binding does not grant the posture-staleness-alert ClusterRole"
[ "$(yq eval '.subjects | length' "${binding}")" = 1 ] &&
  [ "$(yq eval '.subjects[0].name' "${binding}")" = "$(yq eval "${pod_path}.serviceAccountName" "${manifest}")" ] &&
  [ "$(yq eval '.subjects[0].namespace' "${binding}")" = observability ] ||
  fail "the binding must grant only the CronJob's observability ServiceAccount"
if grep -Eq -- '(^|[[:space:]])(-X|--request)([[:space:]]|=|$)' <<<"${script_body}"; then
  fail "the script carries an HTTP method override; it must only read the kube API"
fi
pass "RBAC is list-only on workloadconfigurationscans and the script issues no write"

# The detector reports through its Job result (#4683): no Secret, no delivery.
if [ -e "${retired_secret}" ]; then
  fail "the detector must not ship a chat webhook Secret (#4683): ${retired_secret}"
fi
if [ "$(yq eval "[${pod_path}.volumes[] | select(.secret != null)] | length" "${manifest}")" != 0 ]; then
  fail "the detector must mount no Secret: it reports through its Job result (#4683)"
fi
if grep -q 'secretKeyRef' <<<"$(yq eval "${container_path}.env" "${manifest}")"; then
  fail "the detector must read no Secret through its environment (#4683)"
fi
if grep -Eiq 'webhook|slack|--config -|--data @|payload' <<<"${script_body}"; then
  fail "the detector must not post to a chat webhook (#4683)"
fi
grep -Fq 'echo "ALERT_STATE=firing"' <<<"${script_body}" ||
  fail "a finding must print the fixed ALERT_STATE=firing line"
[ "$(yq eval '.spec.jobTemplate.spec.backoffLimit' "${manifest}")" = 0 ] ||
  fail "a finding must fail the Job on its first run, not be retried away"
pass "the detector reports through its Job result, with no webhook Secret or delivery"

# The threshold is the container's own env var, so Flux must not substitute it.
[ "$(yq eval '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"]' "${manifest}")" = disabled ] ||
  fail "the CronJob must opt out of Flux substitution, or \${MAX_AGE_SECONDS} expands to empty"
max_age="$(yq eval "${container_path}.env[] | select(.name == \"MAX_AGE_SECONDS\") | .value" "${manifest}")"
[ "${max_age}" = 172800 ] || fail "the threshold must be two daily scan intervals (172800s); got: ${max_age}"
[ "$(yq eval '.spec.schedule' "${manifest}")" = '17 */6 * * *' ] || fail "the detector must run every six hours"
# The continuation token is opaque and may carry `+`; curl must encode it.
# shellcheck disable=SC2016  # matching the LITERAL `$cont` in the script.
grep -Fq -- '--data-urlencode "continue=$cont"' <<<"${script_body}" ||
  fail "the continuation token must reach curl through --data-urlencode, never interpolated into the URL"
pass "Flux substitution is disabled, the threshold is 48h, and pagination encodes its token"

# ---------------------------------------------------------------------------
# Behavioural scenarios.
# ---------------------------------------------------------------------------
work_root="$(mktemp -d /tmp/tmp.XXXXXXXXXX)"
trap 'rm -rf "${work_root}"' EXIT
now_epoch="$(date -u +%s)"
readonly now_epoch

ts() { # $1 seconds ago → RFC 3339
  local at=$((now_epoch - $1))
  if date -u -r "${at}" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null; then :; else date -u -d "@${at}" +%Y-%m-%dT%H:%M:%SZ; fi
}
scan() { # $1 seconds ago, $2 workload name → one stored configuration scan
  jq -cn --arg ts "$(ts "$1")" --arg name "$2" '
    {metadata: {name: ("deployment-" + $name), namespace: "default", creationTimestamp: $ts,
                labels: {"kubescape.io/workload-kind": "Deployment", "kubescape.io/workload-name": $name}}}'
}
page() { # $1 continue token ("" = last page); stdin: scans, one per line → list body
  jq -sc --arg cont "$1" '
    {apiVersion: "spdx.softwarecomposition.kubescape.io/v1beta1", kind: "WorkloadConfigurationScanList",
     metadata: (if $cont == "" then {} else {continue: $cont} end), items: .}'
}

# Build one scenario sandbox: a fake serviceaccount dir and a stubbed curl that
# serves the scan list page by page, keyed by the continuation token it is sent
# (pages.tsv maps token → page; "first" is the request without one). Any other
# request is a delivery attempt, which the detector must never make.
setup_scenario() {
  local name="$1"
  local dir="${work_root}/${name}"
  mkdir -p "${dir}/bin" "${dir}/sa" "${dir}/tmp" "${dir}/api"
  printf 'fake-ca' >"${dir}/sa/ca.crt"
  printf 'fake-token' >"${dir}/sa/token"
  # Default: one page, one scan an hour old.
  printf 'first\tpage1\n' >"${dir}/api/pages.tsv"
  scan 3600 web | page '' >"${dir}/api/page1.body"
  printf '200' >"${dir}/api/page1.code"
  cat >"${dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
# Stub curl. A kube API read (an -o to the in-cluster API server) is served from
# the scenario's canned pages; any other call is a delivery attempt.
set -uo pipefail
dir="${SCENARIO_DIR}"
out_file=""
url=""
cont="first"
limit=""
get=0
headers=""
prev=""
for arg in "$@"; do
  [ "${prev}" = "-o" ] && out_file="${arg}"
  [ "${prev}" = "-H" ] && headers="${headers} | ${arg}"
  if [ "${prev}" = "--data-urlencode" ]; then
    case "${arg}" in
      continue=*) cont="${arg#continue=}" ;;
      limit=*) limit="${arg#limit=}" ;;
    esac
  fi
  [ "${arg}" = "--get" ] && get=1
  case "${arg}" in https://*) url="${arg}" ;; esac
  prev="${arg}"
done
case "${url}" in
  https://kubernetes.default.svc/*) ;;
  *) out_file="" ;;
esac
if [ -n "${out_file}" ]; then
  key="$(awk -F '\t' -v t="${cont}" '$1 == t { print $2; exit }' "${dir}/api/pages.tsv")"
  if [ "${url}" != "${STUB_SCANS_URL}" ] || [ "${get}" != 1 ] || [ "${limit}" != 500 ] || [ -z "${key}" ]; then
    printf 'unstubbed: %s get=%s limit=%s continue=%s\n' "${url}" "${get}" "${limit}" "${cont}" >>"${dir}/stub-errors.log"
    printf '599'
    exit 0
  fi
  printf '%s%s\n' "${cont}" "${headers}" >>"${dir}/api-reads.log"
  cat "${dir}/api/${key}.body" >"${out_file}"
  cat "${dir}/api/${key}.code"
  exit 0
fi
printf 'delivered\n' >>"${dir}/deliveries.log"
exit 0
STUB
  chmod +x "${dir}/bin/curl"
  printf '%s' "${dir}"
}

# Run the extracted script in a sandbox, byte-identical to the container's except
# for the in-cluster absolute paths, which are redirected. $2 overrides the
# threshold the manifest sets.
run_scenario() {
  local dir="$1" threshold="${2-${max_age}}"
  local patched="${dir}/script.sh"
  {
    printf '%s\n' 'set -eu'
    printf "MAX_AGE_SECONDS='%s'\n" "${threshold}"
    printf "SA_OVERRIDE='%s'\n" "${dir}/sa"
    # ORDER IS LOAD-BEARING: the `/tmp/` rewrite runs FIRST, so the later
    # rewrite's sandbox path is not rewritten a second time.
    # shellcheck disable=SC2016  # `$SA_OVERRIDE` is emitted INTO the patched script.
    printf '%s\n' "${script_body}" |
      sed -e 's#/tmp/#'"${dir}"'/tmp/#g' \
        -e 's#^\( *\)SA=/var/run/secrets/kubernetes.io/serviceaccount$#\1SA="$SA_OVERRIDE"#'
  } >"${patched}"
  # shellcheck disable=SC2016  # matching the LITERAL `$SA_OVERRIDE` the sed wrote.
  grep -q 'SA="\$SA_OVERRIDE"' "${patched}" ||
    fail "serviceaccount path redirection did not apply; the script's SA line changed shape"
  ! grep -q -- "${dir}/tmp/${dir#/}" "${patched}" ||
    fail "a redirection rewrote another rule's output; the sandbox path is doubled"
  (
    cd "${dir}"
    PATH="${dir}/bin:${PATH}" SCENARIO_DIR="${dir}" STUB_SCANS_URL="${SCANS_URL}" \
      "${script_shell}" "${patched}" >"${dir}/stdout.log" 2>"${dir}/stderr.log"
  )
}
delivered() { [ -f "$1/deliveries.log" ]; }
reads() { if [ -f "$1/api-reads.log" ]; then wc -l <"$1/api-reads.log" | tr -d ' '; else echo 0; fi; }

# A finding fails the Job with the fixed firing line, which the platform alert
# publisher reads from the CronJob's last run. Nothing is posted anywhere.
expect_firing() {
  local dir="$1" what="$2"
  if run_scenario "${dir}"; then fail "${what} exited zero, so the publisher would read it as healthy"; fi
  grep -Fxq 'ALERT_STATE=firing' "${dir}/stdout.log" || fail "${what} did not print ALERT_STATE=firing: $(cat "${dir}/stderr.log")"
  ! delivered "${dir}" || fail "${what} attempted a webhook delivery"
}

expect_quiet() {
  local dir="$1" what="$2"
  run_scenario "${dir}" || fail "${what}: the script exited non-zero: $(cat "${dir}/stderr.log")"
  ! grep -Fq 'ALERT_STATE=' "${dir}/stdout.log" || fail "${what} reported a finding"
  ! delivered "${dir}" || fail "${what} attempted a webhook delivery"
}

# A broken read or threshold fails the Job WITHOUT the firing line, so it reads
# as a failed scan rather than as a finding. $3 overrides the threshold.
expect_error() {
  local dir="$1" what="$2"
  if run_scenario "${dir}" "${3-${max_age}}"; then fail "${what} exited 0"; fi
  ! grep -Fq 'ALERT_STATE=' "${dir}/stdout.log" || fail "${what} reported a finding instead of failing the scan"
  ! delivered "${dir}" || fail "${what} attempted a webhook delivery"
}

# 1. Current data, split over two pages. The newest scan is on page 2; page 1
#    alone holds only ten-day-old scans, so a reader that stopped after one page
#    would fire. Quiet, both pages read, the token passed through verbatim.
dir="$(setup_scenario current)"
printf 'first\tpage1\n%s\tpage2\n' "${TOKEN}" >"${dir}/api/pages.tsv"
{ scan 864000 api; scan 860000 worker; } | page "${TOKEN}" >"${dir}/api/page1.body"
{ scan 3600 web; scan 7200 cron; } | page '' >"${dir}/api/page2.body"
printf '200' >"${dir}/api/page2.code"
expect_quiet "${dir}" "current: fresh scan data on a later page"
[ "$(reads "${dir}")" = 2 ] || fail "current: expected two page reads, got $(reads "${dir}")"
grep -Fq "${TOKEN} | Authorization: Bearer fake-token" "${dir}/api-reads.log" ||
  fail "current: page 2 was not requested with the continuation token, authenticated: $(cat "${dir}/api-reads.log")"
grep -Fq 'Posture scan data is current: 4 object(s)' "${dir}/stdout.log" ||
  fail "current: the quiet verdict did not count all four scans across both pages: $(cat "${dir}/stdout.log")"
pass "current scan data stays quiet, read across every page"

# 2. Just inside and just past the 48h threshold.
dir="$(setup_scenario inside-threshold)"
scan $((max_age - 60)) web | page '' >"${dir}/api/page1.body"
expect_quiet "${dir}" "inside-threshold: scan data one minute younger than the threshold"
dir="$(setup_scenario past-threshold)"
scan $((max_age + 60)) web | page '' >"${dir}/api/page1.body"
expect_firing "${dir}" "past-threshold: scan data one minute older than the threshold"
pass "the threshold is honoured on both sides"

# 3. The prod RED: the newest stored scan is fifty-three days old. Fire, naming
#    its timestamp, its age and the collection size.
dir="$(setup_scenario frozen)"
stale_ts="$(ts $((53 * 86400 + 3600)))"
{ scan $((53 * 86400 + 3600)) web; scan $((60 * 86400)) api; } | page '' >"${dir}/api/page1.body"
expect_firing "${dir}" "frozen: fifty-three-day-old posture data (the RED nothing caught)"
for needle in 'Posture scan data is stale' "${stale_ts}" '53 day(s) old' 'across 2 object(s)'; do
  grep -Fq -- "${needle}" "${dir}/stdout.log" || fail "frozen: the Job log does not say '${needle}': $(cat "${dir}/stdout.log")"
done
pass "frozen posture data fails the Job, naming the newest scan and its age"

# 4. The silent zero: the API answers, but holds no scans at all.
dir="$(setup_scenario empty)"
page '' </dev/null >"${dir}/api/page1.body"
expect_firing "${dir}" "empty: an empty scan collection"
grep -Fq 'The scan collection is EMPTY' "${dir}/stdout.log" || fail "empty: the Job log does not say the collection is empty"
pass "an empty scan collection fails the Job rather than reading as a clean cluster"

# 5. The scanner's aggregated API is not served (HTTP 404): posture data has
#    stopped existing. Fire, never report success.
dir="$(setup_scenario api-absent)"
printf '%s' '{"kind":"Status","code":404}' >"${dir}/api/page1.body"
printf '404' >"${dir}/api/page1.code"
expect_firing "${dir}" "api-absent: a scan API that is not served"
grep -Fq 'NOT SERVED (HTTP 404)' "${dir}/stdout.log" || fail "api-absent: the Job log does not say the API is not served"
pass "a vanished scan API fails the Job"

# 6. Silent-zero guards: a non-200 read, a malformed body, and a failed later
#    page each fail the run without reporting a partial answer.
dir="$(setup_scenario api-error)"
printf '500' >"${dir}/api/page1.code"
expect_error "${dir}" "api-error: an HTTP 500 scan list"
grep -Fq 'HTTP 500 listing configuration scans' "${dir}/stderr.log" || fail "api-error: the failure does not name the HTTP code"
dir="$(setup_scenario api-shape)"
printf '%s' '{"items":{}}' >"${dir}/api/page1.body"
expect_error "${dir}" "api-shape: a malformed scan list"
grep -Fq 'unexpected response shape' "${dir}/stderr.log" || fail "api-shape: the failure does not say why"
dir="$(setup_scenario later-page-error)"
printf 'first\tpage1\n%s\tpage2\n' "${TOKEN}" >"${dir}/api/pages.tsv"
scan 3600 web | page "${TOKEN}" >"${dir}/api/page1.body"
printf '%s' '{}' >"${dir}/api/page2.body"
printf '503' >"${dir}/api/page2.code"
expect_error "${dir}" "later-page-error: a failed second page after a fresh first page"
grep -Fq 'HTTP 503 listing configuration scans' "${dir}/stderr.log" || fail "later-page-error: the failure does not name the HTTP code"
pass "a failed or malformed read fails the run loudly, on any page"

# 7. Pagination that never terminates is refused rather than reported partially.
dir="$(setup_scenario endless)"
printf 'first\tloop\nagain\tloop\n' >"${dir}/api/pages.tsv"
scan 3600 web | page again >"${dir}/api/loop.body"
printf '200' >"${dir}/api/loop.code"
expect_error "${dir}" "endless: pagination that never terminates"
grep -Fq 'pagination did not terminate after 50 pages' "${dir}/stderr.log" || fail "endless: the failure does not say why: $(cat "${dir}/stderr.log")"
[ "$(reads "${dir}")" = 50 ] || fail "endless: expected the 50-page bound, got $(reads "${dir}") reads"
pass "pagination that never terminates fails the run"

# 8. A blanked or zero threshold fails closed before any read, instead of
#    reporting fresh data as stale.
for bad in '' '0' '00' '48h'; do
  dir="$(setup_scenario "threshold-${#bad}-${bad:-blank}")"
  expect_error "${dir}" "threshold: MAX_AGE_SECONDS='${bad}'" "${bad}"
  grep -Fq 'MAX_AGE_SECONDS must be a positive integer' "${dir}/stderr.log" || fail "threshold: '${bad}' failed for the wrong reason: $(cat "${dir}/stderr.log")"
  [ "$(reads "${dir}")" = 0 ] || fail "threshold: '${bad}' read the API before validating its threshold"
done
pass "a blank, zero or non-numeric threshold fails closed before any read"

for d in "${work_root}"/*/; do
  [ -f "${d}/stub-errors.log" ] && fail "unstubbed API call in $(basename "${d}"): $(cat "${d}/stub-errors.log")"
done
printf 'PASS: posture-staleness-alert stays quiet on current data across pages, fails the Job on stale, empty or vanished posture data, and never reports a silent zero\n'
