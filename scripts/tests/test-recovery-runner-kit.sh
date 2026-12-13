#!/usr/bin/env bash
# Build and authenticate the same offline runner kit the operator stages.
set -euo pipefail
umask 077
[[ $# -le 1 ]] || exit 2
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
tool="$root/scripts/recovery-runner-kit.sh"
temp=$(mktemp -d)
trap 'rm -rf -- "$temp"' EXIT
trap 'printf "Recovery runner kit fixture failed at line %s\n" "$LINENO" >&2' ERR
destination=${1:-$temp/staged}
revision=$(git -C "$root" rev-parse HEAD)
archive="$temp/kit.tar"
build=$(bash "$tool" build "$revision" "$archive")
[[ $(bash "$tool" build "$revision" "$archive") == "$build" ]]
[[ $(bash "$tool" build "$revision" "$temp/second.tar") == "$build" ]]
cmp -s -- "$archive" "$temp/second.tar"

openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$temp/fixture-signer" 2>/dev/null
openssl pkey -in "$temp/fixture-signer" -pubout >"$temp/signer.pem"
fingerprint=$(sha256sum <"$temp/signer.pem")
fingerprint=${fingerprint%% *}
sign() {
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_mgf1_md:sha256 -sigopt rsa_pss_saltlen:32 \
    -sign "$temp/fixture-signer" -out "$2" "$1"
}
sign "$archive" "$temp/kit.sig"
stage() { bash "$tool" stage "$1" "$2" "$temp/signer.pem" "$3" "$4"; }
refuses() {
  local reason=$1
  shift
  if stage "$@" >"$temp/stdout" 2>"$temp/verdict"; then exit 1; fi
  [[ ! -s "$temp/stdout" ]] && grep -Fxq "RECOVERY_RUNNER_KIT=REFUSED stage=$reason" "$temp/verdict"
}
refuses signature "$archive" "$temp/kit.sig" "$(printf '%064d' 0)" "$temp/rejected"
cp -- "$archive" "$temp/altered.tar"
printf 'changed bytes' >>"$temp/altered.tar"
refuses signature "$temp/altered.tar" "$temp/kit.sig" "$fingerprint" "$temp/rejected"
cp -- "$archive" "$temp/altered.tar"
printf 'synthetic extra member\n' >"$temp/extra"
tar -rf "$temp/altered.tar" -C "$temp" extra
sign "$temp/altered.tar" "$temp/altered.sig"
refuses archive_layout "$temp/altered.tar" "$temp/altered.sig" "$fingerprint" "$temp/rejected"
[[ ! -e "$temp/rejected" ]]

sha=$(sha256sum <"$archive")
expected="RECOVERY_RUNNER_KIT=STAGED sha256=${sha%% *}"
[[ $(stage "$archive" "$temp/kit.sig" "$fingerprint" "$destination") == "$expected" ]]
[[ $(stage "$archive" "$temp/kit.sig" "$fingerprint" "$destination") == "$expected" ]]
cmp -s -- "$root/scripts/recovery-request.sh" "$destination/scripts/recovery-request.sh"
[[ -f "$destination/scripts/recovery-archive-aws.sh" && -f "$destination/scripts/recovery-source.jq" &&
  -f "$destination/docs/dr/examples/independent-recovery/platform-recovery@.service" ]]
[[ $(stage "$archive" "$temp/kit.sig" "$fingerprint" "$temp/changed") == "$expected" ]]
printf 'synthetic local edit\n' >>"$temp/changed/scripts/recovery-request.sh"
refuses destination "$archive" "$temp/kit.sig" "$fingerprint" "$temp/changed"
grep -Fxq 'synthetic local edit' "$temp/changed/scripts/recovery-request.sh"

printf '%s\n' 'The offline runner kit staged reproducibly, replayed safely and refused tampered files.'
