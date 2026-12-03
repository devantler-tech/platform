#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
umask 077

# Copy diagnostics never print PostgreSQL filenames or contents.
exec 3>&2 2>/dev/null
fail() {
  printf 'RELEASED_V1_ARCHIVE_COPY=UNVERIFIED %s\n' "$1" >&3
  exit 1
}

owns_mount() {
  local path=$1 mode=$2
  [[ -d "$path" && ! -L "$path" ]] || return 1
  awk -v path="$path" -v mode="$mode" '
    $5 == path {
      mounts++
      if (("," $6 ",") ~ ("," mode ",")) qualified++
    }
    index($5, path "/") == 1 { nested++ }
    END { exit !(mounts == 1 && qualified == 1 && nested == 0) }
  ' /proc/self/mountinfo
}

archive() {
  local root=$1
  shift
  tar --create --file=- --directory="$root" --one-file-system --sort=name \
    --format=posix --pax-option='exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime' \
    --numeric-owner --acls --xattrs "$@" pgdata
}

[[ "$(id -u)" == 26 && "$(id -g)" == 26 ]] || fail owner
owns_mount /source ro || fail mounts
owns_mount /destination rw || fail mounts
source_mount=$(stat -c '%d:%i' /source) || fail mounts
destination_mount=$(stat -c '%d:%i' /destination) || fail mounts
[[ "$source_mount" != "$destination_mount" ]] || fail mounts
[[ -s /source/pgdata/PG_VERSION && -s /source/pgdata/global/pg_control ]] || fail postgres-layout
unexpected=$(find /source -xdev -mindepth 1 -maxdepth 1 ! -name pgdata ! -name lost+found -printf x -quit) || fail source
[[ -z "$unexpected" ]] || fail postgres-layout
unexpected=$(find /source/pgdata -xdev \( ! -type f ! -type d -o ! -uid 26 -o ! -gid 26 -o \( -type f -links +1 \) \) -printf x -quit) || fail source
[[ -z "$unexpected" ]] || fail source
stage=/destination/.archive-copy
if [[ -e "$stage" || -L "$stage" ]]; then
  [[ -d "$stage" && ! -L "$stage" ]] || fail stage
  # The destination fsGroup can leave setgid on its root and new subdirectories.
  case "$(stat -c '%u:%g:%a' "$stage")" in
    26:26:700 | 26:26:2700) ;;
    *) fail stage ;;
  esac
  rm -rf --one-file-system -- "$stage" || fail stage
fi
before=$(archive /source | sha256sum) || fail source-read
if [[ -e /destination/pgdata || -L /destination/pgdata ]]; then
  [[ -d /destination/pgdata && ! -L /destination/pgdata ]] || fail destination
  unexpected=$(find /destination -xdev -mindepth 1 -maxdepth 1 ! -name pgdata ! -name lost+found -printf x -quit) || fail destination
  [[ -z "$unexpected" ]] || fail destination
  after=$(archive /destination | sha256sum) || fail readback
  [[ "$before" == "$after" ]] || fail data-or-metadata-mismatch
  printf '%s\n' 'RELEASED_V1_ARCHIVE_COPY=VERIFIED'
  exit 0
fi
unexpected=$(find /destination -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit) || fail destination
[[ -z "$unexpected" ]] || fail destination

mkdir -m 700 -- "$stage" || fail stage
# Preserve the source directory modes during extraction on a setgid volume.
chmod g-s -- "$stage" || fail stage
[[ "$(stat -c '%u:%g:%a' "$stage")" == 26:26:700 ]] || fail stage
archive /source --sparse | tar --extract --file=- --directory="$stage" \
  --acls --xattrs --same-permissions --no-same-owner || fail transfer
after=$(archive "$stage" | sha256sum) || fail readback
[[ "$before" == "$after" ]] || fail data-or-metadata-mismatch
sync -f -- "$stage" || fail flush
mv -nT -- "$stage/pgdata" /destination/pgdata || fail publish
rmdir -- "$stage" || fail stage
sync -f -- /destination || fail flush
after=$(archive /destination | sha256sum) || fail readback
[[ "$before" == "$after" ]] || fail data-or-metadata-mismatch
printf '%s\n' 'RELEASED_V1_ARCHIVE_COPY=VERIFIED'
