#!/bin/bash

fleet_copy_source_layout() {
  test -f "$1/auto.cnf" &&
    test -f "$1/ibdata1" &&
    test -d "$1/mysql" &&
    test -d "$1/fleet" &&
    test -d "$1/#innodb_redo"
}

fleet_copy_source_ownership() {
  local foreign
  foreign=$(find "$1" -xdev -mindepth 1 \
    \( -path "$1/lost+found" -prune \) -o \
    \( ! -type f ! -type d -o ! -uid 999 -o ! -gid 999 -o -type f -links +1 \) -printf x -quit) || return
  test -z "$foreign"
}
