#!/usr/bin/env bash
# Run from independent issuer custody with the approved CA in SSH_AUTH_SOCK.
set +x
set -euo pipefail
umask 077
export LC_ALL=C

refuse() {
  printf 'RECOVERY_TRIGGER_CERT=REFUSED reason=%s\n' "$1" >&2
  exit 1
}

[[ $# == 4 || ( $# == 5 && "$5" == --publish-public ) ]] || refuse usage
issuer=$1 caller=$2 enrollment=$3 output=$4
directory_mode=700 certificate_mode=600
if (( $# == 5 )); then
  directory_mode=755 certificate_mode=644
fi
[[ -S "${SSH_AUTH_SOCK:-}" ]] || refuse signer
[[ "$output" == /* && "${output##*/}" != '' && ! -L "$output" ]] || refuse destination
directory=${output%/*}
[[ -d "$directory" && ! -L "$directory" && -O "$directory" &&
  $(stat -c %a -- "$directory") == "$directory_mode" && (! -e "$output" || -f "$output") ]] || refuse destination
[[ $(stat -f -c %T -- "$directory" 2>/dev/null) == tmpfs ]] || refuse destination

[[ -f "$enrollment" && ! -L "$enrollment" ]] || refuse enrollment
approved=$(jq -ers '
  def fingerprint: type == "string" and test("^SHA256:[A-Za-z0-9+/]{43}$");
  def ipv4:
    type == "string" and test("^(0|[1-9][0-9]{0,2})([.](0|[1-9][0-9]{0,2})){3}$")
    and (split(".") | all(tonumber <= 255));
  select(length == 1) | .[0] | select(type == "object")
  | select(keys == ["caller_fingerprint", "caller_ipv4", "issuer_fingerprint"])
  | select((.issuer_fingerprint | fingerprint) and (.caller_fingerprint | fingerprint) and (.caller_ipv4 | ipv4))
  | [.issuer_fingerprint, .caller_fingerprint, .caller_ipv4] | @tsv
' "$enrollment" 2>/dev/null) || refuse enrollment
IFS=$'\t' read -r approved_issuer approved_caller approved_ipv4 <<<"$approved"

staging=$(mktemp -d -- "$directory/.trigger-issue.XXXXXXXX") || refuse destination
trap 'rm -rf -- "$staging"' EXIT
pin_public_key() {
  local key=$1 digest=$2 copy=$3 kind blob fingerprint
  [[ -f "$key" && ! -L "$key" ]] || return 1
  read -r kind blob _ <"$key" || return 1
  [[ "$kind" =~ ^(ssh|ecdsa|sk)-[A-Za-z0-9@._+-]+$ && "$kind" != *-cert-* &&
    "$blob" =~ ^[A-Za-z0-9+/]+={0,2}$ ]] || return 1
  printf '%s %s\n' "$kind" "$blob" >"$copy"
  fingerprint=$(ssh-keygen -l -E sha256 -f "$copy" 2>/dev/null) || return 1
  [[ "$fingerprint" == *" $digest "* ]]
}
pin_public_key "$issuer" "$approved_issuer" "$staging/issuer.pub" || refuse issuer_key
pin_public_key "$caller" "$approved_caller" "$staging/caller.pub" || refuse caller_key

key_id=platform-recovery-trigger-$(date -u +%Y%m%dT%H%M%SZ)
ssh-keygen -q -U -s "$staging/issuer.pub" -I "$key_id" -n platform-recovery-trigger \
  -V '-30s:+5m' -O clear -O "source-address=$approved_ipv4/32" "$staging/caller.pub" \
  </dev/null >/dev/null 2>&1 || refuse signing
chmod "$certificate_mode" -- "$staging/caller-cert.pub" || refuse destination
mv -fT -- "$staging/caller-cert.pub" "$output" || refuse destination
printf 'RECOVERY_TRIGGER_CERT=ISSUED\n'
