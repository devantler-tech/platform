#!/usr/bin/env bash
# End an expensive read-only validation only when published GitHub refs
# independently confirm that the previously witnessed merge group was replaced.
set -euo pipefail

if [[ ${GITHUB_EVENT_NAME:-} != merge_group || ${GITHUB_REPOSITORY:-} != devantler-tech/platform ]]; then
  exit 0
fi

ref=${GITHUB_REF:-}
commit=${GITHUB_SHA:-}
if [[ ! $ref =~ ^(refs/heads/gh-readonly-queue/main/pr-([1-9][0-9]*))-[0-9a-f]{40}$ ]]; then
  exit 0
fi
prefix=${BASH_REMATCH[1]}
pr=${BASH_REMATCH[2]}
if [[ ! $commit =~ ^[0-9a-f]{40}$ ]] || ! jq -e --arg ref "$ref" --arg commit "$commit" --arg pr "$pr" '
  .Repository == "devantler-tech/platform" and .Ref == $ref and .Group == $commit and (.PR | tostring) == $pr
' >/dev/null 2>&1 <<<"${QUEUE_RECEIPT:-}"; then
  exit 0
fi

published_groups() {
  GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0 \
    timeout --kill-after=2s 10s git -C "${RUNNER_TEMP:-/tmp}" -c credential.helper= \
    ls-remote --refs --sort=refname https://github.com/devantler-tech/platform.git "${prefix}-*" 2>/dev/null
}

shows_replacement() {
  local advertised_commit advertised_ref extra replacement=false
  while IFS=$'\t' read -r advertised_commit advertised_ref extra; do
    if [[ -n $extra || ! $advertised_commit =~ ^[0-9a-f]{40}$ || ! $advertised_ref =~ ^${prefix}-[0-9a-f]{40}$ ]]; then
      return 1
    fi
    if [[ $advertised_ref == "$ref" && $advertised_commit == "$commit" ]]; then
      return 1
    fi
    if [[ $advertised_commit != "$commit" ]]; then
      replacement=true
    fi
  done <<<"$1"
  [[ $replacement == true ]]
}

if snapshot=$(published_groups) && shows_replacement "$snapshot" &&
  confirmed=$(published_groups) && [[ $confirmed == "$snapshot" ]]; then
  echo '::error::GitHub replaced this merge group before validation started.'
  exit 1
fi

exit 0
