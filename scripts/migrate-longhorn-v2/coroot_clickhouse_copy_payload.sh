#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
umask 077

source=/source
target=/destination

# These are ClickHouse data directories. Neither file names nor contents are
# part of the production receipt, even when a command fails.
exec 3>&2
fail() {
  printf 'COROOT_CLICKHOUSE_COPY=UNVERIFIED check=%s\n' "$1" >&3
  exit 1
}
exec 2>/dev/null

has_mount() {
  local path=$1 access=$2
  [[ -d "$path" && ! -L "$path" ]] || return 1
  awk -v path="$path" -v access="$access" '
    $5 == path {
      matched++
      if (("," $6 ",") ~ ("," access ",")) allowed++
    }
    index($5, path "/") == 1 { nested++ }
    END { exit !(matched == 1 && allowed == 1 && nested == 0) }
  ' /proc/self/mountinfo
}

source_shape() {
  local invalid
  [[ -d "$source/metadata" && ! -L "$source/metadata" && -d "$source/store" && ! -L "$source/store" ]] || return 1
  invalid=$(find "$source" -xdev -mindepth 1 -path "$source/lost+found" -prune -o \
    \( \( ! -type f ! -type d ! -type l \) -o ! -uid 65534 -o ! -gid 65534 \) -print -quit) || return 1
  [[ -z "$invalid" ]]
}

links_stay_inside_source() {
  local link destination normalized resolved
  find "$source" -xdev -mindepth 1 -path "$source/lost+found" -prune -o -type l -print0 |
    while IFS= read -r -d '' link; do
      destination=$(readlink -- "$link") || exit 1
      case "$destination" in
        /var/lib/clickhouse/*) normalized=$(realpath -ms -- "$source/${destination#/var/lib/clickhouse/}") ;;
        /*) exit 1 ;;
        *) normalized=$(realpath -ms -- "$(dirname -- "$link")/$destination") ;;
      esac || exit 1
      [[ "$normalized" == "$source/"* ]] || exit 1
      resolved=$(realpath -e -- "$normalized") || exit 1
      [[ "$resolved" == "$source/"* && "$resolved" != "$source/lost+found"* ]] || exit 1
    done
}

archive() (
  local path=$1
  shift
  cd "$path" || return 1
  find . -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -print0 | sort -z |
    tar --create --file=- --one-file-system --sort=name --format=posix \
      --pax-option='exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime' \
      --numeric-owner --acls --xattrs --xattrs-exclude='security.selinux' "$@" --null --files-from=-
)

[[ "$(id -u)" == 65534 && "$(id -g)" == 65534 ]] || fail identity
has_mount "$source" ro || fail mounts
has_mount "$target" rw || fail mounts
source_root=$(stat -c '%d:%i' "$source") || fail roots
target_root=$(stat -c '%d:%i' "$target") || fail roots
[[ "$source_root" != "$target_root" ]] || fail roots
source_shape || fail entries
links_stay_inside_source || fail entries
target_first=$(find "$target" -mindepth 1 -maxdepth 1 ! -name lost+found -print -quit) || fail destination
[[ -z "$target_first" ]] || fail destination

before=$(archive "$source" | sha256sum) || fail source-read
archive "$source" --sparse | tar --extract --file=- --directory="$target" \
  --acls --xattrs --same-permissions --no-same-owner || fail copy
sync -f "$target" || fail sync
after=$(archive "$target" | sha256sum) || fail destination-read
[[ "$before" == "$after" ]] || fail digest
printf '%s\n' 'COROOT_CLICKHOUSE_COPY=VERIFIED'
