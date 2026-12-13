#!/usr/bin/env bash
# Read the effective rules and, for same-repository PRs, the native run result.
set -euo pipefail

fail() {
  printf '::error::Platform Go validation: %s\n' "$*" >&2
  exit 1
}

head="${1:-}"
[[ $# -le 1 && ( -z "$head" || "$head" =~ ^[a-f0-9]{40}$ ) ]] || fail 'expected a full pull request head SHA'
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo=devantler-tech/platform
workflow=.github/workflows/validate-go-project.yaml

rules="$(bash "$script_dir/required-merge-workflows.sh")" || fail 'could not read effective branch protection'
rule_id="$(jq -er --arg path "$workflow" '
  [.[] | select(.path == $path and .repository_id == 933213756 and
    .ref == "refs/heads/main" and .ruleset_source_type == "Organization" and .ruleset_source == "devantler-tech")]
  | if length == 1 then .[0].ruleset_id else empty end
' <<<"$rules")" || fail 'expected one active organization rule for the shared Go workflow'
[[ "$rule_id" =~ ^[1-9][0-9]*$ ]] || fail 'the active Go ruleset has an invalid ID'
rule="$(gh api "repos/$repo/rulesets/$rule_id?includes_parents=true")" || fail 'could not identify the active Go ruleset'
jq -e --argjson id "$rule_id" '
  .id == $id and .name == "Require workflows to pass before merging for opted-in Go projects"
  and .source == "devantler-tech" and .source_type == "Organization" and .enforcement == "active" and .target == "branch"
' <<<"$rule" >/dev/null || fail 'Platform is missing the active opt-in Go rule'
printf 'Platform is covered by the organization Go opt-in rule.\n'

[[ -n "$head" ]] || exit 0

# GitHub exposes organization-required runs under required_workflows, separately
# from same-named local workflows. Compare the latest native run at this PR head.
for attempt in {1..20}; do
  pages="$(gh api "repos/$repo/actions/runs?head_sha=$head&event=pull_request&per_page=100" --paginate --slurp)" ||
    fail 'could not read native workflow runs'
  state="$(jq -er --arg head "$head" --arg path "$workflow" --arg repo "$repo" '
    if type != "array" or length == 0 or
       (all(.[]; (.workflow_runs | type) == "array") | not) then
      error("invalid workflow-run pages")
    else
      [.[].workflow_runs[]] as $runs
      | ($runs | length) as $count
      | if $count >= 1000 or any(.[]; .total_count != $count) then
          error("incomplete workflow-run pages")
        else $runs end
      | [.[] | select(.head_sha == $head and .event == "pull_request" and
        .head_repository.full_name == $repo and .path == $path and
        (.workflow_url | type == "string" and test("^https://api\\.github\\.com/repos/devantler-tech/platform/actions/required_workflows/[0-9]+$")))]
      | if any(.[]; (.id | type) != "number") then error("invalid run ID") else max_by(.id) end
      | if . == null then "waiting"
        elif .status == "completed" and .conclusion == "success" then "success"
        elif .status == "completed" then "failure"
        elif .status == "queued" or .status == "in_progress" or .status == "pending" or
             .status == "waiting" or .status == "requested" then "waiting"
        else "unknown" end
    end
  ' <<<"$pages")" || fail 'could not interpret native Go workflow runs'
  case "$state" in
    success) printf 'The native Go workflow passed at %s.\n' "$head"; exit 0 ;;
    waiting) if [[ "$attempt" -lt 20 ]]; then sleep 15; fi ;;
    *) fail "the latest native Go workflow concluded $state" ;;
  esac
done
fail 'no successful native Go workflow appeared for the current PR head'
