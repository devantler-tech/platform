#!/bin/bash
set -euo pipefail
export LC_ALL=C
umask 077

original=/original
destination=/destination
staging="$destination/.fleet-mysql-copy"
size_limit=21474836480
headroom=67108864

test "$(id -u)" = 999
test "$(id -g)" = 999
test "$(stat -c '%d' "$original")" != "$(stat -c '%d' "$destination")"

mount_access() {
  awk -v target="$1" -v access="$2" '
    $5 == target {
      matches++
      flags = "," $6 ","
      if (index(flags, "," access ",") != 0) qualified++
    }
    END { exit !(matches == 1 && qualified == 1) }
  ' /proc/self/mountinfo
}
mount_access "$original" ro
mount_access "$destination" rw

test -f "$original/auto.cnf"
test -f "$original/ibdata1"
test -d "$original/mysql"
test -d "$original/fleet"
test -d "$original/#innodb_redo"
foreign=$(find "$destination" -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)
test -z "$foreign"
foreign=$(find "$original" -xdev -mindepth 1 \
  \( -path "$original/lost+found" -prune \) -o \
  \( ! -type f ! -type d -o ! -uid 999 -o ! -gid 999 -o -type f -links +1 \) -printf x -quit)
test -z "$foreign"

need=$(du --apparent-size --one-file-system --summarize --block-size=1 --exclude=lost+found -- "$original" | cut -f1)
free=$(df -PB1 -- "$destination" | awk 'NR==2 {print $4}')
[[ "$need" =~ ^[0-9]+$ && "$free" =~ ^[0-9]+$ && "$need" -gt 0 &&
   "$need" -le "$size_limit" && "$free" -le "$size_limit" && "$free" -ge "$((need + headroom))" ]]

archive() {
  local root=$1
  find "$root" -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf '%P\0' |
    sort -z |
    tar --directory="$root" --null --files-from=- --create --file=- --sort=name --format=posix \
      --pax-option='exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime' --numeric-owner --one-file-system
}
digest() {
  archive "$1" | sha256sum | cut -d ' ' -f1
}

mkdir -m 700 -- "$staging"
before=$(digest "$original")
archive "$original" |
  tar --directory="$staging" --extract --file=- --same-permissions --no-same-owner
[[ "$before" =~ ^[0-9a-f]{64}$ && "$(digest "$staging")" == "$before" ]]
sync -f -- "$staging"
find "$staging" -xdev -mindepth 1 -maxdepth 1 -exec mv -t "$destination" -- {} +
rmdir -- "$staging"
sync -f -- "$destination"
[[ "$(digest "$destination")" == "$before" && "$(digest "$original")" == "$before" ]]
printf '%s\n' 'FLEETDM_MYSQL_OFFLINE_COPY=VERIFIED contents=IDENTICAL'
