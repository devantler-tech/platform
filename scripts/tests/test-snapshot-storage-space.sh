#!/usr/bin/env bash
# Contract for the snapshot storage check (platform#9034).
#
# Runs the manifest's own script with a stand-in `df`, and pins the two things that make
# its answer true in the cluster: it mounts the store's volume read-only, on the store's server.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly substrate="${root_dir}/k8s/bases/infrastructure/substrate"
readonly manifest="${substrate}/cron-job-snapshot-storage-space.yaml"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}
pass() { printf 'ok: %s\n' "$1"; }

command -v yq >/dev/null 2>&1 || fail 'yq is required'
tmp="$(mktemp -d)"
trap 'rm -r "$tmp"' EXIT

pod='.spec.jobTemplate.spec.template.spec'
container="${pod}.containers[0]"
value() { yq eval "$1" "$manifest"; }

store_claim="$(yq eval '.metadata.name' "${substrate}/persistent-volume-claim-rustfs-v2.yaml")"
[ "$(value "${pod}.volumes[0].persistentVolumeClaim.claimName")" = "$store_claim" ] ||
  fail 'the check must read the volume the store uses'
[ "$(value "${container}.volumeMounts[0].readOnly")" = true ] || fail 'the volume must be mounted read-only'
[ "$(value "${pod}.affinity.podAffinity.requiredDuringSchedulingIgnoredDuringExecution[0].labelSelector.matchLabels.app")" = rustfs ] ||
  fail 'the check must run on the server that has the volume'
[ "$(value "${pod}.securityContext.fsGroup")" = null ] || fail 'the check must not change who owns the files'
[ "$(value '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"]')" = disabled ] ||
  fail 'Flux must not substitute the shell variables'
pass 'it reads the volume of the store, read-only and on the same server'

value "${container}.command[2]" >"${tmp}/check.sh"
USED_PERCENT="$(value "${container}.env[] | select(.name == \"USED_PERCENT\") | .value")"
export USED_PERCENT
[ "$USED_PERCENT" = 70 ] || fail 'the limit must be 70%'
mkdir "${tmp}/bin"
cat >"${tmp}/bin/df" <<'STUB'
#!/bin/sh
[ "$*" = "-P /data" ] || exit 2
printf '%s\n' 'Filesystem 1024-blocks Used Available Capacity Mounted on'
printf '%s\n' "$DF_LINE"
exit "${DF_STATUS:-0}"
STUB
chmod +x "${tmp}/bin/df"

# case <expected status> <expected text> <what it shows> <df line>
check() {
  local status=0
  DF_LINE="$4" PATH="${tmp}/bin:${PATH}" sh "${tmp}/check.sh" >"${tmp}/out" 2>&1 || status=$?
  [ "$status" = "$1" ] || fail "$3: exit ${status}, expected $1"
  grep -qF "$2" "${tmp}/out" || fail "$3: the output lacks '$2'"
  pass "$3"
}
check 0 'is 69% full' '69% passes' '/dev/longhorn/pvc-1 30787492 21000000 9400000 69% /data'
check 1 'is 70% full' '70% fails' '/dev/longhorn/pvc-1 30787492 21400000 9200000 70% /data'
check 1 'is 100% full' 'a full volume fails' '/dev/longhorn/pvc-1 30787492 30787492 0 100% /data'
check 1 'did not report' "another file system's figure is not used" 'overlay 100 10 90 10% /'
check 1 'no fill level' 'a missing figure fails' '/dev/longhorn/pvc-1 0 0 0 -% /data'
