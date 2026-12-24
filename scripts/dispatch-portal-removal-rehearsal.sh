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
  printf 'Usage: %s [--verify-only] --run <request-id> <release-version> <release-source>\n' "$0" >&2
  printf '   or: %s [--verify-only] <scope-run-id> <receipt-identity-file> <release-version> <release-source>\n' "$0" >&2
  exit 2
fi
version=$3 source=$4
[[ $version =~ ^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}$ && $source =~ ^[a-f0-9]{40}$ ]] || fail input
IFS=. read -r major minor _ <<<"$version"
((10#$major > 3 || (10#$major == 3 && 10#$minor >= 104))) || fail release-version

unset GH_DEBUG GH_HOST GH_ENTERPRISE_HOST GH_ENTERPRISE_TOKEN
export GH_PROMPT_DISABLED=1 GH_NO_UPDATE_NOTIFIER=1 GH_PAGER=cat

readonly cloudflare=devantler-tech/cloudflare cloudflare_id=1367177154
readonly platform=devantler-tech/platform website=devantler-tech/business-site
readonly scope_workflow=.github/workflows/verify-portal-rehearsal-scopes.yaml
readonly restore_workflow=verify-paired-portal-restore-fixture.yaml
readonly artifact_name=portal-rehearsal-scopes
readonly state="${XDG_STATE_HOME:-$HOME/.local/state}/devantler-tech/portal-removal-rehearsal"
readonly workflow="repos/$platform/actions/workflows/$restore_workflow"

github() {
  gh api --hostname github.com -H 'X-GitHub-Api-Version: 2026-03-10' "$@" 2>/dev/null
}

verify_operator() {
  local operator
  operator=$(github user) || fail operator
  jq -e '.login=="devantler" and .id==26203420 and .type=="User"' <<<"$operator" >/dev/null 2>&1 || fail operator
}

verify_release() {
  local release release_commit
  release=$(github "repos/$website/releases/tags/v$version") || fail release
  jq -e --arg tag "v$version" 'select(.tag_name==$tag and .immutable==true and .draft==false)' \
    <<<"$release" >/dev/null 2>&1 || fail release
  release_commit=$(github "repos/$website/commits/v$version") || fail release-source
  jq -e --arg source "$source" '.sha==$source and .commit.verification.verified==true' \
    <<<"$release_commit" >/dev/null 2>&1 || fail release-source
}

require_idle_workflow() {
  local status
  for status in queued pending requested in_progress waiting; do
    [[ $(github "$1/runs?branch=main&status=$status&per_page=1" --jq .total_count) == 0 ]] || fail active-run
  done
}

prepare_state() {
  [[ $state == /* && ! -L $state ]] || fail state
  mkdir -p -- "$state" || fail state
  [[ -O $state ]] || fail state
}

dispatch_run_id() {
  github --method POST "$1/dispatches" --input "$2" |
    jq -er '.workflow_run_id | tostring | select(test("\\A[1-9][0-9]{6,15}\\z"))' 2>/dev/null
}

wait_for_scope() {
  printf 'PORTAL_REMOVAL_REHEARSAL=WAITING_FOR_SCOPE request=%s scope_run=%s\n' "$request_id" "$scope_run"
  exit 0
}

request_id='' expected_scope_head=''
if [[ $1 == --run ]]; then
  request_id=$2
  [[ $request_id =~ ^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$ ]] || fail input
  request="$state/requests/$request_id"
  identity="$request/receipt-identity"
  if "$verify_only"; then
    [[ -d $request && ! -L $state && ! -L $state/requests ]] || fail scope-request
  else
    prepare_state
    [[ ! -L $state/requests ]] || fail state
    mkdir -p -- "$state/requests" || fail state
    [[ -O $state/requests ]] || fail state
  fi
  if [[ ! -e $request && ! -L $request ]]; then
    ! "$verify_only" || fail scope-request
    verify_operator
    verify_release
    require_idle_workflow "$workflow"
    scope_route="repos/$cloudflare/actions/workflows/${scope_workflow##*/}"
    require_idle_workflow "$scope_route"
    expected_scope_head=$(github "repos/$cloudflare/git/ref/heads/main" --jq .object.sha) || fail scope-source
    [[ $expected_scope_head =~ ^[a-f0-9]{40}$ &&
      $(github "repos/$cloudflare/commits/$expected_scope_head" --jq .commit.verification.verified) == true ]] || fail scope-source

    # Reserve the caller's intent before dispatching. Only submit this scope
    # request once, even if GitHub accepts it and the response is lost.
    mkdir -- "$request" 2>/dev/null || fail scope-request
    jq -cn --arg version "$version" --arg source "$source" --arg head "$expected_scope_head" \
      '{version:$version,source:$source,scopeHead:$head}' >"$request/release.json" || fail state
    age-keygen -pq=false -o "$identity" >/dev/null 2>&1 || fail scope-identity
    recipient=$(age-keygen -y "$identity" 2>/dev/null) || fail scope-identity
    [[ $recipient =~ ^age1[a-z0-9]{58}$ ]] || fail scope-identity
    jq -cn --arg head "$expected_scope_head" --arg recipient "$recipient" \
      '{ref:"main",inputs:{confirmation:"VERIFY_PORTAL_REHEARSAL_SCOPES",expected_head:$head,receipt_recipient:$recipient}}' \
      >"$request/scope-dispatch.json" || fail state
    scope_run=$(dispatch_run_id "$scope_route" "$request/scope-dispatch.json") || fail scope-dispatch-uncertain
    printf '%s\n' "$scope_run" >"$request/scope-run" || fail state
    rm -f -- "$request/scope-dispatch.json"
    wait_for_scope
  fi

  [[ -d $request && -O $request && ! -L $request && -f $request/release.json && ! -L $request/release.json ]] || fail scope-request
  expected_scope_head=$(jq -er --arg version "$version" --arg source "$source" '
    select(.version==$version and .source==$source) | .scopeHead | select(test("\\A[a-f0-9]{40}\\z"))
  ' "$request/release.json" 2>/dev/null) || fail request-release
  [[ -f $request/scope-run && ! -L $request/scope-run ]] || fail scope-dispatch-uncertain
  scope_run=$(cat "$request/scope-run")
else
  scope_run=$1 identity=$2
fi
[[ $scope_run =~ ^[1-9][0-9]{6,15}$ ]] || fail input

reservation="$state/$scope_run"
if [[ -n $request_id && (-e $reservation || -L $reservation) ]]; then
  [[ -d $reservation && -O $reservation && ! -L $reservation &&
    -f $reservation/platform-run && ! -L $reservation/platform-run ]] || fail dispatch-uncertain
  run=$(cat "$reservation/platform-run")
  [[ $run =~ ^[1-9][0-9]{6,15}$ ]] || fail state
  stored=$(github "repos/$platform/actions/runs/$run") || fail platform-run
  jq -e --arg id "$run" --arg repo "$platform" --arg path ".github/workflows/$restore_workflow" '
    (.id|tostring)==$id and .repository.full_name==$repo and .path==$path and
    .head_branch=="main" and .event=="workflow_dispatch" and .run_attempt==1
  ' <<<"$stored" >/dev/null 2>&1 || fail platform-run
  if ! "$verify_only"; then
    rm -f -- "$identity" || fail scope-identity
  fi
  printf 'https://github.com/%s/actions/runs/%s\n' "$platform" "$run"
  exit 0
fi
[[ -f $identity && -r $identity && -O $identity && ! -L $identity ]] || fail input

scratch=$(mktemp -d "${TMPDIR:-/tmp}/portal-removal-rehearsal.XXXXXXXX") || fail workspace
trap 'rm -rf -- "$scratch"' EXIT

run_metadata=$(github "repos/$cloudflare/actions/runs/$scope_run") || fail scope-run
scope_state=$(jq -er --arg repo "$cloudflare" --argjson repo_id "$cloudflare_id" --arg id "$scope_run" \
  --arg path "$scope_workflow" --arg expected "$expected_scope_head" '
  select((.id|tostring)==$id and .repository.full_name==$repo and .repository.id==$repo_id and
    .head_repository.full_name==$repo and .head_repository.id==$repo_id and .head_branch=="main" and
    .path==$path and .event=="workflow_dispatch" and .run_attempt==1 and
    .actor.login=="devantler" and .actor.id==26203420 and .actor.type=="User" and
    (.head_sha|test("\\A[a-f0-9]{40}\\z")) and ($expected=="" or .head_sha==$expected)) |
  [.head_sha,.status,(.conclusion // "-")] | @tsv
' <<<"$run_metadata" 2>/dev/null) || fail scope-run
IFS=$'\t' read -r scope_head scope_status scope_conclusion <<<"$scope_state"
if [[ -n $request_id ]]; then
  case $scope_status in
    queued | pending | requested | in_progress | waiting) wait_for_scope ;;
  esac
fi
[[ $scope_status == completed && $scope_conclusion == success ]] || fail scope-run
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

verify_release
if "$verify_only"; then
  printf 'PORTAL_REMOVAL_REHEARSAL=INPUTS_VERIFIED scope_run=%s\n' "$scope_run"
  exit 0
fi

verify_operator
require_idle_workflow "$workflow"
platform_head=$(github "repos/$platform/git/ref/heads/main" --jq .object.sha) || fail platform-source
[[ $platform_head =~ ^[a-f0-9]{40}$ &&
  $(github "repos/$platform/commits/$platform_head" --jq .commit.verification.verified) == true ]] || fail platform-source
workflow_source=$(github "repos/$platform/contents/.github/workflows/$restore_workflow?ref=$platform_head" \
  --jq '.content | @base64d') || fail platform-workflow
yq -e '.on.workflow_dispatch.inputs.expected_head.type == "string"' \
  <<<"$workflow_source" >/dev/null 2>&1 || fail platform-workflow
jq -c --arg head "$platform_head" '.inputs.expected_head = $head' \
  "$scratch/dispatch.json" >"$scratch/bound-dispatch.json" || fail input

# Reserve before the POST. A missing response cannot prove that GitHub did
# not start the run, so retain the reservation even if the request times out.
prepare_state
mkdir -- "$reservation" 2>/dev/null || fail already-submitted
run=$(dispatch_run_id "$workflow" "$scratch/bound-dispatch.json") || fail dispatch-uncertain
printf '%s\n' "$run" >"$reservation/platform-run" || fail state
if [[ -n $request_id ]]; then
  rm -f -- "$identity" || fail scope-identity
fi
printf 'https://github.com/%s/actions/runs/%s\n' "$platform" "$run"
