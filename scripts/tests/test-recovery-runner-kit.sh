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
from_kit() { bash "$tool" "$1" "$2" "$3" "$temp/signer.pem" "$4" "$5"; }
refuses() {
  local reason=$1
  shift
  if from_kit "$@" >"$temp/stdout" 2>"$temp/verdict"; then exit 1; fi
  [[ ! -s "$temp/stdout" ]] && grep -Fxq "RECOVERY_RUNNER_KIT=REFUSED stage=$reason" "$temp/verdict"
}
refuses signature stage "$archive" "$temp/kit.sig" "$(printf '%064d' 0)" "$temp/rejected"
cp -- "$archive" "$temp/altered.tar"
printf 'changed bytes' >>"$temp/altered.tar"
refuses signature stage "$temp/altered.tar" "$temp/kit.sig" "$fingerprint" "$temp/rejected"
refuses signature host-files "$temp/altered.tar" "$temp/kit.sig" "$fingerprint" "$temp/rejected"
cp -- "$archive" "$temp/altered.tar"
printf 'synthetic extra member\n' >"$temp/extra"
tar -rf "$temp/altered.tar" -C "$temp" extra
sign "$temp/altered.tar" "$temp/altered.sig"
refuses archive_layout stage "$temp/altered.tar" "$temp/altered.sig" "$fingerprint" "$temp/rejected"
refuses archive_layout host-files "$temp/altered.tar" "$temp/altered.sig" "$fingerprint" "$temp/rejected"
[[ ! -e "$temp/rejected" ]]

sha=$(sha256sum <"$archive")
expected="RECOVERY_RUNNER_KIT=STAGED sha256=${sha%% *}"
[[ $(from_kit stage "$archive" "$temp/kit.sig" "$fingerprint" "$destination") == "$expected" ]]
[[ $(from_kit stage "$archive" "$temp/kit.sig" "$fingerprint" "$destination") == "$expected" ]]
cmp -s -- "$root/scripts/recovery-request.sh" "$destination/scripts/recovery-request.sh"
cmp -s -- "$root/scripts/run-openbao-backup-sandbox.sh" "$destination/scripts/run-openbao-backup-sandbox.sh"
[[ -f "$destination/scripts/recovery-archive-aws.shlib" && -f "$destination/scripts/recovery-source.jq" &&
  -f "$destination/docs/dr/examples/independent-recovery/platform-recovery@.service" ]]

seed_verifier="$destination/scripts/verify-recovery-seed-disk.sh"
seed="$temp/seed.raw"
printf 'synthetic boot image\n' >"$seed"
raw_bytes=$(stat -c '%s' -- "$seed")
raw_hash=$(sha256sum <"$seed")
raw_hash=${raw_hash%% *}
truncate -s "$((raw_bytes + 4096))" "$seed"
seed_verdict="HETZNER_SEED_BYTES=VERIFIED source=disk_image raw_sha256=$raw_hash raw_bytes=$raw_bytes zero_tail_bytes=4096"
[[ $(bash "$seed_verifier" "$seed" "$raw_bytes" "$raw_hash") == "$seed_verdict" ]]
seed_refuses() {
  local stage=$1 verdict
  if verdict=$(bash "$seed_verifier" "$seed" "$raw_bytes" "$raw_hash"); then exit 1; fi
  [[ "$verdict" == "HETZNER_SEED_BYTES=REFUSED stage=$stage" ]]
}
printf x | dd of="$seed" bs=1 seek="$raw_bytes" conv=notrunc status=none
seed_refuses trailing_bytes
printf x | dd of="$seed" bs=1 seek=0 conv=notrunc status=none
seed_refuses image_digest
truncate -s "$((raw_bytes - 1))" "$seed"
seed_refuses readback_source

[[ $(from_kit stage "$archive" "$temp/kit.sig" "$fingerprint" "$temp/changed") == "$expected" ]]
printf 'synthetic local edit\n' >>"$temp/changed/scripts/recovery-request.sh"
refuses destination stage "$archive" "$temp/kit.sig" "$fingerprint" "$temp/changed"
grep -Fxq 'synthetic local edit' "$temp/changed/scripts/recovery-request.sh"

host="$temp/host"
expected="RECOVERY_RUNNER_KIT=HOST_FILES_READY sha256=${sha%% *}"
for path in "$host" "$temp/second-host" "$host"; do
  [[ $(from_kit host-files "$archive" "$temp/kit.sig" "$fingerprint" "$path") == "$expected" ]]
done
diff -qr --no-dereference -- "$host" "$temp/second-host"
diff -qr --no-dereference -- "$destination/scripts" "$host/opt/platform-recovery/scripts"
examples="$destination/docs/dr/examples/independent-recovery"
[[ -f "$examples/issue-trigger-certificate.sh" && -f "$examples/request-recovery.sh" &&
  -f "$examples/platform-recovery-issuer.service" && -f "$examples/platform-recovery-issuer.timer" &&
  ! -e "$host/etc/platform-recovery/issue-trigger-certificate.sh" &&
  ! -e "$host/opt/platform-recovery/scripts/issue-trigger-certificate.sh" ]]
ssh -G -F "$examples/agent-ssh.conf" platform-recovery >"$temp/client"
for option in 'hostname runner.invalid' 'hostkeyalias platform-recovery' \
  'userknownhostsfile /etc/platform-recovery-agent/known_hosts' 'identityfile /etc/platform-recovery-agent/trigger.pub' \
  'identityagent /run/platform-recovery-agent/identity.sock' \
  'batchmode yes' 'identitiesonly yes' 'forwardagent no' 'clearallforwardings yes'; do
  grep -Fxq "$option" "$temp/client"
done
grep -Eq '^stricthostkeychecking (true|yes)$' "$temp/client"
if grep -q '^controlpath ' "$temp/client"; then exit 1; fi
for file in agent-session.sh recovery-protocol.shlib agent-sshd.conf runner-imds.nft runner-session.sh; do
  cmp -s -- "$examples/$file" "$host/etc/platform-recovery/$file"
done
for unit in platform-recovery.socket platform-recovery@.service platform-recovery-freshness.{service,timer}; do
  cmp -s -- "$examples/$unit" "$host/etc/systemd/system/$unit"
done
[[ ! -e "$host/etc/platform-recovery/freshness.env" && ! -e "$host/etc/systemd/system/timers.target.wants" ]]
socket="$host/etc/systemd/system/platform-recovery.socket"
grep -Fxq 'After=systemd-sysusers.service nftables.service' "$socket"
grep -Fxq 'ExecStartPre=/usr/sbin/nft -f /etc/platform-recovery/runner-imds.nft' "$socket"
worker="$host/etc/systemd/system/platform-recovery@.service"
grep -Fxq 'RequiresMountsFor=/var/lib/platform-recovery' "$worker"
grep -Fxq 'AssertPathIsMountPoint=/var/lib/platform-recovery' "$worker"
grep -Fxq 'RuntimeDirectory=platform-recovery/work/request-%i' "$worker"
grep -Fxq 'RuntimeDirectoryMode=0700' "$worker"
grep -Fq ' RECOVERY_REQUEST_WORK=/run/platform-recovery/work/request-%i ' "$worker"
cmp -s -- "$examples/runner-sysusers.conf" "$host/etc/sysusers.d/platform-recovery.conf"
cmp -s -- "$examples/runner-tmpfiles.conf" "$host/etc/tmpfiles.d/platform-recovery.conf"
file_count=$(find "$destination/scripts" -type f | wc -l)
[[ $(find "$host" -type f | wc -l) -eq $((file_count + 11)) ]]
[[ -z $(find "$host" -type f ! -perm 0644 -print -quit) ]]
[[ -z $(find "$host" -type l -print -quit) ]]
printf 'synthetic local edit\n' >>"$host/etc/platform-recovery/agent-sshd.conf"
refuses destination host-files "$archive" "$temp/kit.sig" "$fingerprint" "$host"
grep -Fxq 'synthetic local edit' "$host/etc/platform-recovery/agent-sshd.conf"

printf '%s\n' 'The offline kit and runner host layout staged reproducibly, replayed safely and refused tampered files.'
