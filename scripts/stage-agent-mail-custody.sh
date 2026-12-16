#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=input
fail() {
  printf 'AGENT_MAIL_CUSTODY=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

# The protected caller passes the private memory-backed directory containing
# the native bootstrap receipt and an approval from the verified host request.
[[ $# == 3 && "$1" =~ ^http://127\.0\.0\.1:[0-9]{1,5}$ && -f "$2" &&
  -d "$3" && ! -L "$3" ]] || fail
readonly origin=$1 jwt_file=$2 input=$3
readonly role=email-agent-rotation-stage
readonly approval="$input/agent-rotation-approval.json" staged="$input/agent-rotation-receipt.json"
[[ $(stat -c '%a' "$input" 2>/dev/null) == 700 &&
  $(stat -f -c '%T' "$input" 2>/dev/null) == tmpfs ]] || fail
for private_file in "$approval" "$staged"; do
  [[ -f "$private_file" && ! -L "$private_file" &&
    $(stat -c '%a' "$private_file" 2>/dev/null) == 600 &&
    $(stat -c '%s' "$private_file" 2>/dev/null) -le 4096 ]] || fail
done
[[ $(stat -Lc '%s' "$jwt_file" 2>/dev/null) -le 16384 ]] || fail
work=$(mktemp -d "$input/agent-custody.XXXXXXXX") || fail
: >"$work/headers"
cleanup() {
  if [[ -s "$work/headers" ]]; then
    curl --disable --silent --noproxy '*' --connect-timeout 2 --max-time 4 \
      --header "@$work/headers" --request POST "$origin/v1/auth/token/revoke-self" >/dev/null 2>&1 || true
  fi
  rm -r -- "$work"
}
trap cleanup EXIT
trap 'exit 2' HUP INT TERM

request() {
  local method=$1 path=$2
  shift 2
  status=$(curl --disable --silent --noproxy '*' --connect-timeout 5 --max-time 20 --max-filesize 65536 \
    --header "@$work/headers" --header 'Content-Type: application/json' --request "$method" \
    --output "$work/response.json" --write-out '%{http_code}' "$@" "$origin/v1/$path" 2>/dev/null)
}

jq -cesS --slurpfile approved "$approval" '
  def matches($pattern): type == "string" and test("\\A" + $pattern + "\\z");
  def native_id: matches("[a-z012379]{1,13}");
  select(length == 1 and ($approved | length) == 1) | first |
  $approved[0] as $request |
  select(($request | keys) == ["account","currentVersion","predecessor","recipientSha256","rotation"]
    and keys == ["account","address","password","predecessor","replacement","rotation"]) |
  select(.address == "agents@devantler.tech"
    and (.rotation | matches("[a-f0-9]{32}")) and .rotation == $request.rotation
    and (.account | native_id) and .account == $request.account
    and (.predecessor | native_id) and .predecessor == $request.predecessor
    and (.replacement | native_id) and .replacement != .predecessor
    and (.password | matches("app_[A-Za-z0-9_-]{16,120}"))
    and ($request.recipientSha256 | matches("[a-f0-9]{64}"))
    and ($request.currentVersion | type == "number" and . == floor and . >= 0 and . <= 4294967295)) |
  . + {currentVersion:$request.currentVersion, recipientSha256:$request.recipientSha256}
' "$staged" >"$work/pending.json" 2>/dev/null || fail
rotation=$(jq -er '.rotation' "$work/pending.json" 2>/dev/null) || fail
readonly record="secret/data/infrastructure/email/agent-rotation/pending/$rotation"

stage=authentication
jq -cn --arg role "$role" --rawfile jwt "$jwt_file" \
  '{role:$role,jwt:($jwt | sub("\n$"; ""))}' >"$work/login.json" 2>/dev/null || fail
request POST auth/kubernetes/login --data-binary "@$work/login.json" || fail
[[ "$status" == 200 ]] || fail
token=$(jq -er '.auth.client_token | select(test("\\A[A-Za-z0-9._-]{1,512}\\z"))' "$work/response.json" 2>/dev/null) || fail
printf 'X-Vault-Token: %s\n' "$token" >"$work/headers"
unset token
jq -e --arg role "$role" '.auth.policies == [$role]' "$work/response.json" >/dev/null 2>&1 || fail

verify_record() {
  jq -cesS 'select(length == 1) | first | .data |
    select(.metadata.version == 1 and .metadata.destroyed == false and .metadata.deletion_time == "") |
    .data' "$work/response.json" >"$work/readback.json" 2>/dev/null &&
    cmp -s "$work/pending.json" "$work/readback.json"
}

stage=existing-record
request GET "$record" || fail
case "$status" in
  200)
    verify_record || fail
    printf '%s\n' 'AGENT_MAIL_CUSTODY=PASS state=RETAINED'
    exit 0
    ;;
  404) ;;
  *) fail ;;
esac

stage=creation
jq -ce '{options:{cas:0},data:.}' "$work/pending.json" >"$work/write.json" 2>/dev/null || fail
# Confirm the stored version even when the create response was interrupted.
request POST "$record" --data-binary "@$work/write.json" || true
stage=readback
request GET "$record" || fail
[[ "$status" == 200 ]] || fail
verify_record || fail
printf '%s\n' 'AGENT_MAIL_CUSTODY=PASS state=MATCHED'
