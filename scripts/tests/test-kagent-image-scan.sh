#!/usr/bin/env bash
# Prove that no kagent image is signed before a scan that can refuse it.
#
# A stub Trivy supplies reports, so this needs no network: a critical vulnerability with a fix
# blocks, anything else is counted, and a failed, malformed or empty scan is UNKNOWN. The workflow
# half checks that every published digest is scanned before it is signed, that a pull request runs
# the same scan, and that the pre-flight scripts run in both harnesses that start with them.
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
[[ "${STUB_RC:-0}" == 0 ]] || exit "${STUB_RC}"
while [[ $# -gt 0 ]]; do
  if [[ "$1" == --output ]]; then cp "${STUB_REPORT}" "$2"; fi
  shift
done
STUB
chmod +x "${work}/bin/trivy"
export STUB_ARGS="${work}/args" STUB_REPORT="${work}/report"

# expect <label> <exit code> <text> <report> [scan options...]
expect() {
  local label="$1" want="$2" text="$3" rc=0 out
  printf '%s' "$4" >"${STUB_REPORT}"
  shift 4
  out="$(PATH="${work}/bin:${PATH}" "${scan}" example.test/image@sha256:1 "$@" 2>&1)" || rc=$?
  [[ "${rc}" == "${want}" ]] || fail "${label}: expected exit ${want}, got ${rc}: ${out}"
  [[ "${out}" == *"${text}"* ]] || fail "${label}: missing '${text}' in: ${out}"
}
# report <vulnerabilities json>: one scanned package with these vulnerabilities
report() { printf '{"ArtifactName":"x","Results":[{"Packages":[{"Name":"p"}],"Vulnerabilities":%s}]}' "$1"; }
critical='{"VulnerabilityID":"CVE-1","Severity":"CRITICAL","FixedVersion":"2"}'
critical_unfixed='{"VulnerabilityID":"CVE-2","Severity":"CRITICAL"}'
high='{"VulnerabilityID":"CVE-3","Severity":"HIGH","FixedVersion":"2"}'

expect 'no vulnerability' 0 '1 packages, 0 vulnerabilities' "$(report '[]')"
expect 'critical with a fix' 1 BLOCKED "$(report "[${high},${critical}]")"
expect 'critical without a fix' 0 '1 critical without one' "$(report "[${critical_unfixed}]")"
expect 'high with a fix' 0 '1 high with a fix' "$(report "[${high}]")"
expect 'block found in a later result' 1 BLOCKED \
  "{\"ArtifactName\":\"x\",\"Results\":[{\"Packages\":[{\"Name\":\"p\"}]},{\"Vulnerabilities\":[${critical}]}]}"
expect 'nothing examined' 2 'no package to examine' '{"ArtifactName":"x"}'
expect 'content-only image' 0 '0 packages' '{"ArtifactName":"x"}' --content-only
expect 'content-only does not excuse a block' 1 BLOCKED "$(report "[${critical}]")" --content-only
expect 'empty report' 2 'not usable' ''
expect 'malformed report' 2 'not usable' '{"ArtifactName":'
expect 'another shape' 2 'not usable' '[]'
expect 'unknown option' 2 'unknown option' "$(report '[]')" --skip
STUB_RC=1 expect 'failed scan' 2 'the scan failed' "$(report '[]')"
expect 'arguments' 0 '' "$(report '[]')"
[[ "$(<"${STUB_ARGS}")" == *"--ignorefile ${root}/.trivyignore.yaml"*" example.test/image@sha256:1" ]] ||
  fail 'the scan does not use the reviewed ignore file on the named image'

# index <job> <step name>: the step's position, which must exist exactly once
index() {
  local found
  found="$(JOB="$1" STEP="$2" yq '.jobs[strenv(JOB)].steps | to_entries[] | select(.value.name == strenv(STEP)) | .key' "${publisher}")"
  [[ "${found}" =~ ^[0-9]+$ ]] || fail "$1 needs exactly one step named '$2'"
  printf '%s' "${found}"
}
build="$(index publish 'Build and push image')"
scanned="$(index publish 'Scan the pushed digest')"
signed="$(index publish 'Sign and verify published digest')"
((build < scanned && scanned < signed)) || fail 'the pushed digest is not scanned before it is signed'
step="$(yq ".jobs.publish.steps[${scanned}]" "${publisher}")"
# shellcheck disable=SC2016 # Literal workflow text.
[[ "${step}" == *'scan-image.sh "${IMAGE}@${DIGEST}"'* && "${step}" == *'steps.build.outputs.digest'* ]] ||
  fail 'the publisher does not scan the digest it signs'
pr_scan="$(index build 'Scan the image')"
preflight="$(index build 'Run the pre-flight scripts in the harness')"
((pr_scan > $(index build 'Build image'))) || fail 'the pull request scan runs before the build'
for gate in ".jobs.publish.steps[${scanned}]" ".jobs.build.steps[${pr_scan}]"; do
  [[ "$(yq "${gate} | (has(\"if\") or has(\"continue-on-error\"))" "${publisher}")" == false ]] ||
    fail "${gate} can be skipped or ignored"
done
[[ "$(yq ".jobs.build.steps[${preflight}].if" "${publisher}")" == "matrix.target == 'claude' || matrix.target == 'codex'" &&
"$(yq ".jobs.build.steps[${preflight}] | has(\"continue-on-error\")" "${publisher}")" == false ]] ||
  fail 'the pre-flight scripts do not run in the Claude and Codex images'

completed=1
printf 'PASS: kagent image scan\n'
