#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
umask 077

# Command errors can name files, so they are discarded. Only these fixed reasons
# and numbers reach the log.
exec 3>&2
fail() {
  printf 'OPENBAO_OFFLINE_COPY=UNVERIFIED %s\n' "$*" >&3
  exit 1
}

owns_mount() {
  local path=$1 access=$2
  [[ -d "$path" && ! -L "$path" ]] || return 1
  awk -v path="$path" -v access="$access" '
    $5 == path {
      matching++
      if (("," $6 ",") ~ ("," access ",")) qualified++
    }
    index($5, path "/") == 1 { nested++ }
    END { exit !(matching == 1 && qualified == 1 && nested == 0) }
  ' /proc/self/mountinfo
}

# Print why the source cannot be preserved, or nothing when it can: the type,
# numeric owner, link count, mode and depth of one entry, never its name.
source_refusal() {
  local path=$1 invalid present
  # A freshly formatted ext4 root can contain an inaccessible recovery directory.
  # The source and destination each keep their own filesystem recovery directory.
  invalid=$(find "$path" -xdev -mindepth 1 \
    \( -path "$path/lost+found" -prune \) -o \
    \( \( ! -type f ! -type d \) -o ! -uid 100 -o ! -gid 1000 -o \( -type f -links +1 \) \) \
    -printf 'type=%y,user=%U,group=%G,links=%n,mode=%m,depth=%d' -quit 2>/dev/null) ||
    {
      printf unreadable
      return
    }
  present=$(find "$path" -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit 2>/dev/null) ||
    {
      printf unreadable
      return
    }
  if [[ -n "$invalid" ]]; then
    printf '%s' "$invalid"
  elif [[ "$present" != x ]]; then
    printf empty
  fi
}

check_destination() {
  local path=$1 present
  present=$(find "$path" -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit) || return 1
  [[ -z "$present" ]]
}

# Kernel security labels belong to the file system's environment: an older source
# can hold SELinux labels that a copy on the same cluster no longer gets. Every
# other attribute, mode, owner, time and ACL is part of the archive.
archive() (
  local root=$1
  shift
  cd "$root" || return 1
  find . -xdev -mindepth 1 -maxdepth 1 ! -name lost+found -print0 |
    sort -z |
    tar --create --file=- --one-file-system --sort=name --null --files-from=- \
      --format=posix --pax-option='exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime' \
      --numeric-owner --acls --xattrs-include='user.*' "$@"
)

# Name what differs between two copies, never a file: types and names, modes,
# owners, sizes, times or contents. Nothing named leaves ACLs and attributes.
differences() {
  local source=$1 target=$2 facet format found=()
  for facet in names modes owners sizes times contents; do
    case "$facet" in
      names) format='%y %P\n' ;;
      modes) format='%m %P\n' ;;
      owners) format='%U:%G %P\n' ;;
      sizes) format='%s %P\n' ;;
      times) format='%T@ %P\n' ;;
      contents) format='' ;;
    esac
    [[ "$(facet_digest "$source" "$facet" "$format")" == "$(facet_digest "$target" "$facet" "$format")" ]] ||
      found+=("$facet")
  done
  (IFS=, && printf '%s' "${found[*]:-attributes}")
}

facet_digest() (
  cd "$1" || return 1
  case "$2" in
    sizes) find . -xdev -path ./lost+found -prune -o -type f -printf "$3" ;;
    contents) find . -xdev -path ./lost+found -prune -o -type f -print0 | xargs -0 -r sha256sum ;;
    *) find . -xdev -mindepth 1 -path ./lost+found -prune -o -printf "$3" ;;
  esac | sort | sha256sum
)

copy_checked() {
  local name=$1 source=/source-$1 target=/destination-$1 before after
  # Hash logical contents and metadata. Sparse transfer archives can include
  # process-specific names and filesystem-specific hole maps.
  before=$(archive "$source" | sha256sum) || fail "$name=read"
  archive "$source" --sparse | tar --extract --file=- --directory="$target" \
    --acls --xattrs-include='user.*' --same-permissions --no-same-owner || fail "$name=write"
  sync -f "$target" || fail "$name=flush"
  after=$(archive "$target" | sha256sum) || fail "$name=reread"
  [[ "$before" == "$after" ]] || fail "$name=differs:$(differences "$source" "$target")"
}

[[ "$(id -u)" == 100 && "$(id -g)" == 1000 ]] || fail identity
refusals=()
for name in data audit; do
  owns_mount "/source-$name" ro || fail "source-$name=mount"
  refusal=$(source_refusal "/source-$name") || fail "source-$name=unreadable"
  [[ -z "$refusal" ]] || refusals+=("source-$name=$refusal")
done
[[ ${#refusals[@]} -eq 0 ]] || fail "${refusals[@]}"
for name in data audit; do
  owns_mount "/destination-$name" rw || fail "destination-$name=mount"
  check_destination "/destination-$name" 2>/dev/null || fail "destination-$name=not-empty"
done
roots=$(stat -c '%d:%i' /source-data /source-audit /destination-data /destination-audit | sort -u | wc -l) || fail roots
[[ "$roots" -eq 4 ]] || fail roots

copy_checked data >/dev/null 2>&1
copy_checked audit >/dev/null 2>&1
printf '%s\n' 'OPENBAO_OFFLINE_COPY=VERIFIED data=1 audit=1'
