#!/usr/bin/env bash
# The caller's administrator owns the endpoint, TLS trust and SSH profile.
set +x
set -euo pipefail
umask 077

exec 2>/dev/null
# shellcheck source=/dev/null
source "${BASH_SOURCE[0]%/*}/recovery-protocol.shlib" || {
  printf '%s\n' '{"status":"refused","reason":"caller_configuration"}'
  exit 1
}

config=/etc/platform-recovery-agent
runtime=/run/platform-recovery-agent
[[ $# == 0 ]] || refuse caller_configuration
read_generation
[[ -d "$runtime" && ! -L "$runtime" && -O "$runtime" &&
  $(stat -c %a -- "$runtime") == 700 && $(stat -f -c %T -- "$runtime") == tmpfs ]] || refuse caller_configuration
[[ -f "$config/issuer-url" && $(stat -c %s -- "$config/issuer-url") -le 2048 ]] || refuse caller_configuration
mapfile -t urls <"$config/issuer-url"
[[ ${#urls[@]} == 1 && "${urls[0]}" =~ ^https://[a-zA-Z0-9.-]+(:[0-9]+)?/[a-zA-Z0-9._/-]+$ ]] || refuse caller_configuration

work=$(mktemp -d -- "$runtime/.request.XXXXXXXX") || refuse caller_configuration
trap 'rm -rf -- "$work"' EXIT
certificate="$work/trigger-cert.pub"
env -i /usr/bin/curl -q --proto '=https' --cacert "$config/issuer-ca.pem" --connect-timeout 4 \
  --max-time 8 --max-filesize 16384 --fail --silent --output "$certificate" "${urls[0]}" </dev/null ||
  refuse trigger_certificate_unavailable
if [[ ! -s "$certificate" || $(stat -c %s -- "$certificate") -gt 16384 ]] ||
  ! /usr/bin/ssh-keygen -L -f "$certificate" >/dev/null 2>&1; then
  refuse trigger_certificate_unavailable
fi

forward_request ssh env -i /usr/bin/ssh -F "$config/ssh_config" -o "CertificateFile=$certificate" platform-recovery
