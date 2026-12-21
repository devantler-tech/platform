#!/usr/bin/env bash
# Read a raw image or an unmounted disk from the independently authenticated rescue host.
set +x
set -Eeuo pipefail
export PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C
exec 3>&1 2>/dev/null
stage=inputs
refuse() {
  printf 'HETZNER_SEED_BYTES=REFUSED stage=%s\n' "$stage" >&3
  exit 1
}
trap refuse ERR

[[ $# == 3 && $(uname -s) == Linux && "$1" == /* ]] || refuse
[[ "$2" =~ ^[1-9][0-9]{0,14}$ && "$3" =~ ^[0-9a-f]{64}$ ]] || refuse
source=$(readlink -e -- "$1")
raw_bytes=$2 raw_sha256=$3

stage=readback_source
if [[ -b "$source" ]]; then
  [[ "$source" == /dev/* && $(lsblk -dnro TYPE -- "$source") == disk ]] || refuse
  mounts=$(lsblk -nro MOUNTPOINTS -- "$source")
  [[ -z "${mounts//[[:space:]]/}" ]] || refuse
  bytes=$(blockdev --getsize64 "$source")
  kind=block_device
else
  [[ -f "$source" ]] || refuse
  bytes=$(stat -c '%s' -- "$source")
  kind=disk_image
fi
[[ "$bytes" =~ ^[1-9][0-9]{0,14}$ && "$bytes" -ge "$raw_bytes" ]] || refuse

stage=image_digest
readback=$(dd if="$source" bs=4M iflag=fullblock,count_bytes count="$raw_bytes" status=none | sha256sum)
[[ "${readback%% *}" == "$raw_sha256" ]] || refuse

stage=trailing_bytes
tail_bytes=$((bytes - raw_bytes))
if ((tail_bytes > 0)); then
  cmp -s --ignore-initial="$raw_bytes:0" --bytes="$tail_bytes" -- "$source" /dev/zero || refuse
fi

printf 'HETZNER_SEED_BYTES=VERIFIED source=%s raw_sha256=%s raw_bytes=%s zero_tail_bytes=%s\n' \
  "$kind" "$raw_sha256" "$raw_bytes" "$tail_bytes" >&3
