#!/usr/bin/env bash
# Copies one volume onto an empty new one and proves that both hold the same.
# Usage: copy.sh <source> <target> <user and group id> <mountinfo>
set -euo pipefail
export LC_ALL=C
umask 077

readonly source=$1 target=$2 id=$3 mounts=$4

# File names and contents are private, so the log names only the check that failed.
exec 3>&2 2>/dev/null
fail() {
  printf 'COROOT_VOLUME_COPY=FAILED check=%s\n' "$1" >&3
  exit 1
}

mounted() {
  awk -v path="$1" -v mode="$2" '
    $5 == path { found++; if (index("," $6 ",", "," mode ",")) right++ }
    index($5, path "/") == 1 { inside++ }
    END { exit !(found == 1 && right == 1 && !inside) }
  ' "$mounts"
}

# One stream with every name, content, size, owner, mode, time and link. The same files give the
# same stream, so its checksum compares two volumes completely.
archive() (
  cd "$1"
  find . -xdev -mindepth 1 -maxdepth 1 ! -path ./lost+found -print0 | sort -z |
    tar --create --file=- --one-file-system --sort=name --format=posix --numeric-owner \
      --pax-option='exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime' \
      --acls --xattrs --xattrs-exclude=security.selinux --null --files-from=-
)

if [[ "$(id -u)" != "$id" || "$(id -g)" != "$id" ]]; then fail identity; fi
mounted "$source" ro || fail source-is-read-only
mounted "$target" rw || fail target-is-mounted

# lost+found belongs to the file system. Anything in it was rescued by a repair, so it counts.
rescued=$(find "$source" -xdev -mindepth 2 -path "$source/lost+found/*" -print -quit) || fail source-readable
[[ -z "$rescued" ]] || fail source-was-repaired
other=$(find "$source" -xdev -mindepth 1 -path "$source/lost+found" -prune -o \
  \( \( ! -type f ! -type d ! -type l \) -o ! -uid "$id" -o ! -gid "$id" \) -print -quit) || fail source-readable
[[ -z "$other" ]] || fail source-has-only-own-files
first=$(find "$source" -xdev -mindepth 1 -maxdepth 1 ! -path "$source/lost+found" -print -quit) || fail source-readable
[[ -n "$first" ]] || fail source-has-files

# An earlier run may have stopped in the middle of a copy.
find "$target" -xdev -mindepth 1 -path "$target/lost+found" -prune -o -print0 | sort -zr |
  while IFS= read -r -d '' entry; do
    if [[ -d "$entry" && ! -L "$entry" ]]; then rmdir -- "$entry"; else rm -f -- "$entry"; fi || exit 1
  done || fail target-is-empty

needed=$(du -sx --apparent-size --block-size=1 -- "$source" | cut -f1) || fail room
free=$(df -PB1 -- "$target" | awk 'NR == 2 { print $4 }') || fail room
((free > needed)) || fail room

before=$({
  archive "$source" | tee /dev/fd/4 |
    tar --extract --file=- --directory="$target" --acls --xattrs --same-permissions --no-same-owner >/dev/null
} 4> >(sha256sum)) || fail copy
sync -f -- "$target" || fail sync
after=$(archive "$target" | sha256sum) || fail target-readable
[[ "$before" == "$after" && "${before%% *}" =~ ^[a-f0-9]{64}$ ]] || fail same-content
printf 'COROOT_VOLUME_COPY=VERIFIED\n' >&3
