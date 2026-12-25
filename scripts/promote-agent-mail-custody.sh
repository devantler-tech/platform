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
# shellcheck source=scripts/agent-mail-custody-common.shlib
source "$(dirname "${BASH_SOURCE[0]}")/agent-mail-custody-common.shlib"
agent_custody_start "$1" "$2" "$3"
readonly approval="$input/agent-rotation-promotion.json" receipt="$input/agent-rotation-install-receipt.json"
readonly current="secret/data/infrastructure/email/agent-rotation/current"
agent_custody_private_file "$receipt" 8192 || fail
agent_custody_read_approval "$approval"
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
agent_custody_read_pending
jq -ce 'del(.address,.password) + {replacementPassword:.password}' \
  "$work/verified-pending.json" >"$work/expected.json" 2>/dev/null || fail

stage=host-receipt
"$verifier" -verify-install-receipt "$work/expected.json" <"$work/receipt.json" >"$work/verdict" 2>/dev/null || fail
[[ $(cat "$work/verdict") == AGENT_MAIL_RECEIPT=PASS ]] || fail

stage=promotion
jq -ce --slurpfile receipt "$work/receipt.json" '
  . as $expected |
  {options:{cas:$expected.currentVersion},
   data: (del(.replacementPassword,.currentVersion)
    + {address:"agents@devantler.tech",priorVersion:$expected.currentVersion,
       password:$expected.replacementPassword,installReceipt:$receipt[0]})}
' "$work/expected.json" >"$work/write.json" 2>/dev/null || fail

matches_committed_promotion() {
  jq -es --slurpfile written "$work/write.json" '
    select(length == 1) | first | .data | $written[0] as $expected |
    .metadata.version == ($expected.options.cas + 1) and .metadata.destroyed == false and .metadata.deletion_time == ""
    and .data == $expected.data
  ' "$work/response.json" >/dev/null 2>&1
}

stage='current-version'
agent_custody_request GET "$current" || fail
case "$status" in
  404)
    [[ "$version" == 0 ]] || fail
    ;;
  200)
    # A previous dispatch can stop after its write committed. Confirming the
    # exact successor is read-only and still requires the approved host receipt.
    if matches_committed_promotion; then
      printf '%s\n' 'AGENT_MAIL_PROMOTION=PASS'
      exit 0
    fi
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
# Read the exact successor even when the response to the conditional write is lost.
agent_custody_request POST "$current" --data-binary "@$work/write.json" || true
stage=readback
agent_custody_request GET "$current" || fail
[[ "$status" == 200 ]] || fail
matches_committed_promotion || fail
printf '%s\n' 'AGENT_MAIL_PROMOTION=PASS'
