#!/usr/bin/env bash
# Exchange a protected run's authorization for its encrypted journal sessions.
set +x
set -euo pipefail
umask 077

fail() {
  printf 'PORTAL_REHEARSAL_HANDOFF=UNVERIFIED stage=%s\n' "$1" >&2
  exit 2
}

[[ $# == 1 && ($1 == request || $1 == receive) ]] || fail command
mode=$1
[[ ${GITHUB_EVENT_NAME:-} == workflow_dispatch && ${GITHUB_REPOSITORY:-} == devantler-tech/platform &&
  ${GITHUB_REF:-} == refs/heads/main && ${GITHUB_REF_PROTECTED:-} == true &&
  ${GITHUB_WORKFLOW_REF:-} == devantler-tech/platform/.github/workflows/verify-paired-portal-restore-fixture.yaml@refs/heads/main &&
  ${GITHUB_RUN_ATTEMPT:-} == 1 && ${RUNNER_ENVIRONMENT:-} == github-hosted &&
  ${GITHUB_SHA:-} =~ ^[a-f0-9]{40}$ && ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]{6,15}$ &&
  ${RUNNER_TEMP:-} == /* && -d $RUNNER_TEMP && ! -L $RUNNER_TEMP ]] || fail dispatch
[[ ${PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE:-} =~ ^[a-f0-9]{64}$ &&
  ${PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE:-} =~ ^[a-f0-9]{64}$ &&
  $PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE != "$PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE" ]] || fail scope
# GitHub App installation tokens can be opaque or use the stateless format.
# REST authenticates the unchanged value. Refuse non-token header characters.
[[ ${GH_TOKEN:-} =~ ^ghs_[A-Za-z0-9._-]{36,}$ && ${#GH_TOKEN} -le 1024 ]] || fail broker-token
unset GH_DEBUG GH_HOST GH_ENTERPRISE_HOST GH_ENTERPRISE_TOKEN CURL_HOME CURL_CA_BUNDLE SSL_CERT_FILE SSL_CERT_DIR
export GH_PROMPT_DISABLED=1 GH_NO_UPDATE_NOTIFIER=1 GH_PAGER=cat

readonly repo=devantler-tech/cloudflare repo_id=1367177154
readonly workflow=portal-rehearsal-session-issuer.yaml
readonly protocol=2026-03-10
readonly work="$RUNNER_TEMP/paired-fixture-sessions"
readonly authorization="$work/authorization.json"
readonly artifact_name=portal-rehearsal-encrypted-sessions

github() {
  gh api --hostname github.com -H "X-GitHub-Api-Version: $protocol" "$@" 2>/dev/null
}

issuer_state() {
  local expected_head=$1 result=$2
  [[ ${#result} -le 1048576 ]] || fail issuer-run
  jq -er --arg repo "$repo" --argjson repo_id "$repo_id" --arg path ".github/workflows/$workflow" \
    --arg id "$issuer_run" --arg head "$expected_head" '
    select((.id|tostring)==$id and .repository.full_name==$repo and .repository.id==$repo_id and
      .head_repository.full_name==$repo and .head_repository.id==$repo_id and .head_branch=="main" and
      .path==$path and .event=="workflow_dispatch" and .run_attempt==1 and
      .actor.type=="Bot" and ((.actor.login=="botantler-1[bot]" and .actor.id==185060876) or
        (.actor.login=="botantler-2[bot]" and .actor.id==296234498)) and
      (.head_sha|test("\\A[a-f0-9]{40}\\z")) and ($head=="" or .head_sha==$head)) |
    [.status,.head_sha,(.conclusion // "-")] | @tsv
  ' <<<"$result" || fail issuer-run
}

if [[ $mode == request ]]; then
  mkdir -m 700 -- "$work" || fail workspace
  trap 'rm -rf -- "$work"' EXIT
  age-keygen -pq=false -o "$work/identity.agekey" 2>/dev/null || fail identity
  recipient=$(age-keygen -y "$work/identity.agekey" 2>/dev/null) || fail identity
  [[ $recipient =~ ^age1[a-z0-9]{58}$ ]] || fail identity
  issuer_run=$(github --method POST "repos/$repo/actions/workflows/$workflow/dispatches" \
    -f ref=main -f "inputs[platform_run]=$GITHUB_RUN_ID" |
    jq -er '.workflow_run_id | tostring | select(test("^[1-9][0-9]{6,15}$"))') || fail issuer-dispatch

  # Make the authorization once the issuer has a runner, so queue time does
  # not consume the issuer's five-minute authorization freshness window.
  status=''
  for ((attempt = 0; attempt < 120; attempt++)); do
    if ! response=$(github "repos/$repo/actions/runs/$issuer_run"); then
      # A just-dispatched run can take a moment to appear. Retry reads only.
      ((attempt < 3)) || fail issuer-run
      sleep 5
      continue
    fi
    result=$(issuer_state "" "$response") || fail issuer-run
    IFS=$'\t' read -r status issuer_head conclusion <<<"$result"
    case $status in
      in_progress) break ;;
      queued | pending | requested | waiting) sleep 5 ;;
      *) fail issuer-start ;;
    esac
  done
  [[ $status == in_progress ]] || fail issuer-start
  printf '%s\n' "$issuer_head" >"$work/issuer-head"
  created_at=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
  jq -cn --arg run "$GITHUB_RUN_ID" --arg head "$GITHUB_SHA" --arg issuer "$issuer_run" --arg recipient "$recipient" \
    --arg journal "$PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE" --arg control "$PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE" \
    --arg created "$created_at" '{schemaVersion:1,kind:"portal-rehearsal-authorization",platformRun:$run,platformHead:$head,
      issuerRun:$issuer,recipient:$recipient,journalScopeSha256:$journal,controlScopeSha256:$control,createdAt:$created}' >"$authorization"
  trap - EXIT
  exit 0
fi

[[ -d $work && ! -L $work && -f $authorization && ! -L $authorization &&
  -f $work/issuer-head && ! -L $work/issuer-head ]] || fail workspace
issuer_run=$(jq -er '.issuerRun | select(test("^[1-9][0-9]{6,15}$"))' "$authorization") || fail authorization
issuer_head=$(cat "$work/issuer-head") || fail authorization
[[ $issuer_head =~ ^[a-f0-9]{40}$ ]] || fail authorization
for ((attempt = 0; attempt < 96; attempt++)); do
  response=$(github "repos/$repo/actions/runs/$issuer_run") || fail issuer-run
  result=$(issuer_state "$issuer_head" "$response") || fail issuer-run
  IFS=$'\t' read -r status _ conclusion <<<"$result"
  case $status in
    completed) break ;;
    in_progress) sleep 5 ;;
    *) fail issuer-completion ;;
  esac
done
[[ $status == completed && $conclusion == success ]] || fail issuer-completion
result=$(github "repos/$repo/actions/runs/$issuer_run/artifacts?per_page=2&name=$artifact_name") || fail artifact-list
[[ ${#result} -le 1048576 ]] || fail artifact-list
artifact=$(jq -er --arg name "$artifact_name" --arg sha "$issuer_head" --arg run "$issuer_run" --argjson id "$repo_id" '
  select(.total_count==1 and (.artifacts|length)==1) | .artifacts[0] |
  select(.name==$name and .expired==false and .size_in_bytes>0 and .size_in_bytes<=65536 and
    (.id|tostring|test("^[1-9][0-9]{6,15}$")) and (.digest|test("^sha256:[a-f0-9]{64}$")) and
    (.workflow_run.id|tostring)==$run and .workflow_run.head_sha==$sha and
    .workflow_run.repository_id==$id and .workflow_run.head_repository_id==$id) |
  [(.id|tostring),.digest] | @tsv
' <<<"$result") || fail artifact-metadata
IFS=$'\t' read -r artifact_id digest <<<"$artifact"

# Send the installation token only to GitHub. Its single storage redirect
# carries a different, short-lived URL for the ciphertext archive.
redirect=$(printf 'header = "Authorization: Bearer %s"\n' "$GH_TOKEN" |
  curl --disable --config - --silent --proto '=https' --noproxy '*' --max-redirs 0 \
    --header "X-GitHub-Api-Version: $protocol" --connect-timeout 5 --max-time 12 \
    --output /dev/null --write-out '%{http_code} %{redirect_url}' \
    --url "https://api.github.com/repos/$repo/actions/artifacts/$artifact_id/zip" 2>/dev/null) || fail artifact-redirect
unset GH_TOKEN
[[ $redirect == '302 https://'* ]] || fail artifact-redirect
archive_url=${redirect#302 }
archive_host=${archive_url#https://}
archive_host=${archive_host%%/*}
[[ $archive_host =~ ^[a-z0-9]+\.blob\.core\.windows\.net$ && $archive_url != *$'\n'* ]] || fail artifact-redirect
printf 'url = %s\n' "$(jq -nc --arg url "$archive_url" '$url')" |
  curl --disable --config - --fail --silent --proto '=https' --noproxy '*' --max-redirs 0 \
    --connect-timeout 5 --max-time 15 --max-filesize 65536 --output "$work/sessions.zip" 2>/dev/null || fail artifact-download
hash=$(sha256sum "$work/sessions.zip") || fail artifact-digest
[[ sha256:${hash%% *} == "$digest" ]] || fail artifact-digest
unzip -Z1 "$work/sessions.zip" | diff -u <(printf '%s\n' portal-rehearsal-sessions.age) - >/dev/null || fail artifact-members
unzip -p "$work/sessions.zip" portal-rehearsal-sessions.age | head -c 32769 >"$work/sessions.age" || fail artifact-member
[[ -s $work/sessions.age && $(wc -c <"$work/sessions.age") -le 32768 ]] || fail artifact-member
rm -f -- "$work/sessions.zip"
