#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=input
fail() {
  printf 'AGENT_MAIL_PROMOTION=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

# The protected caller builds the verifier from its reviewed revision and
# supplies the authorized host request, dispatch identity and signed receipt.
[[ $# == 4 && "$4" == /* && -f "$4" && -x "$4" && ! -L "$4" ]] || fail
readonly verifier=$4
# shellcheck source=scripts/agent-mail-custody-common.sh
source "$(dirname "${BASH_SOURCE[0]}")/agent-mail-custody-common.sh"
agent_custody_start "$1" "$2" "$3"
readonly approval="$input/agent-rotation-promotion.json" receipt="$input/agent-rotation-install-receipt.json"
readonly current="secret/data/infrastructure/email/agent-rotation/current"
agent_custody_private_file "$approval" 4096 || fail
agent_custody_private_file "$receipt" 8192 || fail

jq -cesS '
  def matches($pattern): type == "string" and test("\\A" + $pattern + "\\z");
  def native_id: matches("[a-z012379]{1,13}");
  select(length == 1) | first |
  select(keys == ["account","currentVersion","predecessor","producerRun","producerSha","receiptKeySha256","recipientSha256","rotation"]
    and (.rotation | matches("[a-f0-9]{32}"))
    and (.account | native_id) and (.predecessor | native_id)
    and (.currentVersion | type == "number" and . == floor and . >= 0 and . < 4294967295)
    and (.recipientSha256 | matches("[a-f0-9]{64}"))
    and (.receiptKeySha256 | matches("[a-f0-9]{64}"))
    and (.producerSha | matches("[a-f0-9]{40}"))
    and (.producerRun | matches("[1-9][0-9]{0,20}")))
' "$approval" >"$work/approval.json" 2>/dev/null || fail
jq -cesS 'select(length == 1) | first |
  select(keys == ["payload","publicKey","signature"] and all(.[]; type == "string"))' \
  "$receipt" >"$work/receipt.json" 2>/dev/null || fail
rotation=$(jq -er '.rotation' "$work/approval.json" 2>/dev/null) || fail
version=$(jq -er '.currentVersion' "$work/approval.json" 2>/dev/null) || fail
readonly pending="secret/data/infrastructure/email/agent-rotation/pending/$rotation"

stage=authentication
agent_custody_login email-agent-rotation-promote

stage=pending
agent_custody_request GET "$pending" || fail
[[ "$status" == 200 ]] || fail
jq -cesS --slurpfile approved "$work/approval.json" '
  def matches($pattern): type == "string" and test("\\A" + $pattern + "\\z");
  select(length == 1) | first | .data |
  select(.metadata.version == 1 and .metadata.destroyed == false and .metadata.deletion_time == "") |
  .data | $approved[0] as $request |
  select(keys == ["account","address","currentVersion","password","predecessor","recipientSha256","replacement","rotation"]
    and .address == "agents@devantler.tech"
    and .account == $request.account and .rotation == $request.rotation and .predecessor == $request.predecessor
    and .recipientSha256 == $request.recipientSha256 and .currentVersion == $request.currentVersion
    and (.replacement | matches("[a-z012379]{1,13}")) and .replacement != .predecessor
    and (.password | matches("app_[A-Za-z0-9_-]{16,120}"))) |
  $request + {pendingVersion:1, replacement:.replacement, replacementPassword:.password}
' "$work/response.json" >"$work/expected.json" 2>/dev/null || fail

stage=host-receipt
"$verifier" -verify-install-receipt "$work/expected.json" <"$work/receipt.json" >"$work/verdict" 2>/dev/null || fail
[[ $(cat "$work/verdict") == AGENT_MAIL_RECEIPT=PASS ]] || fail

stage='current-version'
agent_custody_request GET "$current" || fail
case "$status" in
  404)
    [[ "$version" == 0 ]] || fail
    ;;
  200)
    jq -es --slurpfile approved "$work/approval.json" '
      select(length == 1) | first | .data | $approved[0] as $request |
      .metadata.version == $request.currentVersion and .metadata.version > 0
      and .metadata.destroyed == false and .metadata.deletion_time == ""
      and .data.address == "agents@devantler.tech" and .data.account == $request.account
      and .data.replacement == $request.predecessor
    ' "$work/response.json" >/dev/null 2>&1 || fail
    ;;
  *) fail ;;
esac

stage=promotion
jq -ce --slurpfile receipt "$work/receipt.json" '
  . as $expected |
  {options:{cas:$expected.currentVersion},
   data: (del(.replacementPassword,.currentVersion)
    + {address:"agents@devantler.tech",priorVersion:$expected.currentVersion,
       password:$expected.replacementPassword,installReceipt:$receipt[0]})}
' "$work/expected.json" >"$work/write.json" 2>/dev/null || fail
# Read the exact successor even when the response to the conditional write is lost.
agent_custody_request POST "$current" --data-binary "@$work/write.json" || true
stage=readback
agent_custody_request GET "$current" || fail
[[ "$status" == 200 ]] || fail
jq -es --slurpfile written "$work/write.json" '
  select(length == 1) | first | .data | $written[0] as $expected |
  .metadata.version == ($expected.options.cas + 1) and .metadata.destroyed == false and .metadata.deletion_time == ""
  and .data == $expected.data
' "$work/response.json" >/dev/null 2>&1 || fail
printf '%s\n' 'AGENT_MAIL_PROMOTION=PASS'
