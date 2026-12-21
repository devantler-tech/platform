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
[[ $# == 3 ]] || fail
# shellcheck source=scripts/agent-mail-custody-common.shlib
source "$(dirname "${BASH_SOURCE[0]}")/agent-mail-custody-common.shlib"
agent_custody_start "$1" "$2" "$3"
readonly approval="$input/agent-rotation-approval.json" staged="$input/agent-rotation-receipt.json"
agent_custody_private_file "$approval" 4096 || fail
agent_custody_private_file "$staged" 4096 || fail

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
agent_custody_login email-agent-rotation-stage

verify_record() {
  jq -cesS 'select(length == 1) | first | .data |
    select(.metadata.version == 1 and .metadata.destroyed == false and .metadata.deletion_time == "") |
    .data' "$work/response.json" >"$work/readback.json" 2>/dev/null &&
    cmp -s "$work/pending.json" "$work/readback.json"
}

stage=existing-record
agent_custody_request GET "$record" || fail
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
agent_custody_request POST "$record" --data-binary "@$work/write.json" || true
stage=readback
agent_custody_request GET "$record" || fail
[[ "$status" == 200 ]] || fail
verify_record || fail
printf '%s\n' 'AGENT_MAIL_CUSTODY=PASS state=MATCHED'
