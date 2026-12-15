#!/usr/bin/env bash
# Exercise the exact Platform handoff using synthetic GitHub responses and real age.
set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$root"
base=$(mktemp -d)
trap 'rm -rf -- "$base"' EXIT
export HANDOFF_TEST="$base" RUNNER_TEMP="$base/runner"
export GITHUB_EVENT_NAME=workflow_dispatch GITHUB_REF=refs/heads/main GITHUB_REF_PROTECTED=true
export GITHUB_REPOSITORY=devantler-tech/platform GITHUB_RUN_ATTEMPT=1 RUNNER_ENVIRONMENT=github-hosted
export GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/verify-paired-portal-restore-fixture.yaml@refs/heads/main
export GITHUB_RUN_ID=49112345678 GITHUB_SHA HANDOFF_ISSUER=49112345679
GITHUB_SHA=$(git rev-parse HEAD)
export GH_TOKEN=github_pat_synthetic_handoff_credential
export HANDOFF_ACCOUNT=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa HANDOFF_BUCKET=fictional-recovery-journal
export HANDOFF_HEAD=ffffffffffffffffffffffffffffffffffffffff
export PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE
export PATH="$base/bin:$PATH"
mkdir -p "$base/bin" "$base/response" "$RUNNER_TEMP"
digest() {
  local result
  result=$(printf '%s' "$HANDOFF_ACCOUNT/$1" | sha256sum)
  printf '%s' "${result%% *}"
}
PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE=$(digest "$HANDOFF_BUCKET")
PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE=$(digest portal-rehearsal-control)
: >"$base/dispatches"

cat >"$base/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
url='' output='' method=GET request=''
while (( $# )); do
  case "$1" in
    --url) url=$2; shift ;;
    --output) output=$2; shift ;;
    --request) method=$2; shift ;;
    --config|--write-out|--proto|--noproxy|--max-redirs|--connect-timeout|--max-time|--max-filesize|--header) shift ;;
    --data-binary) request=${2#@}; shift ;;
    --disable|--fail|--silent|--show-error) ;;
    *) exit 82 ;;
  esac
  shift
done
read -r configuration
if [[ -z $url ]]; then
  [[ $configuration == 'url = "https://productionresultssa15.blob.core.windows.net/fixture/sessions.zip"' ]]
  cp "$HANDOFF_TEST/sessions.zip" "$output"
  exit
fi
[[ $configuration == 'header = "Authorization: Bearer github_pat_synthetic_handoff_credential"' ]]
api=https://api.github.com/repos/devantler-tech/cloudflare
case "$method $url" in
  "POST $api/actions/workflows/portal-rehearsal-session-issuer.yaml/dispatches")
    jq -e --arg run "$GITHUB_RUN_ID" '. == {ref:"main",inputs:{platform_run:$run},return_run_details:true}' "$request" >/dev/null
    printf '%s\n' dispatched >>"$HANDOFF_TEST/dispatches"
    jq -nc --arg run "$HANDOFF_ISSUER" --arg api "$api" \
      '{workflow_run_id:($run|tonumber),run_url:($api+"/actions/runs/"+$run)}' >"$output"
    ;;
  "GET $api/actions/runs/$HANDOFF_ISSUER")
    jq -nc --arg run "$HANDOFF_ISSUER" --arg head "$HANDOFF_HEAD" '
      {id:($run|tonumber),head_sha:$head,path:".github/workflows/portal-rehearsal-session-issuer.yaml",
        head_branch:"main",event:"workflow_dispatch",run_attempt:1,status:"completed",conclusion:"success",
        repository:{id:1367177154},head_repository:{id:1367177154},actor:{id:185060876,login:"botantler-1[bot]"}}' >"$output"
    ;;
  "GET $api/commits/$HANDOFF_HEAD")
    jq -nc --arg head "$HANDOFF_HEAD" '{sha:$head,commit:{verification:{verified:true,reason:"valid"}}}' >"$output"
    ;;
  "GET $api/actions/runs/$HANDOFF_ISSUER/artifacts?per_page=2&name=portal-rehearsal-encrypted-sessions")
    checksum=$(sha256sum "$HANDOFF_TEST/sessions.zip")
    jq -nc --arg run "$HANDOFF_ISSUER" --arg head "$HANDOFF_HEAD" --arg digest "sha256:${checksum%% *}" '
      {total_count:1,artifacts:[{id:16690000000,name:"portal-rehearsal-encrypted-sessions",size_in_bytes:1000,expired:false,digest:$digest,
        workflow_run:{id:($run|tonumber),head_sha:$head,repository_id:1367177154,head_repository_id:1367177154}}]}' >"$output"
    ;;
  "GET $api/actions/artifacts/16690000000/zip")
    printf '302 https://productionresultssa15.blob.core.windows.net/fixture/sessions.zip'
    ;;
  *) exit 83 ;;
esac
STUB
chmod +x "$base/bin/curl"

bash scripts/paired-portal-journal-sessions.sh request
authorization="$RUNNER_TEMP/paired-fixture-session-request.json"
identity="$RUNNER_TEMP/paired-fixture-session-identity.agekey"
custody="$RUNNER_TEMP/paired-fixture-issued-journal.json"
[[ -s $identity && -s $authorization && ! -e $custody ]]
[[ $(wc -l <"$base/dispatches") -eq 1 ]]
if bash scripts/paired-portal-journal-sessions.sh request >"$base/duplicate.out" 2>&1; then exit 1; fi
grep -qx 'PORTAL_REHEARSAL_HANDOFF=UNVERIFIED stage=request-exists' "$base/duplicate.out"
[[ $(wc -l <"$base/dispatches") -eq 1 ]]
cp "$identity" "$base/original.agekey"
recipient=$(jq -er .recipient "$authorization")
auth_digest=$(sha256sum "$authorization")
make_response() {
  local platform_run=$1 expires=$2
  rm -f -- "$base/response/portal-rehearsal-sessions.age" "$base/sessions.zip"
  jq -nc --slurpfile request "$authorization" --arg platform_run "$platform_run" --arg auth "${auth_digest%% *}" \
    --arg issuer_head "$HANDOFF_HEAD" --arg account "$HANDOFF_ACCOUNT" --arg bucket "$HANDOFF_BUCKET" --arg expires "$expires" '
    $request[0] | .kind="portal-rehearsal-journal-sessions" | .platformRun=$platform_run | del(.recipient,.createdAt) |
    .issuerHead=$issuer_head | .authorizationSha256=$auth | .account=$account | .bucket=$bucket |
    .controlBucket="portal-rehearsal-control" |
    .writer={accessKeyId:("b"*32),secretAccessKey:("c"*64),sessionToken:("b"*32),expiresAt:$expires} |
    .reader={accessKeyId:("c"*32),secretAccessKey:("d"*64),sessionToken:("c"*32),expiresAt:$expires}' |
    age -r "$recipient" -o "$base/response/portal-rehearsal-sessions.age"
  (cd "$base/response" && zip -q "$base/sessions.zip" portal-rehearsal-sessions.age)
}
expiry=$(jq -nr '(now|floor)+600|todateiso8601')
make_response "$GITHUB_RUN_ID" "$expiry"
bash scripts/paired-portal-journal-sessions.sh receive
jq -e --arg run "$GITHUB_RUN_ID" '
  .run==$run and .writer.sessionToken==("b"*32) and .reader.sessionToken==("c"*32) and
  (.indexKey|test("\\A[a-f0-9]{64}\\z")) and (.envelopeKey|test("\\A[a-f0-9]{64}\\z")) and .indexKey!=.envelopeKey
' "$custody" >/dev/null
[[ ! -e $identity ]]

rm -f -- "$custody"
for test_case in foreign expired; do
  cp "$base/original.agekey" "$identity"
  case "$test_case" in
    foreign) make_response 49112345680 "$expiry" ;;
    expired) make_response "$GITHUB_RUN_ID" "$(jq -nr '(now|floor)-1|todateiso8601')" ;;
  esac
  if bash scripts/paired-portal-journal-sessions.sh receive >"$base/refusal.out" 2>&1; then exit 1; fi
  grep -qx 'PORTAL_REHEARSAL_HANDOFF=UNVERIFIED stage=session-binding' "$base/refusal.out"
  [[ ! -e $custody && ! -e $identity ]]
done
printf '%s\n' 'PASS: paired rehearsal requests one issuer, validates and decrypts its sessions, and refuses foreign and expired responses.'
