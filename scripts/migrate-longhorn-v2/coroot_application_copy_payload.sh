#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
umask 077

source=/original
destination=/destination
coroot_uid=65534
max_bytes=$((10 * 1024 * 1024 * 1024))
margin=$((64 * 1024 * 1024))

exec 3>&2
fail() {
  printf 'COROOT_APPLICATION_OFFLINE_COPY=UNVERIFIED %s\n' "$1" >&3
  exit 1
}

# Each claim is a separate mount. Reject nested mounts and inherited access.
owns_mount() {
  local root=$1 access=$2
  [[ -d "$root" && ! -L "$root" ]] || return 1
  awk -v root="$root" -v access="$access" '
    $5 == root {
      matching++
      if (("," $6 ",") ~ ("," access ",")) qualified++
    }
    index($5, root "/") == 1 { nested++ }
    END { exit !(matching == 1 && qualified == 1 && nested == 0) }
  ' /proc/self/mountinfo
}

archive() (
  local root=$1
  shift
  cd "$root" || return 1
  find . -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -print0 |
    sort -z |
    tar --create --file=- --one-file-system --sort=name --null --files-from=- \
      --format=posix --pax-option='exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime' \
      --numeric-owner --acls --xattrs --xattrs-exclude='security.selinux' "$@"
)

copy_payload() {
  local source_device destination_device source_shape source_entry destination_entry source_bytes free_bytes before after
  [[ "$(id -u)" == "$coroot_uid" && "$(id -g)" == "$coroot_uid" ]] || fail identity
  owns_mount "$source" ro || fail source-mount
  owns_mount "$destination" rw || fail destination-mount
  source_device=$(stat -c %d -- "$source") || fail source-device
  destination_device=$(stat -c %d -- "$destination") || fail destination-device
  [[ "$source_device" =~ ^[0-9]+$ && "$destination_device" =~ ^[0-9]+$ && "$source_device" != "$destination_device" ]] || fail shared-filesystem
  source_shape=$(find "$source" -xdev -mindepth 1 \
    \( -path "$source/lost+found" -prune \) -o \
    \( \( ! -type f ! -type d ! -type l \) -o ! -uid "$coroot_uid" -o ! -gid "$coroot_uid" \) -printf x -quit) || fail source-read
  [[ -z "$source_shape" ]] || fail source-shape
  source_entry=$(find "$source" -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit) || fail source-read
  [[ "$source_entry" == x ]] || fail empty-source
  destination_entry=$(find "$destination" -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit) || fail destination-read
  [[ -z "$destination_entry" ]] || fail destination-not-empty
  source_bytes=$(du -sx --apparent-size --exclude="$source/lost+found" --block-size=1 -- "$source" | cut -f1) || fail source-size
  free_bytes=$(df -PB1 -- "$destination" | awk 'NR==2 {print $4}') || fail destination-size
  [[ "$source_bytes" =~ ^[0-9]{1,11}$ && "$free_bytes" =~ ^[0-9]{1,11}$ ]] || fail size-format
  (( source_bytes > 0 && source_bytes < max_bytes && free_bytes <= max_bytes && free_bytes >= source_bytes + margin )) || fail headroom
  before=$(archive "$source" | sha256sum) || fail source-digest
  archive "$source" --sparse | tar --extract --file=- --directory="$destination" \
    --acls --xattrs --same-permissions --no-same-owner || fail copy
  sync -f -- "$destination" || fail flush
  after=$(archive "$destination" | sha256sum) || fail destination-digest
  [[ "$before" == "$after" ]] || fail mismatch
}

# File names and digests stay inside the pod.
copy_payload >/dev/null 2>&1
printf '%s\n' 'COROOT_APPLICATION_OFFLINE_COPY=VERIFIED'
