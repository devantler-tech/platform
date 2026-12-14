#!/usr/bin/env bash
# Verify GitHub still requires the organization Go workflow for Platform.
set -euo pipefail

fail() {
  printf '::error::Platform Go validation: %s\n' "$*" >&2
  exit 1
}

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo=devantler-tech/platform
workflow=.github/workflows/validate-go-project.yaml

rules="$(bash "$script_dir/required-merge-workflows.sh")" || fail 'could not read effective branch protection'
rule_id="$(jq -er --arg path "$workflow" '
  [.[] | select(.path == $path)]
  | select(length == 1) | .[0]
  | select(.repository_id == 933213756 and .ref == "refs/heads/main" and .sha == null and
    .ruleset_source_type == "Organization" and .ruleset_source == "devantler-tech")
  | .ruleset_id
' <<<"$rules")" || fail 'expected one active organization rule for the shared Go workflow'
[[ "$rule_id" =~ ^[1-9][0-9]*$ ]] || fail 'the active Go ruleset has an invalid ID'
rule="$(gh api "repos/$repo/rulesets/$rule_id?includes_parents=true")" || fail 'could not identify the active Go ruleset'
jq -e --argjson id "$rule_id" '
  .id == $id and .name == "Require workflows to pass before merging for opted-in Go projects"
  and .source == "devantler-tech" and .source_type == "Organization" and .enforcement == "active" and .target == "branch"
' <<<"$rule" >/dev/null || fail 'Platform is missing the active opt-in Go rule'
printf 'Platform is covered by the organization Go opt-in rule.\n'
