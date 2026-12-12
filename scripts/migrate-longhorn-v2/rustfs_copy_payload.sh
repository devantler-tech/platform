#!/bin/bash
set -euo pipefail
export LC_ALL=C
umask 077

retry=false
case "$#:${1:-}" in
  0:) ;;
  1:retry-staged-copy) retry=true ;;
  *) exit 1 ;;
esac

test "$(id -u)" = 10001
test "$(id -g)" = 10001
awk '
  $5 == "/source" {
    source++
    if (index("," $6 ",", ",ro,")) sourceReadOnly++
  }
  $5 == "/destination" {
    destination++
    if (index("," $6 ",", ",rw,")) destinationWritable++
  }
  $5 ~ "^/(source|destination)/" { nested++ }
  END { exit !(source == 1 && sourceReadOnly == 1 && destination == 1 && destinationWritable == 1 && !nested) }
' /proc/self/mountinfo
test -r /source
test -w /destination
metadata=/source/.rustfs.sys
[[ -d "$metadata" && ! -L "$metadata" && -r "$metadata" && -x "$metadata" ]]
if [[ -e "$metadata/unclean-shutdown" || -L "$metadata/unclean-shutdown" ]]; then
  printf '%s\n' 'RustFS source still has its unclean shutdown marker' >&2
  exit 1
fi

check_lost_found() {
  local path="$1/lost+found" entry
  if [[ -e "$path" || -L "$path" ]]; then
    [[ -d "$path" && ! -L "$path" ]]
    entry=$(find "$path" -mindepth 1 -maxdepth 1 -printf x -quit)
    test -z "$entry"
  fi
}

pack() (
  cd -- "$1"
  find . -mindepth 1 -maxdepth 1 ! -path ./lost+found -print0 |
    sort -z |
    tar --sort=name --numeric-owner --acls --xattrs --xattrs-exclude=security.selinux \
      --format=posix --pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime \
      --null --files-from=- -cpf -
)

check_lost_found /source
check_lost_found /destination
source_entry=$(find /source -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)
destination_entry=$(find /destination -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)
test -n "$source_entry"
if [[ -n "$destination_entry" && "$retry" == false ]]; then
  printf '%s\n' 'RustFS copy destination is not empty' >&2
  exit 1
fi
unexpected=$(cd /source && find . -mindepth 1 -path ./lost+found -prune -o \
  \( ! -uid 10001 -o ! -gid 10001 -o ! \( -type f -o -type d \) \) -printf x -quit)
if [[ -n "$unexpected" ]]; then
  printf '%s\n' 'RustFS source contains unexpected ownership or file type' >&2
  exit 1
fi
if [[ "$retry" == true && -n "$destination_entry" ]]; then
  # An interrupted extraction can leave the source's read-only directory modes.
  find /destination -xdev -mindepth 1 -path /destination/lost+found -prune -o \
    -type d -uid 10001 -exec chmod u+rwx -- {} \;
  find /destination -mindepth 1 -maxdepth 1 ! -name lost+found -exec rm -rf --one-file-system -- {} +
  destination_entry=$(find /destination -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)
  test -z "$destination_entry"
fi

pack /source | tar --numeric-owner --same-owner --same-permissions --acls --xattrs \
  --xattrs-include='*' --xattrs-exclude=security.selinux -C /destination -xpf -
original=$(pack /source | sha256sum)
restored=$(pack /destination | sha256sum)
[[ "$original" == "$restored" ]]
printf 'RUSTFS_COPY=VERIFIED checksum=%s\n' "${original%% *}" > /dev/termination-log
printf 'RUSTFS_COPY=VERIFIED checksum=%s\n' "${original%% *}"
