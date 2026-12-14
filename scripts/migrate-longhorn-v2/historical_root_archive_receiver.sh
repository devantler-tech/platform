#!/usr/bin/env bash
# shellcheck disable=SC2016 # awk expressions are single-quoted.
set -euo pipefail
export LC_ALL=C
umask 077
exec 3>&2 2>/dev/null

fail() {
  printf 'HISTORICAL_ROOT_STREAM=HELD gate=%s\n' "$1" >&3
  exit 1
}

archive=/archive
final=$archive/historical-point
stage=$archive/.historical-point-staged
bytes=2147483648
[[ $# == 3 && "$2" =~ ^[a-f0-9]{64}$ && "$3" =~ ^[a-f0-9]{64}$ ]] || fail input
mode=$1
binding=$2
expected=$3

exact_mount() {
  awk -v where="$archive" -v access="$1" '
    $5==where {matches++; if (index("," $6 ",", "," access ",") > 0) good++}
    index($5, where "/")==1 { nested++ }
    END {exit !(matches==1 && good==1 && nested==0)}
  ' /proc/self/mountinfo
}

manifest() {
  printf 'format=longhorn-v1-root-v1\nbinding_sha256=%s\nimage_sha256=%s\nlogical_bytes=%s\n' "$binding" "$expected" "$bytes"
}

verify_archive() {
  local entries digest image=$1/point.img receipt=$1/manifest
  [[ -d "$1" && ! -L "$1" && -f "$image" && ! -L "$image" && -f "$receipt" && ! -L "$receipt" ]] || return 1
  entries=$(find "$1" -mindepth 1 -maxdepth 1 -printf x) || return 1
  [[ "$entries" == xx && "$(stat -c '%d:%h:%s' -- "$image")" == "$target_device:1:$bytes" ]] || return 1
  [[ "$(stat -c '%d:%h' -- "$receipt")" == "$target_device:1" && "$(stat -c %s -- "$receipt")" -le 256 ]] || return 1
  cmp -s "$receipt" <(manifest) || return 1
  digest=$(sha256sum < "$image") && [[ "$digest" == "$expected  -" ]]
}

[[ -d "$archive" && ! -L "$archive" ]] || fail archive-mount
access=rw
if [[ "$mode" == verify ]]; then access=ro; fi
exact_mount "$access" || fail archive-mount
target_identity=$(stat -c '%d:%i' -- "$archive") || fail archive-stat
target_device=$(stat -c '%d' -- "$archive") || fail archive-stat
unexpected=$(find "$archive" -mindepth 1 -maxdepth 1 ! -name lost+found ! -name historical-point \
  ! -name .historical-point-staged -print -quit) || fail archive-layout
[[ -z "$unexpected" ]] || fail archive-layout

case "$mode" in
  stage)
    [[ ! -e "$final" && ! -L "$final" && ! -e "$stage" && ! -L "$stage" ]] || fail existing-archive
    pending=$(mktemp -d "$archive/.point-transfer.XXXXXXXX") || fail staging
    cleanup() { [[ ! -d "$pending" ]] || rm -rf -- "$pending"; }
    trap cleanup EXIT
    dd iflag=count_bytes,fullblock bs=1048576 count=$((bytes+1)) conv=sparse of="$pending/point.img" status=none || fail input-read
    [[ "$(stat -c %s -- "$pending/point.img")" == "$bytes" ]] || fail stream-length
    manifest > "$pending/manifest" || fail manifest
    verify_archive "$pending" || fail stream-digest
    [[ "$(stat -c '%d:%i' -- "$archive")" == "$target_identity" ]] || fail changed-archive
    sync -f "$pending" || fail flush-stage
    mv -nT -- "$pending" "$stage" || fail stage-rename
    [[ ! -e "$pending" && ! -L "$pending" ]] || fail competing-stage
    sync -f "$archive" || fail flush-archive
    verify_archive "$stage" || fail readback
    printf 'HISTORICAL_ROOT_STREAM=STAGED bytes=%s binding_sha256=%s image_sha256=%s\n' "$bytes" "$binding" "$expected"
    ;;
  publish)
    if [[ -e "$final" || -L "$final" ]]; then
      [[ ! -e "$stage" && ! -L "$stage" ]] || fail existing-archive
      verify_archive "$final" || fail existing-archive
    else
      verify_archive "$stage" || fail unverified-stage
      [[ "$(stat -c '%d:%i' -- "$archive")" == "$target_identity" ]] || fail changed-archive
      mv -nT -- "$stage" "$final" || fail publish
      [[ ! -e "$stage" && ! -L "$stage" ]] || fail competing-archive
      sync -f "$archive" || fail flush-archive
      verify_archive "$final" || fail published-archive
    fi
    printf 'HISTORICAL_ROOT_STREAM=PUBLISHED bytes=%s binding_sha256=%s image_sha256=%s\n' "$bytes" "$binding" "$expected"
    ;;
  verify)
    [[ ! -e "$stage" && ! -L "$stage" ]] || fail unpublished-stage
    verify_archive "$final" || fail reopened-archive
    [[ "$(stat -c '%d:%i' -- "$archive")" == "$target_identity" ]] || fail changed-archive
    printf 'HISTORICAL_ROOT_STREAM=REOPENED bytes=%s binding_sha256=%s image_sha256=%s\n' "$bytes" "$binding" "$expected"
    ;;
  *) fail input ;;
esac
