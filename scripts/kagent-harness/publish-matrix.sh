#!/usr/bin/env bash
# Select signed kagent images from the build inputs changed by a main push.
set -euo pipefail

images='[
  {"target":"native","artifact":"native-harness","version":"1.0.1"},
  {"target":"claude","artifact":"claude-harness","version":"1.0.0"},
  {"target":"codex","artifact":"codex-harness","version":"1.0.1"},
  {"target":"agent-plugin","artifact":"agentic-engineering-plugin","version":"1.0.0"},
  {"target":"portfolio-memory","artifact":"portfolio-memory","version":"1.0.0"}
]'
context=scripts/kagent-harness
workflow=.github/workflows/publish-kagent-claude-harness.yaml
sha_pattern='^[0-9a-f]{40}$'
targets=""

# Manual rebuilds and comparisons without a known ancestor use all five targets.
if [[ $# == 2 && "$1" =~ $sha_pattern && "$2" =~ $sha_pattern ]] &&
  git merge-base --is-ancestor "$1" "$2" 2>/dev/null &&
  changed=$(git diff --no-renames --name-only "$1" "$2" -- "$workflow" "$context"); then
  while IFS= read -r file; do
    # Match the transitive COPY and bind inputs of the Dockerfile's release stages.
    case "$file" in
      "$context"/runtime-services/*)
        targets+=" portfolio-memory"
        ;;
      "$context"/agent-plugin.json)
        targets+=" agent-plugin claude"
        ;;
      "$context"/kubeconfig | "$context"/install-tools.sh | "$context"/cmd/lane-state/*)
        targets+=" native claude codex"
        ;;
      "$context"/lane-bootstrap)
        targets+=" claude codex"
        ;;
      "$context"/claude | "$context"/lane-redact | "$context"/scheduled-invocation.patch | "$context"/CLAUDE-HARNESS-NOTICE)
        targets+=" claude"
        ;;
      "$context"/codex | "$context"/codex-system.toml | "$context"/codex-terminal-frame.patch | "$context"/CODEX-HARNESS-NOTICE)
        targets+=" codex"
        ;;
      "$context"/native-lane.patch | "$context"/lane/* | "$context"/NATIVE-HARNESS-NOTICE)
        targets+=" native"
        ;;
      *)
        # Re-evaluate the whole matrix after a Dockerfile, workflow or unclassified input change.
        targets=""
        break
        ;;
    esac
  done <<<"$changed"
fi

jq -cn --argjson images "$images" --arg targets "$targets" '
  ($targets | split(" ")) as $selected
  | {include: [$images[] | select($targets == "" or (.target as $target | $selected | index($target) != null))]}
'
