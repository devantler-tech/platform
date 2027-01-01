#!/usr/bin/env bash
# Select signed kagent images from the build inputs changed by a main push.
set -euo pipefail

images='[
  {"target":"native","artifact":"native-harness","version":"1.1.1"},
  {"target":"claude","artifact":"claude-harness","version":"1.1.1"},
  {"target":"codex","artifact":"codex-harness","version":"1.1.1"},
  {"target":"agent-plugin","artifact":"agentic-engineering-plugin","version":"1.0.0"},
  {"target":"portfolio-memory","artifact":"portfolio-memory","version":"1.0.0"}
]'
context=scripts/kagent-harness
workflow=.github/workflows/publish-kagent-claude-harness.yaml
sha_pattern='^[0-9a-f]{40}$'
targets=""

dockerfile_pin_state() {
  local revision="$1" path="$context/Dockerfile" entry
  entry=$(git ls-tree "$revision" -- "$path") || return 1
  [[ "$entry" == "100644 blob "* ]] || return 1
  git show "$revision:$path" | jq -ceRs '
    def ksail_pin: test("^FROM ghcr\\.io/devantler-tech/ksail:v[0-9]+\\.[0-9]+\\.[0-9]+@sha256:[0-9a-f]{64} AS ksail$");
    def plugin_pin: test("^ARG AGENT_PLUGINS_COMMIT=[0-9a-f]{40}$");
    split("\n")
    | map(select(ksail_pin)) as $ksail
    | map(select(plugin_pin)) as $plugin
    | select(($ksail | length) <= 1 and ($plugin | length) <= 1)
    | {ksail: $ksail[0], plugin: $plugin[0],
       source: map(if ksail_pin then ["ksail"] elif plugin_pin then ["plugin"] else . end)}
  '
}

dockerfile_pin_targets() {
  local before after
  before=$(dockerfile_pin_state "$1") && after=$(dockerfile_pin_state "$2") || return 1
  jq -ner --argjson before "$before" --argjson after "$after" '
    select($before.source == $after.source)
    | [
        (select($before.ksail != $after.ksail) | ("native", "claude", "codex")),
        (select($before.plugin != $after.plugin) | ("claude", "agent-plugin"))
      ]
    | select(length > 0) | join(" ")
  '
}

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
      "$context"/claude | "$context"/lane-redact | "$context"/lane-helper-guard | "$context"/claude-managed-settings.json | "$context"/scheduled-invocation.patch | "$context"/comparison-workspace.patch | "$context"/workspace/* | "$context"/CLAUDE-HARNESS-NOTICE)
        targets+=" claude"
        ;;
      "$context"/codex | "$context"/codex-system.toml | "$context"/codex-terminal-frame.patch | "$context"/CODEX-HARNESS-NOTICE)
        targets+=" codex"
        ;;
      "$context"/native-lane.patch | "$context"/lane/* | "$context"/NATIVE-HARNESS-NOTICE)
        targets+=" native"
        ;;
      "$context"/Dockerfile)
        if pin_targets=$(dockerfile_pin_targets "$1" "$2"); then
          targets+=" $pin_targets"
        else
          targets=""
          break
        fi
        ;;
      *)
        # Re-evaluate the whole matrix after a workflow or unclassified input change.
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
