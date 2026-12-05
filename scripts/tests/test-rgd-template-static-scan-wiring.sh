#!/usr/bin/env bash
# Assert every event and deployment route invokes the nested-RGD behavioral gate. This script is
# run from the unconditional repository guards job, independently of the PR validation step it protects.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly REPO_ROOT
readonly CI_WORKFLOW="${RGD_WIRING_CI_WORKFLOW:-${REPO_ROOT}/.github/workflows/ci.yaml}"
readonly MAIN_WORKFLOW="${RGD_WIRING_MAIN_WORKFLOW:-${REPO_ROOT}/.github/workflows/validate-main.yaml}"
readonly CD_WORKFLOW="${RGD_WIRING_CD_WORKFLOW:-${REPO_ROOT}/.github/workflows/cd.yaml}"
readonly DR_WORKFLOW="${RGD_WIRING_DR_WORKFLOW:-${REPO_ROOT}/.github/workflows/dr-rebuild.yaml}"
readonly TESTKUBE_WORKFLOW="${RGD_WIRING_TESTKUBE_WORKFLOW:-${REPO_ROOT}/tests/testkube/workflows/rgd-templates.yaml}"
readonly SETUP_TRIVY="aquasecurity/setup-trivy@81e514348e19b6112ce2a7e3ecbafe19c1e1f567"
readonly SETUP_TESTKUBE="kubeshop/setup-testkube@da4b4be0ae108ecdb0d1a7a546438b97c244acd0"
readonly BEHAVIORAL_RUN=$'shellcheck scripts/scan-rgd-templates.sh scripts/tests/test-rgd-template-static-scan.sh\nbash scripts/tests/test-rgd-template-static-scan.sh\n'
readonly WIRING_RUN=$'shellcheck scripts/tests/test-rgd-template-static-scan-wiring.sh\nbash scripts/tests/test-rgd-template-static-scan-wiring.sh\n'
YAML_PARSER_INSTALL="$(
  cat <<'EOF'
go install github.com/mikefarah/yq/v4@v4.54.1
printf '%s\n' "$GOBIN" >> "$GITHUB_PATH"
EOF
)"
readonly YAML_PARSER_INSTALL

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

command -v yq >/dev/null 2>&1 || fail "yq is required"
command -v jq >/dev/null 2>&1 || fail "jq is required"

ci_workflow_json="$(yq -o=json -I=0 '.' "$CI_WORKFLOW")"
main_workflow_json="$(yq -o=json -I=0 '.' "$MAIN_WORKFLOW")"
cd_workflow_json="$(yq -o=json -I=0 '.' "$CD_WORKFLOW")"
dr_workflow_json="$(yq -o=json -I=0 '.' "$DR_WORKFLOW")"
testkube_workflow_json="$(yq -o=json -I=0 '.' "$TESTKUBE_WORKFLOW")"
k8s_filter_json="$(yq -o=json -I=0 '
  (.jobs.changes.steps[] | select(.id == "filter").with.filters) |
  from_yaml | .k8s
' "$CI_WORKFLOW")"

# Every scanner runs the source validator from this checkout. Tool setup in another
# job (or after this step) cannot supply that job's required compiler.
check_scanner_go() {
  local workflow="$1" job="$2" module="$3" label="$4"
  jq -e --arg job "$job" --arg module "$module" --arg behavior_run "$BEHAVIORAL_RUN" '
    .jobs[$job].steps as $steps
    | [$steps | to_entries[] | select(.value.run == $behavior_run) | .key] as $scans
    | [$steps | to_entries[] | select(
        .value.uses == "actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5"
        and .value.with["go-version-file"] == $module
        and (.value.with | has("go-version") | not)
        and (.value | has("if") | not)
        and (.value["continue-on-error"] // false) == false
      ) | .key] as $setups
    | [$steps | to_entries[] | select(
        ((.value.uses // "") | startswith("actions/checkout@"))
        and (.value | has("if") | not)
        and (.value["continue-on-error"] // false) == false
      ) | .key] as $checkouts
    | ($scans | length) == 1
      and ([$steps[] | select((.uses // "") | startswith("actions/setup-go@"))] | length) == 1
      and ($setups | length) == 1
      and any($checkouts[]; . < $setups[0])
      and $setups[0] < $scans[0]
  ' <<<"$workflow" >/dev/null || fail "$label scanner lacks unconditional checkout-bound Go setup before execution"
}
check_scanner_go "$ci_workflow_json" validate-rgd-templates-merge-group scripts/tests/webapp-compiler/go.mod merge-group
check_scanner_go "$ci_workflow_json" heal-prod-on-failure go.mod heal
check_scanner_go "$cd_workflow_json" validate-rgd-templates go.mod CD
check_scanner_go "$dr_workflow_json" rebuild go.mod DR

# An ambient runner parser may assign different coordinates to identical YAML. Every route must
# install and select the reviewed parser in this job, after Go setup and before the actual scan.
check_scanner_parser() {
  local workflow="$1" job="$2" label="$3"
  jq -e --arg job "$job" --arg behavior_run "$BEHAVIORAL_RUN" \
    --arg install "$YAML_PARSER_INSTALL" '
    .jobs[$job].steps as $steps
    | [$steps | to_entries[] | select(.value.run == $behavior_run) | .key] as $scans
    | [$steps | to_entries[] | select(
        ((.value.run // "") | startswith($install))
        and ((.value.env.GOBIN // "") | test("^\\$\\{\\{ runner.temp \\}\\}/[a-z-]+$"))
        and (.value | has("if") | not)
        and (.value["continue-on-error"] // false) == false
      ) | .key] as $parsers
    | [$steps | to_entries[] | select(
        (.value.uses // "") | startswith("actions/setup-go@")
      ) | .key] as $compilers
    | ($scans | length) == 1 and ($parsers | length) == 1
      and ($compilers | length) == 1
      and $compilers[0] < $parsers[0] and $parsers[0] < $scans[0]
  ' <<<"$workflow" >/dev/null || fail "$label scanner lacks the reviewed YAML parser before execution"
}
check_scanner_parser "$ci_workflow_json" validate-rgd-templates-merge-group merge-group
check_scanner_parser "$ci_workflow_json" heal-prod-on-failure heal
check_scanner_parser "$cd_workflow_json" validate-rgd-templates CD
check_scanner_parser "$dr_workflow_json" rebuild DR

jq -e --arg wiring_run "$WIRING_RUN" '
  .jobs["validate-repository-guards"] as $wiring_job
  | (($wiring_job["continue-on-error"] // false) == false)
  and ($wiring_job | has("if") | not)
  and any($wiring_job.steps[];
    (.run // "") == $wiring_run
    and ((.["continue-on-error"] // false) == false)
    and (has("if") | not))
' <<<"$ci_workflow_json" >/dev/null ||
  fail "the unconditional repository guards job does not independently validate RGD workflow wiring"

jq -e --argjson required_inputs '[
    ".trivy/data/**",
    "scripts/scan-rgd-templates.sh",
    "scripts/rgd-template-static-scan-baseline.tsv",
    "scripts/rgd-template-static-scan-remote-resources.tsv",
    "scripts/tests/test-rgd-template-static-scan.sh",
    "scripts/tests/test-rgd-template-static-scan-wiring.sh"
  ]' '
  . as $k8s_filter
  | (($k8s_filter | type) == "array")
  and ([$required_inputs[] as $input |
    ($k8s_filter | index($input)) != null] | all)
' <<<"$k8s_filter_json" >/dev/null ||
  fail "ci.yaml does not route every RGD gate input through k8s validation"

jq -e --arg setup "$SETUP_TESTKUBE" '
  def unconditional:
    ((.["continue-on-error"] // false) == false) and (has("if") | not);
  .jobs["validate-rgd-templates"] as $gate
  | ["actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1",
     "bash .github/scripts/setup-ksail.sh", "bash tests/testkube/start-runner.sh", $setup,
     "bash tests/testkube/run-rgd-suite.sh"] as $required_steps
  | ($gate.steps | map(.run // .uses // "")) as $route
  | (($gate.if // "") ==
      "github.event_name == '\''pull_request'\'' && (needs.changes.outputs.k8s == '\''true'\'' || needs.changes.outputs.rgd_testkube == '\''true'\'')")
  and (($gate["continue-on-error"] // false) == false)
  and ($gate.needs == ["changes"])
  and ($gate.permissions == {"contents": "read"})
  and all($required_steps[]; . as $required |
    ([$gate.steps[] | select((.run // .uses // "") == $required and unconditional)] | length) == 1)
  and ($required_steps | map(. as $required | $route | index($required)) | . == sort)
  and any($gate.steps[]; .uses == $required_steps[0] and .with["persist-credentials"] == false)
  and any($gate.steps[]; .uses == $setup and .with == {version: "2.16.0", namespace: "testkube"})
  and (.jobs.validate.needs | index("validate-rgd-templates") == null)
  and (.jobs["deploy-prod"].needs | index("validate-rgd-templates") == null)
  and (.jobs["ci-required-checks"].needs | index("validate-rgd-templates") != null)
  and any(.jobs["ci-required-checks"].steps[];
    (.with["job-results"] // "") | contains("${{ needs.validate-rgd-templates.result }}"))
' <<<"$ci_workflow_json" >/dev/null ||
  fail "the independent pull-request job does not retain the required pinned Testkube route"

go_version="$(awk '$1 == "go" {print $2; exit}' "$REPO_ROOT/go.mod")"
jq -e --arg image_prefix "docker.io/library/golang:$go_version-bookworm@sha256:" '
  .kind == "TestWorkflow"
  and .metadata.name == "platform-rgd-templates"
  and .spec.content.git.revision == "{{ config.revision }}"
  and .spec.container.workingDir == "/data/repo"
  and (.spec.container.image | startswith($image_prefix) and
    (ltrimstr($image_prefix) | test("^[a-f0-9]{64}$")))
  and any(.spec.steps[];
    (.run.shell // "" | contains("test \"$actual_revision\" = \"$EXPECTED_REVISION\""))
    and (has("condition") | not))
  and any(.spec.steps[];
    .run.command == ["bash", "-e", "-u", "-o", "pipefail", "-c"]
    and any(.run.args[]?; contains("bash tests/testkube/install-rgd-tools.sh &&\n") and
      contains("bash tests/manifests/validate-rgd-templates.sh"))
    and (has("condition") | not))
' <<<"$testkube_workflow_json" >/dev/null ||
  fail "the pull-request Testkube definition does not retain the revision-bound pinned scanner"
grep -Fxq 'GOBIN=/usr/local/bin go install github.com/mikefarah/yq/v4@v4.54.1' "$REPO_ROOT/tests/testkube/install-rgd-tools.sh" ||
  fail "the Testkube scanner does not install the reviewed YAML parser"
grep -Fxq 'bash scripts/tests/test-rgd-template-static-scan.sh' "$REPO_ROOT/tests/manifests/validate-rgd-templates.sh" ||
  fail "the Testkube scanner does not exercise the behavioral controls"

jq -e --arg setup "$SETUP_TRIVY" --arg behavior_run "$BEHAVIORAL_RUN" '
  .jobs["validate-rgd-templates-merge-group"] as $gate
  | (($gate.if // "") ==
      "github.event_name == '\''merge_group'\'' && needs.changes.outputs.k8s == '\''true'\''")
  and (($gate["continue-on-error"] // false) == false)
  and (($gate.needs | if type == "array" then . else [.] end) | index("changes") != null)
  and any($gate.steps[];
      (.uses // "") == $setup and .with.version == "v0.74.0")
  and any($gate.steps[];
      (.run // "") == $behavior_run
      and ((.["continue-on-error"] // false) == false)
      and (has("if") | not))
  and ((.jobs["deploy-prod"].needs | if type == "array" then . else [.] end)
      | index("validate-rgd-templates-merge-group") != null)
  and ((.jobs["ci-required-checks"].needs | if type == "array" then . else [.] end)
      | index("validate-rgd-templates-merge-group") != null)
' <<<"$ci_workflow_json" >/dev/null ||
  fail "ci.yaml does not gate merge-group deployment on the exact RGD behavioral scan"

jq -e --arg setup "$SETUP_TRIVY" --arg behavior_run "$BEHAVIORAL_RUN" '
  .jobs["heal-prod-on-failure"] as $heal
  | ($heal.steps | map(select((.uses // "") | startswith("actions/checkout@"))) | map(.with.ref // "") | index("main")) as $main_checkout
  | ($heal.steps | map(.uses // "") | index($setup)) as $setup_index
  | ($heal.steps | map(.run // "") | index($behavior_run)) as $scan_index
  | ($heal.steps | map(.uses // "") | index("./.github/actions/deploy-prod")) as $deploy_index
  | ($heal != null)
  and (($heal["continue-on-error"] // false) == false)
  and ($main_checkout != null)
  and ($setup_index != null and $scan_index != null and $deploy_index != null)
  and ($setup_index < $scan_index and $scan_index < $deploy_index)
  and ($heal.steps[$setup_index].with.version == "v0.74.0")
  and (($heal.steps[$scan_index]["continue-on-error"] // false) == false)
  and ($heal.steps[$scan_index] | has("if") | not)
' <<<"$ci_workflow_json" >/dev/null ||
  fail "ci.yaml does not rescan the current main checkout before a heal deployment"

jq -e --arg setup "$SETUP_TESTKUBE" '
  def unconditional:
    ((.["continue-on-error"] // false) == false) and (has("if") | not);
  .jobs["validate-rgd-templates"] as $gate
  | ["actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1",
     "bash tests/testkube/prepare-runner-environment.sh", "bash tests/testkube/start-runner.sh", $setup,
     "bash tests/testkube/run-rgd-suite.sh"] as $required_steps
  | ($gate.steps | map(.run // .uses // "")) as $route
  | ($gate != null and ($gate | unconditional))
  and ($gate | has("needs") | not)
  and ($gate.permissions == {"contents": "read"})
  and all($required_steps[]; . as $required |
    ([$gate.steps[] | select((.run // .uses // "") == $required and unconditional)] | length) == 1)
  and ($required_steps | map(. as $required | $route | index($required)) | . == sort)
  and any($gate.steps[]; .uses == $required_steps[0] and .with["persist-credentials"] == false)
  and any($gate.steps[]; .uses == $setup and .with == {version: "2.16.0", namespace: "testkube"})
' <<<"$main_workflow_json" >/dev/null ||
  fail "validate-main.yaml does not run the pinned Testkube RGD behavioral gate"

jq -e --arg wiring_run "$WIRING_RUN" '
  any(
    .jobs | to_entries[];
    .key != "validate-rgd-templates"
    and ((.value["continue-on-error"] // false) == false)
    and (.value | has("if") | not)
    and any(.value.steps[]?;
      (.run // "") == $wiring_run
      and ((.["continue-on-error"] // false) == false)
      and (has("if") | not))
  )
' <<<"$main_workflow_json" >/dev/null ||
  fail "the direct-main route does not independently protect the RGD gate from self-removal"

jq -e --arg setup "$SETUP_TRIVY" --arg behavior_run "$BEHAVIORAL_RUN" \
  --arg wiring_run "$WIRING_RUN" '
  .jobs["validate-rgd-templates"] as $gate
  | .jobs["validate-pvc-prune-safety"] as $wiring_job
  | ($gate != null)
  and (($gate["continue-on-error"] // false) == false)
  and ($gate | has("if") | not)
  and any($gate.steps[];
      (.uses // "") == $setup and .with.version == "v0.74.0")
  and any($gate.steps[];
      (.run // "") == $behavior_run
      and ((.["continue-on-error"] // false) == false)
      and (has("if") | not))
  and (($wiring_job["continue-on-error"] // false) == false)
  and ($wiring_job | has("if") | not)
  and any($wiring_job.steps[];
      (.run // "") == $wiring_run
      and ((.["continue-on-error"] // false) == false)
      and (has("if") | not))
  and ((.jobs["validate-eks-authorization"].needs |
      if type == "array" then . else [.] end) |
    index("validate-rgd-templates") != null
    and index("validate-pvc-prune-safety") != null)
  and ((.jobs["deploy-prod"].needs |
      if type == "array" then . else [.] end) |
    index("validate-eks-authorization") != null)
' <<<"$cd_workflow_json" >/dev/null ||
  fail "cd.yaml does not gate manual production dispatches on the exact RGD behavioral scan"

jq -e --arg setup "$SETUP_TRIVY" --arg behavior_run "$BEHAVIORAL_RUN" \
  --arg wiring_run "$WIRING_RUN" '
  .jobs.rebuild as $gate
  | .jobs["supersession-gate"] as $wiring_job
  | ($gate.steps | map(.run // "") | index($behavior_run)) as $scan_index
  | ($gate.steps | map((.run // "") | contains("cluster create")) | index(true)) as $create_index
  | ($gate != null)
  and (($gate["continue-on-error"] // false) == false)
  and any($gate.steps[];
      (.uses // "") == $setup and .with.version == "v0.74.0")
  and ($scan_index != null and $create_index != null and $scan_index < $create_index)
  and (($gate.steps[$scan_index]["continue-on-error"] // false) == false)
  and ($gate.steps[$scan_index] | has("if") | not)
  and (($wiring_job["continue-on-error"] // false) == false)
  and ($wiring_job | has("if") | not)
  and any($wiring_job.steps[];
      (.run // "") == $wiring_run
      and ((.["continue-on-error"] // false) == false)
      and (has("if") | not))
' <<<"$dr_workflow_json" >/dev/null ||
  fail "dr-rebuild.yaml does not gate from-zero deployment on the exact RGD behavioral scan"

if [ "${RGD_WIRING_SKIP_ABLATIONS:-false}" != "true" ]; then
  ablation_work="$(mktemp -d)"
  trap 'rm -rf "$ablation_work"' EXIT

  # Each real route must reject a missing, late, skipped, suppressed or unrelated
  # compiler setup. Run the complete wiring validator against each mutated file.
  for route in \
    'ci|validate-rgd-templates-merge-group|merge-group' \
    'ci|heal-prod-on-failure|heal' \
    'cd|validate-rgd-templates|CD' \
    'dr|rebuild|DR'; do
    IFS='|' read -r workflow_kind go_job go_label <<<"$route"
    case "$workflow_kind" in
      ci)
        go_workflow="$CI_WORKFLOW"
        go_override=RGD_WIRING_CI_WORKFLOW
        ;;
      cd)
        go_workflow="$CD_WORKFLOW"
        go_override=RGD_WIRING_CD_WORKFLOW
        ;;
      dr)
        go_workflow="$DR_WORKFLOW"
        go_override=RGD_WIRING_DR_WORKFLOW
        ;;
    esac
    go_ablation_index=0
    for mutation in \
      'del(.jobs[strenv(GO_JOB)].steps[] | select((.uses // "") | test("^actions/setup-go@")))' \
      '.jobs[strenv(GO_JOB)].steps |= (map(select(((.uses // "") | test("^actions/setup-go@")) | not)) + map(select((.uses // "") | test("^actions/setup-go@"))))' \
      '(.jobs[strenv(GO_JOB)].steps[] | select((.uses // "") | test("^actions/setup-go@"))).if = false' \
      '(.jobs[strenv(GO_JOB)].steps[] | select((.uses // "") | test("^actions/setup-go@"))).continue-on-error = true' \
      '(.jobs[strenv(GO_JOB)].steps[] | select((.uses // "") | test("^actions/setup-go@"))).with.go-version-file = "unrelated/go.mod"' \
      '(.jobs[strenv(GO_JOB)].steps[] | select((.uses // "") | test("^actions/setup-go@"))).uses = "actions/setup-go@unreviewed"' \
      '(.jobs[strenv(GO_JOB)].steps[] | select((.uses // "") | test("^actions/setup-go@"))).with.go-version = "1.20"' \
      '(.jobs[strenv(GO_JOB)].steps[] | select((.uses // "") | test("^actions/checkout@"))).if = false'; do
      go_ablation_index=$((go_ablation_index + 1))
      go_fixture="${ablation_work}/go-${workflow_kind}-${go_job}-${go_ablation_index}.yaml"
      cp "$go_workflow" "$go_fixture"
      GO_JOB="$go_job" yq -i "$mutation" "$go_fixture"
      if env "$go_override=$go_fixture" RGD_WIRING_SKIP_ABLATIONS=true \
        "$0" >"${ablation_work}/go-refused.log" 2>&1; then
        fail "the wiring validator accepted $go_label compiler mutation $go_ablation_index"
      fi
      grep -Fq "$go_label scanner lacks unconditional checkout-bound Go setup" \
        "${ablation_work}/go-refused.log" || fail "$go_label compiler mutation failed for an unrelated reason"
    done
    go_fixture="${ablation_work}/go-${workflow_kind}-${go_job}-override.yaml"
    yq -o=json '.' "$go_workflow" | jq --arg job "$go_job" '
      .jobs[$job].steps |= [.[] |
        if ((.uses // "") | startswith("actions/setup-go@"))
        then ., (.with["go-version"] = "1.20") else . end]
    ' >"$go_fixture"
    if env "$go_override=$go_fixture" RGD_WIRING_SKIP_ABLATIONS=true \
      "$0" >"${ablation_work}/go-override.log" 2>&1; then
      fail "the wiring validator accepted a second overriding $go_label compiler setup"
    fi
    grep -Fq "$go_label scanner lacks unconditional checkout-bound Go setup" \
      "${ablation_work}/go-override.log" || fail "$go_label override failed for an unrelated reason"

    parser_ablation_index=0
    for mutation in \
      'del(.jobs[strenv(GO_JOB)].steps[] | select((.run // "") | contains("go install github.com/mikefarah/yq/v4@")))' \
      '.jobs[strenv(GO_JOB)].steps |= (map(select(((.run // "") | contains("go install github.com/mikefarah/yq/v4@")) | not)) + map(select((.run // "") | contains("go install github.com/mikefarah/yq/v4@"))))' \
      '(.jobs[strenv(GO_JOB)].steps[] | select((.run // "") | contains("go install github.com/mikefarah/yq/v4@"))).if = false' \
      '(.jobs[strenv(GO_JOB)].steps[] | select((.run // "") | contains("go install github.com/mikefarah/yq/v4@"))).continue-on-error = true' \
      '(.jobs[strenv(GO_JOB)].steps[] | select((.run // "") | contains("go install github.com/mikefarah/yq/v4@"))).run |= sub("v4.54.1"; "v4.54.3")' \
      '(.jobs[strenv(GO_JOB)].steps[] | select((.run // "") | contains("go install github.com/mikefarah/yq/v4@"))).run |= sub("GITHUB_PATH"; "IGNORED_PATH")'; do
      parser_ablation_index=$((parser_ablation_index + 1))
      parser_fixture="${ablation_work}/parser-${workflow_kind}-${go_job}-${parser_ablation_index}.yaml"
      cp "$go_workflow" "$parser_fixture"
      GO_JOB="$go_job" yq -i "$mutation" "$parser_fixture"
      if env "$go_override=$parser_fixture" RGD_WIRING_SKIP_ABLATIONS=true \
        "$0" >"${ablation_work}/parser-refused.log" 2>&1; then
        fail "the wiring validator accepted $go_label parser mutation $parser_ablation_index"
      fi
      grep -Fq "$go_label scanner lacks the reviewed YAML parser" \
        "${ablation_work}/parser-refused.log" || fail "$go_label parser mutation failed for an unrelated reason"
    done
  done

  main_ablation_index=0
  for mutation in \
    'del(.jobs."validate-rgd-templates")' \
    '.jobs."validate-rgd-templates".if = false' \
    '.jobs."validate-rgd-templates".needs = ["validate-rgd-template-wiring"]' \
    '.jobs."validate-rgd-templates".permissions.contents = "write"' \
    '(.jobs."validate-rgd-templates".steps[] | select((.uses // "") | test("^kubeshop/setup-testkube@"))).with.version = "latest"' \
    '(.jobs."validate-rgd-templates".steps[] | select(.run == "bash tests/testkube/run-rgd-suite.sh")).continue-on-error = true' \
    '.jobs."validate-rgd-templates".steps |= reverse'; do
    main_ablation_index=$((main_ablation_index + 1))
    main_fixture="${ablation_work}/main-testkube-${main_ablation_index}.yaml"
    cp "$MAIN_WORKFLOW" "$main_fixture"
    yq -i "$mutation" "$main_fixture"
    if RGD_WIRING_MAIN_WORKFLOW="$main_fixture" RGD_WIRING_SKIP_ABLATIONS=true \
      "$0" >"${ablation_work}/main-testkube-refused.log" 2>&1; then
      fail "the wiring validator accepted unsafe main scan mutation ${main_ablation_index}"
    fi
    grep -Fq 'validate-main.yaml does not run the pinned Testkube RGD behavioral gate' \
      "${ablation_work}/main-testkube-refused.log" || fail "main scan mutation failed for an unrelated reason"
  done

  # Prove the independent PR route and required aggregate cannot lose the scan.
  pr_ablation_index=0
  # shellcheck disable=SC2016 # GitHub expressions are literal workflow fixture data.
  for mutation in \
    'del(.jobs."validate-rgd-templates")' \
    '.jobs."validate-rgd-templates".needs += ["validate"]' \
    '.jobs."validate-rgd-templates".permissions.contents = "write"' \
    '.jobs."validate-rgd-templates".if = false' \
    '(.jobs."validate-rgd-templates".steps[] | select((.uses // "") | test("^kubeshop/setup-testkube@"))).if = false' \
    '(.jobs."validate-rgd-templates".steps[] | select(.run == "bash tests/testkube/run-rgd-suite.sh")).continue-on-error = true' \
    '.jobs."validate-rgd-templates".steps |= reverse' \
    '.jobs."ci-required-checks".needs |= map(select(. != "validate-rgd-templates"))' \
    '(.jobs."ci-required-checks".steps[] | select(has("with"))).with."job-results" = "${{ needs.validate.result }}"'; do
    pr_ablation_index=$((pr_ablation_index + 1))
    pr_workflow="${ablation_work}/ci-pr-${pr_ablation_index}.yaml"
    cp "$CI_WORKFLOW" "$pr_workflow"
    yq -i "$mutation" "$pr_workflow"
    if RGD_WIRING_CI_WORKFLOW="$pr_workflow" \
      RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/pr-${pr_ablation_index}.log" 2>&1; then
      fail "the wiring validator accepted unsafe PR scan mutation ${pr_ablation_index}"
    fi
  done

  testkube_ablation_index=0
  for mutation in \
    '.spec.container.image = "golang:latest"' \
    '.spec.content.git.revision = "main"' \
    '.spec.steps[0].run.shell = "exit 0"' \
    '.spec.steps[1].run.args = ["exit 0"]'; do
    testkube_ablation_index=$((testkube_ablation_index + 1))
    testkube_fixture="${ablation_work}/testkube-${testkube_ablation_index}.yaml"
    cp "$TESTKUBE_WORKFLOW" "$testkube_fixture"
    yq -i "$mutation" "$testkube_fixture"
    if RGD_WIRING_TESTKUBE_WORKFLOW="$testkube_fixture" \
      RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/testkube-refused.log" 2>&1; then
      fail "the wiring validator accepted unsafe Testkube mutation ${testkube_ablation_index}"
    fi
    grep -Fq 'the pull-request Testkube definition does not retain' "${ablation_work}/testkube-refused.log" ||
      fail "the Testkube mutation failed for an unrelated reason"
  done

  suppressed_wiring_step_workflow="${ablation_work}/ci-wiring-step-continue-on-error.yaml"
  cp "$CI_WORKFLOW" "$suppressed_wiring_step_workflow"
  yq -i '(.jobs."validate-repository-guards".steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan-wiring.sh"))).continue-on-error = true' \
    "$suppressed_wiring_step_workflow"
  if RGD_WIRING_CI_WORKFLOW="$suppressed_wiring_step_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/wiring-step-continue-on-error.log" 2>&1; then
    fail "the wiring validator accepted a failure-suppressed independent wiring step"
  fi

  conditional_wiring_step_workflow="${ablation_work}/ci-wiring-step-false-condition.yaml"
  cp "$CI_WORKFLOW" "$conditional_wiring_step_workflow"
  yq -i '(.jobs."validate-repository-guards".steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan-wiring.sh"))).if = false' \
    "$conditional_wiring_step_workflow"
  if RGD_WIRING_CI_WORKFLOW="$conditional_wiring_step_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/wiring-step-false-condition.log" 2>&1; then
    fail "the wiring validator accepted a conditionally skipped independent wiring step"
  fi

  suppressed_wiring_job_workflow="${ablation_work}/ci-wiring-job-continue-on-error.yaml"
  cp "$CI_WORKFLOW" "$suppressed_wiring_job_workflow"
  yq -i '.jobs."validate-repository-guards".continue-on-error = true' "$suppressed_wiring_job_workflow"
  if RGD_WIRING_CI_WORKFLOW="$suppressed_wiring_job_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/wiring-job-continue-on-error.log" 2>&1; then
    fail "the wiring validator accepted a failure-suppressed independent wiring job"
  fi

  conditional_wiring_job_workflow="${ablation_work}/ci-wiring-job-false-condition.yaml"
  cp "$CI_WORKFLOW" "$conditional_wiring_job_workflow"
  yq -i '.jobs."validate-repository-guards".if = false' "$conditional_wiring_job_workflow"
  if RGD_WIRING_CI_WORKFLOW="$conditional_wiring_job_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/wiring-job-false-condition.log" 2>&1; then
    fail "the wiring validator accepted a conditionally skipped independent wiring job"
  fi

  suppressed_heal_scan_workflow="${ablation_work}/ci-heal-rgd-continue-on-error.yaml"
  cp "$CI_WORKFLOW" "$suppressed_heal_scan_workflow"
  yq -i '(.jobs."heal-prod-on-failure".steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan.sh"))).continue-on-error = true' \
    "$suppressed_heal_scan_workflow"
  if RGD_WIRING_CI_WORKFLOW="$suppressed_heal_scan_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/heal-rgd-continue-on-error.log" 2>&1; then
    fail "the wiring validator accepted a failure-suppressed current-main heal scan"
  fi

  missing_heal_scan_workflow="${ablation_work}/ci-heal-rgd-missing.yaml"
  cp "$CI_WORKFLOW" "$missing_heal_scan_workflow"
  yq -i 'del(.jobs."heal-prod-on-failure".steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan.sh")))' \
    "$missing_heal_scan_workflow"
  if RGD_WIRING_CI_WORKFLOW="$missing_heal_scan_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/heal-rgd-missing.log" 2>&1; then
    fail "the wiring validator accepted removal of the current-main heal scan"
  fi

  suppressed_cd_workflow="${ablation_work}/cd-rgd-continue-on-error.yaml"
  cp "$CD_WORKFLOW" "$suppressed_cd_workflow"
  yq -i '(.jobs."validate-rgd-templates".steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan.sh"))).continue-on-error = true' \
    "$suppressed_cd_workflow"
  if RGD_WIRING_CI_WORKFLOW="$CI_WORKFLOW" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_CD_WORKFLOW="$suppressed_cd_workflow" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/cd-rgd-continue-on-error.log" 2>&1; then
    fail "the wiring validator accepted a failure-suppressed manual-CD RGD scan"
  fi

  suppressed_cd_wiring_workflow="${ablation_work}/cd-rgd-wiring-continue-on-error.yaml"
  cp "$CD_WORKFLOW" "$suppressed_cd_wiring_workflow"
  yq -i '(.jobs."validate-pvc-prune-safety".steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan-wiring.sh"))).continue-on-error = true' \
    "$suppressed_cd_wiring_workflow"
  if RGD_WIRING_CI_WORKFLOW="$CI_WORKFLOW" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_CD_WORKFLOW="$suppressed_cd_wiring_workflow" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/cd-rgd-wiring-continue-on-error.log" 2>&1; then
    fail "the wiring validator accepted a failure-suppressed manual-CD wiring check"
  fi

  detached_cd_workflow="${ablation_work}/cd-rgd-detached.yaml"
  cp "$CD_WORKFLOW" "$detached_cd_workflow"
  yq -i '.jobs."validate-eks-authorization".needs = ["validate-pvc-prune-safety"]' \
    "$detached_cd_workflow"
  if RGD_WIRING_CI_WORKFLOW="$CI_WORKFLOW" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_CD_WORKFLOW="$detached_cd_workflow" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/cd-rgd-detached.log" 2>&1; then
    fail "the wiring validator accepted a manual-CD RGD scan detached from deployment"
  fi

  suppressed_dr_workflow="${ablation_work}/dr-rgd-continue-on-error.yaml"
  cp "$DR_WORKFLOW" "$suppressed_dr_workflow"
  yq -i '(.jobs.rebuild.steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan.sh"))).continue-on-error = true' \
    "$suppressed_dr_workflow"
  if RGD_WIRING_DR_WORKFLOW="$suppressed_dr_workflow" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/dr-rgd-continue-on-error.log" 2>&1; then
    fail "the wiring validator accepted a failure-suppressed DR rebuild RGD scan"
  fi

  suppressed_workflow="${ablation_work}/ci-continue-on-error.yaml"
  cp "$CI_WORKFLOW" "$suppressed_workflow"
  yq -i '(.jobs."validate-rgd-templates-merge-group".steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan.sh"))).continue-on-error = true' \
    "$suppressed_workflow"
  if RGD_WIRING_CI_WORKFLOW="$suppressed_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/continue-on-error.log" 2>&1; then
    fail "the wiring validator accepted a failure-suppressed merge-group RGD scan"
  fi

  suppressed_job_workflow="${ablation_work}/ci-job-continue-on-error.yaml"
  cp "$CI_WORKFLOW" "$suppressed_job_workflow"
  yq -i '.jobs."validate-rgd-templates-merge-group".continue-on-error = true' \
    "$suppressed_job_workflow"
  if RGD_WIRING_CI_WORKFLOW="$suppressed_job_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/job-continue-on-error.log" 2>&1; then
    fail "the wiring validator accepted a failure-suppressed merge-group RGD job"
  fi

  conditional_workflow="${ablation_work}/ci-false-condition.yaml"
  cp "$CI_WORKFLOW" "$conditional_workflow"
  yq -i '(.jobs."validate-rgd-templates-merge-group".steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan.sh"))).if = false' \
    "$conditional_workflow"
  if RGD_WIRING_CI_WORKFLOW="$conditional_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/false-condition.log" 2>&1; then
    fail "the wiring validator accepted a conditionally skipped merge-group RGD scan"
  fi

  conditional_job_workflow="${ablation_work}/ci-false-job-condition.yaml"
  cp "$CI_WORKFLOW" "$conditional_job_workflow"
  yq -i '.jobs."validate-rgd-templates-merge-group".if = false' "$conditional_job_workflow"
  if RGD_WIRING_CI_WORKFLOW="$conditional_job_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/false-job-condition.log" 2>&1; then
    fail "the wiring validator accepted a conditionally skipped merge-group RGD job"
  fi

  shell_suppressed_workflow="${ablation_work}/ci-shell-suppressed.yaml"
  cp "$CI_WORKFLOW" "$shell_suppressed_workflow"
  yq -i '(.jobs."validate-rgd-templates-merge-group".steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan.sh"))).run += " || true"' \
    "$shell_suppressed_workflow"
  if RGD_WIRING_CI_WORKFLOW="$shell_suppressed_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/shell-suppressed.log" 2>&1; then
    fail "the wiring validator accepted a shell-suppressed merge-group RGD scan"
  fi

  echoed_command_workflow="${ablation_work}/ci-echoed-command.yaml"
  cp "$CI_WORKFLOW" "$echoed_command_workflow"
  yq -i '(.jobs."validate-rgd-templates-merge-group".steps[] |
    select((.run // "") | contains("bash scripts/tests/test-rgd-template-static-scan.sh"))).run =
    "echo bash scripts/tests/test-rgd-template-static-scan.sh"' "$echoed_command_workflow"
  if RGD_WIRING_CI_WORKFLOW="$echoed_command_workflow" \
    RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
    RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/echoed-command.log" 2>&1; then
    fail "the wiring validator accepted an echoed merge-group RGD scan command"
  fi

  required_filter_inputs=(
    ".trivy/data/**"
    "scripts/scan-rgd-templates.sh"
    "scripts/rgd-template-static-scan-baseline.tsv"
    "scripts/tests/test-rgd-template-static-scan.sh"
    "scripts/tests/test-rgd-template-static-scan-wiring.sh"
  )
  filter_ablation_index=0
  for filter_input in "${required_filter_inputs[@]}"; do
    filter_ablation_index=$((filter_ablation_index + 1))
    filtered_workflow="${ablation_work}/ci-filter-${filter_ablation_index}.yaml"
    cp "$CI_WORKFLOW" "$filtered_workflow"
    FILTER_INPUT="$filter_input" yq -i \
      '(.jobs.changes.steps[] | select(.id == "filter").with.filters) |=
        (split("\n") | map(select(contains(strenv(FILTER_INPUT)) | not)) | join("\n"))' \
      "$filtered_workflow"
    if RGD_WIRING_CI_WORKFLOW="$filtered_workflow" \
      RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
      RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/filter-${filter_ablation_index}.log" 2>&1; then
      fail "the wiring validator accepted removal of required RGD filter input: $filter_input"
    fi

    relocated_workflow="${ablation_work}/ci-filter-relocated-${filter_ablation_index}.yaml"
    cp "$CI_WORKFLOW" "$relocated_workflow"
    FILTER_INPUT="$filter_input" yq -i \
      '(.jobs.changes.steps[] | select(.id == "filter").with.filters) |=
        (from_yaml |
          .k8s = (.k8s | map(select(. != strenv(FILTER_INPUT)))) |
          .bridge_validation += [strenv(FILTER_INPUT)] |
          to_yaml)' \
      "$relocated_workflow"
    if RGD_WIRING_CI_WORKFLOW="$relocated_workflow" \
      RGD_WIRING_MAIN_WORKFLOW="$MAIN_WORKFLOW" \
      RGD_WIRING_SKIP_ABLATIONS=true "$0" >"${ablation_work}/filter-relocated-${filter_ablation_index}.log" 2>&1; then
      fail "the wiring validator accepted a required RGD input outside the k8s filter: $filter_input"
    fi
  done
fi

echo "PASS: PR, merge-group, failure-heal, direct-main, manual-CD, and DR routes retain the nested-RGD behavioral gate."
