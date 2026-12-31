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
  def partition($job; $groups; $setup; $limit; $runner):
    ($job.strategy.matrix.suite // []) as $suites |
    [$job.steps[] | select(.name as $name | ($setup | index($name)) == null)] as $checks |
    ($job["runs-on"] == $runner) and
    ($job.permissions == {contents: "read"}) and
    (($job["continue-on-error"] // false) == false) and
    ($job.strategy["fail-fast"] == false) and
    ($job.strategy["max-parallel"] | if type == "number"
      then . >= 1 and . <= $limit and . == floor else false end) and
    (($job.strategy.matrix // {} | keys) == ["suite"]) and
    (($suites | sort) == ($groups | sort)) and
    (($suites | unique | length) == ($suites | length)) and
    all($setup[]; . as $name |
      ([$job.steps[] | select(.name == $name and .if == null)] | length) == 1) and
    all($job.steps[]; ((.["continue-on-error"] // false) == false)) and
    all($checks[]; . as $step |
      ([$suites[] | select($step.if == ("matrix.suite == \u0027" + . + "\u0027"))] | length) == 1) and
    all($suites[]; . as $suite |
      ([$checks[] | select(.if == ("matrix.suite == \u0027" + $suite + "\u0027"))] | length) > 0);
  .jobs["validate-manifest-regressions"] as $manifest |
  "🪞 Route Docker Hub pulls through the hosted registry cache" as $registry |
  partition(.jobs["validate-cluster-policies"];
    ["fixtures", "tenant", "services", "placement", "storage", "observability"];
    ["📑 Checkout", "⚙️ Setup Go", "📌 Install the reviewed YAML parser",
     "⚖️ Read Kyverno CLI version", "⚖️ Install Kyverno CLI"]; 3;
    "${{ matrix.suite == 'services' && 'ubuntu-latest' || 'ubuntu-24.04-arm' }}") and
  (.jobs["validate-cluster-policies"].strategy["max-parallel"] == 3) and
  ([$manifest.steps[] | select(.name == $registry)] as $steps |
    ($steps | length) == 1 and
    $steps[0].if == "matrix.suite != 'contracts'" and
    $steps[0].run == "bash scripts/tests/lib/configure-hosted-registry-cache.sh" and
    (($steps[0]["continue-on-error"] // false) == false)) and
  partition(($manifest | .steps |= map(select(.name != $registry)));
    ["contracts", "native-storage", "native-mail"];
    ["📑 Checkout", "⚙️ Setup Go", "📌 Install the reviewed YAML parser",
     "⚖️ Read Kyverno CLI version", "⚖️ Install Kyverno CLI", "⚙️ Setup KSail",
     "📥 Restore kubeconform schema cache"]; 3; "ubuntu-latest")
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
reject_partition "native image proof routed to Arm64" ".jobs[\"$job\"][\"runs-on\"] = \"ubuntu-24.04-arm\""
reject_partition "early cancellation" ".jobs[\"$job\"].strategy[\"fail-fast\"] = true"
reject_partition "ignored failure" ".jobs[\"$job\"][\"continue-on-error\"] = true"
reject_partition "unselected regression" \
  "(.jobs[\"$job\"].steps[] | select(.if != null) | .if) = \"matrix.suite == 'unknown'\""
reject_partition "repeated regression" \
  "(.jobs[\"$job\"].steps[] | select(.if != null)) |= del(.if)"

echo 'PASS: the policy matrix preserves one scheduled copy of every regression; 8 broken routings refused'

# All isolated manifest groups must remain present even when a sibling fails.
# One worker is the equivalent serial control; neither mode may omit a check.
job=validate-manifest-regressions
for workers in 1 2 3; do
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
reject_partition "manifest worker overflow" ".jobs[\"$job\"].strategy[\"max-parallel\"] = 4"
reject_partition "manifest zero workers" ".jobs[\"$job\"].strategy[\"max-parallel\"] = 0"
reject_partition "unselected manifest regression" \
  "(.jobs[\"$job\"].steps[] | select(.if != null) | .if) = \"matrix.suite == 'unknown'\""
reject_partition "repeated manifest regression" \
  "(.jobs[\"$job\"].steps[] | select(.if != null)) |= del(.if)"
reject_partition "missing registry routing for one native suite" \
  "(.jobs[\"$job\"].steps[] | select(.name == \"🪞 Route Docker Hub pulls through the hosted registry cache\") | .if) = \"matrix.suite == 'native-storage'\""
echo 'PASS: serial and parallel manifest workers retain complete routing and reject 10 broken routings'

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
  '.jobs["validate-repository-guards"].permissions.actions = "write"' \
  '.jobs["validate-repository-guards"].permissions.actions = "read"' \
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
  [$job.strategy.matrix.suite[] | "matrix.suite == \u0027" + . + "\u0027"] as $suites |
  ($job.needs == ["changes"]) and ($job.if == $selection) and
  ($job.permissions == {contents: "read"}) and
  (($job["continue-on-error"] // false) == false) and
  (["🔐 Prove snapshot readback with pinned static tooling",
    "🔏 Validate image-verifier liveness checker",
    "🧪 Validate Cilium ExternalAuth cross-node probe",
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
        (.if as $condition | ($suites | index($condition)) != null) and
        ((.["continue-on-error"] // false) == false) and
        (.run | type == "string" and length > 0))] | length) == 1 and
      ([$workflow.jobs.validate.steps[]? | select(.name == $name)] | length) == 0)) and
  (.jobs["ci-required-checks"].needs | index("validate-manifest-regressions") != null) and
  (.jobs["validate-agent-lane-runtime"] as $lanes |
    $lanes.needs == ["changes"] and $lanes.if == $selection and
    $lanes["runs-on"] == "ubuntu-latest" and $lanes.permissions == {contents: "read"} and
    (($lanes["continue-on-error"] // false) == false) and
    ($workflow.jobs["ci-required-checks"].needs | index("validate-agent-lane-runtime") != null) and
    (["agentic-engineer-lane-store-lease", "agentic-engineer-lane-store-gateway",
      "claude-engineer-lane", "openai-subscription-lane", "model-proxy-envoy-config", "page-reader-envoy-config",
      "github-broker-gate", "oidc-issuer"] | all(.[]; . as $test |
      ("scripts/tests/test-" + $test + ".sh") as $script |
      ([$lanes.steps[] | select(.if == null and ((.["continue-on-error"] // false) == false) and
        .run == ("shellcheck " + $script + "\nbash " + $script + "\n"))] | length) == 1 and
      ([$workflow.jobs.validate.steps[] | select((.run // "") | contains($script))] | length) == 0)))
' "${work}/workflow.json" >/dev/null
regression_step="$(jq -c '[.steps[] | select(.name == "🧪 Require selected manifest and agent lane regressions")]' <<<"${gate}")"
jq -e 'length == 1 and .[0].env == {
  EVENT_NAME: "${{ github.event_name }}",
  SELECTED: "${{ needs.changes.outputs.k8s }}",
  REGRESSION_RESULT: "${{ needs.validate-manifest-regressions.result }}",
  AGENT_LANE_RESULT: "${{ needs.validate-agent-lane-runtime.result }}"
} and (.[0] | has("if") | not)
  and ((.[0]["continue-on-error"] // false) == false)
  and (.[0].run | type == "string" and length > 0)' <<<"${regression_step}" >/dev/null
jq -r '.[0].run' <<<"${regression_step}" >"${work}/regression-gate.sh"
for event in pull_request merge_group; do
  for selected in true false unknown ''; do
    accepted=''
    case "$event:$selected" in
      pull_request:true) accepted=success ;;
      pull_request:false | merge_group:*) accepted=skipped ;;
    esac
    for changed in REGRESSION_RESULT AGENT_LANE_RESULT; do
      for result in success failure cancelled skipped pending unknown ''; do
        expected=1 actual=0
        if [[ -n "$accepted" && "$result" == "$accepted" ]]; then
          expected=0
        fi
        env "EVENT_NAME=$event" "SELECTED=$selected" "REGRESSION_RESULT=$accepted" \
          "AGENT_LANE_RESULT=$accepted" "$changed=$result" \
          bash -e "${work}/regression-gate.sh" >"${work}/regression-output" 2>&1 || actual=$?
        if [ "$actual" -ne "$expected" ]; then
          printf 'FAIL: regression job %s event=%s selected=%s result=%s expected=%s actual=%s\n' \
            "$changed" "$event" "$selected" "$result" "$expected" "$actual" >&2
          exit 1
        fi
      done
    done
  done
done
echo 'PASS: the manifest and agent lane jobs run their selected regressions once and each required verdict is enforced'

jq -e '
  .jobs["validate-repository-guards"] as $guards |
  .jobs["ci-required-checks"] as $gate |
  [$guards.steps[] | select(.run == "bash scripts/check-native-go-workflow.sh")] as $native |
  all(.jobs[]; ((.uses // "") | contains("/validate-go-project.yaml@") | not)) and
  (($guards["continue-on-error"] // false) == false) and
  ($native | length == 1) and ($native[0].if == null) and
  (($native[0]["continue-on-error"] // false) == false) and
  ($native[0].env == {GH_TOKEN: "${{ github.token }}"}) and
  ($gate.needs | index("validate-repository-guards") != null) and
  any($gate.steps[];
    (.with["job-results"] // "") | contains("${{ needs.validate-repository-guards.result }}"))
' "${work}/workflow.json" >/dev/null
echo 'PASS: required CI checks native Go rule coverage without rerunning the workflow'
