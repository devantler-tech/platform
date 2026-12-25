#!/bin/bash

fleet_copy_source_layout() {
  test -f "$1/auto.cnf" &&
    test -f "$1/ibdata1" &&
    test -d "$1/mysql" &&
    test -d "$1/fleet" &&
    test -d "$1/#innodb_redo"
}

fleet_copy_source_ownership_issue() {
  local issue target socket="$1/mysql.sock"
  # The pinned image recreates this socket alias on startup. It is not database data.
  if [[ -e "$socket" || -L "$socket" ]]; then
    if [[ ! -L "$socket" ]] ||
      ! IFS= read -r -d '' target < <(readlink -z -- "$socket" 2>/dev/null) ||
      [[ "$target" != /var/run/mysqld/mysqld.sock || $(stat -c '%u:%g:%h' -- "$socket" 2>/dev/null) != 999:999:1 ]]; then
      printf '%s' source-socket
      return
    fi
  fi
  # Report only a fixed rejection category. Find's errors can include database paths.
  if ! issue=$(find "$1" -xdev -mindepth 1 \
    \( \( -path "$1/lost+found" -o -path "$socket" \) -prune \) -o \
    \( ! -type f ! -type d -printf source-type -quit \) -o \
    \( ! -uid 999 -printf source-owner -quit \) -o \
    \( ! -gid 999 -printf source-group -quit \) -o \
    \( -type f -links +1 -printf source-hardlink -quit \) 2>/dev/null); then
    issue=source-unreadable
  fi
  printf '%s' "$issue"
}
