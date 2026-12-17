#!/usr/bin/env bash

# Remove the earlier Velero location's data from the shared backup bucket once
# its retention has passed, then its Backup records (#7762, step 1).
#
# Since the switch to the recovery bucket, the read-only `previous` location
# keeps the earlier backups and Kopia repositories under the shared bucket's
# Velero prefix, and the shared bucket still holds the earlier copies of the
# daily OpenBao snapshots. Velero deletes nothing in a read-only location, so
# this removes both prefixes explicitly. Every other prefix in the shared bucket
# keeps its data.
#
# WHAT IT DOES, in order, refusing at the first thing it cannot prove:
#   1. Requires the confirmed first-attempt main dispatch, and a time outside
#      01:30-05:45 UTC, when the nightly backups run.
#   2. Reads the committed bootstrap ConfigMaps and requires the reviewed shared
#      bucket, Velero prefix and recovery bucket.
#   3. Requires the live `previous` location to be that read-only prefix and
#      recently synchronised, the `default` location to be the recovery bucket
#      and Available, and no other backup location or Barman ObjectStore to name
#      either prefix.
#   4. Requires no Velero Backup, Restore, PodVolumeBackup, PodVolumeRestore,
#      DataUpload or DataDownload in progress; every Backup record at `previous`
#      past its expiration; the newest daily-full Backup Completed at `default`
#      within 26 hours; and the OpenBao snapshot CronJob, which mirrors to the
#      recovery bucket, successful within 26 hours.
#   5. Starts one pod beside the shared credential, proven by the Umami
#      ObjectStore (scripts/remove-previous-velero-location-pod.sh), and lists
#      the whole bucket.
#   6. Removes exactly the objects listed under the two prefixes, one request per
#      object, then lists the bucket again. Both prefixes must list no objects,
#      and every object listed outside them before must still be listed.
#   7. Only then deletes the Backup records at `previous`, each one conditional
#      on its UID, with kubectl. Velero's own sync deletes Completed and
#      PartiallyFailed records whose backup left the store; Failed ones stay
#      until removed here. Waits for one more sync and requires none to remain.
#
# Every step is safe to rerun: an empty prefix is not an error, and a record
# that is already gone is not one either. If the bucket refuses a removal, for
# example under a bucket lock, the run reports how many objects were removed
# and how many remain, keeps every Backup record, and fails.
#
# Exit status: 0 complete, 1 refused, failed or incomplete.

set -euo pipefail

readonly context='admin@prod'
readonly velero_namespace='velero'
readonly previous_location='previous'
readonly daily_schedule='velero-daily-full'
readonly snapshot_namespace='openbao'
readonly snapshot_cronjob='vault-snapshot'
readonly shared_namespace='umami'
readonly shared_reference_store='umami-db'
readonly shared_reference_prefix='cnpg/umami-db'
readonly shared_secret='umami-db-backup-r2'
readonly reviewed_shared_bucket='platform-backups'
readonly reviewed_velero_prefix='velero/prod'
readonly reviewed_recovery_bucket='platform-recovery'
readonly reviewed_recovery_prefix='velero-recovery'
readonly snapshot_prefix='openbao-snapshots'
readonly confirm_phrase='remove-previous-velero-location-data'
readonly ready_marker='==== PREVIOUS LOCATION POD READY ===='
# How recent the newest daily backup and OpenBao snapshot must be, and how
# recently Velero must have synchronised the `previous` location.
readonly max_backup_age=$((26 * 3600))
readonly max_sync_age=900
# The digest-pinned images the Wedding backup proofs and the OpenBao snapshot
# mirror already run; the test asserts they stay identical.
readonly mc_image='quay.io/minio/aistor/mc:RELEASE.2026-03-12T04-18-55Z@sha256:6c33dc0fbf65c362be95003cd010ed95a41c556500833ea139f86de40c4c4e9f'
readonly tools_image='docker.io/library/busybox:1.38.0-musl@sha256:80e38f9a1b39188b8bdb28879178edb322a4402b081a9aedda1924609decd6f6'

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly root_dir
readonly pod_script="${root_dir}/scripts/remove-previous-velero-location-pod.sh"

kubectl_bin="${KUBECTL:-kubectl}"
readonly kubectl_bin
poll_interval="${REMOVAL_POLL_INTERVAL:-10}"
poll_limit="${REMOVAL_POLL_LIMIT:-60}"
readonly poll_interval poll_limit

work_dir="$(mktemp -d "${REMOVAL_WORK_DIR:-${TMPDIR:-/tmp}}/previous-velero-location.XXXXXXXX")"
readonly work_dir
# Cleanup removes only what this run created, never a same-named object it found.
created=()
name=''
# Invoked by the EXIT trap below. shellcheck reports this trap-only handler as
# unused (SC2329 on 0.11) or unreachable (SC2317 on the older CI runner); the
# test suite asserts the deletions actually happen.
# shellcheck disable=SC2317,SC2329
cleanup() {
  local entry
  for entry in ${created[@]+"${created[@]}"}; do
    kube "${shared_namespace}" delete "${entry}" "${name}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
  done
  rm -rf "${work_dir}"
}
trap cleanup EXIT

stage='admission'
fail() {
  printf 'PREVIOUS_LOCATION_REMOVAL=REFUSED stage=%s\n' "${stage}" >&2
  printf 'remove-previous-velero-location: %s\n' "$1" >&2
  exit 1
}

[[ "$#" -eq 1 && "$1" == '--remove-confirmed' ]] ||
  fail 'refusing to run: use --remove-confirmed from the confirmed main dispatch. Nothing has been touched.'
[[ "${GITHUB_ACTIONS:-}" == true && "${GITHUB_REPOSITORY:-}" == devantler-tech/platform &&
  "${GITHUB_EVENT_NAME:-}" == workflow_dispatch && "${GITHUB_REF:-}" == refs/heads/main &&
  "${GITHUB_RUN_ATTEMPT:-}" == 1 && "${GITHUB_RUN_ID:-}" =~ ^[0-9]+$ &&
  "${PREVIOUS_LOCATION_REMOVAL_CONFIRM:-}" == "${confirm_phrase}" ]] ||
  fail 'removal requires the confirmed first-attempt main dispatch; nothing has been touched'

name="previous-velero-location-${GITHUB_RUN_ID}"
readonly name
[[ "${#name}" -le 63 ]] || fail 'the run identifier is too long for a pod name'

# kube <namespace> <kubectl arguments...>
kube() {
  local namespace="$1"
  shift
  "${kubectl_bin}" --context "${context}" --namespace "${namespace}" --request-timeout=20s "$@"
}

# kube_all <kubectl arguments...> reads across every namespace.
kube_all() {
  "${kubectl_bin}" --context "${context}" --request-timeout=20s "$@"
}

now() {
  local value
  value="$(date -u +%s)" || fail 'could not read the clock'
  [[ "${value}" =~ ^[0-9]+$ ]] || fail 'the clock did not return epoch seconds'
  printf '%s' "${value}"
}

# require_window refuses from 01:30 to 05:45 UTC inclusive. The daily Velero
# backup, the database base backups in the shared bucket and the OpenBao
# snapshot all run in that window.
require_window() {
  local minute
  minute=$((($(now) % 86400) / 60))
  ((minute < 90 || minute > 345)) ||
    fail 'refusing between 01:30 and 05:45 UTC, when the nightly backups run; nothing more has been touched'
}

stage='window'
require_window

# The committed bootstrap ConfigMaps name the buckets, the Velero prefix and the
# R2 endpoint. The cluster value overrides the base value, as Flux substitutes
# them. A live value is not trusted on its own: a credential is about to be
# handed to that endpoint, and objects removed from that bucket.
stage='committed-configuration'
base_config="${REMOVAL_BASE_CONFIG:-${root_dir}/k8s/bases/bootstrap/config-map.yaml}"
cluster_config="${REMOVAL_CLUSTER_CONFIG:-${root_dir}/k8s/clusters/prod/bootstrap/config-map.yaml}"
committed() {
  local file values
  for file in "${cluster_config}" "${base_config}"; do
    [[ -r "${file}" ]] || fail "could not read ${file#"${root_dir}"/}"
    values="$(sed -n "s/^  $1: *//p" "${file}")" || fail "could not read the committed $1"
    [[ "${values}" != *$'\n'* ]] || fail "a bootstrap ConfigMap commits $1 more than once"
    if [[ -n "${values}" ]]; then
      printf '%s' "${values}"
      return 0
    fi
  done
  fail "the bootstrap ConfigMaps do not commit $1"
}
endpoint="$(committed r2_endpoint)"
shared_bucket="$(committed r2_bucket)"
velero_prefix="$(committed r2_prefix_velero)"
recovery_bucket="$(committed r2_recovery_bucket)"
recovery_prefix="$(committed r2_recovery_prefix_velero)"
readonly endpoint shared_bucket velero_prefix recovery_bucket recovery_prefix
[[ "${endpoint}" =~ ^https://[a-z0-9][a-z0-9.-]*$ ]] ||
  fail 'the committed R2 endpoint is not an https URL with a bare host'
[[ "${shared_bucket}" == "${reviewed_shared_bucket}" && "${velero_prefix}" == "${reviewed_velero_prefix}" ]] ||
  fail 'the committed shared bucket or Velero prefix is not the reviewed one'
[[ "${recovery_bucket}" == "${reviewed_recovery_bucket}" && "${recovery_prefix}" == "${reviewed_recovery_prefix}" &&
  "${recovery_bucket}" != "${shared_bucket}" ]] ||
  fail 'the committed recovery bucket is not the reviewed one, separate from the shared bucket'

# Shared jq definitions. Timestamps are compared with the clock read above, never
# jq's own, so the run is judged against one time.
# shellcheck disable=SC2016 # jq, not the shell, expands these names.
readonly jq_defs='
  def epoch: sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601;
  def recent($now; $limit): type == "string" and (epoch as $at | $now - $at >= -300 and $now - $at <= $limit);
  def overlaps($path; $target): ($path | ltrimstr("/") | rtrimstr("/")) as $p |
    $p == "" or $p == $target or ($p | startswith($target + "/")) or ($target | startswith($p + "/"));
'

# require_locations refuses unless `previous` is exactly the reviewed read-only
# prefix and was synchronised recently, so its Backup records reflect the store;
# `default` is the Available recovery location; and nothing else names either
# prefix of the shared bucket.
require_locations() {
  local at
  at="$(now)"
  kube "${velero_namespace}" get backupstoragelocations.velero.io -o json >"${work_dir}/locations.json" 2>/dev/null ||
    fail 'could not list the Velero backup locations'
  jq -e --arg bucket "${shared_bucket}" --arg prefix "${velero_prefix}" --arg endpoint "${endpoint}" \
    --argjson now "${at}" --argjson sync "${max_sync_age}" "${jq_defs}"'
    [.items[] | select(.metadata.name == "previous")] |
    length == 1 and (.[0] |
      .metadata.deletionTimestamp == null and
      .spec.objectStorage.bucket == $bucket and .spec.objectStorage.prefix == $prefix and
      .spec.accessMode == "ReadOnly" and (.spec.default // false) == false and
      .spec.config.s3Url == $endpoint and
      .status.phase == "Available" and (.status.lastSyncedTime | recent($now; $sync)))
  ' "${work_dir}/locations.json" >/dev/null 2>&1 ||
    fail 'the previous location is not the reviewed read-only prefix, Available and synchronised within 15 minutes'
  jq -e --arg bucket "${recovery_bucket}" --arg prefix "${recovery_prefix}" '
    [.items[] | select(.metadata.name == "default")] |
    length == 1 and (.[0] |
      .metadata.deletionTimestamp == null and
      .spec.objectStorage.bucket == $bucket and .spec.objectStorage.prefix == $prefix and
      (.spec.accessMode // "ReadWrite") == "ReadWrite" and .spec.default == true and
      .status.phase == "Available")
  ' "${work_dir}/locations.json" >/dev/null 2>&1 ||
    fail 'the default location is not the Available recovery location'
  jq -e --arg bucket "${shared_bucket}" --arg velero "${velero_prefix}" --arg snapshots "${snapshot_prefix}" "${jq_defs}"'
    (.items | type == "array") and
    ([.items[] | select(.metadata.name != "previous" and .spec.objectStorage.bucket == $bucket) |
      (.spec.objectStorage.prefix // "") | select(overlaps(.; $velero) or overlaps(.; $snapshots))] | length == 0)
  ' "${work_dir}/locations.json" >/dev/null 2>&1 ||
    fail 'another Velero location names a removal prefix of the shared bucket'
  kube_all get objectstores.barmancloud.cnpg.io --all-namespaces -o json >"${work_dir}/stores.json" 2>/dev/null ||
    fail 'could not list every ObjectStore'
  jq -e --arg root "s3://${shared_bucket}" --arg velero "${velero_prefix}" --arg snapshots "${snapshot_prefix}" "${jq_defs}"'
    (.items | type == "array") and
    ([.items[].spec | .. | strings | select(. == $root or startswith($root + "/")) | ltrimstr($root) |
      select(overlaps(.; $velero) or overlaps(.; $snapshots))] | length == 0)
  ' "${work_dir}/stores.json" >/dev/null 2>&1 ||
    fail 'an ObjectStore names a removal prefix of the shared bucket'
}

# require_velero_idle refuses while any Velero operation is in progress. A phase
# outside the terminal set, including none yet, is in progress. The Backup list
# must not be empty: the daily schedule always leaves records, so an empty
# answer is a failed read, not an idle cluster.
require_velero_idle() {
  local kind terminal
  for kind in backups restores podvolumebackups podvolumerestores datauploads datadownloads; do
    case "${kind}" in
      backups | restores) terminal='["Completed","PartiallyFailed","Failed","FailedValidation"]' ;;
      *) terminal='["Completed","Failed","Canceled"]' ;;
    esac
    kube "${velero_namespace}" get "${kind}.velero.io" -o json >"${work_dir}/${kind}.json" 2>/dev/null ||
      fail "could not list the Velero ${kind}"
    jq -e --argjson terminal "${terminal}" --arg kind "${kind}" '
      (.items | type == "array") and
      ($kind != "backups" or (.items | length > 0)) and
      ([.items[] | select((.status.phase // "") as $phase | $terminal | index($phase) | not)] | length == 0)
    ' "${work_dir}/${kind}.json" >/dev/null 2>&1 ||
      fail "Velero ${kind} are in progress, or the list could not be read"
  done
}

# previous_records <backups.json> prints the Backup records at `previous`. A
# record whose label and spec disagree about the location refuses the run.
previous_records() {
  jq -e '
    [.items[] | select(.spec.storageLocation == "previous" or .metadata.labels["velero.io/storage-location"] == "previous")] |
    if all(.spec.storageLocation == "previous" and .metadata.labels["velero.io/storage-location"] == "previous")
    then . else error("inconsistent location") end
  ' "$1" 2>/dev/null
}

# require_expired refuses until every Backup record at `previous` is past its
# expiration. A record without one is never treated as expired.
require_expired() {
  local at summary
  at="$(now)"
  previous_records "${work_dir}/backups.json" >"${work_dir}/previous.json" ||
    fail 'a Backup record names the previous location in its label or its spec, but not both'
  summary="$(jq -r --argjson now "${at}" "${jq_defs}"'
    [length, ([.[] | select((.status.expiration | type == "string" and epoch < $now) | not)] | length),
      ([.[] | .status.expiration // empty] | max // "none")] | @tsv
  ' "${work_dir}/previous.json")" || fail 'could not read the Backup expirations'
  IFS=$'\t' read -r previous_total unexpired latest <<<"${summary}"
  printf 'Backup records at the previous location: %s, not yet expired: %s, latest expiration: %s\n' \
    "${previous_total}" "${unexpired}" "${latest}"
  [[ "${unexpired}" == 0 ]] ||
    fail "${unexpired} Backup records at the previous location have not passed their expiration"
}

# require_daily_backup refuses unless the newest daily-full Backup is a Completed
# backup at the default location that started within 26 hours.
require_daily_backup() {
  local at
  at="$(now)"
  jq -e --arg schedule "${daily_schedule}" --argjson now "${at}" --argjson age "${max_backup_age}" "${jq_defs}"'
    [.items[] | select(.metadata.labels["velero.io/schedule-name"] == $schedule)] |
    sort_by((.status.startTimestamp // .metadata.creationTimestamp) | epoch) | last |
    . != null and .metadata.deletionTimestamp == null and
    .spec.storageLocation == "default" and .status.phase == "Completed" and
    (.status.startTimestamp | recent($now; $age))
  ' "${work_dir}/backups.json" >/dev/null 2>&1 ||
    fail 'the newest daily-full backup is not a Completed backup at the default location from the last 26 hours'
}

# require_snapshot_mirror refuses unless the OpenBao snapshot CronJob mirrors to
# the recovery bucket, requires that mirror, and succeeded within 26 hours. The
# earlier copies in the shared bucket are then not the newest ones.
require_snapshot_mirror() {
  local at
  at="$(now)"
  kube "${snapshot_namespace}" get cronjobs.batch "${snapshot_cronjob}" -o json >"${work_dir}/snapshot.json" 2>/dev/null ||
    fail 'could not read the OpenBao snapshot CronJob'
  jq -e --arg remote "backup/${recovery_bucket}/${snapshot_prefix}" --arg shared "/${shared_bucket}/${snapshot_prefix}" \
    --argjson now "${at}" --argjson age "${max_backup_age}" "${jq_defs}"'
    .metadata.deletionTimestamp == null and (.spec.suspend // false) == false and
    ([.spec.jobTemplate.spec.template.spec.containers[]? | select(.name == "mirror")] |
      length == 1 and (.[0] |
        ([.env[]? | select(.name == "REQUIRE_REMOTE_SNAPSHOT") | .value] == ["true"]) and
        (((.command // []) + (.args // [])) | join("\n") | contains($remote) and (contains($shared) | not)))) and
    (.status.lastSuccessfulTime | recent($now; $age))
  ' "${work_dir}/snapshot.json" >/dev/null 2>&1 ||
    fail 'the OpenBao snapshot CronJob has not mirrored to the recovery bucket successfully within 26 hours'
}

# require_store <namespace> <store> <destination> <secret> refuses unless the
# live ObjectStore writes to the reviewed destination through exactly the
# reviewed Secret keys the pod mounts, at the committed endpoint.
require_store() {
  local namespace="$1" store="$2" destination="$3" secret="$4"
  kube "${namespace}" get objectstores.barmancloud.cnpg.io "${store}" -o json >"${work_dir}/store.json" 2>/dev/null ||
    fail "could not read the ${store} ObjectStore"
  jq -e --arg path "${destination}" --arg endpoint "${endpoint}" --arg secret "${secret}" '
    .metadata.deletionTimestamp == null and
    .spec.configuration.destinationPath == $path and
    .spec.configuration.endpointURL == $endpoint and
    .spec.configuration.s3Credentials.accessKeyId == {name:$secret,key:"ACCESS_KEY_ID"} and
    .spec.configuration.s3Credentials.secretAccessKey == {name:$secret,key:"SECRET_ACCESS_KEY"}
  ' "${work_dir}/store.json" >/dev/null 2>&1 ||
    fail "the ${store} ObjectStore is not wired to the reviewed destination and credential"
}

stage='locations'
require_locations
stage='velero-activity'
require_velero_idle
stage='retention'
require_expired
stage='daily-backup'
require_daily_backup
stage='snapshot-mirror'
require_snapshot_mirror
# The Umami store proves which Secret holds the credential for the shared
# bucket. Its own catalogue is listed and must keep every object.
stage='credential'
require_store "${shared_namespace}" "${shared_reference_store}" "s3://${shared_bucket}/${shared_reference_prefix}" "${shared_secret}"

start_pod() {
  local manifest
  kube "${shared_namespace}" create configmap "${name}" --from-file="removal.sh=${pod_script}" >/dev/null ||
    fail 'could not stage the removal script'
  created+=(configmap)

  # The heredoc is quoted, so nothing in it expands, and each placeholder is
  # replaced by a value validated above. Every one of those values is restricted
  # to characters that cannot end a YAML string or act as a replacement pattern
  # (no quote, newline, backslash or `&`), which is what keeps the unquoted
  # replacements below portable across bash 3.2 and 5.2.
  manifest="$(
    cat <<'MANIFEST'
apiVersion: v1
kind: Pod
metadata:
  name: __NAME__
  namespace: __NAMESPACE__
  labels:
    app.kubernetes.io/name: previous-velero-location-removal
    app.kubernetes.io/managed-by: remove-previous-velero-location
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  activeDeadlineSeconds: 14400
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    fsGroup: 65532
    seccompProfile:
      type: RuntimeDefault
  volumes:
    - name: tools
      emptyDir:
        sizeLimit: 8Mi
    - name: script
      configMap:
        name: __NAME__
    - name: credential
      secret:
        secretName: __SECRET__
        items:
          - key: ACCESS_KEY_ID
            path: ACCESS_KEY_ID
          - key: SECRET_ACCESS_KEY
            path: SECRET_ACCESS_KEY
    - name: work
      emptyDir:
        sizeLimit: 2Gi
    # `mc alias set` writes the credential into its config directory. Keep that
    # in memory so the key never lands on node storage.
    - name: mc-config
      emptyDir:
        medium: Memory
        sizeLimit: 1Mi
  initContainers:
    - name: install-tools
      image: __TOOLS_IMAGE__
      command:
        - /bin/sh
        - -ec
        - cp /bin/busybox /tools/busybox; /tools/busybox --install -s /tools
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
      resources:
        requests:
          cpu: 10m
          memory: 8Mi
        limits:
          cpu: 100m
          memory: 32Mi
      volumeMounts:
        - name: tools
          mountPath: /tools
  containers:
    - name: removal
      image: __IMAGE__
      command: ["/tools/sh", "/removal/removal.sh", "serve"]
      securityContext:
        runAsNonRoot: true
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
      env:
        - name: PATH
          value: /tools:/usr/local/bin:/usr/bin:/bin
        - name: ENDPOINT
          value: "__ENDPOINT__"
        - name: BUCKET
          value: "__BUCKET__"
        - name: VELERO_PREFIX
          value: "__VELERO_PREFIX__"
        - name: SNAPSHOT_PREFIX
          value: "__SNAPSHOT_PREFIX__"
        - name: REMOVAL_CONFIRM
          value: "__REMOVAL_CONFIRM__"
        - name: CREDENTIALS_DIR
          value: /credentials
        - name: WORK_DIR
          value: /work
        - name: MC_CONFIG_DIR
          value: /mc-config
      resources:
        requests:
          cpu: 100m
          memory: 128Mi
        limits:
          memory: 1Gi
      volumeMounts:
        - name: tools
          mountPath: /tools
          readOnly: true
        - name: script
          mountPath: /removal
          readOnly: true
        - name: credential
          mountPath: /credentials
          readOnly: true
        - name: work
          mountPath: /work
        - name: mc-config
          mountPath: /mc-config
MANIFEST
  )"
  manifest="${manifest//__NAME__/${name}}"
  manifest="${manifest//__NAMESPACE__/${shared_namespace}}"
  manifest="${manifest//__IMAGE__/${mc_image}}"
  manifest="${manifest//__TOOLS_IMAGE__/${tools_image}}"
  manifest="${manifest//__SECRET__/${shared_secret}}"
  manifest="${manifest//__ENDPOINT__/${endpoint}}"
  manifest="${manifest//__BUCKET__/${shared_bucket}}"
  manifest="${manifest//__VELERO_PREFIX__/${velero_prefix}}"
  manifest="${manifest//__SNAPSHOT_PREFIX__/${snapshot_prefix}}"
  manifest="${manifest//__REMOVAL_CONFIRM__/${confirm_phrase}}"

  printf '%s\n' "${manifest}" | kube "${shared_namespace}" create -f - >/dev/null ||
    fail 'could not start the removal pod'
  created+=(pod)
}

# wait_ready waits for the pod to store its credential.
wait_ready() {
  local phase='' attempt
  for ((attempt = 0; attempt < poll_limit; attempt++)); do
    phase="$(kube "${shared_namespace}" get pod "${name}" -o 'jsonpath={.status.phase}')" || phase=''
    [[ "${phase}" == Succeeded || "${phase}" == Failed ]] && break
    if [[ "${phase}" == Running ]] &&
      kube "${shared_namespace}" logs "pod/${name}" -c removal 2>/dev/null | grep -xF "${ready_marker}" >/dev/null; then
      return 0
    fi
    sleep "${poll_interval}"
  done
  kube "${shared_namespace}" logs "pod/${name}" -c removal 2>/dev/null | grep '^previous-location-pod: ' >&2 || true
  fail "the removal pod never became ready (phase '${phase:-unknown}')"
}

# in_pod <timeout> <command...> runs one command of the pod script.
in_pod() {
  local timeout="$1"
  shift
  "${kubectl_bin}" --context "${context}" --namespace "${shared_namespace}" --request-timeout="${timeout}" \
    exec -i "${name}" -c removal -- /tools/sh /removal/removal.sh "$@" </dev/null
}

# collect <pod file> copies one of the pod's summaries.
collect() {
  "${kubectl_bin}" --context "${context}" --namespace "${shared_namespace}" --request-timeout=5m \
    exec "${name}" -c removal -- cat "/work/$1" >"${work_dir}/$1" ||
    fail "could not collect $1 from the pod"
}

# field <file> <kind> <name> prints the count a summary records, or fails.
field() {
  local value
  value="$(awk -F '\t' -v kind="$2" -v name="$3" '$1 == kind && $2 == name { print $3; found++ } END { if (found != 1) exit 1 }' "$1")" ||
    fail "the ${1##*/} summary does not record exactly one $2 $3"
  [[ "${value}" =~ ^[0-9]+$ ]] || fail "the ${1##*/} summary records a malformed $2 $3"
  printf '%s' "${value}"
}

stage='pod'
start_pod
wait_ready

stage='listing-before'
in_pod 45m snapshot before || fail 'the pod could not list the shared bucket'
collect before.summary
velero_before="$(field "${work_dir}/before.summary" target "${velero_prefix}/")"
snapshots_before="$(field "${work_dir}/before.summary" target "${snapshot_prefix}/")"
kept_before="$(field "${work_dir}/before.summary" kept-total all)"
# The listing must see the credential's own catalogue, so an empty answer is
# never mistaken for an empty bucket.
umami_before="$(field "${work_dir}/before.summary" kept "${shared_reference_prefix}")"
((umami_before > 0)) || fail "the listing shows no objects under ${shared_reference_prefix}"
printf 'Before: %s objects under %s/, %s under %s/, %s elsewhere in the shared bucket\n' \
  "${velero_before}" "${velero_prefix}" "${snapshots_before}" "${snapshot_prefix}" "${kept_before}"
awk -F '\t' '$1 == "kept" { printf "  kept prefix %s: %s objects\n", $2, $3 }' "${work_dir}/before.summary"

planned=$((velero_before + snapshots_before))
lock_answers=0
failed_streams=0
if ((planned > 0)); then
  # Conditions can change while the bucket is listed: check them again.
  stage='window'
  require_window
  stage='velero-activity'
  require_velero_idle
  stage='retention'
  require_expired
  stage='removal'
  in_pod 3h remove || fail 'the removal command failed before it reported'
  collect removal.summary
  lock_answers="$(field "${work_dir}/removal.summary" removal lock-answers)"
  failed_streams="$(field "${work_dir}/removal.summary" removal failed-streams)"
else
  printf 'Nothing is left under either prefix; continuing with the Backup records.\n'
fi

stage='listing-after'
in_pod 45m snapshot after || fail 'the pod could not list the shared bucket after the removal'
collect after.summary
in_pod 15m compare || fail 'the pod could not compare the objects outside the two prefixes'
collect compare.summary
velero_after="$(field "${work_dir}/after.summary" target "${velero_prefix}/")"
snapshots_after="$(field "${work_dir}/after.summary" target "${snapshot_prefix}/")"
kept_after="$(field "${work_dir}/after.summary" kept-total all)"
missing="$(field "${work_dir}/compare.summary" missing all)"
umami_after="$(field "${work_dir}/after.summary" kept "${shared_reference_prefix}")"
printf 'After: %s objects under %s/, %s under %s/, %s elsewhere in the shared bucket\n' \
  "${velero_after}" "${velero_prefix}" "${snapshots_after}" "${snapshot_prefix}" "${kept_after}"
awk -F '\t' -v before_file="${work_dir}/before.summary" '
  BEGIN { while ((getline line < before_file) > 0) { split(line, f, "\t"); if (f[1] == "kept") before[f[2]] = f[3] } }
  $1 == "kept" { seen[$2] = 1; printf "  kept prefix %s: %s objects before, %s after\n", $2, before[$2] + 0, $3 }
  END { for (p in before) if (!(p in seen)) printf "  kept prefix %s: %s objects before, 0 after\n", p, before[p] }' \
  "${work_dir}/after.summary"

# An object outside the two prefixes that is gone afterwards fails the run, even
# though the removal plan could not name it.
stage='other-prefixes'
if ((missing > 0 || umami_after == 0)); then
  awk -F '\t' '$1 == "missing-in" { printf "  missing under %s: %s objects\n", $2, $3 }' "${work_dir}/compare.summary" >&2
  fail "${missing} objects listed outside the two prefixes before the removal are missing afterwards; the Backup records were kept"
fi

stage='removal'
remaining=$((velero_after + snapshots_after))
if ((remaining > 0)); then
  printf 'PREVIOUS_LOCATION_REMOVAL=PARTIAL removed=%s remaining=%s lock-answers=%s failed-streams=%s\n' \
    "$((planned > remaining ? planned - remaining : 0))" "${remaining}" "${lock_answers}" "${failed_streams}" >&2
  printf 'remove-previous-velero-location: removed %s of %s listed objects. %s objects remain under %s/ (%s before) and %s under %s/ (%s before). Every Backup record was kept.\n' \
    "$((planned > remaining ? planned - remaining : 0))" "${planned}" "${velero_after}" "${velero_prefix}" "${velero_before}" \
    "${snapshots_after}" "${snapshot_prefix}" "${snapshots_before}" >&2
  if ((lock_answers > 0)); then
    printf 'remove-previous-velero-location: the bucket refused removals under a bucket lock (ObjectLockedByBucketPolicy, in %s answer lines). Rerun once the lock retention has passed.\n' \
      "${lock_answers}" >&2
  else
    printf 'remove-previous-velero-location: the bucket named no bucket lock. The removal is safe to rerun.\n' >&2
  fi
  exit 1
fi
printf 'Both prefixes list no objects: removed %s objects.\n' "${planned}"

# remove_record <name> <uid> deletes one Backup record if it is still the one
# that was checked. Velero's sync may delete it first; that is not a failure.
remove_record() {
  local record="$1" uid="$2" current attempt
  [[ "${record}" =~ ^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$ ]] || fail 'a Backup record has an unexpected name'
  current="$(kube "${velero_namespace}" get backups.velero.io "${record}" --ignore-not-found -o json)" ||
    fail 'could not read a Backup record before deleting it'
  [[ -n "${current}" ]] || return 0
  [[ "$(jq -r '.metadata.uid' <<<"${current}")" == "${uid}" ]] || fail 'a Backup record was replaced during the run'
  jq -n --arg uid "${uid}" '{apiVersion:"v1",kind:"DeleteOptions",preconditions:{uid:$uid},propagationPolicy:"Background"}' \
    >"${work_dir}/delete-options.json"
  kube_all delete --raw="/apis/velero.io/v1/namespaces/${velero_namespace}/backups/${record}" \
    -f "${work_dir}/delete-options.json" >/dev/null 2>&1 || true
  for ((attempt = 0; attempt < poll_limit; attempt++)); do
    current="$(kube "${velero_namespace}" get backups.velero.io "${record}" --ignore-not-found -o json)" ||
      fail 'could not read a Backup record after deleting it'
    [[ -n "${current}" ]] || return 0
    [[ "$(jq -r '.metadata.uid' <<<"${current}")" == "${uid}" ]] || fail 'a Backup record was recreated after it was deleted'
    sleep "${poll_interval}"
  done
  fail 'a Backup record was not deleted in time'
}

stage='records'
require_window
require_velero_idle
require_expired
removed_records=0
while IFS=$'\t' read -r record uid; do
  [[ -n "${record}" ]] || continue
  remove_record "${record}" "${uid}"
  removed_records=$((removed_records + 1))
done < <(jq -r '.[] | [.metadata.name, .metadata.uid] | @tsv' "${work_dir}/previous.json")

# Velero recreates a record for any backup still in the store. Wait for one sync
# that started after the last deletion, then require that none came back.
stage='records-verify'
deleted_at="$(now)"
synced=false
for ((attempt = 0; attempt < poll_limit; attempt++)); do
  kube "${velero_namespace}" get backupstoragelocations.velero.io "${previous_location}" -o json >"${work_dir}/previous-location.json" 2>/dev/null ||
    fail 'could not read the previous location after deleting the records'
  if jq -e --argjson at "${deleted_at}" "${jq_defs}"'
    .status.phase == "Available" and (.status.lastSyncedTime | type == "string" and epoch > $at)
  ' "${work_dir}/previous-location.json" >/dev/null 2>&1; then
    synced=true
    break
  fi
  sleep "${poll_interval}"
done
[[ "${synced}" == true ]] || fail 'Velero did not synchronise the previous location after the records were deleted'
kube "${velero_namespace}" get backups.velero.io -o json >"${work_dir}/backups.json" 2>/dev/null ||
  fail 'could not list the Backup records after deleting them'
previous_records "${work_dir}/backups.json" >"${work_dir}/previous.json" ||
  fail 'a Backup record names the previous location in its label or its spec, but not both'
left="$(jq 'length' "${work_dir}/previous.json")" || fail 'could not count the remaining Backup records'
[[ "${left}" == 0 ]] || fail "${left} Backup records at the previous location remain after a sync"

printf 'PREVIOUS_LOCATION_REMOVAL=COMPLETE objects=%s records=%s velero-prefix=EMPTY snapshot-prefix=EMPTY other-prefixes=UNCHANGED\n' \
  "${planned}" "${removed_records}"
