#!/usr/bin/env bash

# Pin the behaviour of the removal of the previous Velero location's data
# (#7762): .github/workflows/remove-previous-velero-location.yaml,
# scripts/remove-previous-velero-location.sh (runs on the runner) and
# scripts/remove-previous-velero-location-pod.sh (runs in the cluster).
#
# WHY THIS EXISTS. The removal cannot be undone. Its dangerous mistakes are
# quiet ones:
#
#   * removing anything outside the two reviewed prefixes of the shared bucket;
#   * removing while a backup or restore runs, before the retention has passed,
#     or without a current backup at the recovery location;
#   * reporting complete when the bucket refused some removals;
#   * deleting Backup records while their data is still in the store;
#   * handing a credential to an endpoint or bucket nobody reviewed.
#
# Every case runs the REAL runner and the REAL pod script against a fake kubectl,
# a fake mc and a fake clock, then breaks one thing and proves the guard for it
# refuses. Needs jq and yq, no cluster and no credentials.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly runner="${root_dir}/scripts/remove-previous-velero-location.sh"
readonly pod_script="${root_dir}/scripts/remove-previous-velero-location-pod.sh"
readonly workflow="${root_dir}/.github/workflows/remove-previous-velero-location.yaml"
readonly image_reference="${root_dir}/scripts/verify-wedding-backup-denial.sh"

work_dir="$(mktemp -d)"
readonly work_dir
# shellcheck disable=SC2317,SC2329 # Invoked indirectly by the EXIT trap.
cleanup() {
  rm -rf "${work_dir}"
}
trap cleanup EXIT

readonly bin="${work_dir}/bin"
mkdir -p "${bin}"
cases_run=0

fail() {
  printf '\nFAIL: %s\n' "$1" >&2
  exit 1
}

require_text() {
  grep -qF -- "$2" <<<"$1" || fail "$3: expected '$2'. Got: $1"
}

refute_text() {
  if grep -qF -- "$2" <<<"$1"; then
    fail "$3: did not expect '$2'. Got: $1"
  fi
}

epoch() {
  jq -rn --arg at "$1" '$at | fromdateiso8601'
}

iso() {
  jq -rn --argjson at "$1" '$at | todateiso8601'
}

# ---------------------------------------------------------------------------
# Fake clock. The runner reads the time only through `date -u +%s`.
# ---------------------------------------------------------------------------
cat >"${bin}/date" <<'FAKE'
#!/bin/sh
if [ "$*" = '-u +%s' ]; then cat "${FAKE_K}/now"; exit 0; fi
for candidate in /bin/date /usr/bin/date; do
  [ -x "${candidate}" ] && exec "${candidate}" "$@"
done
exit 127
FAKE
chmod +x "${bin}/date"

# macOS has no timeout(1); the pod's BusyBox does. The fake runs the command.
cat >"${bin}/timeout" <<'FAKE'
#!/bin/sh
shift
exec "$@"
FAKE
chmod +x "${bin}/timeout"

# ---------------------------------------------------------------------------
# Fake mc. The bucket is a file of listing records. `rm` records each removed
# key in a file of its own process, so parallel streams never race, and `ls`
# leaves those keys out. Anything but `alias set`, `ls --json --recursive` and
# `rm --json --force --stdin` is recorded as forbidden. Every failure writes the
# endpoint host and an address to stderr, so redaction is exercised.
# ---------------------------------------------------------------------------
cat >"${bin}/mc" <<'FAKE'
#!/bin/sh
set -u
f="${FAKE_MC}"
noisy_error() {
  printf 'mc: <ERROR> request to https://abc123.r2.cloudflarestorage.com/x failed\n' >&2
  printf 'mc: <ERROR> dial tcp: lookup abc123.r2.cloudflarestorage.com on 10.96.0.10:53: no such host\n' >&2
}
case "$1" in
  alias)
    if [ "$2" != set ]; then printf '%s\n' "$*" >>"${f}/forbidden"; exit 64; fi
    printf '%s %s\n' "$3" "$5" >>"${f}/aliases"
    exit 0
    ;;
  ls)
    if [ "$*" != 'ls --json --recursive store/platform-backups/' ]; then
      printf '%s\n' "$*" >>"${f}/forbidden"; exit 64
    fi
    printf 'listed\n' >>"${f}/listed"
    listings="$(wc -l <"${f}/listed" | tr -d ' ')"
    # Hooks that change the world once the bucket has been listed.
    if [ "${listings}" = 1 ]; then
      [ -e "${f}/on-list-clock" ] && cp "${f}/on-list-clock" "${FAKE_K}/now"
      [ -e "${f}/on-list-backups" ] && cp "${f}/on-list-backups" "${FAKE_K}/api/velero/backups.velero.io.json"
    fi
    if [ -e "${f}/ls-rc" ]; then noisy_error; exit "$(cat "${f}/ls-rc")"; fi
    cat "${f}"/removed.* 2>/dev/null >"${f}/gone.$$" || true
    if [ "${listings}" -ge 2 ] && [ -e "${f}/vanish" ]; then cat "${f}/vanish" >>"${f}/gone.$$"; fi
    awk -v gone_file="${f}/gone.$$" '
      BEGIN { while ((getline line < gone_file) > 0) gone["\"key\":\"" line "\""] = 1 }
      { for (k in gone) if (index($0, k) > 0) next; print }' "${f}/bucket"
    rm -f "${f}/gone.$$"
    if [ "${listings}" -ge 2 ] && [ -e "${f}/appear" ]; then cat "${f}/appear"; fi
    exit 0
    ;;
  rm)
    printf '%s\n' "$*" >>"${f}/rm-argv"
    if [ "$*" != 'rm --json --force --stdin' ]; then
      printf '%s\n' "$*" >>"${f}/forbidden"; exit 64
    fi
    rc=0
    while IFS= read -r target; do
      printf '%s\n' "${target}" >>"${f}/requested.$$"
      key="${target#store/platform-backups/}"
      if [ -e "${f}/locked" ] && grep -qxF "${key}" "${f}/locked"; then
        # mc prints an indented JSON error; the Code names the lock.
        printf '{\n "status": "error",\n "error": {\n  "message": "Failed to remove `%s`.",\n  "cause": {\n   "error": {\n    "Code": "ObjectLockedByBucketPolicy",\n    "Message": "Object is locked"\n   }\n  }\n }\n}\n' "${target}" >&2
        rc=1
        continue
      fi
      if [ -e "${f}/refuse" ] && grep -qxF "${key}" "${f}/refuse"; then
        noisy_error
        rc=1
        continue
      fi
      # A silent stream answers success and removes nothing.
      [ -e "${f}/silent" ] || printf '%s\n' "${key}" >>"${f}/removed.$$"
      printf '{"status":"success","key":"%s"}\n' "${target}"
    done
    exit "${rc}"
    ;;
esac
printf '%s\n' "$*" >>"${f}/forbidden"
exit 64
FAKE
chmod +x "${bin}/mc"

# ---------------------------------------------------------------------------
# Fake kubectl. Lists live in api/<namespace>/<resource>.json. `exec` runs the
# real pod script with the environment the runner wrote into the pod manifest,
# so the manifest wiring is part of what each case proves. Anything that would
# change the cluster other than the run-owned pod and ConfigMap and a
# UID-conditional Backup deletion is recorded as forbidden.
# ---------------------------------------------------------------------------
cat >"${bin}/kubectl" <<'FAKE'
#!/usr/bin/env bash
set -u
k="${FAKE_K}"
namespace=''
args=()
while [ "$#" -gt 0 ]; do
  case "$1" in
    --context)
      [ "$2" = admin@prod ] || { printf 'context %s\n' "$2" >>"${k}/forbidden"; exit 64; }
      shift 2 ;;
    --namespace) namespace="$2"; shift 2 ;;
    --request-timeout=*) shift ;;
    *) args+=("$1"); shift ;;
  esac
done
set -- "${args[@]}"
printf '%s %s\n' "${namespace:-all}" "$*" >>"${k}/calls"

manifest_env() {
  awk -v want="$1" '$0 ~ "- name: " want "$" { getline; gsub(/^ *value: *"?|"?$/, ""); print; exit }' "${k}/pod.yaml"
}

case "$1" in
  get)
    resource="$2"
    shift 2
    if [ "${resource}" = pod ]; then
      cat "${k}/pod-phase" 2>/dev/null || printf 'Running'
      exit 0
    fi
    if [ "$1" = --all-namespaces ]; then
      cat "${k}/api/all/${resource}.json" 2>/dev/null || exit 1
      exit 0
    fi
    list="${k}/api/${namespace}/${resource}.json"
    [ -e "${list}" ] || { printf 'Error from server: no such resource\n' >&2; exit 1; }
    if [ "$1" = -o ]; then
      cat "${list}"
      exit 0
    fi
    item="$(jq -c --arg name "$1" '.items[] | select(.metadata.name == $name)' "${list}")"
    if [ -n "${item}" ]; then printf '%s\n' "${item}"; exit 0; fi
    [ "${2:-}" = --ignore-not-found ] && exit 0
    printf 'Error from server (NotFound): %s "%s" not found\n' "${resource}" "$1" >&2
    exit 1
    ;;
  create)
    if [ "$2" = configmap ]; then
      [ "${namespace}" = umami ] || { printf 'configmap in %s\n' "${namespace}" >>"${k}/forbidden"; exit 64; }
      cp "${4#--from-file=removal.sh=}" "${k}/configmap-script"
      exit 0
    fi
    [ "$2 $3" = '-f -' ] || { printf '%s\n' "$*" >>"${k}/forbidden"; exit 64; }
    cat >"${k}/pod.yaml"
    ;;
  logs)
    [ -e "${k}/never-ready" ] || printf '==== PREVIOUS LOCATION POD READY ====\n'
    ;;
  delete)
    if [ "${2%%=*}" = --raw ]; then
      path="${2#--raw=}"
      [ "$3" = -f ] || { printf 'raw delete without options\n' >>"${k}/forbidden"; exit 64; }
      case "${path}" in
        /apis/velero.io/v1/namespaces/velero/backups/*) record="${path##*/}" ;;
        *) printf 'raw delete of %s\n' "${path}" >>"${k}/forbidden"; exit 64 ;;
      esac
      uid="$(jq -r 'select(.kind == "DeleteOptions" and .propagationPolicy == "Background") | .preconditions.uid' "$4")"
      list="${k}/api/velero/backups.velero.io.json"
      current="$(jq -r --arg name "${record}" '.items[] | select(.metadata.name == $name) | .metadata.uid' "${list}")"
      [ -n "${current}" ] || { printf 'Error from server (NotFound)\n' >&2; exit 1; }
      [ "${current}" = "${uid}" ] || { printf 'Error from server (Conflict): precondition failed\n' >&2; exit 1; }
      [ -e "${k}/raw-refuse" ] && { printf 'Error from server (Forbidden)\n' >&2; exit 1; }
      printf '%s %s\n' "${record}" "${uid}" >>"${k}/raw-deleted"
      jq --arg name "${record}" '.items |= map(select(.metadata.name != $name))' "${list}" >"${list}.next"
      if [ -e "${k}/recreate" ]; then
        jq --arg name "${record}" --slurpfile old "${list}" \
          '.items += [($old[0].items[] | select(.metadata.name == $name) | .metadata.uid = "recreated")]' "${list}.next" >"${list}.again"
        mv "${list}.again" "${list}.next"
      fi
      # A sync that brings back a record under another name.
      if [ -e "${k}/resync" ] && [ ! -e "${k}/resynced" ]; then
        jq '.items += [{metadata:{name:"velero-daily-full-resynced",uid:"uid-resynced",labels:{"velero.io/storage-location":"previous"}},
          spec:{storageLocation:"previous"},status:{phase:"Failed",expiration:"2026-12-01T00:00:00Z"}}]' "${list}.next" >"${list}.again"
        mv "${list}.again" "${list}.next"
        touch "${k}/resynced"
      fi
      mv "${list}.next" "${list}"
      # Velero synchronises the location a little later, unless it is stalled.
      if [ ! -e "${k}/no-sync" ]; then
        synced="$(jq -rn --argjson now "$(cat "${k}/now")" '$now + 60 | todateiso8601')"
        locations="${k}/api/velero/backupstoragelocations.velero.io.json"
        jq --arg at "${synced}" '(.items[] | select(.metadata.name == "previous") | .status.lastSyncedTime) = $at' \
          "${locations}" >"${locations}.next"
        mv "${locations}.next" "${locations}"
      fi
      [ -e "${k}/raw-notfound" ] && { printf 'Error from server (NotFound)\n' >&2; exit 1; }
      exit 0
    fi
    if [ "${namespace}" = umami ] && { [ "$2" = pod ] || [ "$2" = configmap ]; }; then
      printf '%s %s %s\n' "${namespace}" "$2" "$3" >>"${k}/deleted"
      exit 0
    fi
    printf 'delete %s\n' "$*" >>"${k}/forbidden"
    exit 64
    ;;
  exec)
    while [ "$1" != -- ]; do shift; done
    shift
    if [ "$1" = cat ]; then
      cat "${k}/work/${2#/work/}"
      exit $?
    fi
    [ "$1 $2" = '/tools/sh /removal/removal.sh' ] || { printf 'exec %s\n' "$*" >>"${k}/forbidden"; exit 64; }
    PATH="${FAKE_BIN}:${PATH}" FAKE_MC="${k}/mc" \
      ENDPOINT="$(manifest_env ENDPOINT)" BUCKET="$(manifest_env BUCKET)" \
      VELERO_PREFIX="$(manifest_env VELERO_PREFIX)" SNAPSHOT_PREFIX="$(manifest_env SNAPSHOT_PREFIX)" \
      REMOVAL_CONFIRM="$(manifest_env REMOVAL_CONFIRM)" WORK_DIR="${k}/work" \
      CREDENTIALS_DIR="${k}/credentials" MC_CONFIG_DIR="${k}/mc-config" \
      sh "${k}/configmap-script" "${@:3}"
    ;;
  *)
    printf '%s\n' "$*" >>"${k}/forbidden"
    exit 64
    ;;
esac
FAKE
chmod +x "${bin}/kubectl"

readonly endpoint='https://abc123.r2.cloudflarestorage.com'
noon="$(epoch 2026-12-15T12:00:00Z)"
readonly noon

# record <key> [size] [etag] [type]
record() {
  printf '{"status":"success","type":"%s","lastModified":"2026-11-01T00:00:00Z","size":%s,"key":"%s","etag":"%s","url":"%s/platform-backups/%s","versionOrdinal":1,"storageClass":"STANDARD"}\n' \
    "${4:-file}" "${2:-100}" "$1" "${3:-e1}" "${endpoint}" "$1"
}

# The objects the removal must take, and the ones it must leave.
readonly targets=(
  'velero/prod/backups/velero-daily-full-20261120021700/velero-backup.json'
  'velero/prod/backups/velero-daily-full-20261120021700/velero-daily-full-20261120021700.tar.gz'
  'velero/prod/kopia/velero/kopia.repository'
  'velero/prod/kopia/velero/p0123456789abcdef0123456789abcdef-s1'
  'openbao-snapshots/openbao-20261101.snap'
  'openbao-snapshots/openbao-20261102.snap'
)
readonly kept=(
  'cnpg/umami-db/umami-db/base/20261214T030000/data.tar'
  'cnpg/umami-db/umami-db/wals/0000000100000000/000000010000000000000001.gz'
  'cnpg/coroot-db/coroot-db/base/20261214T033000/data.tar'
  'cnpg/business-site-portal-db/portal-db/base/20261214T034500/data.tar'
  'velero/prod-archive/keep'
  'velero/staging/backups/x/velero-backup.json'
  'openbao-snapshots-old/keep'
  'wedding-backup-denial-probe/probe'
)

# items <json objects...> wraps objects in a list.
items() {
  jq -sc '{items: .}' <<<"$*"
}

# backup <name> <location> <phase> <start> [expiration] [schedule]
backup() {
  jq -nc --arg name "$1" --arg location "$2" --arg phase "$3" --arg start "$4" --arg expiration "${5:-}" --arg schedule "${6:-}" '
    {metadata:{name:$name,uid:("uid-" + $name),creationTimestamp:$start,
      labels:({"velero.io/storage-location":$location} + (if $schedule == "" then {} else {"velero.io/schedule-name":$schedule} end))},
     spec:{storageLocation:$location},
     status:({phase:$phase,startTimestamp:$start} + (if $expiration == "" then {} else {expiration:$expiration} end))}'
}

# store_json <name> <destination> <secret>
store_json() {
  jq -nc --arg name "$1" --arg path "$2" --arg secret "$3" --arg endpoint "${endpoint}" '
    {metadata:{name:$name},spec:{configuration:{destinationPath:$path,endpointURL:$endpoint,
      s3Credentials:{accessKeyId:{name:$secret,key:"ACCESS_KEY_ID"},secretAccessKey:{name:$secret,key:"SECRET_ACCESS_KEY"}}}}}'
}

# new_case prepares a scenario the removal completes; each case breaks one thing.
new_case() {
  cases_run=$((cases_run + 1))
  k="${work_dir}/case-${cases_run}"
  mkdir -p "${k}/mc" "${k}/work" "${k}/credentials" "${k}/mc-config" "${k}/api/velero" "${k}/api/all" \
    "${k}/api/openbao" "${k}/api/umami"
  printf '%s\n' "${noon}" >"${k}/now"
  printf 'AKIDEXAMPLE' >"${k}/credentials/ACCESS_KEY_ID"
  printf 'secret-value' >"${k}/credentials/SECRET_ACCESS_KEY"
  printf 'data:\n  r2_endpoint: %s\n  r2_bucket: platform-backups\n  r2_recovery_bucket: platform-backups\n  r2_prefix_velero: velero\n  r2_recovery_prefix_velero: velero-recovery\n' \
    "${endpoint}" >"${k}/base.yaml"
  printf 'data:\n  r2_prefix_velero: velero/prod\n  r2_recovery_bucket: platform-recovery\n' >"${k}/cluster.yaml"

  local key
  : >"${k}/mc/bucket"
  for key in "${targets[@]}" "${kept[@]}"; do record "${key}" >>"${k}/mc/bucket"; done

  items \
    "$(jq -nc --arg endpoint "${endpoint}" --arg synced "$(iso $((noon - 60)))" '
      {metadata:{name:"previous"},spec:{objectStorage:{bucket:"platform-backups",prefix:"velero/prod"},accessMode:"ReadOnly",config:{s3Url:$endpoint}},
       status:{phase:"Available",lastSyncedTime:$synced}}')" \
    "$(jq -nc --arg endpoint "${endpoint}" '
      {metadata:{name:"default"},spec:{default:true,objectStorage:{bucket:"platform-recovery",prefix:"velero-recovery"},accessMode:"ReadWrite",config:{s3Url:$endpoint}},
       status:{phase:"Available"}}')" \
    >"${k}/api/velero/backupstoragelocations.velero.io.json"
  items \
    "$(backup velero-daily-full-20261120021700 previous Completed 2026-11-20T02:17:00Z 2026-12-04T02:17:00Z velero-daily-full)" \
    "$(backup velero-daily-full-20261121021700 previous PartiallyFailed 2026-11-21T02:17:00Z 2026-12-05T02:17:00Z velero-daily-full)" \
    "$(backup velero-daily-full-20261122021700 previous Failed 2026-11-22T02:17:00Z 2026-12-06T02:17:00Z velero-daily-full)" \
    "$(backup velero-daily-full-20261214021700 default Completed 2026-12-14T02:17:00Z 2026-12-28T02:17:00Z velero-daily-full)" \
    "$(backup velero-daily-full-20261215021700 default Completed 2026-12-15T02:17:00Z 2026-12-29T02:17:00Z velero-daily-full)" \
    "$(backup longhorn-migration-1 default Completed 2026-12-15T09:00:00Z 2026-12-22T09:00:00Z)" \
    >"${k}/api/velero/backups.velero.io.json"
  items '{"metadata":{"name":"restore-1"},"status":{"phase":"Completed"}}' >"${k}/api/velero/restores.velero.io.json"
  items '{"metadata":{"name":"pvb-1"},"status":{"phase":"Completed"}}' '{"metadata":{"name":"pvb-2"},"status":{"phase":"Canceled"}}' \
    >"${k}/api/velero/podvolumebackups.velero.io.json"
  items >"${k}/api/velero/podvolumerestores.velero.io.json"
  items '{"metadata":{"name":"du-1"},"status":{"phase":"Failed"}}' >"${k}/api/velero/datauploads.velero.io.json"
  items >"${k}/api/velero/datadownloads.velero.io.json"
  items "$(jq -nc --arg at "$(iso $((noon - 9 * 3600)))" '
    {metadata:{name:"vault-snapshot"},spec:{suspend:false,jobTemplate:{spec:{template:{spec:{containers:[
      {name:"mirror",env:[{name:"MC_CONFIG_DIR",value:"/mc-config"},{name:"REQUIRE_REMOTE_SNAPSHOT",value:"true"}],
       command:["/tools/sh","-euc","remote=\"backup/platform-recovery/openbao-snapshots\"\nmc mirror --overwrite /snapshots/ \"$remote/\""]}]}}}}},
     status:{lastSuccessfulTime:$at}}')" >"${k}/api/openbao/cronjobs.batch.json"
  items "$(store_json umami-db s3://platform-backups/cnpg/umami-db umami-db-backup-r2)" >"${k}/api/umami/objectstores.barmancloud.cnpg.io.json"
  items "$(store_json umami-db s3://platform-backups/cnpg/umami-db umami-db-backup-r2)" \
    "$(store_json coroot-db s3://platform-backups/cnpg/coroot-db coroot-db-backup-r2)" \
    "$(store_json wedding-db-dedicated s3://wedding-db-backups/cnpg/wedding-db wedding-db-backup-r2-dedicated)" \
    >"${k}/api/all/objectstores.barmancloud.cnpg.io.json"
}

# edit <file> <jq filter> rewrites a fixture in place.
edit() {
  jq -c "$2" "$1" >"$1.next"
  mv "$1.next" "$1"
}

# run_case [runner arguments...] sets out, err and rc.
run_case() {
  local args=("$@")
  [[ "$#" -gt 0 ]] || args=(--remove-confirmed)
  rc=0
  PATH="${bin}:${PATH}" FAKE_K="${k}" FAKE_BIN="${bin}" KUBECTL="${bin}/kubectl" \
    REMOVAL_BASE_CONFIG="${k}/base.yaml" REMOVAL_CLUSTER_CONFIG="${k}/cluster.yaml" \
    REMOVAL_POLL_INTERVAL=0 REMOVAL_POLL_LIMIT=2 REMOVAL_WORK_DIR="${k}" \
    GITHUB_ACTIONS=true GITHUB_REPOSITORY="${TEST_REPOSITORY:-devantler-tech/platform}" \
    GITHUB_EVENT_NAME="${TEST_EVENT:-workflow_dispatch}" GITHUB_REF="${TEST_REF:-refs/heads/main}" \
    GITHUB_RUN_ID=77 GITHUB_RUN_ATTEMPT="${TEST_ATTEMPT:-1}" \
    PREVIOUS_LOCATION_REMOVAL_CONFIRM="${TEST_CONFIRM:-remove-previous-velero-location-data}" \
    bash "${runner}" "${args[@]}" >"${k}/out" 2>"${k}/err" || rc=$?
  out="$(cat "${k}/out")"
  err="$(cat "${k}/err")"
  [[ ! -e "${k}/mc/forbidden" ]] || fail "case ${cases_run}: the pod ran a forbidden mc command: $(cat "${k}/mc/forbidden")"
  [[ ! -e "${k}/forbidden" ]] || fail "case ${cases_run}: a forbidden kubectl call was made: $(cat "${k}/forbidden")"
  refute_text "${out}${err}" 'abc123' "case ${cases_run}: the endpoint host reached the output"
  refute_text "${out}${err}" '10.96.0.10' "case ${cases_run}: an address reached the output"
  refute_text "${out}${err}" 'secret-value' "case ${cases_run}: the stored value reached the output"
  refute_text "${out}${err}" 'AKIDEXAMPLE' "case ${cases_run}: the stored value reached the output"
}

removed_keys() {
  cat "${k}/mc"/removed.* 2>/dev/null | sort
}

# require_refused <label> <stage> [early] asserts the run refused at that stage
# with no object removed and no Backup record deleted. With `early`, it also
# asserts the refusal came before the pod beside the credential was started.
require_refused() {
  [[ "${rc}" -eq 1 ]] || fail "$1: expected exit 1, got ${rc}. stdout: ${out} stderr: ${err}"
  require_text "${err}" "PREVIOUS_LOCATION_REMOVAL=REFUSED stage=$2" "$1"
  [[ ! -e "${k}/mc/rm-argv" ]] || fail "$1: the removal ran before the refusal"
  [[ ! -e "${k}/raw-deleted" ]] || fail "$1: a Backup record was deleted"
  refute_text "${out}" COMPLETE "$1"
  if [[ "${3:-}" == early ]]; then
    [[ ! -e "${k}/pod.yaml" && ! -e "${k}/configmap-script" ]] || fail "$1: the pod was started before the refusal"
  fi
}

# require_untouched also asserts nothing at all was read or created.
require_untouched() {
  require_refused "$1" "$2"
  [[ ! -e "${k}/calls" ]] || fail "$1: the cluster was contacted before the refusal: $(cat "${k}/calls")"
}

# require_cleaned asserts the run-owned pod and ConfigMap were removed.
require_cleaned() {
  for entry in 'umami pod previous-velero-location-77' 'umami configmap previous-velero-location-77'; do
    grep -qxF "${entry}" "${k}/deleted" 2>/dev/null || fail "$1: ${entry} was not removed"
  done
}

# require_records_kept asserts no Backup record was deleted.
require_records_kept() {
  [[ ! -e "${k}/raw-deleted" ]] || fail "$1: a Backup record was deleted: $(cat "${k}/raw-deleted")"
  [[ "$(jq '[.items[] | select(.spec.storageLocation == "previous")] | length' "${k}/api/velero/backups.velero.io.json")" == 3 ]] ||
    fail "$1: the previous location's Backup records changed"
}

expected_targets="$(printf '%s\n' "${targets[@]}" | sort)"
readonly expected_targets

# ---------------------------------------------------------------------------
# Complete.
# ---------------------------------------------------------------------------
new_case
run_case
[[ "${rc}" -eq 0 ]] || fail "complete: expected exit 0, got ${rc}. stderr: ${err}"
require_text "${out}" 'PREVIOUS_LOCATION_REMOVAL=COMPLETE objects=6 records=3 velero-prefix=EMPTY snapshot-prefix=EMPTY other-prefixes=UNCHANGED' 'complete'
[[ "$(removed_keys)" == "${expected_targets}" ]] || fail "complete: removed $(removed_keys)"
[[ "$(sort -u "${k}/mc/rm-argv")" == 'rm --json --force --stdin' ]] || fail 'complete: an unexpected removal command ran'
require_text "${out}" 'Before: 4 objects under velero/prod/, 2 under openbao-snapshots/, 8 elsewhere in the shared bucket' 'complete'
require_text "${out}" 'After: 0 objects under velero/prod/, 0 under openbao-snapshots/, 8 elsewhere in the shared bucket' 'complete'
for prefix in cnpg/umami-db:2 cnpg/coroot-db:1 cnpg/business-site-portal-db:1 velero/prod-archive:1 velero/staging:1 \
  openbao-snapshots-old:1 wedding-backup-denial-probe:1; do
  require_text "${out}" "kept prefix ${prefix%:*}: ${prefix#*:} objects before, ${prefix#*:} after" "complete: ${prefix%:*}"
done
require_text "${out}" 'Backup records at the previous location: 3, not yet expired: 0, latest expiration: 2026-12-06T02:17:00Z' 'complete'
[[ "$(sort "${k}/raw-deleted")" == $'velero-daily-full-20261120021700 uid-velero-daily-full-20261120021700\nvelero-daily-full-20261121021700 uid-velero-daily-full-20261121021700\nvelero-daily-full-20261122021700 uid-velero-daily-full-20261122021700' ]] ||
  fail "complete: the wrong Backup records were deleted: $(cat "${k}/raw-deleted")"
[[ "$(jq '[.items[] | select(.spec.storageLocation == "default")] | length' "${k}/api/velero/backups.velero.io.json")" == 3 ]] ||
  fail 'complete: a Backup record at the default location was deleted'
require_cleaned 'complete'
cmp -s "${k}/configmap-script" "${pod_script}" || fail 'complete: the staged script is not the reviewed pod script'
manifest="$(cat "${k}/pod.yaml")"
require_text "${manifest}" 'namespace: umami' 'pod manifest'
require_text "${manifest}" 'secretName: umami-db-backup-r2' 'pod manifest'
[[ "$(grep -c 'secretName:' "${k}/pod.yaml")" -eq 1 ]] || fail 'the pod mounts more than one credential'
require_text "${manifest}" 'automountServiceAccountToken: false' 'pod manifest'
require_text "${manifest}" 'value: "platform-backups"' 'pod manifest'
require_text "${manifest}" 'value: "velero/prod"' 'pod manifest'
require_text "${manifest}" 'value: "openbao-snapshots"' 'pod manifest'
printf 'PASS: the removal takes exactly the two prefixes, keeps every other prefix and deletes only the expired previous records\n'

# A rerun after completion finds nothing to remove and no record to delete.
new_case
run_case
first_streams="$(wc -l <"${k}/mc/rm-argv" | tr -d ' ')"
run_case
[[ "${rc}" -eq 0 ]] || fail "rerun: expected exit 0, got ${rc}. stderr: ${err}"
require_text "${out}" 'PREVIOUS_LOCATION_REMOVAL=COMPLETE objects=0 records=0' 'rerun'
require_text "${out}" 'Nothing is left under either prefix' 'rerun'
[[ "$(wc -l <"${k}/mc/rm-argv" | tr -d ' ')" == "${first_streams}" ]] || fail 'rerun: the second run sent removal requests'
printf 'PASS: a rerun after completion removes nothing and reports complete\n'

# Velero's own sync may delete a record first; that is not a failure.
new_case
touch "${k}/raw-notfound"
run_case
[[ "${rc}" -eq 0 ]] || fail "record already gone: expected exit 0, got ${rc}. stderr: ${err}"
printf 'PASS: a record Velero already removed is not a failure\n'

# ---------------------------------------------------------------------------
# Admission and the time window.
# ---------------------------------------------------------------------------
for bad in ref repository event attempt confirmation argument; do
  new_case
  case "${bad}" in
    ref) TEST_REF=refs/heads/feature run_case ;;
    repository) TEST_REPOSITORY=someone/platform run_case ;;
    event) TEST_EVENT=push run_case ;;
    attempt) TEST_ATTEMPT=2 run_case ;;
    confirmation) TEST_CONFIRM=remove run_case ;;
    argument) run_case --confirm ;;
  esac
  require_untouched "admission ${bad}" admission
done
printf 'PASS: only the confirmed first-attempt main dispatch is admitted\n'

for at in 01:30:00 03:00:00 05:45:59; do
  new_case
  epoch "2026-12-15T${at}Z" >"${k}/now"
  run_case
  require_untouched "window ${at}" window
done
for at in 01:29:59 05:46:00; do
  new_case
  epoch "2026-12-15T${at}Z" >"${k}/now"
  # The newest daily backup and snapshot stay within 26 hours of these times.
  edit "${k}/api/openbao/cronjobs.batch.json" ".items[0].status.lastSuccessfulTime = \"$(iso $(($(cat "${k}/now") - 3600)))\""
  edit "${k}/api/velero/backupstoragelocations.velero.io.json" \
    "(.items[] | select(.metadata.name == \"previous\") | .status.lastSyncedTime) = \"$(iso $(($(cat "${k}/now") - 60)))\""
  edit "${k}/api/velero/backups.velero.io.json" \
    "(.items[] | select(.metadata.name == \"velero-daily-full-20261215021700\") | .status.startTimestamp) = \"$(iso $(($(cat "${k}/now") - 3600)))\""
  run_case
  [[ "${rc}" -eq 0 ]] || fail "window ${at}: expected exit 0, got ${rc}. stderr: ${err}"
done
# The window is checked again after the bucket is listed.
new_case
epoch 2026-12-16T01:35:00Z >"${k}/mc/on-list-clock"
run_case
require_refused 'window reached during the run' window
require_records_kept 'window reached during the run'
require_cleaned 'window reached during the run'
printf 'PASS: the run refuses from 01:30 to 05:45 UTC, also when the window opens mid-run\n'

# ---------------------------------------------------------------------------
# Committed configuration.
# ---------------------------------------------------------------------------
for bad in prefix bucket recovery endpoint duplicate; do
  new_case
  case "${bad}" in
    prefix) printf 'data:\n  r2_prefix_velero: velero\n  r2_recovery_bucket: platform-recovery\n' >"${k}/cluster.yaml" ;;
    bucket) sed -i.bak 's/r2_bucket: platform-backups/r2_bucket: other-backups/' "${k}/base.yaml" ;;
    recovery) printf 'data:\n  r2_prefix_velero: velero/prod\n' >"${k}/cluster.yaml" ;;
    endpoint) sed -i.bak 's#r2_endpoint: https://#r2_endpoint: http://#' "${k}/base.yaml" ;;
    duplicate) printf '  r2_prefix_velero: velero/other\n' >>"${k}/cluster.yaml" ;;
  esac
  run_case
  require_untouched "committed ${bad}" committed-configuration
done
printf 'PASS: the committed bucket, prefixes and endpoint must be the reviewed ones\n'

# ---------------------------------------------------------------------------
# Live locations and other writers.
# ---------------------------------------------------------------------------
readonly locations_file='api/velero/backupstoragelocations.velero.io.json'
for bad in read-write prefix unavailable stale-sync endpoint default-unavailable default-bucket missing-previous \
  other-location-parent other-location-child store-root store-snapshots; do
  new_case
  case "${bad}" in
    read-write) filter='(.items[] | select(.metadata.name == "previous") | .spec.accessMode) = "ReadWrite"' ;;
    prefix) filter='(.items[] | select(.metadata.name == "previous") | .spec.objectStorage.prefix) = "velero"' ;;
    unavailable) filter='(.items[] | select(.metadata.name == "previous") | .status.phase) = "Unavailable"' ;;
    stale-sync) filter="(.items[] | select(.metadata.name == \"previous\") | .status.lastSyncedTime) = \"$(iso $((noon - 3600)))\"" ;;
    endpoint) filter='(.items[] | select(.metadata.name == "previous") | .spec.config.s3Url) = "https://elsewhere.example.com"' ;;
    default-unavailable) filter='(.items[] | select(.metadata.name == "default") | .status.phase) = "Unavailable"' ;;
    default-bucket) filter='(.items[] | select(.metadata.name == "default") | .spec.objectStorage.bucket) = "platform-backups"' ;;
    missing-previous) filter='.items |= map(select(.metadata.name != "previous"))' ;;
    other-location-parent) filter='.items += [{metadata:{name:"extra"},spec:{objectStorage:{bucket:"platform-backups",prefix:"velero"}},status:{phase:"Available"}}]' ;;
    other-location-child) filter='.items += [{metadata:{name:"extra"},spec:{objectStorage:{bucket:"platform-backups",prefix:"openbao-snapshots/x"}},status:{phase:"Available"}}]' ;;
    store-root | store-snapshots) filter='.' ;;
  esac
  edit "${k}/${locations_file}" "${filter}"
  case "${bad}" in
    store-root) edit "${k}/api/all/objectstores.barmancloud.cnpg.io.json" '.items += [{spec:{configuration:{destinationPath:"s3://platform-backups"}}}]' ;;
    store-snapshots) edit "${k}/api/all/objectstores.barmancloud.cnpg.io.json" '.items += [{spec:{configuration:{destinationPath:"s3://platform-backups/openbao-snapshots/"}}}]' ;;
  esac
  run_case
  require_refused "location ${bad}" locations early
done
# A location in the same bucket under a sibling prefix is not a writer of either.
new_case
edit "${k}/${locations_file}" '.items += [{metadata:{name:"extra"},spec:{objectStorage:{bucket:"platform-backups",prefix:"velero/prod-archive"}},status:{phase:"Available"}}]'
run_case
[[ "${rc}" -eq 0 ]] || fail "sibling location: expected exit 0, got ${rc}. stderr: ${err}"
new_case
rm -f "${k}/api/all/objectstores.barmancloud.cnpg.io.json"
run_case
require_refused 'unreadable ObjectStores' locations early
printf 'PASS: the previous location must be the reviewed read-only prefix, synced, and nothing else may name either prefix\n'

# ---------------------------------------------------------------------------
# Velero activity.
# ---------------------------------------------------------------------------
for kind in backups restores podvolumebackups podvolumerestores datauploads datadownloads; do
  for phase in InProgress ''; do
    new_case
    if [[ -n "${phase}" ]]; then
      edit "${k}/api/velero/${kind}.velero.io.json" ".items += [{metadata:{name:\"active\"},spec:{},status:{phase:\"${phase}\"}}]"
    else
      edit "${k}/api/velero/${kind}.velero.io.json" '.items += [{metadata:{name:"active"},spec:{}}]'
    fi
    run_case
    require_refused "active ${kind} ${phase:-without phase}" velero-activity early
  done
  new_case
  rm "${k}/api/velero/${kind}.velero.io.json"
  run_case
  require_refused "unreadable ${kind}" velero-activity early
done
for phase in Deleting WaitingForPluginOperations Finalizing; do
  new_case
  edit "${k}/api/velero/backups.velero.io.json" ".items += [{metadata:{name:\"active\"},spec:{storageLocation:\"default\"},status:{phase:\"${phase}\"}}]"
  run_case
  require_refused "backup ${phase}" velero-activity early
done
new_case
edit "${k}/api/velero/backups.velero.io.json" '.items = []'
run_case
require_refused 'empty Backup list' velero-activity early
# A backup that starts while the bucket is listed refuses the removal.
new_case
jq -c '.items += [{metadata:{name:"started"},spec:{storageLocation:"default"},status:{phase:"InProgress"}}]' \
  "${k}/api/velero/backups.velero.io.json" >"${k}/mc/on-list-backups"
run_case
require_refused 'backup started during the run' velero-activity
require_records_kept 'backup started during the run'
require_cleaned 'backup started during the run'
printf 'PASS: any Velero backup, restore or data movement in progress refuses the run\n'

# ---------------------------------------------------------------------------
# Retention of the previous location.
# ---------------------------------------------------------------------------
for bad in unexpired no-expiration label-only spec-only; do
  new_case
  case "${bad}" in
    unexpired) filter='(.items[] | select(.metadata.name == "velero-daily-full-20261122021700") | .status.expiration) = "2026-12-15T12:00:01Z"' ;;
    no-expiration) filter='(.items[] | select(.metadata.name == "velero-daily-full-20261122021700") | .status) |= del(.expiration)' ;;
    label-only) filter='(.items[] | select(.metadata.name == "velero-daily-full-20261122021700") | .spec.storageLocation) = "default"' ;;
    spec-only) filter='(.items[] | select(.metadata.name == "velero-daily-full-20261122021700") | .metadata.labels["velero.io/storage-location"]) = "default"' ;;
  esac
  edit "${k}/api/velero/backups.velero.io.json" "${filter}"
  run_case
  require_refused "retention ${bad}" retention early
done
printf 'PASS: every previous Backup record must be past its expiration\n'

# ---------------------------------------------------------------------------
# A current backup at the recovery location and a current OpenBao snapshot.
# ---------------------------------------------------------------------------
for bad in partially-failed old previous-location none; do
  new_case
  newest='.items[] | select(.metadata.name == "velero-daily-full-20261215021700")'
  case "${bad}" in
    partially-failed) filter="(${newest} | .status.phase) = \"PartiallyFailed\"" ;;
    old) filter="(${newest} | .status.startTimestamp) = \"$(iso $((noon - 26 * 3600 - 1)))\"" ;;
    previous-location) filter="(${newest} | .spec.storageLocation) = \"elsewhere\"" ;;
    none) filter='.items |= map(select(.metadata.labels["velero.io/schedule-name"] != "velero-daily-full" or .spec.storageLocation == "previous"))' ;;
  esac
  edit "${k}/api/velero/backups.velero.io.json" "${filter}"
  run_case
  require_refused "daily backup ${bad}" daily-backup early
done
for bad in old suspended not-required shared-bucket never; do
  new_case
  case "${bad}" in
    old) filter=".items[0].status.lastSuccessfulTime = \"$(iso $((noon - 26 * 3600 - 1)))\"" ;;
    suspended) filter='.items[0].spec.suspend = true' ;;
    not-required) filter='(.items[0].spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "REQUIRE_REMOTE_SNAPSHOT") | .value) = "false"' ;;
    shared-bucket) filter='.items[0].spec.jobTemplate.spec.template.spec.containers[0].command[2] |= gsub("platform-recovery"; "platform-backups")' ;;
    never) filter='.items[0].status = {}' ;;
  esac
  edit "${k}/api/openbao/cronjobs.batch.json" "${filter}"
  run_case
  require_refused "snapshot ${bad}" snapshot-mirror early
done
new_case
edit "${k}/api/umami/objectstores.barmancloud.cnpg.io.json" '.items[0].spec.configuration.destinationPath = "s3://platform-backups/cnpg/other"'
run_case
require_refused 'credential store' credential early
printf 'PASS: a current daily backup, a current OpenBao snapshot and the reviewed credential are required\n'

# ---------------------------------------------------------------------------
# Listing failures and other prefixes.
# ---------------------------------------------------------------------------
for bad in ls-rc error-record error-file-record escaped-key no-umami never-ready; do
  new_case
  case "${bad}" in
    ls-rc) printf '1' >"${k}/mc/ls-rc" ;;
    error-record) printf '{"status":"error","error":{"message":"listing interrupted"}}\n' >>"${k}/mc/bucket" ;;
    # A record that is not a success is refused even when it looks like an object.
    error-file-record) record 'cnpg/coroot-db/coroot-db/base/partial' | sed 's/"status":"success"/"status":"error"/' >>"${k}/mc/bucket" ;;
    escaped-key) record "cnpg/umami-db/odd$(printf '\134')u0026name" >>"${k}/mc/bucket" ;;
    no-umami) grep -v 'cnpg/umami-db/' "${k}/mc/bucket" >"${k}/mc/bucket.next" && mv "${k}/mc/bucket.next" "${k}/mc/bucket" ;;
    never-ready) touch "${k}/never-ready" ;;
  esac
  run_case
  case "${bad}" in
    never-ready) require_refused "listing ${bad}" pod ;;
    *) require_refused "listing ${bad}" listing-before ;;
  esac
  require_cleaned "listing ${bad}"
done
# A folder marker under a removal prefix refuses the whole plan unremoved.
new_case
record 'velero/prod/kopia/' 0 e0 folder >>"${k}/mc/bucket"
run_case
[[ "${rc}" -eq 1 ]] || fail 'folder marker: expected exit 1'
require_text "${err}" 'the removal plan holds an unsafe key' 'folder marker'
[[ -z "$(removed_keys)" ]] || fail 'folder marker: objects were removed'
require_records_kept 'folder marker'
# An object outside the two prefixes that disappears fails the run and keeps the records.
new_case
printf '%s\n' 'cnpg/coroot-db/coroot-db/base/20261214T033000/data.tar' >"${k}/mc/vanish"
run_case
[[ "${rc}" -eq 1 ]] || fail 'vanished object: expected exit 1'
require_text "${err}" 'stage=other-prefixes' 'vanished object'
require_text "${err}" 'missing under cnpg/coroot-db: 1 objects' 'vanished object'
require_records_kept 'vanished object'
require_cleaned 'vanished object'
printf 'PASS: an incomplete listing refuses, and a vanished object outside the prefixes fails the run\n'

# ---------------------------------------------------------------------------
# The bucket refuses removals.
# ---------------------------------------------------------------------------
new_case
printf '%s\n' "${targets[2]}" "${targets[4]}" >"${k}/mc/locked"
run_case
[[ "${rc}" -eq 1 ]] || fail "locked: expected exit 1, got ${rc}"
require_text "${err}" 'PREVIOUS_LOCATION_REMOVAL=PARTIAL removed=4 remaining=2' 'locked'
require_text "${err}" 'removed 4 of 6 listed objects. 1 objects remain under velero/prod/ (4 before) and 1 under openbao-snapshots/ (2 before)' 'locked'
require_text "${err}" 'ObjectLockedByBucketPolicy' 'locked'
require_text "${err}" 'Every Backup record was kept' 'locked'
[[ "$(removed_keys | wc -l | tr -d ' ')" == 4 ]] || fail 'locked: a lock stopped the removal of other objects'
require_records_kept 'locked'
require_cleaned 'locked'
refute_text "${out}" COMPLETE 'locked'
printf 'PASS: a bucket lock is reported with what was and was not removed, and the records are kept\n'

for bad in refused silent appeared; do
  new_case
  case "${bad}" in
    refused) printf '%s\n' "${targets[0]}" >"${k}/mc/refuse" ;;
    silent) touch "${k}/mc/silent" ;;
    appeared) record 'velero/prod/backups/new/velero-backup.json' >"${k}/mc/appear" ;;
  esac
  run_case
  [[ "${rc}" -eq 1 ]] || fail "${bad}: expected exit 1, got ${rc}"
  require_text "${err}" 'PREVIOUS_LOCATION_REMOVAL=PARTIAL' "${bad}"
  require_text "${err}" 'the bucket named no bucket lock. The removal is safe to rerun.' "${bad}"
  require_records_kept "${bad}"
  require_cleaned "${bad}"
done
printf 'PASS: anything the after listing still shows fails the run, whatever mc reported\n'

# ---------------------------------------------------------------------------
# The Backup records.
# ---------------------------------------------------------------------------
for bad in recreate resync no-sync raw-refuse; do
  new_case
  touch "${k}/${bad}"
  run_case
  [[ "${rc}" -eq 1 ]] || fail "records ${bad}: expected exit 1, got ${rc}"
  refute_text "${out}" COMPLETE "records ${bad}"
  case "${bad}" in
    recreate) require_text "${err}" 'recreated after it was deleted' "records ${bad}" ;;
    resync) require_text "${err}" '1 Backup records at the previous location remain after a sync' "records ${bad}" ;;
    no-sync) require_text "${err}" 'Velero did not synchronise the previous location' "records ${bad}" ;;
    raw-refuse) require_text "${err}" 'was not deleted in time' "records ${bad}" ;;
  esac
done
printf 'PASS: records are deleted only by UID and only complete once a later sync leaves none\n'

# ---------------------------------------------------------------------------
# The pod script on its own.
# ---------------------------------------------------------------------------
# pod <bucket> <velero prefix> <snapshot prefix> <command...> sets pod_out and pod_rc.
pod() {
  local bucket="$1" velero="$2" snapshots="$3"
  shift 3
  pod_rc=0
  pod_out="$(PATH="${bin}:${PATH}" FAKE_MC="${k}/mc" FAKE_K="${k}" ENDPOINT="${POD_ENDPOINT:-${endpoint}}" \
    BUCKET="${bucket}" VELERO_PREFIX="${velero}" SNAPSHOT_PREFIX="${snapshots}" REMOVAL_CONFIRM="${POD_CONFIRM-remove-previous-velero-location-data}" \
    WORK_DIR="${k}/work" CREDENTIALS_DIR="${k}/credentials" MC_CONFIG_DIR="${k}/mc-config" SERVE_TIMEOUT=0 \
    sh "${pod_script}" "$@" 2>&1 </dev/null)" || pod_rc=$?
}

new_case
pod platform-backups velero/prod openbao-snapshots serve
[[ "${pod_rc}" -eq 0 ]] || fail "serve: expected exit 0, got ${pod_rc}: ${pod_out}"
require_text "${pod_out}" '==== PREVIOUS LOCATION POD READY ====' 'serve'
[[ "$(cat "${k}/mc/aliases")" == "store AKIDEXAMPLE" ]] || fail 'serve did not store the credential under one alias'
refute_text "${pod_out}" 'secret-value' 'serve: the stored value reached the output'
# Each unreviewed location is refused by its own check, before mc runs at all.
rm -f "${k}/mc/listed"
pod other-backups velero/prod openbao-snapshots snapshot before
[[ "${pod_rc}" -eq 1 ]] || fail 'the pod accepted another bucket'
require_text "${pod_out}" 'the bucket is not the reviewed shared bucket' 'another bucket'
pod platform-backups velero openbao-snapshots snapshot before
[[ "${pod_rc}" -eq 1 ]] || fail 'the pod accepted another Velero prefix'
require_text "${pod_out}" 'the Velero prefix is not the reviewed one' 'another Velero prefix'
pod platform-backups velero/prod openbao-snapshots-old snapshot before
[[ "${pod_rc}" -eq 1 ]] || fail 'the pod accepted another snapshot prefix'
require_text "${pod_out}" 'the snapshot prefix is not the reviewed one' 'another snapshot prefix'
POD_ENDPOINT='http://plain.example.com' pod platform-backups velero/prod openbao-snapshots snapshot before
[[ "${pod_rc}" -eq 1 ]] || fail 'the pod accepted a plain http endpoint'
require_text "${pod_out}" 'the R2 endpoint must be https' 'plain http endpoint'
[[ ! -e "${k}/mc/listed" && ! -e "${k}/mc/forbidden" ]] || fail 'the pod ran mc for an unreviewed location'
for unknown in delete rm purge mirror ''; do
  pod platform-backups velero/prod openbao-snapshots "${unknown}"
  [[ "${pod_rc}" -eq 1 ]] || fail "the pod accepted the command '${unknown}'"
done
pod platform-backups velero/prod openbao-snapshots remove
[[ "${pod_rc}" -eq 1 ]] || fail 'remove ran without a before snapshot'
pod platform-backups velero/prod openbao-snapshots snapshot before
[[ "${pod_rc}" -eq 0 ]] || fail "snapshot: expected exit 0: ${pod_out}"
POD_CONFIRM='' pod platform-backups velero/prod openbao-snapshots remove
[[ "${pod_rc}" -eq 1 && -z "$(removed_keys)" ]] || fail 'remove ran without the confirmation'
# A complete plan with one unsafe or foreign key removes nothing at all.
for bad in 'velero/prod/../cnpg/umami-db/x' 'velero/prod//x' 'cnpg/umami-db/x' 'velero/prod-archive/keep' "${targets[0]}"; do
  pod platform-backups velero/prod openbao-snapshots snapshot before
  printf '%s\t100\te1\t2026-11-01T00:00:00Z\n' "${bad}" >>"${k}/work/before.targets"
  pod platform-backups velero/prod openbao-snapshots remove
  [[ "${pod_rc}" -eq 1 && -z "$(removed_keys)" ]] || fail "an unsafe plan line '${bad}' caused a removal"
  require_text "${pod_out}" 'nothing was removed' "unsafe plan '${bad}'"
done
cases_run=$((cases_run + 1))
printf 'PASS: the pod script refuses unreviewed locations, unknown commands and any unsafe plan\n'

# The pod script removes only listed objects. Every mc invocation must be one of
# these, and the removal never recursive, so a later edit cannot widen it quietly.
invocations="$(grep -v -e '^ *#' -e '^for tool in ' "${pod_script}" | grep -oE '(^|[^A-Za-z_"])mc [a-z]+( set)?' | sed -E 's/^[^m]*//' | sort -u)"
[[ "${invocations}" == $'mc alias set\nmc ls\nmc rm' ]] ||
  fail "the pod script runs mc commands other than alias set, ls and rm: ${invocations}"
[[ "$(grep -v '^ *#' "${pod_script}" | grep -oE 'mc rm [^<]*' | sort -u)" == 'mc rm --json --force --stdin ' ]] ||
  fail 'the pod script removes with flags other than --json --force --stdin'
if grep -qE -- 'velero +backup +delete|--purge|--bypass|--versions|delete +backups?(\.velero\.io)? ' \
  < <(grep -hv '^ *#' "${pod_script}" "${runner}"); then
  fail 'the removal scripts contain a velero CLI deletion, a version bypass or an unconditional Backup deletion'
fi
printf 'PASS: the pod script only runs mc alias set, mc ls and mc rm --json --force --stdin\n'

# The pinned images are the ones the Wedding backup proofs run.
for image in mc_image tools_image; do
  ours="$(sed -n "s/^readonly ${image}='\\([^']*\\)'\$/\\1/p" "${runner}")"
  theirs="$(sed -n "s/^readonly ${image}='\\([^']*\\)'\$/\\1/p" "${image_reference}")"
  [[ -n "${ours}" && "${ours}" == "${theirs}" ]] || fail "${image} differs from the reviewed pinned image"
done
printf 'PASS: the removal pins the same images as the Wedding backup proofs\n'

# ---------------------------------------------------------------------------
# The workflow.
# ---------------------------------------------------------------------------
[[ "$(yq -r '.on | keys | join(",")' "${workflow}")" == workflow_dispatch ]] || fail 'the workflow has a trigger other than workflow_dispatch'
[[ "$(yq -o=json -I=0 '.permissions' "${workflow}")" == '{}' ]] || fail 'the workflow grants top-level permissions'
[[ "$(yq -o=json -I=0 '.jobs.removal.permissions' "${workflow}")" == '{"contents":"read"}' ]] || fail 'the job grants more than contents: read'
[[ "$(yq -r '.jobs.removal.environment' "${workflow}")" == prod ]] || fail 'the job does not run in the prod environment'
[[ "$(yq -r '.concurrency.group' "${workflow}") $(yq -r '.concurrency["cancel-in-progress"]' "${workflow}")" == 'prod-deploy false' ]] ||
  fail 'the workflow does not queue behind production deploys'
# shellcheck disable=SC2016 # A literal GitHub expression, not a shell one.
[[ "$(yq -r '.jobs.removal.steps[1].with.ref' "${workflow}") $(yq -r '.jobs.removal.steps[1].with["persist-credentials"]' "${workflow}")" == '${{ github.sha }} false' ]] ||
  fail 'the workflow does not check out the dispatched revision without credentials'
[[ "$(yq -r '[.jobs.removal.steps[] | select(.env.KUBE_CONFIG)] | length' "${workflow}")" == 1 ]] ||
  fail 'the production kubeconfig reaches more than one step'
require_text "$(yq -r '.jobs.removal.steps[-1].run' "${workflow}")" 'bash scripts/remove-previous-velero-location.sh --remove-confirmed' 'workflow'
workflow_guard="$(yq -r '.jobs.removal.steps[0].run' "${workflow}")"
for change in none ref repository event workflow attempt runner confirmation; do
  new_case
  rc=0
  env_ref=refs/heads/main repository=devantler-tech/platform event=workflow_dispatch attempt=1 runner_env=github-hosted
  workflow_ref='devantler-tech/platform/.github/workflows/remove-previous-velero-location.yaml@refs/heads/main'
  confirm=remove-previous-velero-location-data
  case "${change}" in
    ref) env_ref=refs/heads/feature ;;
    repository) repository=someone/platform ;;
    event) event=push ;;
    workflow) workflow_ref='devantler-tech/platform/.github/workflows/other.yaml@refs/heads/main' ;;
    attempt) attempt=2 ;;
    runner) runner_env=self-hosted ;;
    confirmation) confirm=remove ;;
  esac
  GITHUB_REPOSITORY="${repository}" GITHUB_EVENT_NAME="${event}" GITHUB_REF="${env_ref}" \
    GITHUB_WORKFLOW_REF="${workflow_ref}" GITHUB_RUN_ATTEMPT="${attempt}" RUNNER_ENVIRONMENT="${runner_env}" \
    CONFIRM="${confirm}" bash -c "${workflow_guard}" >"${k}/guard-out" 2>"${k}/guard-err" || rc=$?
  if [[ "${change}" == none ]]; then
    [[ "${rc}" == 0 ]] || fail "the workflow guard refused the confirmed main dispatch: $(cat "${k}/guard-err")"
  else
    [[ "${rc}" == 2 ]] || fail "the workflow guard admitted a changed ${change}"
    require_text "$(cat "${k}/guard-err")" 'PREVIOUS_LOCATION_REMOVAL=REFUSED stage=dispatch' "workflow ${change}"
  fi
done
printf 'PASS: the workflow is a dispatch-only, first-attempt main job with read-only repository access\n'

printf '\nAll %s cases passed.\n' "${cases_run}"
