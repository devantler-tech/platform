#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=input
fail() {
  printf 'AGENT_MAIL_RETIREMENT_TICKET=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

# Run inside the protected retirement operation while it owns the deployment
# lock. The caller supplies the original approval and the reviewed verifier.
[[ $# == 4 && "$4" == /* && -f "$4" && -x "$4" && ! -L "$4" ]] || fail
readonly verifier=$4
# shellcheck source=scripts/agent-mail-custody-common.shlib
source "$(dirname "${BASH_SOURCE[0]}")/agent-mail-custody-common.shlib"
agent_custody_start "$1" "$2" "$3"
readonly ticket="$input/agent-rotation-retirement.json"
agent_custody_read_approval "$input/agent-rotation-promotion.json"

stage=authentication
agent_custody_login email-agent-rotation-retire-read

stage=current
agent_custody_request GET secret/data/infrastructure/email/agent-rotation/current || fail
[[ "$status" == 200 ]] || fail
jq -cesS --slurpfile approved "$work/approval.json" '
  def matches($pattern): type == "string" and test("\\A" + $pattern + "\\z");
  select(length == 1) | first | .data | $approved[0] as $request |
  select(.metadata.version == ($request.currentVersion + 1)
    and .metadata.destroyed == false and .metadata.deletion_time == "") |
  .data | . as $active |
  select(keys == ["account","address","installReceipt","password","pendingVersion","predecessor","priorVersion","producerRun",
                  "producerSha","receiptKeySha256","recipientSha256","replacement","rotation"]
    and .address == "agents@devantler.tech" and .pendingVersion == 1
    and (del(.address,.installReceipt,.password,.pendingVersion,.priorVersion,.replacement)
         + {currentVersion:$active.priorVersion}) == $request
    and (.replacement | matches("[a-z012379]{1,13}")) and .replacement != .predecessor
    and (.password | matches("app_[A-Za-z0-9_-]{16,120}"))
    and (.installReceipt | type == "object" and keys == ["payload","publicKey","signature"] and all(.[]; type == "string"))) |
  {expected:($request + {pendingVersion, replacement, replacementPassword:.password}),
   receipt:.installReceipt,
   ticket:{rotation,address,account,predecessor,replacement,priorVersion,activeVersion:(.priorVersion + 1)}}
' "$work/response.json" >"$work/current.json" 2>/dev/null || fail

stage=host-receipt
jq -ce '.expected' "$work/current.json" >"$work/expected.json" 2>/dev/null || fail
jq -ce '.receipt' "$work/current.json" >"$work/receipt.json" 2>/dev/null || fail
"$verifier" -verify-install-receipt "$work/expected.json" <"$work/receipt.json" >"$work/verdict" 2>/dev/null || fail
[[ $(cat "$work/verdict") == AGENT_MAIL_RECEIPT=PASS ]] || fail

stage=ticket
jq -ce '.ticket' "$work/current.json" >"$work/ticket.json" 2>/dev/null || fail
if ! ln -T -- "$work/ticket.json" "$ticket" 2>/dev/null; then
  agent_custody_private_file "$ticket" 1024 || fail
  cmp -s -- "$work/ticket.json" "$ticket" || fail
fi
printf '%s\n' 'AGENT_MAIL_RETIREMENT_TICKET=PASS'
