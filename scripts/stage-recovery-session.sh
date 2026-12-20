#!/usr/bin/env bash
set +x
set -euo pipefail
umask 077

fail() {
  printf '::error::Stage recovery session could not be prepared (%s).\n' "$1" >&2
  exit 1
}

[[ $# == 2 && ($2 == probe || $2 == seed || $2 == restore) ]] || fail command
phase=$2
[[ ${GITHUB_ACTIONS:-} == true && ${GITHUB_EVENT_NAME:-} == workflow_dispatch &&
  ${GITHUB_REPOSITORY:-} == devantler-tech/platform && ${GITHUB_REF:-} == refs/heads/main &&
  ${GITHUB_REF_PROTECTED:-} == true && ${GITHUB_RUN_ATTEMPT:-} == 1 &&
  ${GITHUB_ACTOR_ID:-} == 26203420 && ${RUNNER_ENVIRONMENT:-} == github-hosted &&
  ${GITHUB_WORKFLOW_REF:-} == devantler-tech/platform/.github/workflows/rehearse-stage-rebuild.yaml@refs/heads/main &&
  ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]{6,15}$ && ${GITHUB_SHA:-} =~ ^[a-f0-9]{40}$ &&
  ${RUNNER_TEMP:-} == /* && -d $RUNNER_TEMP && ! -L $RUNNER_TEMP ]] || fail dispatch
[[ $(git rev-parse HEAD) == "$GITHUB_SHA" && $(findmnt -n -o FSTYPE --target /dev/shm) == tmpfs ]] || fail workspace

readonly issuer_repo=devantler-tech/cloudflare issuer_repo_id=1367177154
readonly issuer_workflow=issue-stage-recovery-session.yaml
readonly work="/dev/shm/platform-stage-r2-$GITHUB_RUN_ID-$phase"
readonly authorization="$work/authorization.json"
readonly artifact_name=stage-recovery-encrypted-session

unset GH_DEBUG GH_HOST GH_ENTERPRISE_HOST GH_ENTERPRISE_TOKEN CURL_HOME CURL_CA_BUNDLE SSL_CERT_FILE SSL_CERT_DIR
export GH_PROMPT_DISABLED=1 GH_NO_UPDATE_NOTIFIER=1 GH_PAGER=cat

github() {
  [[ ${GH_TOKEN:-} =~ ^ghs_[A-Za-z0-9._-]{36,}$ && ${#GH_TOKEN} -le 1024 ]] || return 1
  gh api --hostname github.com -H 'X-GitHub-Api-Version: 2026-03-10' "$@" 2>/dev/null
}

issuer_state() {
  local issuer_run=$1 expected_head=$2 response
  response=$(github "repos/$issuer_repo/actions/runs/$issuer_run") || return 1
  [[ ${#response} -le 1048576 ]] || return 1
  jq -er --arg repo "$issuer_repo" --argjson repo_id "$issuer_repo_id" --arg path ".github/workflows/$issuer_workflow" \
    --arg id "$issuer_run" --arg head "$expected_head" '
      select((.id|tostring) == $id and .repository.full_name == $repo and .repository.id == $repo_id and
        .head_repository.full_name == $repo and .head_repository.id == $repo_id and .head_branch == "main" and
        .path == $path and .event == "workflow_dispatch" and .run_attempt == 1 and
        .actor.type == "Bot" and ((.actor.login == "botantler-1[bot]" and .actor.id == 185060876) or
          (.actor.login == "botantler-2[bot]" and .actor.id == 296234498)) and
        (.head_sha|test("\\A[a-f0-9]{40}\\z")) and ($head == "" or .head_sha == $head)) |
      [.status,.head_sha,(.conclusion // "-")] | @tsv
    ' <<<"$response"
}

case "$1" in
  request)
    [[ -f ${GITHUB_OUTPUT:-} ]] || fail outputs
    mkdir -m 700 -- "$work" || fail workspace
    trap 'rm -rf -- "$work"' EXIT
    age-keygen -pq=false -o "$work/identity.agekey" 2>/dev/null || fail identity
    recipient=$(age-keygen -y "$work/identity.agekey" 2>/dev/null) || fail identity
    [[ $recipient =~ ^age1[a-z0-9]{58}$ ]] || fail identity
    issuer_run=$(github --method POST "repos/$issuer_repo/actions/workflows/$issuer_workflow/dispatches" \
      -f ref=main -f "inputs[platform_run]=$GITHUB_RUN_ID" |
      jq -er '.workflow_run_id | tostring | select(test("^[1-9][0-9]{6,15}$"))') || fail issuer-dispatch

    status=
    for ((attempt = 0; attempt < 96; attempt++)); do
      if ! response=$(issuer_state "$issuer_run" ""); then
        ((attempt < 3)) || fail issuer-run
        sleep 5
        continue
      fi
      IFS=$'\t' read -r status issuer_head _ <<<"$response"
      case "$status" in
        in_progress) break ;;
        queued | pending | requested | waiting) sleep 5 ;;
        *) fail issuer-start ;;
      esac
    done
    [[ $status == in_progress ]] || fail issuer-start
    printf '%s\n' "$issuer_head" >"$work/issuer-head"
    created=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
    jq -cn --arg run "$GITHUB_RUN_ID" --arg sha "$GITHUB_SHA" --arg issuer "$issuer_run" --arg phase "$phase" \
      --arg recipient "$recipient" --arg created "$created" '
        {schemaVersion:1,kind:"stage-recovery-authorization",platformRun:$run,platformHead:$sha,
         issuerRun:$issuer,phase:$phase,recipient:$recipient,createdAt:$created}
      ' >"$authorization"
    printf 'authorization=%s\nname=stage-recovery-authorization-%s\n' "$authorization" "$issuer_run" >>"$GITHUB_OUTPUT"
    trap - EXIT
    ;;
  await)
    [[ -f ${GITHUB_OUTPUT:-} && -f $authorization && -f $work/issuer-head ]] || fail workspace
    issuer_run=$(jq -er '.issuerRun | select(test("^[1-9][0-9]{6,15}$"))' "$authorization") || fail authorization
    read -r issuer_head <"$work/issuer-head" || fail authorization
    [[ $issuer_head =~ ^[a-f0-9]{40}$ ]] || fail authorization
    status=
    for ((attempt = 0; attempt < 96; attempt++)); do
      response=$(issuer_state "$issuer_run" "$issuer_head") || fail issuer-run
      IFS=$'\t' read -r status _ conclusion <<<"$response"
      case "$status" in
        completed) break ;;
        in_progress) sleep 5 ;;
        *) fail issuer-completion ;;
      esac
    done
    [[ $status == completed && $conclusion == success ]] || fail issuer-completion
    metadata=$(github "repos/$issuer_repo/actions/runs/$issuer_run/artifacts?per_page=2&name=$artifact_name") || fail encrypted-artifact
    [[ ${#metadata} -le 1048576 ]] || fail encrypted-artifact
    artifact_id=$(jq -er --arg name "$artifact_name" --arg sha "$issuer_head" --arg run "$issuer_run" --argjson repo "$issuer_repo_id" '
      select(.total_count == 1 and (.artifacts|length) == 1) | .artifacts[0] |
      select(.name == $name and .expired == false and .size_in_bytes > 0 and .size_in_bytes <= 32768 and
        (.digest|test("\\Asha256:[a-f0-9]{64}\\z")) and (.workflow_run.id|tostring) == $run and
        .workflow_run.head_sha == $sha and .workflow_run.repository_id == $repo and .workflow_run.head_repository_id == $repo) |
      .id | tostring | select(test("\\A[1-9][0-9]{6,15}\\z"))
    ' <<<"$metadata") || fail artifact-provenance
    printf 'artifact-id=%s\nissuer-run=%s\n' "$artifact_id" "$issuer_run" >>"$GITHUB_OUTPUT"
    ;;
  verify)
    ciphertext="$RUNNER_TEMP/stage-recovery-$phase/stage-recovery-session.age"
    [[ -f $work/identity.agekey && -f $authorization && -f $work/issuer-head && -f $ciphertext &&
      ! -L $ciphertext && $(wc -c <"$ciphertext") -le 32768 ]] || fail ciphertext
    [[ ! -e $work/session.json && ! -L $work/session.json ]] || fail workspace
    pending=$(mktemp "$work/session.XXXXXXXX")
    trap 'rm -f -- "$pending"' EXIT
    age -d -i "$work/identity.agekey" "$ciphertext" 2>/dev/null | head -c 16385 >"$pending" || fail decrypt
    [[ $(wc -c <"$pending") -le 16384 ]] || fail decrypt
    sha=$(sha256sum "$authorization") || fail authorization
    issuer_run=$(jq -er .issuerRun "$authorization") || fail authorization
    read -r issuer_head <"$work/issuer-head" || fail authorization
    min_usable=300 max_usable=1800
    if [[ $phase == probe ]]; then
      min_usable=20 max_usable=180
    fi
    jq -e --arg run "$GITHUB_RUN_ID" --arg head "$GITHUB_SHA" --arg issuer "$issuer_run" --arg phase "$phase" \
      --arg issuer_head "$issuer_head" --arg sha "${sha%% *}" --argjson min "$min_usable" --argjson max "$max_usable" '
      select(type == "array" and length == 1) | .[0] |
      .schemaVersion == 1 and .kind == "stage-recovery-session" and .phase == $phase and
      .platformRun == $run and .platformHead == $head and .issuerRun == $issuer and
      .issuerHead == $issuer_head and .authorizationSha256 == $sha and .bucket == "platform-recovery-rehearsal" and
      (.endpoint|test("\\Ahttps://[a-f0-9]{32}\\.r2\\.cloudflarestorage\\.com\\z")) and
      (((.expiresAt|fromdateiso8601) - now) as $remaining | $remaining >= $min and $remaining <= $max) and
      (.credentials|keys == ["accessKeyId","secretAccessKey","sessionToken"] and
         (.accessKeyId|test("\\A[a-f0-9]{32}\\z")) and (.secretAccessKey|test("\\A[a-f0-9]{64}\\z")) and
         (.sessionToken|length>=16 and length<=6144 and test("\\A[A-Za-z0-9._~+/=-]+\\z")))
    ' -s "$pending" >/dev/null 2>&1 || fail receipt
    mv "$pending" "$work/session.json" || fail workspace
    rm -f -- "$work/identity.agekey"
    printf 'Verified the temporary Stage recovery session for the %s phase.\n' "$phase"
    ;;
  probe)
    session="$work/session.json"
    [[ $phase == probe && -f $session && ! -L $session ]] || fail workspace
    endpoint=$(jq -er '.endpoint | select(test("\\Ahttps://[a-f0-9]{32}\\.r2\\.cloudflarestorage\\.com\\z"))' "$session") ||
      fail endpoint
    count=$(
      AWS_ACCESS_KEY_ID=$(jq -er '.credentials.accessKeyId' "$session") \
      AWS_SECRET_ACCESS_KEY=$(jq -er '.credentials.secretAccessKey' "$session") \
      AWS_SESSION_TOKEN=$(jq -er '.credentials.sessionToken' "$session") \
      AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_EC2_METADATA_DISABLED=true \
      AWS_MAX_ATTEMPTS=2 aws --no-cli-pager --region auto --cli-connect-timeout 5 --cli-read-timeout 10 \
        --endpoint-url "$endpoint" s3api list-objects-v2 --bucket platform-recovery-rehearsal \
        --prefix "identity-preflight/$GITHUB_RUN_ID/" --max-keys 1 --query KeyCount --output text 2>/dev/null
    ) || fail readback
    [[ $count == 0 ]] || fail readback
    printf '%s\n' 'The Stage workload retrieved and used a temporary R2 session.'
    ;;
  cleanup)
    [[ ! -L $work ]] || fail workspace
    rm -rf -- "$work"
    ;;
  *) fail command ;;
esac
