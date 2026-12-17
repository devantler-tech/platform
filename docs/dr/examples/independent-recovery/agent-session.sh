#!/usr/bin/env bash
# Relay one digest to the local recovery worker from the fixed OpenSSH command.
set +x
set -euo pipefail
umask 077
export LC_ALL=C
exec 2>/dev/null

socket=/run/platform-recovery-agent/request.sock

refuse() {
  printf '{"status":"refused","reason":"%s"}\n' "$1"
  exit 1
}
request='' read_status=0
IFS= read -r -d '' -n 66 -t 5 request || read_status=$?
pattern=$'^[a-f0-9]{64}\n$'
[[ "$read_status" == 1 && "$request" =~ $pattern ]] || refuse invalid_request
[[ -S "$socket" && ! -L "$socket" ]] || refuse runner_unavailable
generation=${request%$'\n'}
result=$(printf '%s' "$request" | /usr/bin/nc -N -U "$socket") || refuse runner_unavailable

# The socket gives us a receipt without a process exit code. Admit a single
# safe response and preserve success and refusal semantics at the SSH boundary.
refusal='^\{"status":"refused","reason":"[a-z_]{1,64}"\}$'
if [[ "$result" =~ $refusal ]]; then
  printf '%s\n' "$result"
  exit 1
fi
flux_review='^\{"status":"operator_review_required","generation_sha256":"'"$generation"'","reason":"(flux_operator_rollout|flux_controller_readiness)"\}$'
if [[ "$result" =~ $flux_review ]]; then
  printf '%s\n' "$result"
  exit 1
fi
receipt='^\{"status":"([a-z_]{1,64})","generation_sha256":"'"$generation"'"\}$'
[[ "$result" =~ $receipt ]] || refuse runner_receipt_unavailable
case "${BASH_REMATCH[1]}" in
  bootstrap_verified | target_staged | images_staged | restored_held | private_workloads_ready | private_workloads_stopped)
    printf '%s\n' "$result"
    ;;
  in_progress | operator_review_required)
    printf '%s\n' "$result"
    exit 1
    ;;
  *) refuse runner_receipt_unavailable ;;
esac
