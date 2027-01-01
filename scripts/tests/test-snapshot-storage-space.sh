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
cat >"${tmp}/bin/find" <<'STUB'
#!/bin/sh
[ "$1 $2 $3" = "/data -type f" ] || exit 2
[ -z "${FILES:-}" ] || cat "$FILES"
STUB
chmod +x "${tmp}/bin/df" "${tmp}/bin/find"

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

line='/dev/longhorn/pvc-1 30787492 21000000 9400000 69% /data'
check 0 'What fills it could not be read.' 'an unreadable store does not hide the fill level' "$line"
grep -qF 'is 69% full' "${tmp}/out" || fail 'the fill level must still be reported'

now="$(date +%s)"
store=/data/ate-snapshots/openai/atespaces/agentic-engineer
export FILES="${tmp}/files"
{
  printf '%s %s %s\n' 104857600 "$((now - 60))" "${store}/actors/run-1/snapshots/a/fs/pages.img/x/part.1"
  printf '%s %s %s\n' 52428800 "$((now - 60))" "${store}/actors/run-1/snapshots/a/fs/multitar.img/x/part.1"
  printf '%s %s %s\n' 20971520 "$((now - 2 * 86400 - 60))" "${store}/actors/run-2/snapshots/b/fs/multitar.img/x/part.1"
  printf '%s %s %s\n' 8388608 "$((now - 60))" '/data/ate-snapshots/claude-api/atespaces/agentic-engineer/actors/run-3/snapshots/c/fs/multitar.img/x/part.1'
  printf '%s %s %s\n' 31457280 "$((now - 9 * 86400))" "${store}/tags/version-1/fs/pages.img/x/part.1"
  printf '%s %s %s\n' 1048576 "$((now - 4 * 86400))" '/data/.rustfs.sys/tmp/left-over'
} >"$FILES"
check 0 'states of runs (openai): 2 copies, 170 MiB, of it memory 100. By age in days: under 1: 150, 1 to 2: 20, 3 to 6: 0, 7 or more: 0' \
  'the states of runs are counted by agent, run, memory and age' "$line"
grep -qF 'states of runs (claude-api): 1 copies, 8 MiB' "${tmp}/out" || fail 'each agent must be counted on its own'
grep -qF 'starting copies: 1 copies, 30 MiB, of it memory 30. By age in days: under 1: 0, 1 to 2: 0, 3 to 6: 0, 7 or more: 30' "${tmp}/out" ||
  fail 'the starting copies must be counted on their own'
grep -qF 'other files: 0 copies, 1 MiB' "${tmp}/out" || fail 'what belongs to neither must be shown too'
if grep -qE 'run-[123]|version-1|left-over' "${tmp}/out"; then fail 'the output must name no copy'; fi
pass 'starting copies and other files are shown apart, without names'
check 1 'states of runs (openai): 2 copies' 'a full store shows what fills it as well' '/dev/longhorn/pvc-1 30787492 21400000 9200000 70% /data'
