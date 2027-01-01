#!/usr/bin/env bash
# Prove that no kagent image is signed before a scan that can refuse it.
#
# A stub Trivy supplies reports, so this needs no network: a critical vulnerability with a fix
# blocks, anything else is counted, and a failed, malformed or empty scan is UNKNOWN. The workflow
# half checks that every published digest is scanned before it is signed, that a pull request runs
# the same scan, that the pre-flight scripts run in every harness, and that the controller is
# scanned before the image it signs is archived.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
scan="${root}/scripts/kagent-harness/scan-image.sh"
publisher="${root}/.github/workflows/publish-kagent-claude-harness.yaml"
work="$(mktemp -d)"
completed=0
cleanup() {
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: kagent image scan: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
fail() {
  printf 'FAIL: kagent image scan: %s\n' "$1" >&2
  exit 1
}
for tool in jq yq; do command -v "${tool}" >/dev/null || fail "${tool} is required"; done

mkdir "${work}/bin"
cat >"${work}/bin/trivy" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >"${STUB_ARGS}"
env | sed -n 's/^\(TRIVY_[A-Z_]*\)=.*/\1/p' >"${STUB_ARGS}.env"
[[ "${STUB_RC:-0}" == 0 ]] || exit "${STUB_RC}"
while [[ $# -gt 0 ]]; do
  if [[ "$1" == --output ]]; then cp "${STUB_REPORT}" "$2"; fi
  shift
done
STUB
chmod +x "${work}/bin/trivy"
export STUB_ARGS="${work}/args" STUB_REPORT="${work}/report"

# expect <label> <exit code> <text> <report> [build target]
expect() {
  local label="$1" want="$2" text="$3" target="${5:-claude}" rc=0 out
  printf '%s' "$4" >"${STUB_REPORT}"
  out="$(PATH="${work}/bin:${PATH}" "${scan}" example.test/image@sha256:1 "${target}" 2>&1)" || rc=$?
  [[ "${rc}" == "${want}" ]] || fail "${label}: expected exit ${want}, got ${rc}: ${out}"
  [[ "${out}" == *"${text}"* ]] || fail "${label}: missing '${text}' in: ${out}"
}
os='{"Class":"os-pkgs","Packages":[{"Name":"p"}]}'
binary='{"Class":"lang-pkgs","Packages":[{"Name":"p"}]}'
# results <result...>: a report with these results
results() {
  local IFS=,
  printf '{"ArtifactName":"x","Results":[%s]}' "$*"
}
# report <vulnerabilities>: a harness report with these vulnerabilities
report() { results "${os}" "{\"Class\":\"lang-pkgs\",\"Packages\":[{\"Name\":\"p\"}],\"Vulnerabilities\":[$1]}"; }
critical='{"VulnerabilityID":"CVE-1","Severity":"CRITICAL","FixedVersion":"2"}'
critical_unfixed='{"VulnerabilityID":"CVE-2","Severity":"CRITICAL"}'
high='{"VulnerabilityID":"CVE-3","Severity":"HIGH","FixedVersion":"2"}'

expect 'no vulnerability' 0 '1 system and 1 binary packages, 0 vulnerabilities' "$(report '')"
expect 'critical with a fix' 1 BLOCKED "$(report "${high},${critical}")"
expect 'critical without a fix' 0 '1 critical without one' "$(report "${critical_unfixed}")"
expect 'high with a fix' 0 '1 high with a fix' "$(report "${high}")"
for target in claude codex native controller; do
  expect "${target} without system packages" 2 'no operating system package' "$(results "${binary}")" "${target}"
  expect "${target} without binaries" 2 'no binary' "$(results "${os}")" "${target}"
done
expect 'memory service' 0 '0 system and 1 binary' "$(results "${binary}")" portfolio-memory
expect 'memory service without its binary' 2 'no binary' "$(results)" portfolio-memory
expect 'plugin package' 0 '0 system and 0 binary' '{"ArtifactName":"x"}' agent-plugin
expect 'plugin package with a blocked binary' 1 BLOCKED "$(report "${critical}")" agent-plugin
expect 'nothing examined' 2 'no operating system package' '{"ArtifactName":"x"}'
expect 'empty report' 2 'not usable' ''
expect 'malformed report' 2 'not usable' '{"ArtifactName":'
expect 'another shape' 2 'not usable' '[]'
expect 'unknown target' 2 'unknown build target' "$(report '')" other
STUB_RC=1 expect 'failed scan' 2 'the scan failed' "$(report '')"

# Any option that narrows the scan would hide a blocking vulnerability, so the call is exact.
expect 'arguments' 0 '' "$(report '')"
arguments="$(sed -E 's#--config [^ ]+/trivy\.yaml#--config EMPTY#; s#--output [^ ]+#--output REPORT#' "${STUB_ARGS}")"
[[ "${arguments}" == "image --config EMPTY --quiet --scanners vuln --pkg-types os,library --severity UNKNOWN,LOW,MEDIUM,HIGH,CRITICAL --list-all-pkgs --format json --exit-code 0 --ignorefile ${root}/.trivyignore.yaml --output REPORT example.test/image@sha256:1" ]] ||
  fail "the scan was called with: ${arguments}"

# A TRIVY_* variable can narrow the scan as well, so only the cache folder reaches Trivy.
TRIVY_CACHE_DIR=x TRIVY_SKIP_DIRS=x TRIVY_IGNORE_STATUS=x expect 'variables' 0 '' "$(report '')"
[[ "$(cat "${STUB_ARGS}.env")" == TRIVY_CACHE_DIR ]] || fail "Trivy received: $(cat "${STUB_ARGS}.env")"

# index <job> <step name>: the step's position, which must exist exactly once
index() {
  local found
  found="$(JOB="$1" STEP="$2" yq '.jobs[strenv(JOB)].steps | to_entries[] | select(.value.name == strenv(STEP)) | .key' "${publisher}")"
  [[ "${found}" =~ ^[0-9]+$ ]] || fail "$1 needs exactly one step named '$2'"
  printf '%s' "${found}"
}
# exact <job> <step name> <expected JSON>: the whole step, so no condition, option or
# `|| true` can be added to it unseen
exact() {
  local at actual
  at="$(index "$1" "$2")"
  actual="$(yq -o=json "del(.jobs[\"$1\"].steps[${at}].name) | .jobs[\"$1\"].steps[${at}]" "${publisher}" | jq -cS .)"
  [[ "${actual}" == "$(jq -cS . <<<"$3")" ]] || fail "$1 step '$2' is not the reviewed one: ${actual}"
}
build="$(index publish 'Build and push image')"
scanned="$(index publish 'Scan the pushed digest')"
signed="$(index publish 'Sign and verify published digest')"
((build < scanned && scanned < signed)) || fail 'the pushed digest is not scanned before it is signed'
tagged="$(index publish 'Point the main tag at the signed image')"
((signed < tagged)) || fail 'the main tag moves before the image is signed'
[[ "$(yq -o=json ".jobs.publish.steps[${tagged}] | keys" "${publisher}" | jq -c sort)" == '["env","name","run"]' ]] ||
  fail 'the main tag can move to an unsigned image'
(($(index build 'Scan the image') > $(index build 'Build image'))) || fail 'the pull request scan runs before the build'
# shellcheck disable=SC2016 # Literal workflow text.
{
  exact publish 'Scan the pushed digest' '{
    "env": {"DIGEST": "${{ steps.build.outputs.digest }}", "BUILD_TARGET": "${{ matrix.target }}"},
    "run": "set -euo pipefail\ntest -n \"${DIGEST}\"\nscripts/kagent-harness/scan-image.sh \"${IMAGE}@${DIGEST}\" \"${BUILD_TARGET}\"\n"}'
  exact build 'Scan the image' '{
    "run": "scripts/kagent-harness/scan-image.sh \"kagent-${BUILD_TARGET}:pr\" \"${BUILD_TARGET}\""}'
  exact build 'Run the pre-flight scripts in the harness' '{
    "if": "matrix.target == '\''claude'\'' || matrix.target == '\''codex'\'' || matrix.target == '\''native'\''",
    "run": "scripts/kagent-harness/smoke-preflight.sh \"kagent-${BUILD_TARGET}:pr\" \"${BUILD_TARGET}\""}'
  sign="$(yq -o=json ".jobs.publish.steps[${signed}]" "${publisher}")"
  jq -e '(keys == ["env", "name", "run"]) and .env == {"DIGEST": "${{ steps.build.outputs.digest }}"}
    and ([.run | split("\n")[] | select(test("cosign +sign"))] == [".github/scripts/retry-signing.sh cosign sign --yes \"${IMAGE}@${DIGEST}\""])' \
    <<<"${sign}" >/dev/null || fail 'the signing step can run without the scan, or signs something else'
}
# Signing happens in that one step, and no job or earlier step ignores a failure.
[[ "$(yq -o=json '.' "${publisher}" | jq '[.jobs[].steps[]? | select((.run // "") | test("cosign +sign"))] | length')" == 1 ]] ||
  fail 'an image is signed outside the reviewed step'
[[ "$(yq -o=json '.' "${publisher}" | jq '[.jobs[] | ., .steps[]? | select(has("continue-on-error"))] | length')" == 0 ]] ||
  fail 'the publisher ignores a failure'
[[ "$(yq '.jobs.publish.strategy.fail-fast' "${publisher}")" == false ]] ||
  fail 'one refused image cancels the others'
# This test runs when only the publisher changes, and an accepted vulnerability is scanned.
ci="${root}/.github/workflows/ci.yaml"
yq -e '.jobs.changes.steps[] | select(.with.filters) | .with.filters | from_yaml | .k8s[] | select(. == ".github/workflows/publish-kagent-claude-harness.yaml")' "${ci}" >/dev/null 2>&1 ||
  fail 'a change to the publisher alone does not run this test'
yq -e '.on.pull_request.paths[] | select(. == ".trivyignore.yaml")' "${publisher}" >/dev/null 2>&1 ||
  fail 'an accepted vulnerability is not scanned on its pull request'

# The controller is built and scanned in one job. The next job signs the image that job archived.
publisher="${root}/.github/workflows/publish-kagent-controller.yaml"
built="$(index verify 'Build and smoke-test the image')"
scanned="$(index verify 'Scan the image')"
archived="$(index verify 'Archive the verified image')"
((built < scanned && scanned < archived)) || fail 'the controller is not scanned between its build and its archive'
# shellcheck disable=SC2016 # Literal workflow text.
exact verify 'Scan the image' '{
  "run": "scripts/kagent-harness/scan-image.sh \"${IMAGE}:${IMAGE_TAG}\" controller"}'
yq -o=json '.' "${publisher}" | jq -e --argjson after "${scanned}" '
  .jobs.publish.needs == "verify"
  and .jobs.publish.if == "github.ref == '\''refs/heads/main'\'' && github.event_name != '\''pull_request'\''"
  and ([.jobs[] | ., .steps[] | select(has("continue-on-error"))] | length) == 0
  and ([.jobs.verify.steps[$after:][] | select((.run // "") | test("docker +((image|buildx|builder|container) +)?(build|bake|tag|pull|load|import|commit)"))] | length) == 0
  and ([.jobs | to_entries[] | .key as $job | .value.steps[] | select((.run // "") | test("cosign +sign")) | $job]) == ["publish"]
  and ([.jobs.publish.steps[] | select((.run // "") | contains("= \"${IMAGE_ID}\""))] | length) == 1' >/dev/null ||
  fail 'the controller can be signed without the scan, or as another image'
for path in .trivyignore.yaml scripts/kagent-harness/scan-image.sh; do
  WANT="${path}" yq -e '.on.pull_request.paths[] | select(. == strenv(WANT))' "${publisher}" >/dev/null 2>&1 ||
    fail "a change to ${path} does not scan the controller on its pull request"
done
yq -e '.jobs.changes.steps[] | select(.with.filters) | .with.filters | from_yaml | .k8s[] | select(. == ".github/workflows/publish-kagent-controller.yaml")' "${ci}" >/dev/null 2>&1 ||
  fail 'a change to the controller publisher alone does not run this test'

completed=1
printf 'PASS: kagent image scan\n'
