#!/usr/bin/env bash

# The old audit volume is detached from OpenBao before this comparison. The
# restored volume may include later records, so compare every original file
# with the corresponding prefix and keep filenames and bytes out of output.
audit_replay_compare_tree() (
  set -euo pipefail
  export LC_ALL=C
  exec 2>/dev/null
  local original=$1 restored=$2 root unexpected
  for root in "$original" "$restored"; do
    [[ -d "$root" && ! -L "$root" ]] || exit 1
    unexpected=$(find "$root" -xdev -mindepth 1 -path "$root/lost+found" -prune -o \
      \( \( ! -type d ! -type f \) -o \( -type f -links +1 \) \) -print -quit) || exit 1
    [[ -z "$unexpected" ]] || exit 1
  done
  find "$original" -xdev -mindepth 1 -path "$original/lost+found" -prune -o -print0 | (
    has_records=false
    while IFS= read -r -d '' entry; do
      relative=${entry#"$original"/}
      [[ "$relative" != "$entry" && -n "$relative" ]] || exit 1
      counterpart=$restored/$relative
      if [[ -d "$entry" ]]; then
        [[ -d "$counterpart" && ! -L "$counterpart" ]] || exit 1
        continue
      fi
      [[ -f "$entry" && ! -L "$entry" && -f "$counterpart" && ! -L "$counterpart" ]] || exit 1
      before=$(stat -c '%d:%i:%s:%y:%z' "$entry") || exit 1
      replay_before=$(stat -c '%d:%i:%s:%y:%z' "$counterpart") || exit 1
      bytes=$(stat -c '%s' "$entry") || exit 1
      replay_bytes=$(stat -c '%s' "$counterpart") || exit 1
      [[ "$bytes" =~ ^[0-9]{1,11}$ && "$replay_bytes" =~ ^[0-9]{1,11}$ ]] || exit 1
      (( bytes <= 42949672960 && replay_bytes >= bytes )) || exit 1
      source_hash=$(sha256sum < "$entry") || exit 1
      replay_hash=$(head -c "$bytes" < "$counterpart" | sha256sum) || exit 1
      [[ "$source_hash" == "$replay_hash" && "$before" == "$(stat -c '%d:%i:%s:%y:%z' "$entry")" &&
        "$replay_before" == "$(stat -c '%d:%i:%s:%y:%z' "$counterpart")" ]] || exit 1
      if (( bytes > 0 )); then has_records=true; fi
    done
    [[ "$has_records" == true ]]
  )
)

audit_replay_verify_mounts() {
  local mount_info=$1 original=$2 restored=$3
  awk -v original="$original" -v restored="$restored" '
    $5 == original || $5 == restored {
      mounts[$5]++
      if ($4 != "/" || ("," $6 ",") !~ /,ro,/) next
      for (i = 7; i <= NF - 3 && $i != "-"; i++) {}
      if (i > NF - 3 || $(i+1) != "ext4") next
      if ($5 == original) {
        super_options = "," $(i+3) ","
        if (super_options !~ /,ro,/ || super_options !~ /,(noload|norecovery),/) next
      }
      verified[$5]++
    }
    index($5, original "/") == 1 || index($5, restored "/") == 1 { nested++ }
    END { exit !(mounts[original] == 1 && mounts[restored] == 1 && verified[original] == 1 && verified[restored] == 1 && nested == 0) }
  ' "$mount_info"
}

verify_openbao_audit_replay() (
  set -euo pipefail
  exec 3>&2 2>/dev/null
  local original=/audit-original restored=/audit-restored original_device restored_device
  if ! audit_replay_verify_mounts /proc/self/mountinfo "$original" "$restored"; then
    printf 'OPENBAO_AUDIT_REPLAY=UNVERIFIED stage=mount\n' >&3
    exit 1
  fi
  original_device=$(stat -c %d "$original") || exit 1
  restored_device=$(stat -c %d "$restored") || exit 1
  if [[ "$original_device" == "$restored_device" ]] || ! audit_replay_compare_tree "$original" "$restored"; then
    printf 'OPENBAO_AUDIT_REPLAY=UNVERIFIED stage=content\n' >&3
    exit 1
  fi
  printf '%s\n' 'OPENBAO_AUDIT_REPLAY=VERIFIED originalPrefix=COMPLETE writes=0'
)
