#!/bin/bash
set -euo pipefail
export LC_ALL=C
umask 077

copy_phase='gate-projection'
report_copy_failure() {
  if (($1 != 0)); then
    printf '%s\n' "FLEETDM_MYSQL_OFFLINE_COPY=FAILED phase=$copy_phase" >&2
  fi
}
trap 'report_copy_failure "$?"' EXIT
printf '%s\n' 'FLEETDM_MYSQL_OFFLINE_COPY=WAITING_FOR_ISOLATION'
for ((n = 0; n < 420; n++)); do
  if [[ $(</gate/state) == "$1" ]]; then break; fi
  sleep 1
done
[[ $(</gate/state) == "$1" ]]

original=/original
destination=/destination
staging="$destination/.fleet-mysql-copy"
size_limit=21474836480
headroom=67108864

copy_phase='mounts'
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

copy_phase='source-layout'
fleet_copy_source_layout "$original"
copy_phase='destination-empty'
foreign=$(find "$destination" -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)
test -z "$foreign"
copy_phase='source-ownership'
issue=$(fleet_copy_source_ownership_issue "$original")
test -z "$issue"

copy_phase='capacity'
need=$(du --apparent-size --one-file-system --summarize --block-size=1 --exclude=lost+found -- "$original" | cut -f1)
free=$(df -PB1 -- "$destination" | awk 'NR==2 {print $4}')
[[ "$need" =~ ^[0-9]+$ && "$free" =~ ^[0-9]+$ && "$need" -gt 0 &&
  "$need" -le "$size_limit" && "$free" -le "$size_limit" && "$free" -ge "$((need + headroom))" ]]

archive() {
  local root=$1
  # The source gate verified the image-generated socket alias if present.
  find "$root" -xdev -mindepth 1 -maxdepth 1 ! -name lost+found ! -path "$root/mysql.sock" -printf '%P\0' |
    sort -z |
    tar --directory="$root" --null --files-from=- --create --file=- --sort=name --format=posix \
      --pax-option='exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime' --numeric-owner --one-file-system
}
digest() {
  archive "$1" | sha256sum | cut -d ' ' -f1
}

copy_phase='source-checksum'
before=$(digest "$original")
copy_phase='staging-copy'
mkdir -m 700 -- "$staging"
archive "$original" |
  tar --directory="$staging" --extract --file=- --same-permissions --no-same-owner
copy_phase='staging-checksum'
[[ "$before" =~ ^[0-9a-f]{64}$ && "$(digest "$staging")" == "$before" ]]
copy_phase='destination-publish'
sync -f -- "$staging"
find "$staging" -xdev -mindepth 1 -maxdepth 1 -exec mv -t "$destination" -- {} +
rmdir -- "$staging"
sync -f -- "$destination"
copy_phase='final-checksum'
[[ "$(digest "$destination")" == "$before" && "$(digest "$original")" == "$before" ]]
printf '%s\n' 'FLEETDM_MYSQL_OFFLINE_COPY=VERIFIED contents=IDENTICAL'
