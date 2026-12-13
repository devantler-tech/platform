#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
umask 077

# Record boundary names only. The mounted data may include application state.
exec 3>&2
fail() {
  printf 'COROOT_APPLICATION_OFFLINE_COPY=UNVERIFIED check=%s\n' "$1" >&3
  exit 1
}
exec 2>/dev/null

readonly source=/source
readonly destination=/destination
readonly capacity=10737418240
readonly margin=67108864

check_mount() {
  local path=$1 mode=$2
  [[ -d "$path" && ! -L "$path" ]] || return 1
  awk -v path="$path" -v mode="$mode" '
    $5 == path {
      exact++
      if (index("," $6 ",", "," mode ",")) expected++
    }
    index($5, path "/") == 1 { nested++ }
    END { exit !(exact == 1 && expected == 1 && nested == 0) }
  ' /proc/self/mountinfo
}

check_lost_found() {
  local entry="$1/lost+found" child
  [[ -e "$entry" || -L "$entry" ]] || return 0
  [[ -d "$entry" && ! -L "$entry" ]] || return 1
  child=$(find "$entry" -xdev -mindepth 1 -printf x -quit) || return 1
  [[ -z "$child" ]]
}

archive() (
  local directory=$1
  shift
  cd "$directory" || return 1
  find . -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -print0 | sort -z |
    tar --create --file=- --one-file-system --sort=name --format=posix --numeric-owner \
      --pax-option='exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime' --acls --xattrs \
      --xattrs-exclude=security.selinux "$@" --null --files-from=-
)

[[ "$(id -u)" == 65534 && "$(id -g)" == 65534 ]] || fail identity
if ! check_mount "$source" ro || ! check_mount "$destination" rw; then
  fail mounts
fi
source_root=$(stat -c '%d:%i' -- "$source") || fail roots
destination_root=$(stat -c '%d:%i' -- "$destination") || fail roots
[[ "$source_root" != "$destination_root" ]] || fail roots
if ! check_lost_found "$source" || ! check_lost_found "$destination"; then
  fail reserved-directory
fi

foreign=$(find "$source" -xdev -mindepth 1 -path "$source/lost+found" -prune -o \
  \( \( ! -type d ! -type f \) -o ! -uid 65534 -o ! -gid 65534 \) -printf x -quit) || fail source
[[ -z "$foreign" ]] || fail source
foreign=$(find "$destination" -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit) || fail destination
[[ -z "$foreign" ]] || fail destination
needed=$(du -sx --block-size=1 -- "$source" | cut -f1) || fail capacity
free=$(df -PB1 -- "$destination" | awk 'NR==2 {print $4}') || fail capacity
[[ "$needed" =~ ^[0-9]+$ && "$free" =~ ^[0-9]+$ && "$needed" -le "$capacity" && "$free" -le "$capacity" ]] || fail capacity
test "$free" -ge "$((needed + margin))" || fail capacity

before=$(archive "$source" | sha256sum) || fail source-read
archive "$source" --sparse | tar --extract --file=- --directory="$destination" \
  --acls --xattrs --same-permissions --no-same-owner || fail copy
sync -f -- "$destination" || fail sync
after=$(archive "$destination" | sha256sum) || fail destination-read
[[ "$before" == "$after" && "${before%% *}" =~ ^[a-f0-9]{64}$ ]] || fail digest
printf 'COROOT_APPLICATION_OFFLINE_COPY=VERIFIED checksum=%s\n' "${before%% *}" >/dev/termination-log || fail termination-receipt
