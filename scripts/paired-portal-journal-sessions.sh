#!/usr/bin/env bash
# Request and receive an encrypted, one-run R2 authorization for the paired fixture.
set +x
set -euo pipefail
umask 077
fail() {
  printf 'PORTAL_REHEARSAL_HANDOFF=UNVERIFIED stage=%s\n' "$1" >&2
  exit 2
}

github_token=${GH_TOKEN:-}
unset GH_TOKEN CURL_HOME CURL_CA_BUNDLE SSL_CERT_FILE SSL_CERT_DIR
[[ $# == 1 && ($1 == request || $1 == receive) ]] || fail command
mode=$1
[[ ${GITHUB_REPOSITORY:-} == devantler-tech/platform && ${GITHUB_EVENT_NAME:-} == workflow_dispatch &&
  ${GITHUB_REF:-} == refs/heads/main && ${GITHUB_REF_PROTECTED:-} == true &&
  ${GITHUB_WORKFLOW_REF:-} == devantler-tech/platform/.github/workflows/verify-paired-portal-restore-fixture.yaml@refs/heads/main &&
  ${GITHUB_RUN_ATTEMPT:-} == 1 && ${RUNNER_ENVIRONMENT:-} == github-hosted &&
  ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]{6,15}$ && ${GITHUB_SHA:-} =~ ^[a-f0-9]{40}$ &&
  ${PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE:-} =~ ^[a-f0-9]{64}$ &&
  ${PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE:-} =~ ^[a-f0-9]{64}$ &&
  $PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE != "$PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE" ]] || fail dispatch
[[ $(git rev-parse HEAD) == "$GITHUB_SHA" && ${RUNNER_TEMP:-} == /* &&
-d $RUNNER_TEMP && ! -L $RUNNER_TEMP ]] || fail source
[[ ${#github_token} -ge 20 && ${#github_token} -le 1024 && $github_token =~ ^[A-Za-z0-9_]+$ ]] ||
  fail github-authorization
scratch=$(mktemp -d "$RUNNER_TEMP/paired-session-handoff.XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
trap 'exit 2' HUP INT TERM
identity="$RUNNER_TEMP/paired-fixture-session-identity.agekey"
authorization="$RUNNER_TEMP/paired-fixture-session-request.json"
custody="$RUNNER_TEMP/paired-fixture-issued-journal.json"
api=https://api.github.com/repos/devantler-tech/cloudflare
issuer_workflow=portal-rehearsal-session-issuer.yaml
issuer_repo_id=1367177154

github_request() {
  local url=$1 file=$2 body=${3:-}
  local -a arguments=(--request GET)
  if [[ -n $body ]]; then arguments=(--request POST --header 'Content-Type: application/json' --data-binary "@$body"); fi
  printf 'header = "Authorization: Bearer %s"\n' "$github_token" |
    curl --disable --config - --fail --silent --proto '=https' --noproxy '*' --max-redirs 0 \
      --header 'Accept: application/vnd.github+json' --header 'X-GitHub-Api-Version: 2026-03-10' \
      --connect-timeout 5 --max-time 12 --max-filesize 1048576 --output "$file" --url "$url" "${arguments[@]}" 2>/dev/null
}

file_sha() {
  local result
  result=$(sha256sum "$1") && printf '%s' "${result%% *}"
}

if [[ $mode == request ]]; then
  [[ ! -e $identity && ! -L $identity && ! -e $authorization && ! -L $authorization ]] || fail request-exists
  age-keygen -pq -o "$identity" 2>/dev/null || fail identity
  recipient=$(age-keygen -y "$identity" 2>/dev/null) || fail identity
  jq -n --arg run "$GITHUB_RUN_ID" '{ref:"main",inputs:{platform_run:$run},return_run_details:true}' \
    >"$scratch/dispatch.json" || fail request
  # The response designates one issuer. Do not retry an uncertain dispatch.
  github_request "$api/actions/workflows/$issuer_workflow/dispatches" "$scratch/dispatch-result.json" "$scratch/dispatch.json" ||
    fail issuer-dispatch
  issuer_run=$(jq -er --arg api "$api" '
    (.workflow_run_id|tostring) as $run | select(($run|test("\\A[1-9][0-9]{6,15}\\z")) and
      .run_url==($api+"/actions/runs/"+$run)) | $run
  ' "$scratch/dispatch-result.json" 2>/dev/null) || fail issuer-dispatch-result
  (
    set -o noclobber
    jq -n --arg platform_run "$GITHUB_RUN_ID" --arg platform_head "$GITHUB_SHA" \
      --arg issuer_run "$issuer_run" --arg recipient "$recipient" \
      --arg journal "$PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE" --arg control "$PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE" '
    {schemaVersion:1,kind:"portal-rehearsal-authorization",platformRun:$platform_run,platformHead:$platform_head,
      issuerRun:$issuer_run,recipient:$recipient,journalScopeSha256:$journal,controlScopeSha256:$control,
      createdAt:(now|floor|todateiso8601)}
  ' >"$authorization"
  ) || fail authorization
  printf '%s\n' 'PORTAL_REHEARSAL_HANDOFF=REQUESTED'
  exit 0
fi

[[ -f $identity && ! -L $identity && -f $authorization && ! -L $authorization &&
  $(wc -c <"$authorization") -le 4096 && ! -e $custody && ! -L $custody ]] || fail local-state
issuer_run=$(jq -er --arg run "$GITHUB_RUN_ID" --arg head "$GITHUB_SHA" \
  --arg journal "$PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE" --arg control "$PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE" '
  select(.platformRun==$run and .platformHead==$head and .journalScopeSha256==$journal and .controlScopeSha256==$control) |
  .issuerRun | select(type=="string" and test("\\A[1-9][0-9]{6,15}\\z"))
' "$authorization" 2>/dev/null) || fail authorization
auth_sha=$(file_sha "$authorization") || fail authorization
issuer_head=''
for ((attempt = 0; attempt < 72; attempt++)); do
  github_request "$api/actions/runs/$issuer_run" "$scratch/issuer-run.json" || fail issuer-run
  status=$(jq -er --arg run "$issuer_run" --arg path ".github/workflows/$issuer_workflow" --argjson repo "$issuer_repo_id" '
    select((.id|tostring)==$run and .path==$path and .head_branch=="main" and .event=="workflow_dispatch" and .run_attempt==1 and
      .repository.id==$repo and .head_repository.id==$repo and
      ((.actor.id==185060876 and .actor.login=="botantler-1[bot]") or (.actor.id==296234498 and .actor.login=="botantler-2[bot]"))) |
    .status | select(type=="string")
  ' "$scratch/issuer-run.json" 2>/dev/null) || fail issuer-run
  if [[ $status == completed ]]; then
    issuer_head=$(jq -er 'select(.conclusion=="success") | .head_sha | select(test("\\A[a-f0-9]{40}\\z"))' \
      "$scratch/issuer-run.json" 2>/dev/null) || fail issuer-result
    break
  fi
  sleep 10
done
[[ -n $issuer_head ]] || fail issuer-timeout
github_request "$api/commits/$issuer_head" "$scratch/issuer-commit.json" || fail issuer-signature
jq -e --arg head "$issuer_head" '.sha==$head and .commit.verification.verified==true and
  .commit.verification.reason=="valid"' "$scratch/issuer-commit.json" >/dev/null 2>&1 || fail issuer-signature

artifact_name=portal-rehearsal-encrypted-sessions
github_request "$api/actions/runs/$issuer_run/artifacts?per_page=2&name=$artifact_name" "$scratch/artifacts.json" || fail artifacts
artifact=$(jq -er --arg name "$artifact_name" --arg run "$issuer_run" --arg head "$issuer_head" --argjson repo "$issuer_repo_id" '
  select(.total_count==1 and (.artifacts|length)==1) | .artifacts[0] |
  select(.name==$name and .expired==false and (.size_in_bytes|type=="number" and .>0 and .<=32768) and
    (.workflow_run.id|tostring)==$run and .workflow_run.head_sha==$head and
    .workflow_run.repository_id==$repo and .workflow_run.head_repository_id==$repo and
    (.id|tostring|test("\\A[1-9][0-9]{6,15}\\z")) and (.digest|type=="string" and test("\\Asha256:[a-f0-9]{64}\\z"))) |
  [(.id|tostring),(.digest|ltrimstr("sha256:"))] | @tsv
' "$scratch/artifacts.json" 2>/dev/null) || fail artifacts
IFS=$'\t' read -r artifact_id archive_sha <<<"$artifact"

# The short-lived GitHub token reaches only GitHub; storage receives the signed URL.
redirect=$(printf 'header = "Authorization: Bearer %s"\n' "$github_token" |
  curl --disable --config - --silent --proto '=https' --noproxy '*' --max-redirs 0 \
    --header 'X-GitHub-Api-Version: 2026-03-10' --connect-timeout 5 --max-time 12 \
    --output /dev/null --write-out '%{http_code} %{redirect_url}' \
    --url "$api/actions/artifacts/$artifact_id/zip" 2>/dev/null) || fail artifact-redirect
unset github_token
[[ $redirect == '302 https://'* ]] || fail artifact-redirect
archive_url=${redirect#302 }
archive_host=${archive_url#https://}
archive_host=${archive_host%%/*}
[[ $archive_host =~ ^[a-z0-9]+\.blob\.core\.windows\.net$ && $archive_url != *$'\n'* ]] || fail artifact-redirect
printf 'url = %s\n' "$(jq -nc --arg url "$archive_url" '$url')" |
  curl --disable --config - --fail --silent --proto '=https' --noproxy '*' --max-redirs 0 \
    --connect-timeout 5 --max-time 15 --max-filesize 32768 --output "$scratch/sessions.zip" 2>/dev/null || fail artifact-download
unset archive_url redirect
[[ $(file_sha "$scratch/sessions.zip") == "$archive_sha" ]] || fail artifact-digest
unzip -Z1 "$scratch/sessions.zip" >"$scratch/members" 2>/dev/null || fail artifact-members
[[ $(wc -l <"$scratch/members") -eq 1 && $(cat "$scratch/members") == portal-rehearsal-sessions.age ]] || fail artifact-members
unzip -p "$scratch/sessions.zip" portal-rehearsal-sessions.age 2>/dev/null |
  head -c 16385 >"$scratch/sessions.age" || fail artifact-member
[[ $(wc -c <"$scratch/sessions.age") -le 16384 ]] || fail artifact-member
age -d -i "$identity" "$scratch/sessions.age" 2>/dev/null |
  head -c 16385 >"$scratch/sessions.json" || fail decrypt
rm -f -- "$identity"
[[ $(wc -c <"$scratch/sessions.json") -le 16384 ]] || fail session-size

# Require a single unambiguous encrypted receipt, including the exact run,
# authorization digest, source, requested scopes, and remaining session life.
jq --stream -ne '[inputs | if length==2 then .[0] else .[0][:-1] end] as $paths |
  ($paths|length)==($paths|unique|length)' "$scratch/sessions.json" >/dev/null 2>&1 || fail session-format
jq -se --arg run "$GITHUB_RUN_ID" --arg head "$GITHUB_SHA" --arg issuer "$issuer_run" --arg issuer_head "$issuer_head" \
  --arg auth "$auth_sha" --arg journal "$PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE" --arg control "$PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE" '
  def session: type=="object" and keys==["accessKeyId","expiresAt","secretAccessKey","sessionToken"] and
    (.accessKeyId|type=="string" and test("\\A[a-f0-9]{32}\\z")) and
    (.secretAccessKey|type=="string" and test("\\A[a-f0-9]{64}\\z")) and
    (.sessionToken|type=="string" and length>=16 and length<=6144 and test("\\A[A-Za-z0-9._~+/=-]+\\z")) and
    (.expiresAt|fromdateiso8601|. as $expiry|now as $now|$expiry>$now+30 and $expiry<=$now+900);
  length==1 and (.[0] | .schemaVersion==1 and .kind=="portal-rehearsal-journal-sessions" and
    .platformRun==$run and .platformHead==$head and .issuerRun==$issuer and .issuerHead==$issuer_head and
    .authorizationSha256==$auth and .journalScopeSha256==$journal and .controlScopeSha256==$control and
    (.account|type=="string" and test("\\A[a-f0-9]{32}\\z")) and
    (.bucket|type=="string" and test("\\A[a-z0-9][a-z0-9-]{1,61}[a-z0-9]\\z")) and
    .controlBucket=="portal-rehearsal-control" and .bucket!=.controlBucket and
    (.writer|session) and (.reader|session) and .writer.accessKeyId!=.reader.accessKeyId and
    .writer.secretAccessKey!=.reader.secretAccessKey and .writer.sessionToken!=.reader.sessionToken)
' "$scratch/sessions.json" >/dev/null 2>&1 || fail session-binding

account=$(jq -er .account "$scratch/sessions.json")
journal_bucket=$(jq -er .bucket "$scratch/sessions.json")
scope() {
  local result
  result=$(printf '%s' "$account/$1" | sha256sum) && printf '%s' "${result%% *}"
}
[[ $(scope "$journal_bucket") == "$PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE" &&
$(scope portal-rehearsal-control) == "$PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE" ]] || fail journal-scope

openssl rand -hex 32 >"$scratch/index" || fail journal-key
openssl rand -hex 32 >"$scratch/envelope" || fail journal-key
(
  set -o noclobber
  jq -e --rawfile index "$scratch/index" --rawfile envelope "$scratch/envelope" '
  {run:.platformRun,account,bucket,controlBucket,writer,reader,
    indexKey:($index|rtrimstr("\n")),envelopeKey:($envelope|rtrimstr("\n"))}
' "$scratch/sessions.json" >"$custody"
) || fail custody
printf '%s\n' 'PORTAL_REHEARSAL_HANDOFF=VERIFIED'
