#!/usr/bin/env bash
# Refuses a change that would make KSail rewrite the settings of the running autoscaled servers.
#
# Two autoscaled servers get an extra Longhorn V2 disk (#5842). Its setting is applied by the
# migration workflow. When talos/, ksail.prod.yaml or the KSail release changes,
# KSail rebuilds the settings of servers whose pool Git declares, which drops a disk Git does not
# declare while Longhorn keeps data on it. ksail.prod.yaml therefore no longer declares their pool
# and only lists its name, so KSail leaves the servers alone. TestKSailLeavesTheOldStorageServersAlone
# checks it. Until the servers are gone, prove for every other change that this stays so, then
# record it here.
#
# Usage: guard-attached-disk-settings.sh <repository root> <ksail version> [--print]
#
# Exit 0: unchanged. Exit 1: changed. Exit 2: an input could not be read, never "unchanged".
# Comments and formatting do not count. --print shows the digest of the current inputs.
#
# Remove this script, its test, the recorded digest and the CI step once no autoscaled server
# has an extra disk.
set -euo pipefail

root="${1:?repository root is required}"
version="${2:?KSail version is required}"

unreadable() {
  printf 'ATTACHED-DISK-SETTINGS=UNKNOWN %s\n' "$1" >&2
  exit 2
}

[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || unreadable 'the KSail version is not a release number'
[[ -d "$root/talos" && -s "$root/ksail.prod.yaml" ]] || unreadable 'talos/ or ksail.prod.yaml is missing'

inputs="$(mktemp)"
files="$(mktemp)"
trap 'rm -f "$inputs" "$files"' EXIT

(cd "$root" && find talos -type f | LC_ALL=C sort) >"$files" || unreadable 'talos/ cannot be listed'
[[ -s "$files" ]] || unreadable 'talos/ holds no files'
echo ksail.prod.yaml >>"$files"

printf 'ksail %s\n' "$version" >"$inputs"
while IFS= read -r file; do
  printf 'file %s\n' "$file" >>"$inputs"
  yq -o=json -I=0 '... comments=""' "$root/$file" >>"$inputs" || unreadable "$file is not valid YAML"
done <"$files"

digest="$(openssl dgst -sha256 -r "$inputs" | cut -d' ' -f1)"
[[ "$digest" =~ ^[0-9a-f]{64}$ ]] || unreadable 'the digest could not be computed'

if [[ "${3:-}" == --print ]]; then
  printf '%s\n' "$digest"
  exit 0
fi

recorded="$(cat "$root/scripts/attached-disk-settings.sha256")" || unreadable 'no digest is recorded'
[[ "$recorded" =~ ^[0-9a-f]{64}$ ]] || unreadable 'the recorded digest is malformed'

if [[ "$digest" != "$recorded" ]]; then
  cat >&2 <<'MESSAGE'
ATTACHED-DISK-SETTINGS=CHANGED
This change touches talos/, ksail.prod.yaml or the KSail release. Its deploy can drop the setting
of the extra storage disks on the running autoscaled servers, which hold live data (#5842).
Hold it until those servers are replaced. Record a new digest only after proving that the deploy
keeps the setting on both servers.
MESSAGE
  exit 1
fi
echo 'ATTACHED-DISK-SETTINGS=UNCHANGED'
