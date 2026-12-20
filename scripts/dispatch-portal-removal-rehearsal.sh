#!/usr/bin/env bash
# Carry a protected Cloudflare scope receipt into the protected fictional restore.
set +x
set -euo pipefail
umask 077

fail() {
  printf 'PORTAL_REMOVAL_REHEARSAL=UNVERIFIED stage=%s\n' "$1" >&2
  exit 2
}

verify_only=false
if [[ ${1:-} == --verify-only ]]; then
  verify_only=true
  shift
fi
if [[ $# != 4 ]]; then
  printf 'Usage: %s [--verify-only] <scope-run-id> <receipt-identity-file> <release-version> <release-source>\n' "$0" >&2
  exit 2
fi
scope_run=$1 identity=$2 version=$3 source=$4
[[ $scope_run =~ ^[1-9][0-9]{6,15}$ && $version =~ ^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}$ &&
  $source =~ ^[a-f0-9]{40}$ && -f $identity && -r $identity && -O $identity && ! -L $identity ]] || fail input
IFS=. read -r major minor _ <<<"$version"
((10#$major > 3 || (10#$major == 3 && 10#$minor >= 104))) || fail release-version

unset GH_DEBUG GH_HOST GH_ENTERPRISE_HOST GH_ENTERPRISE_TOKEN
export GH_PROMPT_DISABLED=1 GH_NO_UPDATE_NOTIFIER=1 GH_PAGER=cat

readonly cloudflare=devantler-tech/cloudflare cloudflare_id=1367177154
readonly platform=devantler-tech/platform website=devantler-tech/business-site
readonly scope_workflow=.github/workflows/verify-portal-rehearsal-scopes.yaml
readonly restore_workflow=verify-paired-portal-restore-fixture.yaml
readonly artifact_name=portal-rehearsal-scopes

github() {
  gh api --hostname github.com -H 'X-GitHub-Api-Version: 2026-03-10' "$@" 2>/dev/null
}

scratch=$(mktemp -d "${TMPDIR:-/tmp}/portal-removal-rehearsal.XXXXXXXX") || fail workspace
trap 'rm -rf -- "$scratch"' EXIT

run_metadata=$(github "repos/$cloudflare/actions/runs/$scope_run") || fail scope-run
scope_head=$(jq -er --arg repo "$cloudflare" --argjson repo_id "$cloudflare_id" --arg id "$scope_run" \
  --arg path "$scope_workflow" '
  select((.id|tostring)==$id and .repository.full_name==$repo and .repository.id==$repo_id and
    .head_repository.full_name==$repo and .head_repository.id==$repo_id and .head_branch=="main" and
    .path==$path and .event=="workflow_dispatch" and .run_attempt==1 and
    .actor.login=="devantler" and .actor.id==26203420 and .actor.type=="User" and
    .status=="completed" and .conclusion=="success") |
  .head_sha | select(test("\\A[a-f0-9]{40}\\z"))
' <<<"$run_metadata" 2>/dev/null) || fail scope-run
[[ $(github "repos/$cloudflare/commits/$scope_head" --jq .commit.verification.verified) == true ]] || fail scope-source

listing=$(github "repos/$cloudflare/actions/runs/$scope_run/artifacts?per_page=2&name=$artifact_name") || fail artifact-list
artifact=$(jq -er --arg name "$artifact_name" --arg sha "$scope_head" --arg run "$scope_run" --argjson repo_id "$cloudflare_id" '
  select(.total_count==1 and (.artifacts|length)==1) | .artifacts[0] |
  select(.name==$name and .expired==false and .size_in_bytes>0 and .size_in_bytes<=65536 and
    (.id|tostring|test("\\A[1-9][0-9]{6,15}\\z")) and (.digest|test("\\Asha256:[a-f0-9]{64}\\z")) and
    (.workflow_run.id|tostring)==$run and .workflow_run.head_sha==$sha and
    .workflow_run.repository_id==$repo_id and .workflow_run.head_repository_id==$repo_id) |
  [(.id|tostring),.digest] | @tsv
' <<<"$listing" 2>/dev/null) || fail artifact-metadata
IFS=$'\t' read -r artifact_id digest <<<"$artifact"
github "repos/$cloudflare/actions/artifacts/$artifact_id/zip" |
  head -c 65537 >"$scratch/scopes.zip" || fail artifact-download
[[ -s $scratch/scopes.zip && $(wc -c <"$scratch/scopes.zip") -le 65536 ]] || fail artifact-download
hash=$(shasum -a 256 "$scratch/scopes.zip") || fail artifact-digest
[[ sha256:${hash%% *} == "$digest" ]] || fail artifact-digest
[[ $(unzip -Z1 "$scratch/scopes.zip" 2>/dev/null) == portal-rehearsal-scopes.age ]] || fail artifact-members
unzip -p "$scratch/scopes.zip" portal-rehearsal-scopes.age 2>/dev/null |
  head -c 8193 >"$scratch/scopes.age" || fail artifact-member
[[ -s $scratch/scopes.age && $(wc -c <"$scratch/scopes.age") -le 8192 ]] || fail artifact-member
age --decrypt --identity "$identity" "$scratch/scopes.age" 2>/dev/null |
  head -c 8193 >"$scratch/scopes.json" || fail receipt-decrypt
[[ -s $scratch/scopes.json && $(wc -c <"$scratch/scopes.json") -le 8192 ]] || fail receipt-decrypt

jq -ces --arg head "$scope_head" --arg run "$scope_run" --arg version "$version" --arg source "$source" '
  select(length==1) | .[0] |
  select(type=="object") |
  select((keys|sort)==["controlScopeSha256","head","journalScopeSha256","kind","run","schemaVersion"] and
    .schemaVersion==1 and .kind=="portal-rehearsal-scope-receipt" and .run==$run and .head==$head and
    (.journalScopeSha256|test("\\A[a-f0-9]{64}\\z")) and (.controlScopeSha256|test("\\A[a-f0-9]{64}\\z")) and
    .journalScopeSha256!=.controlScopeSha256) |
  {ref:"main",inputs:{confirm:"verify-paired-portal-restore-fixture",release_version:$version,release_source:$source,
    issue_journal_sessions:"true",removal_journal_bucket_scope:.journalScopeSha256,
    removal_journal_control_scope:.controlScopeSha256}}
' "$scratch/scopes.json" >"$scratch/dispatch.json" 2>/dev/null || fail receipt-binding

release=$(github "repos/$website/releases/tags/v$version") || fail release
jq -e --arg tag "v$version" 'select(.tag_name==$tag and .immutable==true and .draft==false)' \
  <<<"$release" >/dev/null 2>&1 || fail release
release_commit=$(github "repos/$website/commits/v$version") || fail release-source
jq -e --arg source "$source" '.sha==$source and .commit.verification.verified==true' \
  <<<"$release_commit" >/dev/null 2>&1 || fail release-source
if "$verify_only"; then
  printf 'PORTAL_REMOVAL_REHEARSAL=INPUTS_VERIFIED scope_run=%s\n' "$scope_run"
  exit 0
fi

operator=$(github user) || fail operator
jq -e '.login=="devantler" and .id==26203420 and .type=="User"' <<<"$operator" >/dev/null 2>&1 || fail operator
workflow="repos/$platform/actions/workflows/$restore_workflow"
for status in queued pending requested in_progress waiting; do
  [[ $(github "$workflow/runs?branch=main&status=$status&per_page=1" --jq .total_count) == 0 ]] || fail active-run
done
platform_head=$(github "repos/$platform/git/ref/heads/main" --jq .object.sha) || fail platform-source
[[ $platform_head =~ ^[a-f0-9]{40}$ &&
  $(github "repos/$platform/commits/$platform_head" --jq .commit.verification.verified) == true ]] || fail platform-source

# Reserve before the POST. A missing response cannot prove that GitHub did
# not start the run, so retain the reservation even if the request times out.
state="${XDG_STATE_HOME:-$HOME/.local/state}/devantler-tech/portal-removal-rehearsal"
[[ $state == /* && ! -L $state ]] || fail state
mkdir -p -- "$state" || fail state
[[ -O $state ]] || fail state
reservation="$state/$scope_run"
mkdir -- "$reservation" 2>/dev/null || fail already-submitted
response=$(github --method POST "$workflow/dispatches" --input "$scratch/dispatch.json") || fail dispatch-uncertain
run=$(jq -er '.workflow_run_id | tostring | select(test("\\A[1-9][0-9]{6,15}\\z"))' \
  <<<"$response" 2>/dev/null) || fail dispatch-uncertain
printf '%s\n' "$run" >"$reservation/platform-run" || fail state
printf 'https://github.com/%s/actions/runs/%s\n' "$platform" "$run"
