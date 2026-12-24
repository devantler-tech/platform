#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"

export GITHUB_EVENT_NAME=merge_group GITHUB_REPOSITORY=devantler-tech/platform
export GITHUB_REF=refs/heads/gh-readonly-queue/main/pr-123-1111111111111111111111111111111111111111
export GITHUB_SHA=2222222222222222222222222222222222222222
export REFUSAL_FIXTURE="$work"
export QUEUE_RECEIPT
QUEUE_RECEIPT=$(jq -nc --arg ref "$GITHUB_REF" --arg commit "$GITHUB_SHA" '{Repository:"devantler-tech/platform", Ref:$ref, Group:$commit, PR:123}')
prefix=${GITHUB_REF%-*}
other_ref="$prefix-3333333333333333333333333333333333333333"
other_commit=4444444444444444444444444444444444444444

printf '%s\t%s\n' "$GITHUB_SHA" "$GITHUB_REF" >"$work/current"
printf '%s\t%s\n' "$other_commit" "$other_ref" >"$work/replacement"
printf '%s\t%s\n' "$GITHUB_SHA" "$other_ref" >"$work/same-commit"
printf '%s\t%s\n' "$other_commit" "$GITHUB_REF" >"$work/moved"
printf '%s\t%s\n' "$other_commit" "${other_ref/pr-123-/pr-124-}" >"$work/unrelated"
printf '%s\t%s\n' garbage "$other_ref" >"$work/malformed"
cat "$work/current" "$work/replacement" >"$work/current-and-replacement"
touch "$work/missing"

cat >"$work/bin/git" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
work=${REFUSAL_FIXTURE:?}
line_no=$(($(wc -l <"$work/reads") + 1))
printf 'read\n' >>"$work/reads"
reply=$(sed -n "${line_no}p" "$work/sequence")
if [[ $reply == unavailable || -z $reply ]]; then
  exit 128
fi
cat "$work/$reply"
STUB
chmod +x "$work/bin/git"

run_case() {
  local expected=$1 status=0
  shift
  printf '%s\n' "$@" >"$work/sequence"
  : >"$work/reads"
  PATH="$work/bin:$PATH" bash "$root/.github/scripts/refuse-replaced-validation.sh" >"$work/output" || status=$?
  if [[ $status != "$expected" ]]; then
    printf 'Queue ref reads %s returned %d, want %d\n' "$*" "$status" "$expected" >&2
    cat "$work/output" >&2
    return 1
  fi
}

run_case 0 current
run_case 0 current-and-replacement
run_case 0 same-commit
run_case 0 missing
run_case 0 unavailable
run_case 0 unrelated
run_case 0 malformed
run_case 0 replacement unavailable
run_case 0 replacement current
run_case 1 replacement replacement
run_case 1 moved moved
QUEUE_RECEIPT='{}' run_case 0 replacement replacement
GITHUB_EVENT_NAME=pull_request run_case 0 replacement replacement

echo 'PASS: only a repeated, witnessed replacement stops validation'
