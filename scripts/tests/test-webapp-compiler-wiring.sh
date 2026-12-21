#!/usr/bin/env bash
# Execute the real required-result boundary; a skipped selected compiler is not success.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ci="$(yq -o=json '.' "${root}/.github/workflows/ci.yaml")"
main="$(yq -o=json '.' "${root}/.github/workflows/validate-main.yaml")"
work="$(mktemp -d)"
trap 'rm -rf -- "${work}"' EXIT
fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# Execute the actual hosted script's entire credential preamble. Neither input
# nor a copied variable's inherited export attribute may reach child processes.
fixture_token=ghs_opaque-fixture.value.with.dots
awk '/^root=/{exit} {print}' "$root/scripts/tests/test-webapp-runtime-hosted.sh" >"$work/preamble.sh"
cat >>"$work/preamble.sh" <<'PREAMBLE'
[[ "$hosted_ci_read_token" == "$FIXTURE_TOKEN" ]]
bash -c '[[ -z "${PREBUILT_CI_READ_TOKEN:-}" && -z "${hosted_ci_read_token:-}" ]]'
PREAMBLE
PREBUILT_CI_READ_TOKEN="$fixture_token" FIXTURE_TOKEN="$fixture_token" hosted_ci_read_token=ambient_export_attribute \
  bash -x "$work/preamble.sh" >"$work/preamble.log" 2>&1
if grep -Fq "$fixture_token" "$work/preamble.log"; then fail 'hosted credential reached traced output'; fi

# Require the compiler, scanner and hosted trial inside the read-only job.
# $1 is workflow JSON; $2 is its exact selection expression, or empty for main.
# Lint runs separately so only the runtime script receives the CI credential.
check_job() {
  local input="$1" selection="$2"
  jq -e --arg selection "${selection}" --arg main_fixture "steps.merge-webapp-proof.outputs.reusable != 'true'" '
    .jobs["validate-webapp-compiler"] as $job
    | $job != null
      and $job.permissions == (if $selection == "" then {"contents":"read","actions":"read"} else {"contents":"read"} end)
      and ($job["continue-on-error"] // false) == false
      and ($job["timeout-minutes"] > 0 and $job["timeout-minutes"] <= 25)
      and (if $selection == "" then ($job | has("if") | not)
           else $job.if == $selection and $job.needs == ["changes"] end)
      and ([ $job.steps[] | select((.run // "") | contains("bash scripts/tests/test-webapp-compiler.sh")) ]
           | length == 0)
      and $job["runs-on"] == "ubuntu-24.04"
      and ([ $job.steps[] | select((.run // "") | contains("bash scripts/tests/test-webapp-compiled-scan.sh")) ]
           | length == 1 and (.[0] | has("if") | not)
             and (.[0]["continue-on-error"] // false) == false
             and .[0].run == ((if $selection == "" then ""
                else ": \"${KRO_API_BASE:?missing compiled WebApp API base}\"\n" end)
               + "shellcheck scripts/tests/test-webapp-compiled-scan.sh\nbash scripts/tests/test-webapp-compiled-scan.sh\n"))
      and ([ $job.steps[] | select((.run // "") | contains("bash scripts/tests/test-webapp-runtime-hosted.sh")) ]
           | length == 1
             and (if $selection == "" then .[0].if == $main_fixture else (.[0] | has("if") | not) end)
             and (.[0]["continue-on-error"] // false) == false
             and .[0].run == "bash scripts/tests/test-webapp-runtime-hosted.sh"
             and .[0].env == {PREBUILT_CI_READ_TOKEN:"${{ github.token }}"})
      and ([$job.steps | to_entries[] | select((.value.uses // "") | startswith("kubeshop/setup-testkube@"))] as $cli
        | [$job.steps | to_entries[] | select(.value.id == "webapp-runtime")] as $runtime
        | ($cli | length) == 1 and ($runtime | length) == 1 and $cli[0].key < $runtime[0].key
          and ($cli[0].value.uses | test("^kubeshop/setup-testkube@[a-f0-9]{40}( |$)"))
          and (if $selection == "" then $cli[0].value.if == $main_fixture else ($cli[0].value | has("if") | not) end)
          and ($cli[0].value["continue-on-error"] // false) == false
          and $cli[0].value.with.namespace == "testkube"
          and $runtime[0].value.run == "bash scripts/tests/test-webapp-runtime-hosted.sh")
      and (if $selection == "" then
        [$job.steps | to_entries[] | select(.value.id == "merge-webapp-proof")] as $proof |
        [$job.steps | to_entries[] | select((.value.uses // "") | startswith("kubeshop/setup-testkube@"))] as $cli |
        ($proof | length) == 1 and ($cli | length) == 1 and $proof[0].key < $cli[0].key
          and $proof[0].value.if == "github.event_name == '\''push'\''"
          and $proof[0].value.env == {GH_TOKEN:"${{ github.token }}"}
          and $proof[0].value.run == "bash .github/scripts/find-testkube-merge-proof.sh webapp"
        else ([$job.steps[] | select(.id == "merge-webapp-proof")] | length) == 0 end)
      and ([ $job.steps[] | select((.run // "") | contains("shellcheck scripts/tests/test-webapp-runtime-hosted.sh")) ]
           | length == 1 and (.[0] | has("if") | not)
             and (.[0]["continue-on-error"] // false) == false
             and .[0].run == "shellcheck scripts/tests/test-webapp-runtime-hosted.sh\n"
             and (.[0].env.PREBUILT_CI_READ_TOKEN? // "") == "")
      and (.env.PREBUILT_CI_READ_TOKEN? // "") == ""
      and ($job.env.PREBUILT_CI_READ_TOKEN? // "") == ""
      and ([ $job.steps[] | select(.env.PREBUILT_CI_READ_TOKEN?) ] | length) == 1
      and ([ $job.steps[] | select((.run // "") | contains("bash scripts/tests/test-webapp-inputs.sh")) ]
           | length == 1 and (.[0] | has("if") | not)
             and (.[0]["continue-on-error"] // false) == false
             and .[0].run == "shellcheck scripts/validate-webapp-inputs.sh scripts/tests/test-webapp-inputs.sh\nbash scripts/tests/test-webapp-inputs.sh\n")
  ' <<<"${input}" >/dev/null || fail 'compiler job is absent, bypassed or unbounded'
}
check_job "${ci}" "needs.changes.outputs.k8s == 'true'"
check_job "${main}" ""

# Exercise the scan entrypoint without starting envtest. The selected base
# must reach the compiler, and a failed compile must stop before Trivy scans.
scan_fixture="$work/scan-fixture/scripts/tests"
mkdir -p "$scan_fixture" "$work/bin"
cp "$root/scripts/tests/test-webapp-compiled-scan.sh" "$scan_fixture/"
printf '%s\n' 'exit 0' >"$scan_fixture/test-webapp-inputs-wiring.sh"
cat >"$scan_fixture/test-webapp-compiler.sh" <<'COMPILER'
printf '%s\n' "$KRO_API_BASE" >"$COMPILER_RECEIPT"
[[ "$PLATFORM_COMPILED_WEBAPP_DIR" == /*/compiled ]] || exit 2
mkdir -p "$PLATFORM_COMPILED_WEBAPP_DIR"
printf '{}\n' >"$PLATFORM_COMPILED_WEBAPP_DIR/enabled.json"
echo 'fixture compiler failed'
exit 1
COMPILER
cat >"$work/bin/trivy" <<'TRIVY'
#!/usr/bin/env bash
if [[ "$1" == --version ]]; then
  echo 'Version: 0.74.0'
else
  touch "$SCANNER_RECEIPT"
fi
TRIVY
chmod +x "$work/bin/trivy"
if PATH="$work/bin:$PATH" KRO_API_BASE=fixture-base COMPILER_RECEIPT="$work/compiler.receipt" \
  SCANNER_RECEIPT="$work/scanner.receipt" bash "$scan_fixture/test-webapp-compiled-scan.sh" >"$work/scan.log" 2>&1; then
  fail 'a failed WebApp compile must fail the scan'
fi
grep -Fxq fixture-base "$work/compiler.receipt" && grep -Fxq 'fixture compiler failed' "$work/scan.log" &&
  [[ ! -e "$work/scanner.receipt" ]] || fail 'the scan did not compile the selected base before running Trivy'
# KRO ignores CEL rules when it compares an installed API, so the compiler must
# judge the Tenant API against the base revision, fetched before it runs
# (platform#6420). On main the commit itself is the installed API.
check_api_base() {
  jq -e '
    .jobs["validate-webapp-compiler"].steps as $steps
    | [$steps | to_entries[] | select((.value.run // "") | contains("KRO_API_BASE="))] as $base
    | [$steps | to_entries[] | select((.value.run // "") | contains("bash scripts/tests/test-webapp-compiled-scan.sh"))] as $compile
    | [$steps | to_entries[] | select((.value.uses // "") | startswith("actions/checkout@"))] as $checkout
    | ($base | length) == 1 and ($compile | length) == 1
      and ($checkout | length) == 1 and $checkout[0].key < $base[0].key
      and ($checkout[0].value.with["fetch-depth"] | type == "number" and (. == 0 or . >= 2))
      and $checkout[0].value.with["persist-credentials"] == false
      and $base[0].key < $compile[0].key
      and ($base[0].value | has("if") | not)
      and ($base[0].value["continue-on-error"] // false) == false
      and $base[0].value.env == {
        EVENT_NAME: "${{ github.event_name }}",
        PR_BASE_REF: "${{ github.base_ref }}",
        MERGE_GROUP_BASE_SHA: "${{ github.event.merge_group.base_sha }}"}
      and ($base[0].value.run | contains("git fetch --no-tags --quiet --depth=1 origin \"$refspec\""))
      and ($base[0].value.run | contains(">>\"$GITHUB_ENV\""))
      and ($compile[0].value.env.KRO_API_BASE? // "") == ""
  ' <<<"$1" >/dev/null || fail 'the compiler must judge the Tenant API against the fetched base revision'
}
check_api_base "${ci}"

# A speculative queue base is in the candidate's ancestry even when a separate
# fetch by SHA cannot reach it. Exercise the real workflow step with no remote.
jq -er '.jobs["validate-webapp-compiler"].steps[] | select((.run // "") | contains("KRO_API_BASE=")) | .run' \
  <<<"${ci}" >"$work/resolve-api-base.sh"
checkout_depth="$(jq -er '.jobs["validate-webapp-compiler"].steps[] | select((.uses // "") | startswith("actions/checkout@")) | .with["fetch-depth"]' <<<"${ci}")"
git init -q --initial-branch=main "$work/base-origin"
git -C "$work/base-origin" config user.name 'Fixture'
git -C "$work/base-origin" config user.email 'fixture@example.invalid'
git -C "$work/base-origin" -c commit.gpgsign=false commit -q --allow-empty -m 'Queue base'
queue_base="$(git -C "$work/base-origin" rev-parse HEAD)"
git -C "$work/base-origin" -c commit.gpgsign=false commit -q --allow-empty -m 'Queue candidate'
git init -q "$work/candidate"
if [[ "$checkout_depth" == 0 ]]; then
  git -C "$work/candidate" fetch -q "file://$work/base-origin" HEAD
else
  git -C "$work/candidate" fetch -q --depth="$checkout_depth" "file://$work/base-origin" HEAD
fi
git -C "$work/candidate" checkout -q --detach FETCH_HEAD
git -C "$work/candidate" remote add origin "file://$work/unavailable-origin"
(
  cd "$work/candidate"
  EVENT_NAME=merge_group MERGE_GROUP_BASE_SHA="$queue_base" GITHUB_ENV="$work/queue.env" \
    bash -e "$work/resolve-api-base.sh"
) || fail 'the compiler must resolve a speculative base from the candidate checkout'
grep -Fxq "KRO_API_BASE=$queue_base" "$work/queue.env" || fail 'the compiler selected a different queue base'
if (
  cd "$work/candidate"
  EVENT_NAME=merge_group MERGE_GROUP_BASE_SHA=0000000000000000000000000000000000000000 \
    GITHUB_ENV="$work/unavailable.env" bash -e "$work/resolve-api-base.sh"
) >"$work/unavailable.log" 2>&1; then
  fail 'a missing merge-group base must still fail'
fi

jq -e '[.jobs["validate-webapp-compiler"].steps[] | select((.run // "") | contains("bash scripts/tests/test-webapp-compiled-scan.sh"))]
  | length == 1 and .[0].env == {KRO_API_BASE: "HEAD"}' <<<"${main}" >/dev/null ||
  fail 'main must judge the Tenant API against itself'
for mutation in \
  'del(.jobs["validate-webapp-compiler"].steps[] | select((.run // "") | contains("KRO_API_BASE=")))' \
  '(.jobs["validate-webapp-compiler"].steps[] | select((.run // "") | contains("KRO_API_BASE="))).if = "false"' \
  '(.jobs["validate-webapp-compiler"].steps[] | select((.run // "") | contains("KRO_API_BASE=")))["continue-on-error"] = true' \
  '(.jobs["validate-webapp-compiler"].steps[] | select((.run // "") | contains("bash scripts/tests/test-webapp-compiled-scan.sh"))).env.KRO_API_BASE = "HEAD"' \
  '.jobs["validate-webapp-compiler"].steps |= (map(select((.run // "") | contains("KRO_API_BASE=") | not)) + map(select((.run // "") | contains("KRO_API_BASE="))))'; do
  if (check_api_base "$(jq "$mutation" <<<"${ci}")") >"${work}/api-base.log" 2>&1; then
    fail "a missing, skippable, overridden or late base revision was accepted: ${mutation}"
  fi
done
jq -e '
  (.jobs["deploy-prod"].needs | index("validate-webapp-compiler") != null)
  and (.jobs["ci-required-checks"].needs | index("validate-webapp-compiler") != null)
  and any(.jobs["ci-required-checks"].steps[];
    (.with["job-results"] // "") | contains("${{ needs.validate-webapp-compiler.result }}"))
  and (.jobs["validate-repository-guards"] | has("if") | not)
  and (.jobs["validate-repository-guards"]["continue-on-error"] // false) == false
  and ([.jobs["validate-repository-guards"].steps[] |
    select((.run // "") | contains("bash scripts/tests/test-webapp-compiler-wiring.sh"))] |
    length == 1 and (.[0] | has("if") | not)
      and (.[0]["continue-on-error"] // false) == false
      and .[0].run == "shellcheck scripts/tests/test-webapp-compiler.sh scripts/tests/test-webapp-compiler-wiring.sh\nbash scripts/tests/test-webapp-compiler-wiring.sh\n")
' <<<"${ci}" >/dev/null || fail 'compiler result must gate deployment and required CI independently'
filter="$(yq -o=json '.jobs.changes.steps[] | select(.id == "filter") | .with.filters | from_yaml | .k8s' "${root}/.github/workflows/ci.yaml")"
jq -e '
  index("scripts/tests/test-webapp-compiler.sh") != null
  and index("scripts/tests/test-webapp-compiler-wiring.sh") != null
  and index("scripts/tests/webapp-compiler/**") != null
  and index("scripts/tests/test-webapp-runtime-hosted.sh") != null
  and index("tests/testkube/run-webapp-e2e.sh") != null
  and index("tests/testkube/install-runner.sh") != null
  and index("tests/testkube/runner-values.yaml") != null
  and index("k8s/**") != null
  and index("scripts/tests/test-webapp-compiled-scan.sh") != null
  and index("scripts/validate-webapp-inputs.sh") != null
  and index("scripts/validate-webapp-inputs/**") != null
  and index("scripts/webapp-inputs.jq") != null
  and index("scripts/tests/test-webapp-inputs.sh") != null
  and index("scripts/tests/test-webapp-inputs-wiring.sh") != null
' <<<"${filter}" >/dev/null || fail 'compiler inputs must select validation'
step="$(jq -c '[.jobs["ci-required-checks"].steps[] |
  select(.env.COMPILER_RESULT == "${{ needs.validate-webapp-compiler.result }}")]' <<<"${ci}")"
jq -e 'length == 1 and (.[0] | has("if") | not)
  and (.[0]["continue-on-error"] // false) == false
  and .[0].env.EVENT_NAME == "${{ github.event_name }}"
  and .[0].env.SELECTED == "${{ needs.changes.outputs.k8s }}"
  and (.[0].run | type == "string" and length > 0)' <<<"${step}" >/dev/null ||
  fail 'required compiler result boundary is missing or bypassed'
jq -r '.[0].run' <<<"${step}" >"${work}/gate.sh"
check() {
  local event="$1" selected="$2" result="$3" expected="$4" actual=0
  EVENT_NAME="${event}" SELECTED="${selected}" COMPILER_RESULT="${result}" \
    bash -e "${work}/gate.sh" >"${work}/result.log" 2>&1 || actual=$?
  [[ "${actual}" == "${expected}" ]] || fail "unexpected result for ${event}/${selected}/${result}"
}
for event in pull_request merge_group; do
  check "${event}" true success 0
  for result in failure cancelled skipped pending unknown ''; do
    check "${event}" true "${result}" 1
  done
  check "${event}" false skipped 0
  check "${event}" false failure 1
  check "${event}" '' skipped 1
  check "${event}" unexpected skipped 1
done
check push true success 1
nonexecuting="$(jq '(.jobs["validate-webapp-compiler"].steps[] |
  select((.run // "") | contains("bash scripts/tests/test-webapp-compiled-scan.sh"))).run =
  "echo bash scripts/tests/test-webapp-compiled-scan.sh"' <<<"${ci}")"
if (check_job "${nonexecuting}" "needs.changes.outputs.k8s == 'true'") >"${work}/nonexecuting.log" 2>&1; then
  fail 'printing the compiler and scan command must not count as executing it'
fi
duplicated="$(jq '.jobs["validate-webapp-compiler"].steps += [{run:"bash scripts/tests/test-webapp-compiler.sh"}]' <<<"${ci}")"
if (check_job "${duplicated}" "needs.changes.outputs.k8s == 'true'") >"${work}/duplicated.log" 2>&1; then
  fail 'the workflow must compile the WebApp only once'
fi
for mutation in \
  '(.jobs["validate-webapp-compiler"].steps[]|select(.env.PREBUILT_CI_READ_TOKEN?)).if="false"' \
  '(.jobs["validate-webapp-compiler"].steps[]|select(.env.PREBUILT_CI_READ_TOKEN?))["continue-on-error"]=true' \
  'del(.jobs["validate-webapp-compiler"].steps[].env.PREBUILT_CI_READ_TOKEN)' \
  '.jobs["validate-webapp-compiler"].env.PREBUILT_CI_READ_TOKEN="ambient"' \
  '.env.PREBUILT_CI_READ_TOKEN="ambient"' \
  '.jobs["validate-webapp-compiler"].steps[0].env.PREBUILT_CI_READ_TOKEN="ambient"' \
  'del(.jobs["validate-webapp-compiler"].steps[] | select((.uses // "") | startswith("kubeshop/setup-testkube@")))' \
  '(.jobs["validate-webapp-compiler"].steps[]|select((.uses // "") | startswith("kubeshop/setup-testkube@"))).if="false"' \
  '(.jobs["validate-webapp-compiler"].steps[]|select((.run//"")|contains("shellcheck scripts/tests/test-webapp-runtime-hosted.sh"))).if="false"'; do
  mutated="$(jq "$mutation" <<<"${ci}")"
  if (check_job "$mutated" "needs.changes.outputs.k8s == 'true'") >"${work}/mutation.log" 2>&1; then
    fail 'hosted runtime or credential-boundary regression was accepted'
  fi
done
# The route-schema pin lives in three places that must move together (#5218).
gateway_required="$(awk '$1 == "sigs.k8s.io/gateway-api" { print $2 }' "${root}/scripts/tests/webapp-compiler/go.mod")"
gateway_reviewed="$(sed -nE 's/.*sigs\.k8s\.io\/gateway-api\)" == (v[0-9.]+) \]\] \|\| fail .unreviewed route schema.*/\1/p' "${root}/scripts/tests/test-webapp-runtime-hosted.sh")"
gateway_ceiling="$(jq -r '[.packageRules[] | select(.matchFileNames == ["scripts/tests/webapp-compiler/go.mod"] and .matchPackageNames == ["sigs.k8s.io/gateway-api"]) | .allowedVersions] | if length == 1 then .[0] else "" end' "${root}/.github/renovate.json")"
[[ -n "${gateway_required}" && "${gateway_reviewed}" == "${gateway_required}" && "${gateway_ceiling}" == "<=${gateway_required#v}" ]] ||
  fail "gateway-api pin disagrees: go.mod=${gateway_required:-none} guard=${gateway_reviewed:-none} renovate=${gateway_ceiling:-none}"
echo 'PASS: selected KRO compiler proof is required before merge and deploy'
