#!/usr/bin/env bash
# Exercise the live-rules consumer: moved workflow paths must change the result,
# and incomplete or malformed reads must never become a missing-workflow verdict.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin"
cat >"$work/bin/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "${FAIL_READ:-0}" == 0 ]] || exit 47
case "$*" in
  'api repos/devantler-tech/platform/rules/branches/main --paginate --slurp') cat "$RULES" ;;
  'api repos/devantler-tech/platform/rulesets/12?includes_parents=true') cat "$RULE" ;;
  "api repos/devantler-tech/platform/actions/runs?head_sha=${TEST_HEAD}&event=pull_request&per_page=100 --paginate --slurp")
    cat "$RUNS"
    [[ "${PARTIAL_READ:-0}" == 0 ]] || exit 47
    ;;
  "api --paginate --slurp repos/devantler-tech/platform/actions/runs?head_sha=${TEST_HEAD}&per_page=100")
    cat "$RUNS"
    [[ "${PARTIAL_READ:-0}" == 0 ]] || exit 47
    ;;
  *) exit 99 ;;
esac
EOF
chmod +x "$work/bin/gh"
export PATH="$work/bin:$PATH" RULES="$work/rules.json" RUNS="$work/runs.json"
export TEST_HEAD=0123456789012345678901234567890123456789
fail() {
  echo "$*" >&2
  exit 1
}
fixture() {
  jq -n --arg path "$1" '[[{type:"required_status_checks",parameters:{required_status_checks:[{context:"CI - Required Checks"}]} }],[{type:"workflows",ruleset_id:12,ruleset_source_type:"Organization",ruleset_source:"devantler-tech",parameters:{workflows:[{path:$path,repository_id:948529001,ref:"refs/heads/main"}]}}]]' >"$RULES"
}
fixture .github/workflows/dependency-review.yaml
output="$(bash "$root/scripts/required-merge-workflows.sh")"
jq -e 'length==1 and .[0].path==".github/workflows/dependency-review.yaml" and .[0].repository_id==948529001 and .[0].ref=="refs/heads/main" and .[0].ruleset_id==12' <<<"$output" >/dev/null || fail 'later-page required workflow or source identity was lost'
fixture .github/workflows/replacement.yaml
output="$(bash "$root/scripts/required-merge-workflows.sh")"
jq -e 'length==1 and .[0].path==".github/workflows/replacement.yaml"' <<<"$output" >/dev/null || fail 'source-model drift left a stale workflow path'
fixture .github/workflows/dependency-review.yaml
if FAIL_READ=1 bash "$root/scripts/required-merge-workflows.sh" >"$work/output" 2>"$work/error"; then fail 'failed API read passed'; fi
[[ ! -s "$work/output" ]] || fail 'failed read emitted a usable result'
for mutation in \
  '.[1][0].parameters.workflows[0].repository_id=null' \
  '.[1][0].parameters.workflows[0].path=".github/workflows/../other.yaml"' \
  '.[1][0].parameters.workflows[0].ref=null' \
  '.[1][0].parameters.workflows=[]' \
  '.[1][0].ruleset_id=null' \
  '.[1][0].parameters=null'; do
  fixture .github/workflows/dependency-review.yaml
  jq "$mutation" "$RULES" >"$work/mutated.json"
  mv "$work/mutated.json" "$RULES"
  if bash "$root/scripts/required-merge-workflows.sh" >"$work/output" 2>"$work/error"; then fail "malformed rule passed: $mutation"; fi
  [[ ! -s "$work/output" ]] || fail 'malformed rule emitted a usable result'
done
printf '[]\n' >"$RULES"
if bash "$root/scripts/required-merge-workflows.sh" >"$work/output" 2>"$work/error"; then fail 'no page at all passed'; fi
printf '[[{"type":"merge_queue","parameters":{}}]]\n' >"$RULES"
output="$(bash "$root/scripts/required-merge-workflows.sh")"
[[ "$output" == '[]' ]] || fail 'a complete source without workflow rules invented a requirement'

# Consume the actual runbook query blocks against a changed live source model.
# Reintroducing a stale literal in either query or the poll must fail this test.
runbook="${RUNBOOK_PATH:-$root/docs/operations/merge-queue-blocked.md}"
extract_block() {
  local heading="$1" destination="$2"
  awk -v heading="$heading" '
    index($0, heading)==1 {wanted=1}
    wanted && /^```(sh|bash)$/ {inside=1; next}
    inside && /^```$/ {exit}
    inside {print}
  ' "$runbook" | sed "s/<head>/$TEST_HEAD/g" >"$destination"
  [[ -s "$destination" ]] || fail "runbook query missing: $heading"
}
extract_block '**Did it fire at all?**' "$work/count.sh"
extract_block '**Is the requirement satisfied?**' "$work/success.sh"
extract_block '**Run this one with Bash specifically**' "$work/poll.sh"
fixture .github/workflows/replacement.yaml
export managed
managed="$(bash "$root/scripts/required-merge-workflows.sh" | jq -er '.[0].path')"
export new_head="$TEST_HEAD"
jq -n --arg path "$managed" '[{workflow_runs:[{path:".github/workflows/unrelated.yaml",status:"completed",conclusion:"success"},{path:$path,status:"completed",conclusion:"failure"}]},{workflow_runs:[{path:$path,status:"completed",conclusion:"success"}]}]' >"$RUNS"
[[ "$(bash "$work/count.sh")" == 2 ]] || fail 'actual runbook count used a stale path or lost a page'
[[ "$(bash "$work/success.sh")" == 1 ]] || fail 'actual runbook success query used a stale path or accepted a failed run'
for block in count success; do
  if PARTIAL_READ=1 bash "$work/$block.sh" >"$work/output" 2>"$work/error"; then fail "actual runbook $block query accepted a partial API read"; fi
  [[ ! -s "$work/output" ]] || fail "actual runbook $block query emitted a usable partial result"
done
cat >"$work/bin/seq" <<'EOF'
#!/usr/bin/env bash
[[ "$*" == '1 30' ]] || exit 99
printf '1\n'
EOF
cat >"$work/bin/sleep" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod +x "$work/bin/seq" "$work/bin/sleep"
# shellcheck disable=SC2016 # These variables belong to the runbook subprocess.
printf '\nprintf "%%s|%%s\\n" "$managed_run" "$managed_conclusion"\n' >>"$work/poll.sh"
[[ "$(bash "$work/poll.sh")" == '1|success' ]] || fail 'actual runbook poll used a stale path or stopped before a verdict'
[[ "$(PARTIAL_READ=1 bash "$work/poll.sh")" == '|' ]] || fail 'actual runbook poll accepted a partial API read'
jq -n --arg path "$managed" '[{workflow_runs:[{path:$path,status:"in_progress",conclusion:null}]}]' >"$RUNS"
[[ "$(bash "$work/success.sh")" == 0 ]] || fail 'actual runbook strict query accepted a running run'
[[ "$(bash "$work/poll.sh")" == '|' ]] || fail 'actual runbook poll called a running run failed or satisfied'
jq -n --arg path "$managed" '[{workflow_runs:[{path:$path,status:"completed",conclusion:"failure"}]}]' >"$RUNS"
[[ "$(bash "$work/poll.sh")" == '1|failed' ]] || fail 'actual runbook poll hid a genuinely failed run'
printf '[{"workflow_runs":[]}]\n' >"$RUNS"
[[ "$(bash "$work/poll.sh")" == '|' ]] || fail 'actual runbook poll inferred failure or satisfaction from absence'
if FAIL_READ=1 bash "$work/count.sh" >/dev/null 2>&1; then fail 'actual runbook query accepted a failed API read'; fi
printf 'Required merge-workflow source consumer passed.\n'

# The CI gate accepts the opted-in organization rule and the latest native
# result at the requested PR head. A same-named local workflow cannot satisfy it.
export RULE="$work/rule.json"
native="$root/scripts/check-native-go-workflow.sh"
workflow=.github/workflows/validate-go-project.yaml
fixture "$workflow"
jq '.[1][0].parameters.workflows[0].repository_id = 933213756' "$RULES" >"$work/native-rules.json"
cp "$work/native-rules.json" "$RULES"
jq -n '{id:12,name:"Require workflows to pass before merging for opted-in Go projects",enforcement:"active",source:"devantler-tech",source_type:"Organization",target:"branch"}' >"$work/native-rule.json"
cp "$work/native-rule.json" "$RULE"
jq -n --arg head "$TEST_HEAD" --arg path "$workflow" '{
  id:14, head_sha:$head, event:"pull_request", path:$path,
  head_repository:{full_name:"devantler-tech/platform"},
  workflow_url:"https://api.github.com/repos/devantler-tech/platform/actions/required_workflows/42",
  status:"completed", conclusion:"success"
}' >"$work/native-run.json"
jq -s '[{total_count:length,workflow_runs:.}]' "$work/native-run.json" >"$RUNS"
bash "$native"
bash "$native" "$TEST_HEAD"
native_refuses() {
  local detail="$1"
  shift
  if bash "$native" "$@" >"$work/output" 2>"$work/error"; then
    fail "native Go workflow accepted $detail"
  fi
}
for mutation in '.name = "Require workflows to pass before merging for Go"' '.enforcement = "evaluate"' '.id = 41'; do
  jq "$mutation" "$work/native-rule.json" >"$RULE"
  native_refuses "$mutation"
  grep -q 'missing the active opt-in Go rule' "$work/error"
done
cp "$work/native-rule.json" "$RULE"

jq '.[1][0].parameters.workflows[0].repository_id = 948529001' "$work/native-rules.json" >"$RULES"
native_refuses 'the wrong workflow source'
grep -q 'expected one active organization rule' "$work/error"
jq '.[1] += [.[1][0] | .ruleset_id=13]' "$work/native-rules.json" >"$RULES"
native_refuses 'overlapping Go rules'
grep -q 'expected one active organization rule' "$work/error"
cp "$work/native-rules.json" "$RULES"

for conclusion in '"failure"' '"cancelled"' '"skipped"' null; do
  jq -s --argjson conclusion "$conclusion" '
    [ .[0] ] as $older
    | (.[0] | .id=15 | .conclusion=$conclusion) as $latest
    | [{total_count:2,workflow_runs:$older}, {total_count:2,workflow_runs:[$latest]}]
  ' "$work/native-run.json" >"$RUNS"
  native_refuses "$conclusion on the latest run" "$TEST_HEAD"
  grep -q 'latest native Go workflow concluded failure' "$work/error"
done
jq -s '[{total_count:2,workflow_runs:[.[0],(.[0] | .id=15 | .status="in_progress" | .conclusion=null)]}]' "$work/native-run.json" >"$RUNS"
native_refuses 'an earlier success with a newer pending run' "$TEST_HEAD"
grep -q 'no successful native Go workflow' "$work/error"

jq -s '[{total_count:2,workflow_runs:[.[0]]},{total_count:2,workflow_runs:[(.[0] | .id=15 | .workflow_url="https://api.github.com/repos/devantler-tech/platform/actions/workflows/42")]}]' "$work/native-run.json" >"$RUNS"
bash "$native" "$TEST_HEAD"
jq -s '[{total_count:2,workflow_runs:[(.[0] | .head_sha="eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"),(.[0] | .id=15 | .workflow_url="https://api.github.com/repos/devantler-tech/platform/actions/workflows/42")]}]' "$work/native-run.json" >"$RUNS"
native_refuses 'a stale head and a same-named local workflow' "$TEST_HEAD"
grep -q 'no successful native Go workflow' "$work/error"

jq -s '[{total_count:2,workflow_runs:.}]' "$work/native-run.json" >"$RUNS"
native_refuses 'an incomplete run listing' "$TEST_HEAD"
grep -q 'could not interpret native Go workflow runs' "$work/error"
jq -s '[{total_count:length,workflow_runs:.}]' "$work/native-run.json" >"$RUNS"
PARTIAL_READ=1 native_refuses 'a failed API read after valid output' "$TEST_HEAD"
grep -q 'could not read native workflow runs' "$work/error"
native_refuses 'an invalid head' invalid
grep -q 'expected a full pull request head SHA' "$work/error"
printf 'Native Go coverage and run-result controls passed.\n'
