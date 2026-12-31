#!/usr/bin/env bash
# Restart the permanent servers one at a time on the image without iSCSI (#5781).
# Only remove-iscsi-from-servers.yaml runs this.
#
# KSail does the work on each server: it moves the programs away, installs the image,
# restarts the server and opens it again. This script turns off KSail's own wait for storage
# between two servers, because it never ends. It starts KSail once for each server,
# ends it as soon as that server is back and open, and starts it again only when all of this
# holds:
#   - every server is ready, and no one else closed one;
#   - etcd has three healthy members with one leader;
#   - every volume has three healthy copies, detached ones too, and no snapshot is being removed;
#   - every database is complete, and its standbys follow;
#   - no restore runs, and no backup still copies files from the next server;
#   - the programs of each worker that still has to restart fit on the others;
#   - KSail's own plan holds this image and nothing that removes or replaces a server.
#
# Ending KSail there is safe: the server is open again, and KSail's notes on it let the next
# start finish what is left. That is also why the whole run can be started again after any stop.
# While a server is being changed nothing ends KSail: databases switch then, as they should.
#
# The log is public: it shows counts, never the name of a volume or a database.
set -euo pipefail

readonly servers='["prod-control-plane-1","prod-control-plane-2","prod-control-plane-3","prod-worker-4","prod-worker-5","prod-worker-6"]'
readonly old_image=93f5f26de33d6534dcd3444c2b244d125f8e72eac7d6b9eddd17e11046cf50d1
readonly new_image="${KSAIL_PLANNED_IMAGE:?}"
readonly interval="${MOVE_INTERVAL_SECONDS:-20}"
# How long nothing may get better before the run ends, and how long a backup may take. Longhorn
# waits 10 minutes before it replaces a missing copy, so the first limit is well above that.
readonly sick_limit="${MOVE_SICK_SECONDS:-1200}" busy_limit="${MOVE_BUSY_SECONDS:-3600}"
# The job ends after 350 minutes. A worker may need about 95 minutes until it is open again.
readonly last_start="${MOVE_LAST_START_SECONDS:-14000}"
# What the nightly backup leaves out on purpose.
readonly backup_policy=k8s/providers/hetzner/infrastructure/controllers/velero/config-maps/config-map-daily-volumes.yaml
# How long to try when the cluster could not be read even once: then something is set up wrong.
readonly unread_limit="${MOVE_UNREAD_SECONDS:-180}"

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
umask 077
mkfifo "${work}/output"

# Rules that name the claims whose files the backup skips. An unreadable file ends the run here.
left_out="$(yq -r '.data["policy.yaml"]' "${backup_policy}" | yq -o=json '.' |
  jq -ec '[.volumePolicies[] | select(.action.type == "skip" and .conditions.pvcLabels) | .conditions]')"
readonly left_out

stop() {
  echo "::error::$1" >&2
  exit 1
}

# read_list <name> <kubectl arguments...>: one list, as an array.
read_list() {
  local name="$1"
  shift
  kubectl --context admin@prod --request-timeout=30s get "$@" -o json 2>/dev/null |
    jq -ec '.items' >"${work}/${name}.json" 2>/dev/null || {
    echo "${name}" >>"${work}/unread"
    return 1
  }
}

# read_streaming: which standbys receive from their main database. The network rules let only
# programs in the cluster reach Prometheus, so this goes through a forwarded port.
read_streaming() {
  local forward port="" tries=0 code=0
  : >"${work}/forward"
  kubectl --context admin@prod -n observability port-forward --address=127.0.0.1 service/coroot-prometheus :9090 \
    >"${work}/forward" 2>/dev/null &
  forward=$!
  while [[ -z "${port}" ]] && ((tries++ < 60)) && kill -0 "${forward}" 2>/dev/null; do
    port="$(sed -nE 's/^Forwarding from 127\.0\.0\.1:([0-9]+) .*/\1/p' "${work}/forward" | head -n 1)"
    [[ -n "${port}" ]] || sleep 0.25
  done
  if [[ -n "${port}" ]]; then
    curl --disable --noproxy '*' --fail --silent --max-time 20 "http://127.0.0.1:${port}/api/v1/query?query=pg_wal_receiver_status" |
      jq -ec 'select(.status == "success") | .data.result' >"${work}/streaming.json" 2>/dev/null || code=1
  else
    code=1
  fi
  kill "${forward}" 2>/dev/null || true
  wait "${forward}" 2>/dev/null || true
  if ((code != 0)); then echo "the standbys in Prometheus" >>"${work}/unread"; fi
  return "${code}"
}

# Three members, each healthy, each naming the same leader, none still learning.
etcd_healthy() {
  local addresses row members="" leaders=""
  addresses="$(jq -er '[.[] | select(.metadata.labels | has("node-role.kubernetes.io/control-plane"))
    | [.status.addresses[] | select(.type == "ExternalIP" and (.address | test("^[0-9.]+$"))) | .address][0]]
    | select(length == 3 and all(type == "string")) | join(",")' "${work}/nodes.json")" || return 1
  # An error text can hold an address, so it is not shown.
  timeout 60 talosctl --endpoints "${addresses}" --nodes "${addresses}" etcd status \
    >"${work}/etcd" 2>/dev/null || return 1
  while IFS= read -r row; do
    [[ "${row}" =~ ^[^\ ]+\ +([0-9a-f]{16})\ .*%\)\ +([0-9a-f]{16})\ +[0-9]+\ +[0-9]+\ +[0-9]+\ +false(\ +[0-9.]+)*\ *$ ]] || return 1
    members+="${BASH_REMATCH[1]}"$'\n'
    leaders+="${BASH_REMATCH[2]}"$'\n'
  done < <(sed '1d;/^$/d' "${work}/etcd")
  [[ "$(sort -u <<<"${members%$'\n'}" | grep -c .)" == 3 && "$(grep -c . <<<"${members}")" == 3 &&
  "$(sort -u <<<"${leaders%$'\n'}" | grep -c .)" == 1 ]] || return 1
  grep -Fxq "$(head -n 1 <<<"${leaders}")" <<<"${members}"
}

# look: writes the verdict to verdict.json. Fails when something cannot be read.
look() {
  local pid failed=0 pids=()
  : >"${work}/unread"
  read_streaming &
  pids+=($!)
  read_list nodes nodes &
  pids+=($!)
  read_list pods pods -A &
  pids+=($!)
  read_list claims -A persistentvolumeclaims &
  pids+=($!)
  read_list volumes -n longhorn-system volumes.longhorn.io &
  pids+=($!)
  read_list replicas -n longhorn-system replicas.longhorn.io &
  pids+=($!)
  read_list engines -n longhorn-system engines.longhorn.io &
  pids+=($!)
  read_list snapshots -n longhorn-system snapshots.longhorn.io &
  pids+=($!)
  read_list storageNodes -n longhorn-system nodes.longhorn.io &
  pids+=($!)
  read_list managers -n longhorn-system daemonsets.apps -l app=longhorn-manager &
  pids+=($!)
  read_list databases -A clusters.postgresql.cnpg.io &
  pids+=($!)
  read_list databaseBackups -A backups.postgresql.cnpg.io &
  pids+=($!)
  read_list backups -n velero backups.velero.io &
  pids+=($!)
  read_list restores -n velero restores.velero.io &
  pids+=($!)
  read_list fileCopies -n velero podvolumebackups.velero.io &
  pids+=($!)
  read_list fileRestores -n velero podvolumerestores.velero.io &
  pids+=($!)
  read_list dataUploads -n velero datauploads.velero.io &
  pids+=($!)
  read_list dataDownloads -n velero datadownloads.velero.io &
  pids+=($!)
  for pid in "${pids[@]}"; do wait "${pid}" || failed=1; done
  ((failed == 0)) || return 1
  local name
  for name in nodes pods claims volumes replicas engines snapshots storageNodes managers databases databaseBackups \
    backups restores fileCopies fileRestores dataUploads dataDownloads streaming; do
    jq -c --arg name "${name}" '{($name): .}' "${work}/${name}.json" || return 1
  done | jq -cs add | jq -c --argjson servers "${servers}" --arg old "${old_image}" --arg new "${new_image}" --argjson left_out "${left_out}" \
    -f "${here}/move-servers-to-image.jq" >"${work}/verdict.json" 2>/dev/null
}

# KSail's wait cannot read the state of a volume that is not in use, and then waits out its hour,
# also at a server that is finished already. Everything it looks at is checked below. Only this
# run's checkout changes, so a deploy keeps the wait.
yq -i 'del(.spec.cluster.talos.storageHealthTimeout)' ksail.prod.yaml
yq -o=json '.spec.cluster.talos' ksail.prod.yaml |
  jq -e 'has("extensions") and (has("storageHealthTimeout") or has("requireStorageHealth") | not)' >/dev/null ||
  stop "KSail's own wait for storage could not be turned off, so no server restarts."

# An agent worker gets an hour to finish its agent's run before it ends. When emptying a server
# takes longer than KSail's limit, KSail opens the server again and stops.
yq -i '.spec.cluster.talos.drainTimeout = "65m"' ksail.prod.yaml

was_read=false
# settle: returns when the next server may restart, and ends the run when it may not.
settle() {
  local reasons busy progress last="" since=${SECONDS} good=0 limit said="" unread
  echo "Checking the servers, etcd, volumes, databases, backups and room."
  while :; do
    limit="${sick_limit}"
    if look; then
      was_read=true
      if jq -e '.wrong | length > 0' "${work}/verdict.json" >/dev/null; then
        jq -r '"  \(.wrong[])"' "${work}/verdict.json" >&2
        stop "No server was restarted in this step. Waiting does not change this, see docs/dr/runbook.md, scenario 2."
      fi
      reasons="$(jq -r '.sick[]' "${work}/verdict.json")"
      etcd_healthy || reasons+="${reasons:+$'\n'}etcd does not have three healthy members"
      busy="$(jq -r '.busy[]' "${work}/verdict.json")"
      if [[ -z "${reasons}" && -n "${busy}" ]]; then reasons="${busy}" limit="${busy_limit}"; fi
      progress="$(jq -c '[.progress, .busy]' "${work}/verdict.json")${reasons}"
    else
      unread="$(sort "${work}/unread" | paste -sd ',' - | sed 's/,/, /g')"
      reasons="the cluster cannot be read: ${unread:-the answers do not fit together}" progress=unread
      if [[ "${was_read}" == false ]]; then limit="${unread_limit}"; fi
    fi
    if [[ -z "${reasons}" ]]; then
      # Twice in a row: right after a restart a problem can take a moment to show.
      good=$((good + 1))
      if ((good == 2)); then return; fi
    else
      good=0
      if [[ "${reasons}" != "${said}" ]]; then printf "  Waiting: %s\n" "${reasons//$'\n'/; }"; fi
    fi
    said="${reasons}"
    if [[ "${progress}" != "${last}" ]]; then last="${progress}" since=${SECONDS}; fi
    ((SECONDS - since < limit)) ||
      stop "Nothing got better for $((limit / 60)) minutes, so no other server restarts. Find the cause, then start the workflow again."
    sleep "${interval}"
  done
}

# move <one more server follows>: runs KSail until the server it takes is open again.
# Returns 0 when KSail was ended there, and 1 when it finished by itself.
#
# KSail also waits for storage before it restarts a server it has emptied, so that line counts
# only after it opened the server. KSail does not wait for this script. Before it can restart
# the next server it has to close and empty it, so it is ended long before that. If it did
# close the next one, everything is still checked before KSail goes on with it.
move() {
  local more="$1" pid line opened=false ended=false code=0
  ksail --config ksail.prod.yaml cluster update --yes >"${work}/output" 2>&1 </dev/null &
  pid=$!
  while IFS= read -r line || [[ -n "${line}" ]]; do
    if [[ "${ended}" == true ]]; then
      if [[ "${line}" == *"    Draining "* ]]; then echo "    KSail had closed the next server already. It goes on after the checks."; fi
      continue
    fi
    if [[ "${more}" == true ]] && { [[ "${line}" == *"✓ Node "*" upgraded successfully"* ]] ||
      [[ "${opened}" == true && ("${line}" == *"Waiting for storage volumes to rebuild"* || "${line}" == *"] Upgrading "*) ]]; }; then
      # KILL, and before anything else, so KSail cannot go on while it ends.
      kill -KILL "${pid}" 2>/dev/null || true
      ended=true
    fi
    if [[ "${line}" == *"    Uncordoning "* ]]; then opened=true; fi
    if [[ "${line}" == *"evicting pod "* ]]; then continue; fi
    if [[ "${line}" == *"Waiting for storage volumes to rebuild"* ]]; then
      echo "    Waiting for storage volumes to rebuild."
    elif [[ "${ended}" == false || "${line}" != *"] Upgrading "* ]]; then
      # KSail names the volumes it waited for, and the programs it could not move.
      sed -E -e 's/( after [0-9hms.]+: ).*/\1(names hidden)/; s/pvc-[0-9a-f-]{8,}/(volume)/g' \
        -e '/evict|[Pp]ods?[^a-z]/{s/"[^"]*"/(name)/g;s#[a-z0-9][a-z0-9.-]*/[a-z0-9][a-z0-9.-]*#(name)#g;}' <<<"${line}"
    fi
  done <"${work}/output"
  wait "${pid}" 2>/dev/null || code=$?
  if [[ "${ended}" == true ]]; then return 0; fi
  if ((code != 0)); then
    stop "KSail stopped with exit code ${code}. Read its last lines. The servers it did not reach still run the old image. Find the cause, then start the workflow again."
  fi
  return 1
}

for ((start = 1; start <= 14; start++)); do
  settle
  left="$(jq '.left | length' "${work}/verdict.json")"
  finish="$(jq '.finish' "${work}/verdict.json")"
  echo "::notice::${left} of 6 servers still run the old image."
  ((SECONDS < last_start)) ||
    stop "Too little time is left for another server. Nothing is wrong: start the workflow again, and it goes on with the next one."
  "${here}/guard-ksail-plan.sh"
  if ((left > 1)) || [[ "${finish}" == true && "${left}" -gt 0 ]]; then more=true; else more=false; fi
  if ! move "${more}"; then
    settle
    [[ "$(jq '.left | length' "${work}/verdict.json")" == 0 ]] ||
      stop "KSail finished, but a server still runs the old image."
    echo "All six servers run the image without iSCSI."
    exit 0
  fi
done
stop "KSail was started 14 times and is not finished. Read the log before you start it again."
