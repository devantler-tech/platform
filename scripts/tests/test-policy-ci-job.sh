#!/usr/bin/env bash
# Exercise the required aggregate's real policy-result boundary. Removing its
# prerequisite or accepting a selected non-success must fail this regression.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
workflow="${root}/.github/workflows/ci.yaml"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

gate="$(yq -o=json '.jobs.ci-required-checks' "${workflow}")"
policy="$(yq -o=json '.jobs.validate-cluster-policies' "${workflow}")"
if ! jq -e --arg selection "github.event_name == 'pull_request' && needs.changes.outputs.k8s == 'true'" '
  .needs == ["changes"] and .if == $selection
' <<<"${policy}" >/dev/null; then
  echo 'FAIL: independent policy job scheduling changed' >&2
  exit 1
fi

# Exercise the authored matrix routing, not a second list of validation commands.
# Every non-setup step must run in exactly one declared suite. An omitted or
# duplicate suite, a misspelled condition, or an unconditional regression would
# otherwise lose coverage or run the same tests repeatedly.
cat >"${work}/partition.jq" <<'JQ'
  def partition($job; $groups; $setup; $limit):
    ($job.strategy.matrix.suite // []) as $suites |
    [$job.steps[] | select(.name as $name | ($setup | has($name) | not))] as $checks |
    ($job["runs-on"] == "ubuntu-latest") and
    ($job.permissions == {contents: "read"}) and
    (($job["continue-on-error"] // false) == false) and
    ($job.strategy["fail-fast"] == false) and
    ($job.strategy["max-parallel"] | if type == "number"
      then . >= 1 and . <= $limit and . == floor else false end) and
    (($job.strategy.matrix // {} | keys) == ["suite"]) and
    (($suites | sort) == ($groups | sort)) and
    (($suites | unique | length) == ($suites | length)) and
    all($setup | to_entries[]; . as $step |
      ([$job.steps[] | select(.name == $step.key and .if == $step.value)] | length) == 1) and
    all($job.steps[]; ((.["continue-on-error"] // false) == false)) and
    all($checks[]; . as $step |
      ([$suites[] | select($step.if == ("matrix.suite == \u0027" + . + "\u0027"))] | length) == 1) and
    all($suites[]; . as $suite |
      ([$checks[] | select(.if == ("matrix.suite == \u0027" + $suite + "\u0027"))] | length) > 0);
  "env.RUN_POLICY_TESTKUBE == \u0027true\u0027" as $testkube |
  .jobs["validate-cluster-policies"] as $policy |
  ($policy.env.RUN_POLICY_TESTKUBE == "\u0024{{ matrix.suite != \u0027services\u0027 }}") and
  partition($policy;
    ["fixtures", "tenant", "services", "placement", "storage", "observability"];
    {"📑 Checkout": null,
     "⚙️ Setup Go": "matrix.suite != \u0027fixtures\u0027",
     "📌 Install the reviewed YAML parser": "matrix.suite != \u0027fixtures\u0027",
     "⚖️ Read Kyverno CLI version": "matrix.suite != \u0027fixtures\u0027",
     "⚖️ Install Kyverno CLI": "matrix.suite != \u0027fixtures\u0027",
     "Select a job-owned Kubernetes config": $testkube,
     "Install KSail": $testkube,
     "Start the isolated Kubernetes cluster": $testkube,
     "Set up the Testkube CLI": $testkube,
     "Retain Testkube execution evidence": ("always() && " + $testkube),
     "Delete the isolated cluster": ("always() && " + $testkube)}; 3) and
  ($policy.strategy["max-parallel"] == 3) and
  all($policy.strategy.matrix.suite[]; . as $suite |
    (if $suite == "fixtures" then "bash tests/testkube/run-policy-fixtures.sh"
      else "bash tests/cluster-policies/" + $suite + ".sh" end) as $command |
    ([$policy.steps[] |
      select(.run == $command) |
      .if] == ["matrix.suite == \u0027" + $suite + "\u0027"])) and
  ([$policy.steps[] | select(.run == "bash tests/testkube/run-policy-storage.sh") | .if] ==
    ["matrix.suite == \u0027storage\u0027"]) and
  ([$policy.steps[] | select(.run == "bash tests/testkube/run-policy-tenant.sh") | .if] ==
    ["matrix.suite == \u0027tenant\u0027"]) and
  ([$policy.steps[] | select(.run == "bash tests/testkube/run-policy-observability.sh") | .if] ==
    ["matrix.suite == \u0027observability\u0027"]) and
  ([$policy.steps[] | select(.run == "bash tests/testkube/run-policy-placement.sh") | .if] ==
    ["matrix.suite == \u0027placement\u0027"]) and
  partition(.jobs["validate-manifest-regressions"];
    ["contracts", "native"];
    (["📑 Checkout", "⚙️ Setup Go", "📌 Install the reviewed YAML parser",
     "⚖️ Read Kyverno CLI version", "⚖️ Install Kyverno CLI", "⚙️ Setup KSail",
     "📥 Restore kubeconform schema cache"] | map({key: ., value: null}) | from_entries); 2)
JQ

# partition_result distinguishes a rejected matrix from an unreadable routing observation.
partition_result() {
  local input="$1" result=0
  jq -e -f "${work}/partition.jq" "$input" >"${work}/partition-result" || result=$?
  case "$result" in
    0 | 1) return "$result" ;;
    *)
      echo 'FAIL: CI partition observation could not be evaluated' >&2
      return 2
      ;;
  esac
}

yq -o=json '.' "$workflow" >"${work}/workflow.json"
if ! partition_result "${work}/workflow.json"; then
  echo 'FAIL: CI matrices must retain exactly one scheduled copy of every validation step' >&2
  exit 1
fi

# reject_partition requires each broken routing to fail for a policy verdict, not a parser error.
reject_partition() {
  local name="$1" mutation="$2" result=0
  jq "$mutation" "${work}/workflow.json" >"${work}/mutated.json"
  partition_result "${work}/mutated.json" || result=$?
  if [ "$result" -ne 1 ]; then
    printf 'FAIL: %s must reject incomplete routing, got %s\n' "$name" "$result" >&2
    exit 1
  fi
}

job=validate-cluster-policies
reject_partition "missing suite" "del(.jobs[\"$job\"].strategy.matrix.suite[0])"
reject_partition "duplicate suite" \
  ".jobs[\"$job\"].strategy.matrix.suite += [.jobs[\"$job\"].strategy.matrix.suite[0]]"
reject_partition "unknown suite" ".jobs[\"$job\"].strategy.matrix.suite += [\"unknown\"]"
reject_partition "early cancellation" ".jobs[\"$job\"].strategy[\"fail-fast\"] = true"
reject_partition "ignored failure" ".jobs[\"$job\"][\"continue-on-error\"] = true"
reject_partition "unselected regression" \
  "(.jobs[\"$job\"].steps[] | select(.if != null) | .if) = \"matrix.suite == 'unknown'\""
reject_partition "repeated regression" \
  "(.jobs[\"$job\"].steps[] | select(.if != null)) |= del(.if)"
reject_partition "suite runs the wrong test script" \
  "(.jobs[\"$job\"].steps[] | select(.run == \"bash tests/testkube/run-policy-fixtures.sh\")).run = \"bash tests/cluster-policies/tenant.sh\""
reject_partition "missing Testkube storage comparison" \
  "del(.jobs[\"$job\"].steps[] | select(.run == \"bash tests/testkube/run-policy-storage.sh\"))"
reject_partition "missing Testkube tenant comparison" \
  "del(.jobs[\"$job\"].steps[] | select(.run == \"bash tests/testkube/run-policy-tenant.sh\"))"
reject_partition "missing Testkube observability comparison" \
  "del(.jobs[\"$job\"].steps[] | select(.run == \"bash tests/testkube/run-policy-observability.sh\"))"
reject_partition "missing Testkube placement comparison" \
  "del(.jobs[\"$job\"].steps[] | select(.run == \"bash tests/testkube/run-policy-placement.sh\"))"
reject_partition "missing Testkube setup selector" "del(.jobs[\"$job\"].env.RUN_POLICY_TESTKUBE)"

yq -o=json '.' "$root/tests/testkube/workflows/policy-fixtures.yaml" |
  jq -e '(.metadata.name == "platform-policy-fixtures") and
    ([.spec.steps[].run.args[]? | contains("bash tests/cluster-policies/fixtures.sh")] | any)' >/dev/null
yq -o=json '.' "$root/tests/testkube/workflows/policy-tenant.yaml" |
  jq -e '(.metadata.name == "platform-policy-tenant") and
    ([.spec.steps[].run.args[]? | contains("bash tests/cluster-policies/tenant.sh")] | any)' >/dev/null

echo 'PASS: the policy matrix preserves scheduled regressions and Testkube comparisons; 13 broken routings refused'

# Both isolated manifest groups must remain present even when a sibling fails.
# One worker is the equivalent serial control; neither mode may omit a check.
job=validate-manifest-regressions
for workers in 1 2; do
  jq --argjson workers "$workers" '.jobs["validate-manifest-regressions"].strategy["max-parallel"] = $workers' \
    "${work}/workflow.json" >"${work}/serial-control.json"
  partition_result "${work}/serial-control.json" || {
    echo 'FAIL: serial and parallel manifest controls must retain complete routing' >&2
    exit 1
  }
done
reject_partition "missing manifest suite" "del(.jobs[\"$job\"].strategy.matrix.suite[0])"
reject_partition "duplicate manifest suite" \
  ".jobs[\"$job\"].strategy.matrix.suite += [.jobs[\"$job\"].strategy.matrix.suite[0]]"
reject_partition "unknown manifest suite" ".jobs[\"$job\"].strategy.matrix.suite += [\"unknown\"]"
reject_partition "manifest early cancellation" ".jobs[\"$job\"].strategy[\"fail-fast\"] = true"
reject_partition "manifest ignored failure" ".jobs[\"$job\"][\"continue-on-error\"] = true"
reject_partition "manifest worker overflow" ".jobs[\"$job\"].strategy[\"max-parallel\"] = 3"
reject_partition "manifest zero workers" ".jobs[\"$job\"].strategy[\"max-parallel\"] = 0"
reject_partition "unselected manifest regression" \
  "(.jobs[\"$job\"].steps[] | select(.if != null) | .if) = \"matrix.suite == 'unknown'\""
reject_partition "repeated manifest regression" \
  "(.jobs[\"$job\"].steps[] | select(.if != null)) |= del(.if)"
echo 'PASS: both manifest worker limits retain complete routing; 9 broken routings refused'

# The two fixed guard jobs use separate checkouts and remain required for every
# event. A serial diagnostic dependency may order them, but no path selection,
# missing result or tolerated failure may turn either family into a green gate.
cat >"${work}/guards.jq" <<'JQ'
  . as $workflow |
  "go -C scripts/tests/gateway-receiver-admission test -timeout 8m ./..." as $native_command |
  [$workflow.jobs | to_entries[] | .key as $owner | .value.steps[]? |
    select(.run == $native_command or .env.GATEWAY_RECEIVER_NATIVE_TEST != null) |
    {owner: $owner, step: .}] as $native |
  ($native | length == 1) and
  ($native[0].owner == "validate-independent-guards") and
  ($native[0].step.run == $native_command) and
  ($native[0].step.env == {GATEWAY_RECEIVER_NATIVE_TEST: "1"}) and
  all(["validate-repository-guards", "validate-independent-guards"][]; . as $name |
    $workflow.jobs[$name] as $job |
    ($job | type == "object") and
    ($job["runs-on"] == "ubuntu-latest") and
    ($job.permissions == {contents: "read"}) and
    ($job | has("if") | not) and
    (($job["continue-on-error"] // false) == false) and
    (($job.steps | length) > 3) and
    all(($job.steps // [])[]; .if == null and ((.["continue-on-error"] // false) == false))) and
  (.jobs["validate-repository-guards"] | has("needs") | not) and
  (.jobs["validate-go-regressions"] | has("needs") | not) and
  ((.jobs["validate-independent-guards"].needs // []) as $needs |
    $needs == [] or $needs == ["validate-repository-guards", "validate-go-regressions"]) and
  all(["deploy-prod", "ci-required-checks"][]; . as $consumer |
    ($workflow.jobs[$consumer].needs | index("validate-independent-guards") != null))
JQ
yq -o=json '.' "$workflow" >"${work}/workflow.json"
if ! jq -e -f "${work}/guards.jq" "${work}/workflow.json" >/dev/null; then
  echo 'FAIL: guard families and the native receiver proof must stay unconditional and required' >&2
  exit 1
fi
jq '.jobs["validate-independent-guards"].needs = ["validate-repository-guards", "validate-go-regressions"]' \
  "${work}/workflow.json" >"${work}/serial-guards.json"
jq -e -f "${work}/guards.jq" "${work}/serial-guards.json" >/dev/null
for mutation in \
  'del(.jobs["validate-independent-guards"])' \
  '.jobs["validate-independent-guards"].if = "false"' \
  '.jobs["validate-independent-guards"]["continue-on-error"] = true' \
  '.jobs["validate-independent-guards"].steps[3]["continue-on-error"] = true' \
  '.jobs["validate-independent-guards"].steps[3].if = "false"' \
  '.jobs["validate-independent-guards"].needs = ["changes"]' \
  '.jobs["validate-independent-guards"].permissions.contents = "write"' \
  '.jobs["deploy-prod"].needs -= ["validate-independent-guards"]' \
  '.jobs["ci-required-checks"].needs -= ["validate-independent-guards"]' \
  '.jobs["validate-independent-guards"].steps |= map(select(.env.GATEWAY_RECEIVER_NATIVE_TEST == null))' \
  '.jobs["validate-independent-guards"].steps += [.jobs["validate-independent-guards"].steps[] | select(.env.GATEWAY_RECEIVER_NATIVE_TEST != null)]' \
  '(.jobs["validate-independent-guards"].steps[] | select(.env.GATEWAY_RECEIVER_NATIVE_TEST != null)).env.GATEWAY_RECEIVER_NATIVE_TEST = "0"' \
  '(.jobs["validate-independent-guards"].steps[] | select(.env.GATEWAY_RECEIVER_NATIVE_TEST != null)).run = "go test -run=TestDoesNotExist ./..."' \
  '.jobs["validate-go-regressions"].steps += [.jobs["validate-independent-guards"].steps[] | select(.env.GATEWAY_RECEIVER_NATIVE_TEST != null)] | .jobs["validate-independent-guards"].steps |= map(select(.env.GATEWAY_RECEIVER_NATIVE_TEST == null))'; do
  jq "$mutation" "${work}/workflow.json" >"${work}/mutated-guards.json"
  actual=0
  jq -e -f "${work}/guards.jq" "${work}/mutated-guards.json" >/dev/null || actual=$?
  if [ "$actual" -ne 1 ]; then
    printf 'FAIL: incomplete guard family must be rejected, got %s: %s\n' "$actual" "$mutation" >&2
    exit 1
  fi
done
guard_step="$(jq -c '[.steps[] | select(.name == "🔐 Require independent guards")]' <<<"${gate}")"
jq -e 'length == 1 and .[0].env == {
  INDEPENDENT_GUARDS_RESULT: "${{ needs.validate-independent-guards.result }}"
} and (.[0] | has("if") | not)
  and ((.[0]["continue-on-error"] // false) == false)
  and (.[0].run | type == "string" and length > 0)' <<<"${guard_step}" >/dev/null
jq -r '.[0].run' <<<"${guard_step}" >"${work}/publication-guard-gate.sh"
for result in success failure cancelled skipped pending unknown ''; do
  actual=0
  INDEPENDENT_GUARDS_RESULT="$result" bash -e "${work}/publication-guard-gate.sh" >"${work}/guard-output" 2>&1 || actual=$?
  expected=1
  [ "$result" != success ] || expected=0
  if [ "$actual" -ne "$expected" ]; then
    printf 'FAIL: independent guards result=%s expected=%s actual=%s\n' "$result" "$expected" "$actual" >&2
    exit 1
  fi
done
echo 'PASS: both guard families retain the native proof; 14 incomplete routes and every non-success result refused'
if ! jq -e '.needs | index("validate-cluster-policies") != null' <<<"${gate}" >/dev/null; then
  echo 'FAIL: required aggregate must wait for the independent policy job' >&2
  exit 1
fi
step="$(jq -c '[.steps[] | select(.name == "⚖️ Require selected policy validation")]' <<<"${gate}")"
jq -e 'length == 1 and (.[0].run | type == "string" and length > 0)' <<<"${step}" >/dev/null
jq -r '.[0].run' <<<"${step}" >"${work}/gate.sh"
# Check the authored boundary mappings, not only an isolated copy of its shell.
jq -e '.[0].env == {
  EVENT_NAME: "${{ github.event_name }}",
  SELECTED: "${{ needs.changes.outputs.k8s }}",
  POLICY_RESULT: "${{ needs.validate-cluster-policies.result }}"
}' <<<"${step}" >/dev/null

# check exercises the actual aggregate decision with controlled upstream job outcomes.
check() {
  local event="$1" selected="$2" result="$3" expected="$4" actual=0
  EVENT_NAME="${event}" SELECTED="${selected}" POLICY_RESULT="${result}" \
    bash -e "${work}/gate.sh" >"${work}/output" 2>&1 || actual=$?
  if [ "${actual}" -ne "${expected}" ]; then
    printf 'FAIL: event=%s selected=%s result=%s expected=%s actual=%s\n' \
      "${event}" "${selected}" "${result}" "${expected}" "${actual}" >&2
    cat "${work}/output" >&2
    exit 1
  fi
}

check pull_request true success 0
for result in failure cancelled skipped pending unknown ''; do
  check pull_request true "${result}" 1
done
check pull_request false skipped 0
check pull_request '' skipped 1
check pull_request unexpected skipped 1
check merge_group true skipped 0
check merge_group false skipped 0

echo 'PASS: selected policy validation must succeed; intentional non-selection is accepted'

jq -e --arg selection "github.event_name == 'pull_request' && needs.changes.outputs.k8s == 'true'" '
  . as $workflow |
  .jobs["validate-manifest-regressions"] as $job |
  ($job.needs == ["changes"]) and ($job.if == $selection) and
  ($job.permissions == {contents: "read"}) and
  (($job["continue-on-error"] // false) == false) and
  (["🔐 Prove snapshot readback with pinned static tooling",
    "🐤 Validate staged OpenBao standby repair",
    "🔐 Prove isolated snapshot recovery on the matching server",
    "🔒 Validate Crossplane provider egress policy",
    "✉️ Verify Email credential custody against pinned OpenBao",
    "✉️ Prove native mail accounts and recipient restrictions",
    "✉️ Prove native gateway client identity boundaries",
    "🔐 Validate Kyverno review admission boundaries",
    "🗺️ Validate every unscanned namespace is reviewed",
    "🩺 Validate declarative Coroot application health",
    "🔁 Validate KSail startup layer ordering"] | all(.[];
      . as $name |
      ([$job.steps[] | select(.name == $name and
        (.if == "matrix.suite == '\''contracts'\''" or .if == "matrix.suite == '\''native'\''") and
        ((.["continue-on-error"] // false) == false) and
        (.run | type == "string" and length > 0))] | length) == 1 and
      ([$workflow.jobs.validate.steps[]? | select(.name == $name)] | length) == 0)) and
  (.jobs["ci-required-checks"].needs | index("validate-manifest-regressions") != null)
' "${work}/workflow.json" >/dev/null
regression_step="$(jq -c '[.steps[] | select(.name == "🧪 Require selected manifest regressions")]' <<<"${gate}")"
jq -e 'length == 1 and .[0].env == {
  EVENT_NAME: "${{ github.event_name }}",
  SELECTED: "${{ needs.changes.outputs.k8s }}",
  REGRESSION_RESULT: "${{ needs.validate-manifest-regressions.result }}"
} and (.[0] | has("if") | not)
  and ((.[0]["continue-on-error"] // false) == false)
  and (.[0].run | type == "string" and length > 0)' <<<"${regression_step}" >/dev/null
jq -r '.[0].run' <<<"${regression_step}" >"${work}/regression-gate.sh"
for event in pull_request merge_group; do
  for selected in true false unknown ''; do
    for result in success failure cancelled skipped pending unknown ''; do
      expected=1 actual=0
      case "$event:$selected:$result" in
        pull_request:true:success | pull_request:false:skipped | merge_group:*:skipped) expected=0 ;;
      esac
      EVENT_NAME="$event" SELECTED="$selected" REGRESSION_RESULT="$result" \
        bash -e "${work}/regression-gate.sh" >"${work}/regression-output" 2>&1 || actual=$?
      if [ "$actual" -ne "$expected" ]; then
        printf 'FAIL: manifest regressions event=%s selected=%s result=%s expected=%s actual=%s\n' \
          "$event" "$selected" "$result" "$expected" "$actual" >&2
        exit 1
      fi
    done
  done
done
echo 'PASS: all eleven manifest regressions run once and selected non-success outcomes are refused'

jq -e --arg selection "github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository" '
  .jobs["validate-go-project"] as $job |
  ($job.if == $selection) and
  ($job.uses | test("^devantler-tech/\\.github/\\.github/workflows/validate-go-project\\.yaml@[0-9a-f]{40}( |$)")) and
  ($job.with == {"apply-signed-fixes": false, "enable-test-parallelism": true, "test-parallelism": 8}) and
  ($job.permissions.contents == "read") and
  (($job["continue-on-error"] // false) == false) and
  (.jobs["ci-required-checks"].needs | index("validate-go-project") != null)
' "${work}/workflow.json" >/dev/null
go_step="$(jq -c '[.steps[] | select(.name == "🧪 Require the organization Go workflow on same-repository pull requests")]' <<<"${gate}")"
jq -e 'length == 1 and .[0].env == {
  EVENT_NAME: "${{ github.event_name }}",
  HEAD_REPOSITORY: "${{ github.event.pull_request.head.repo.full_name }}",
  REPOSITORY: "${{ github.repository }}",
  GO_PROJECT_RESULT: "${{ needs.validate-go-project.result }}"
} and (.[0] | has("if") | not)
  and ((.[0]["continue-on-error"] // false) == false)
  and (.[0].run | type == "string" and length > 0)' <<<"${go_step}" >/dev/null
jq -r '.[0].run' <<<"${go_step}" >"${work}/go-project-gate.sh"
for event in pull_request merge_group push ''; do
  for head in devantler-tech/platform someone/platform ''; do
    for result in success failure cancelled skipped pending unknown ''; do
      expected=1 actual=0
      case "$event:$head:$result" in
        pull_request:devantler-tech/platform:success | pull_request:someone/platform:skipped | \
          pull_request::skipped | merge_group:*:skipped) expected=0 ;;
      esac
      EVENT_NAME="$event" HEAD_REPOSITORY="$head" REPOSITORY=devantler-tech/platform \
        GO_PROJECT_RESULT="$result" bash -e "${work}/go-project-gate.sh" >"${work}/go-project-output" 2>&1 || actual=$?
      if [ "$actual" -ne "$expected" ]; then
        printf 'FAIL: Go workflow event=%s head=%s result=%s expected=%s actual=%s\n' \
          "$event" "$head" "$result" "$expected" "$actual" >&2
        exit 1
      fi
    done
  done
done
echo 'PASS: same-repository pull requests require the organization Go workflow; forks and merge groups require it skipped'
