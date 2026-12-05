#!/bin/bash

fleet_copy_source_layout() {
  test -f "$1/auto.cnf" &&
    test -f "$1/ibdata1" &&
    test -d "$1/mysql" &&
    test -d "$1/fleet" &&
    test -d "$1/#innodb_redo"
}

fleet_copy_source_ownership_issue() {
  local issue
  # Report only a fixed rejection category. Find's errors can include database paths.
  if ! issue=$(find "$1" -xdev -mindepth 1 \
    \( -path "$1/lost+found" -prune \) -o \
    \( ! -type f ! -type d -printf source-type -quit \) -o \
    \( ! -uid 999 -printf source-owner -quit \) -o \
    \( ! -gid 999 -printf source-group -quit \) -o \
    \( -type f -links +1 -printf source-hardlink -quit \) 2>/dev/null); then
    issue=source-unreadable
  fi
  printf '%s' "$issue"
}
