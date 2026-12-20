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
pending=$archive/.historical-point-pending
bytes=2147483648
[[ $# -ge 3 && "$2" =~ ^[a-f0-9]{64}$ && "$3" =~ ^[a-f0-9]{64}$ ]] || fail input
mode=$1
binding=$2
expected=$3
restore_uid=
if [[ "$mode" == verify-restored ]]; then
  [[ $# == 4 && "$4" =~ ^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$ ]] || fail input
  restore_uid=$4
else
  [[ $# == 3 ]] || fail input
fi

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
  digest=$(sha256sum <"$image") && [[ "$digest" == "$expected  -" ]]
}

[[ -d "$archive" && ! -L "$archive" ]] || fail archive-mount
access=rw
if [[ "$mode" == verify || "$mode" == verify-restored ]]; then access=ro; fi
exact_mount "$access" || fail archive-mount
target_identity=$(stat -c '%d:%i' -- "$archive") || fail archive-stat
target_device=$(stat -c '%d' -- "$archive") || fail archive-stat
exec 8<"$archive"
flock -n 8 || fail competing-operation
[[ "$(stat -Lc '%d:%i' -- /proc/self/fd/8)" == "$target_identity" ]] || fail changed-archive
layout=(! -name lost+found ! -name historical-point ! -name .historical-point-staged ! -name .historical-point-pending)
if [[ -n "$restore_uid" && ( -e "$archive/.velero" || -L "$archive/.velero" ) ]]; then
  # Velero's non-root helper may leave the mover's root-owned completion marker.
  markers=$archive/.velero
  marker=$markers/$restore_uid
  [[ -d "$markers" && ! -L "$markers" && "$(stat -c '%d' -- "$markers")" == "$target_device" &&
    -f "$marker" && ! -L "$marker" && "$(stat -c '%d:%h:%s' -- "$marker")" == "$target_device:1:0" ]] ||
    fail restore-marker
  extra=$(find "$markers" -mindepth 1 -maxdepth 1 ! -name "$restore_uid" -print -quit) || fail restore-marker
  [[ -z "$extra" ]] || fail restore-marker
  layout+=(! -name .velero)
fi
unexpected=$(find "$archive" -mindepth 1 -maxdepth 1 "${layout[@]}" -print -quit) || fail archive-layout
[[ -z "$unexpected" ]] || fail archive-layout

remove_pending() {
  local entry extra
  [[ ! -e "$pending" && ! -L "$pending" ]] && return 0
  [[ -d "$pending" && ! -L "$pending" &&
    "$(stat -c '%d:%u' -- "$pending")" == "$target_device:$(id -u)" ]] || return 1
  extra=$(find "$pending" -mindepth 1 -maxdepth 1 ! -name point.img ! -name manifest -print -quit) || return 1
  [[ -z "$extra" ]] || return 1
  for entry in "$pending/point.img" "$pending/manifest"; do
    [[ -e "$entry" || -L "$entry" ]] || continue
    [[ -f "$entry" && ! -L "$entry" &&
      "$(stat -c '%d:%u:%h' -- "$entry")" == "$target_device:$(id -u):1" ]] || return 1
  done
  rm -f -- "$pending/point.img" "$pending/manifest" && rmdir -- "$pending"
}

case "$mode" in
  stage)
    [[ ! -e "$final" && ! -L "$final" ]] || fail existing-archive
    if [[ -e "$stage" || -L "$stage" ]]; then
      [[ ! -e "$pending" && ! -L "$pending" ]] || fail competing-stage
      verify_archive "$stage" || fail unverified-stage
      cmp -s -- - "$stage/point.img" || fail stream-digest
    else
      remove_pending || fail conflicting-pending
      mkdir -- "$pending" || fail staging
      trap remove_pending EXIT
      dd iflag=count_bytes,fullblock bs=1048576 count=$((bytes + 1)) conv=sparse of="$pending/point.img" status=none || fail input-read
      [[ "$(stat -c %s -- "$pending/point.img")" == "$bytes" ]] || fail stream-length
      manifest >"$pending/manifest" || fail manifest
      verify_archive "$pending" || fail stream-digest
      [[ "$(stat -c '%d:%i' -- "$archive")" == "$target_identity" ]] || fail changed-archive
      sync -f "$pending" || fail flush-stage
      mv -nT -- "$pending" "$stage" || fail stage-rename
      [[ ! -e "$pending" && ! -L "$pending" ]] || fail competing-stage
    fi
    [[ "$(stat -c '%d:%i' -- "$archive")" == "$target_identity" ]] || fail changed-archive
    sync -f "$archive" || fail flush-archive
    verify_archive "$stage" || fail readback
    printf 'HISTORICAL_ROOT_STREAM=STAGED bytes=%s binding_sha256=%s image_sha256=%s\n' "$bytes" "$binding" "$expected"
    ;;
  publish)
    [[ ! -e "$pending" && ! -L "$pending" ]] || fail pending-stage
    if [[ -e "$final" || -L "$final" ]]; then
      [[ ! -e "$stage" && ! -L "$stage" ]] || fail existing-archive
    else
      verify_archive "$stage" || fail unverified-stage
      [[ "$(stat -c '%d:%i' -- "$archive")" == "$target_identity" ]] || fail changed-archive
      mv -nT -- "$stage" "$final" || fail publish
      [[ ! -e "$stage" && ! -L "$stage" ]] || fail competing-archive
    fi
    # A previous attempt can stop after the rename and before the flush.
    [[ "$(stat -c '%d:%i' -- "$archive")" == "$target_identity" ]] || fail changed-archive
    sync -f "$archive" || fail flush-archive
    verify_archive "$final" || fail published-archive
    printf 'HISTORICAL_ROOT_STREAM=PUBLISHED bytes=%s binding_sha256=%s image_sha256=%s\n' "$bytes" "$binding" "$expected"
    ;;
  verify|verify-restored)
    [[ ! -e "$pending" && ! -L "$pending" ]] || fail pending-stage
    [[ ! -e "$stage" && ! -L "$stage" ]] || fail unpublished-stage
    verify_archive "$final" || fail reopened-archive
    [[ "$(stat -c '%d:%i' -- "$archive")" == "$target_identity" ]] || fail changed-archive
    printf 'HISTORICAL_ROOT_STREAM=REOPENED bytes=%s binding_sha256=%s image_sha256=%s\n' "$bytes" "$binding" "$expected"
    ;;
  *) fail input ;;
esac
