#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=input
fail() {
  printf 'AGENT_MAIL_HANDOFF=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

# Arguments are the protected loopback origin, projected JWT file, private
# tmpfs directory and a new ciphertext path. No predecessor proof leaves the Mac.
[[ $# == 4 && "$4" == /* && ! -e "$4" && ! -L "$4" ]] || fail
readonly output=$4
# shellcheck source=scripts/agent-mail-custody-common.shlib
source "$(dirname "${BASH_SOURCE[0]}")/agent-mail-custody-common.shlib"
agent_custody_start "$1" "$2" "$3"
readonly recipient_file="$input/agent-rotation-recipient"
agent_custody_read_approval "$input/agent-rotation-promotion.json"
agent_custody_private_file "$recipient_file" 1959 || fail
recipient=$(cat "$recipient_file") || fail
[[ ${#recipient} == 1959 && "$recipient" =~ ^age1pq1[02-9ac-hj-np-z]+$ ]] || fail
sha=$(sha256sum -- "$recipient_file") || fail
rotation=$(jq -er '.rotation' "$work/approval.json" 2>/dev/null) || fail
version=$(jq -er '.currentVersion' "$work/approval.json" 2>/dev/null) || fail
jq -e --arg sha "${sha%% *}" '.recipientSha256 == $sha' "$work/approval.json" >/dev/null 2>&1 || fail

stage=authentication
agent_custody_login email-agent-rotation-handoff-read

stage=current-version
agent_custody_request GET secret/metadata/infrastructure/email/agent-rotation/current || fail
case "$status" in
  404) [[ "$version" == 0 ]] || fail ;;
  200)
    jq -es --arg version "$version" '
      select(length == 1) | first | .data |
      .current_version == ($version | tonumber) and .current_version > 0
      and (.versions[$version] | .destroyed == false and .deletion_time == "")
    ' "$work/response.json" >/dev/null 2>&1 || fail
    ;;
  *) fail ;;
esac

stage=pending
agent_custody_request GET "secret/data/infrastructure/email/agent-rotation/pending/$rotation" || fail
[[ "$status" == 200 ]] || fail
agent_custody_read_pending

stage=seal
jq -ce '. + {format:"agent-mail-handoff-v1"}' "$work/verified-pending.json" 2>/dev/null |
  age --encrypt --recipient "$recipient" --output "$work/handoff.age" 2>/dev/null || fail
[[ -s "$work/handoff.age" && $(stat -c '%s' "$work/handoff.age" 2>/dev/null) -le 32768 ]] || fail
(
  set -C
  cat "$work/handoff.age" >"$output"
) 2>/dev/null || fail
printf '%s\n' 'AGENT_MAIL_HANDOFF=SEALED'
