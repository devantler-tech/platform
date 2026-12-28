#!/usr/bin/env bash
# Relay one digest to the local recovery worker from the fixed OpenSSH command.
set +x
set -euo pipefail
umask 077
exec 2>/dev/null
# shellcheck source=/dev/null
source "${BASH_SOURCE[0]%/*}/recovery-protocol.shlib" || {
  printf '%s\n' '{"status":"refused","reason":"runner_configuration"}'
  exit 1
}

socket=/run/platform-recovery-agent/request.sock
read_generation
[[ -S "$socket" && ! -L "$socket" ]] || refuse runner_unavailable
forward_request socket /usr/bin/nc -N -U "$socket"
