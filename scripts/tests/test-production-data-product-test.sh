#!/usr/bin/env bash

# Exercise the production data product test runner against a fake cluster.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT
mkdir "${scratch}/bin"
digest="sha256:$(printf 'a%.0s' {1..64})"
readonly digest
readonly id=0123456789abcdef01234567
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

cat >"${scratch}/bin/kubectl" <<'FAKE'
#!/usr/bin/env bash
case " $* " in
  *" proxy "*)
    echo 'Starting to serve on 127.0.0.1:12345'
    echo $$ >"${FAKE_DIR}/proxy-pid"
    exec sleep 30
    ;;
  *" get --raw "*) printf '{"result":{"status":"%s"}}\n' "${FAKE_STATUS}" ;;
  *" khoist "* | *" apps-tests "*)
    stale=other
    [[ " $* " == *" ${FAKE_STALE_STAGE:-none} "* ]] || stale="${FAKE_REVISION}"
    printf '{"metadata":{"generation":2},"status":{"lastAppliedRevision":"%s","conditions":[{"type":"Ready","status":"True","observedGeneration":2}]}}\n' "${stale}"
    ;;
  *) exit 1 ;;
esac
FAKE
cat >"${scratch}/bin/curl" <<'FAKE'
#!/usr/bin/env bash
echo x >>"${FAKE_DIR}/submits"
while (($#)); do
  [[ "$1" != --data-binary ]] || cp "${2#@}" "${FAKE_DIR}/request.json"
  shift
done
[[ "${FAKE_SUBMIT:-ok}" == ok ]] || exit 22
printf '{"id":"0123456789abcdef01234567"}\n'
FAKE
chmod +x "${scratch}/bin/"*

# run <expected exit> <expected text> [VAR=value...]
run() {
  local expected=$1 text=$2 status=0
  shift 2
  : >"${scratch}/submits"
  env PATH="${scratch}/bin:${PATH}" FAKE_DIR="${scratch}" FAKE_REVISION="latest@${digest}" FAKE_STATUS=passed \
    DATA_PRODUCT_TEST_WAIT_SECONDS=2 DATA_PRODUCT_TEST_STAGE_WAIT_SECONDS=2 DATA_PRODUCT_TEST_POLL_SECONDS=0.1 "$@" \
    bash scripts/run-production-data-product-test.sh admin@prod "${digest}" 1-1-deploy >"${scratch}/out" 2>&1 || status=$?
  [[ "${status}" == "${expected}" ]] || fail "expected exit ${expected}, got ${status}: $(<"${scratch}/out")"
  grep -qF "${text}" "${scratch}/out" || fail "expected '${text}', got: $(<"${scratch}/out")"
}

run 0 "passed (Testkube execution ${id})"
! kill -0 "$(<"${scratch}/proxy-pid")" 2>/dev/null || fail 'the proxy outlived the test run'
jq -e --arg revision "latest@${digest}" '
  .config == {revision: $revision, domain: "platform.devantler.tech", ksailReleases: "true", publisherReview: "true"} and
  .tags["deployment-id"] == "1-1-deploy"' "${scratch}/request.json" >/dev/null || fail 'the submitted test is wrong'
run 1 "failed (Testkube execution ${id})" FAKE_STATUS=failed
run 1 'did not finish in time' FAKE_STATUS=running
run 1 'did not finish in time' FAKE_STATUS=
for stage in khoist apps-tests; do
  run 1 'not started' FAKE_STALE_STAGE="${stage}"
  [[ ! -s "${scratch}/submits" ]] || fail "a test started before the ${stage} stage was ready"
done
run 1 'could not be started' FAKE_SUBMIT=lost
[[ "$(wc -l <"${scratch}/submits")" -eq 1 ]] || fail 'a lost answer must not start a second test'

# The deploy reports the result and never fails on it.
step="$(yq -er '[.runs.steps[] | select(.name == "🧪 Run the production data product test")] | .[0].run' \
  .github/actions/deploy-prod/action.yml)"
mkdir "${scratch}/scripts"
printf '#!/usr/bin/env bash\necho "data product test: failed"\nexit 1\n' >"${scratch}/scripts/run-production-data-product-test.sh"
(cd "${scratch}" && GITHUB_RUN_ID=1 GITHUB_RUN_ATTEMPT=1 GITHUB_JOB=deploy PLATFORM_MANIFEST_DIGEST="${digest}" \
  HOME="${scratch}" bash -euo pipefail -c "${step}") >"${scratch}/out" || fail 'a failed test must not fail the deploy'
grep -q '^::warning::data product test: failed$' "${scratch}/out" || fail 'a failed test must be reported as a warning'
printf 'PASS: the production data product test runs once per ready deploy and never fails it\n'
