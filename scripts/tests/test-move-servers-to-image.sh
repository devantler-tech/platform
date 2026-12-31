#!/usr/bin/env bash
# The servers restart one at a time, and only while everything else is healthy. Fake
# commands stand in for the cluster and KSail; nothing leaves this computer.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT
mkdir -p "${tmp_dir}/scripts" "${tmp_dir}/bin" "${tmp_dir}/state"
cp "${repo_root}/scripts/move-servers-to-image.sh" "${repo_root}/scripts/move-servers-to-image.jq" "${tmp_dir}/scripts/"
policy=k8s/providers/hetzner/infrastructure/controllers/velero/config-maps/config-map-daily-volumes.yaml
mkdir -p "${tmp_dir}/${policy%/*}"
cp "${repo_root}/${policy}" "${tmp_dir}/${policy}"
cp "${repo_root}/ksail.prod.yaml" "${tmp_dir}/"
export STATE="${tmp_dir}/state" PATH="${tmp_dir}/bin:${PATH}"

old=93f5f26de33d6534dcd3444c2b244d125f8e72eac7d6b9eddd17e11046cf50d1
new=cbe8b54248ecae548fdd6a6240d0cbd5ad1ce85d4f5d1c1e250a69d619c5d1c2
servers='["prod-control-plane-1","prod-control-plane-2","prod-control-plane-3","prod-worker-4","prod-worker-5","prod-worker-6"]'

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  [[ ! -f "${tmp_dir}/output" ]] || cat "${tmp_dir}/output" >&2
  exit 1
}

# A healthy production in small: six servers, one volume in use, one detached, one database.
jq -n --arg old "${old}" '
  def yes: [{type: "Ready", status: "True"}];
  def node($name; $ip; $labels): {metadata: {name: $name, labels: $labels, annotations: {"extensions.talos.dev/schematic": $old}}, spec: {},
    status: {conditions: yes, allocatable: {pods: "10", cpu: "3900m", memory: "8Gi"},
      addresses: [{type: "InternalIP", address: "10.0.0.1"}, {type: "ExternalIP", address: "2001:db8::1"}, {type: "ExternalIP", address: $ip}]}};
  def pod($name; $node; $kind; $labels; $ip; $volumes): {metadata: {name: $name, namespace: "app", uid: "uid-\($name)", labels: $labels, ownerReferences: [{kind: $kind}]},
    spec: {nodeName: $node, volumes: $volumes, containers: [{resources: {requests: {cpu: "500m", memory: "1Gi"}}}]},
    status: {phase: "Running", podIP: $ip, conditions: yes}};
  def member($n; $role): pod("db-\($n)"; "prod-worker-\($n + 3)"; "Cluster";
    {"cnpg.io/cluster": "db", "cnpg.io/podRole": "instance", "cnpg.io/instanceRole": $role}; "10.1.0.\($n)"; [{name: "pgdata", persistentVolumeClaim: {claimName: "db-\($n)"}}]);
  def volume($name; $state; $robustness): {metadata: {name: $name}, spec: {dataEngine: "v2", engineNodeID: ""},
    status: {state: $state, robustness: $robustness, kubernetesStatus: {namespace: "app"}}};
  {"node-role.kubernetes.io/control-plane": ""} as $cp
  | ["prod-worker-4", "prod-worker-5", "prod-worker-6"] as $workers
  | {
    nodes: [node("prod-control-plane-1"; "192.0.2.9"; $cp), node("prod-control-plane-2"; "192.0.2.10"; $cp), node("prod-control-plane-3"; "192.0.2.3"; $cp),
      node("prod-worker-4"; "192.0.2.7"; {}), node("prod-worker-5"; "192.0.2.6"; {}), node("prod-worker-6"; "192.0.2.8"; {})],
    pods: ([member(1; "primary"), member(2; "replica"), member(3; "replica"), pod("web"; "prod-worker-5"; "ReplicaSet"; {}; "10.1.0.9"; [])]
      + [$workers[] | pod("agent-\(.)"; .; "DaemonSet"; {}; "10.1.1.1"; [])]),
    volumes: [volume("pvc-used"; "attached"; "healthy"), volume("pvc-idle"; "detached"; "unknown")],
    replicas: [("pvc-used", "pvc-idle") as $v | $workers[] | {metadata: {name: "\($v)-\(.)"}, spec: {volumeName: $v, engineName: "\($v)-e", active: true, nodeID: ., diskID: "disk-\(.)", healthyAt: "x", failedAt: ""}}],
    claims: [range(1; 4) | {metadata: {name: "db-\(.)", uid: "claim-\(.)", namespace: "app", labels: {kind: "database"}}, spec: {storageClassName: "longhorn-v2"}}],
    engines: [("pvc-used", "pvc-idle") | {metadata: {name: "\(.)-e"}, spec: {volumeName: ., active: true}, status: {purgeStatus: null}}],
    snapshots: [{metadata: {name: "s"}, spec: {volume: "pvc-used"}, status: {markRemoved: false}}], storageNodes: [$workers[] | {metadata: {name: .}, status: {conditions: yes, diskStatus: {main: {diskUUID: "disk-\(.)", conditions: yes}}}}],
    managers: [{spec: {template: {spec: {containers: [{command: ["longhorn-manager", "--data-engine-mode", "v2-only"]}]}}},
      status: {desiredNumberScheduled: 3, updatedNumberScheduled: 3, numberAvailable: 3}}],
    databases: [{metadata: {name: "db", namespace: "app"}, spec: {instances: 3},
      status: {phase: "Cluster in healthy state", currentPrimary: "db-1", targetPrimary: "db-1", readyInstances: 3}}],
    streaming: [("10.1.0.2:5432", "10.1.0.3:5432") | {metric: {address: .}, value: [0, "1"]}],
    databaseBackups: [{metadata: {namespace: "app"}, spec: {cluster: {name: "db"}}, status: {phase: "completed"}}],
    backups: [{metadata: {uid: "b0"}, status: {phase: "Completed"}}], restores: [], fileCopies: [], fileRestores: [], dataUploads: [], dataDownloads: []
  }' >"${tmp_dir}/healthy.json"

# judge <jq change> [<jq filter for the result>]
left_out='[{"pvcLabels": {"kind": "logs", "part": "x"}}, {"pvcLabels": {"kind": "mirrored"}, "storageClass": ["hcloud"]}]'
judge() {
  jq "$1" "${tmp_dir}/healthy.json" | jq -c --argjson servers "${servers}" --arg old "${old}" --arg new "${new}" --argjson left_out "${left_out}" \
    -f "${repo_root}/scripts/move-servers-to-image.jq" >"${tmp_dir}/output" 2>&1 || fail "cannot judge: $1"
}
# clear <what> <change>, and says <list> <text> <what> <change>
clear() {
  judge "$2"
  jq -e '.wrong + .sick + .busy == []' "${tmp_dir}/output" >/dev/null || fail "stopped: $1"
}
says() {
  judge "$4"
  jq -e --arg list "$1" --arg text "$2" '.[$list] | any(.[]; contains($text))' "${tmp_dir}/output" >/dev/null || fail "did not say '$2': $3"
}

clear 'a healthy cluster' .
[[ "$(jq -c '[.left, .finish]' "${tmp_dir}/output")" == '[["prod-worker-5","prod-worker-4","prod-worker-6","prod-control-plane-2","prod-control-plane-3","prod-control-plane-1"],false]' ]] ||
  fail 'the servers are not in the order KSail takes them: workers first, addresses compared as text'
moved='.nodes[4].metadata.annotations["extensions.talos.dev/schematic"] = "'"${new}"'"'
held='.spec.unschedulable = true | .metadata.annotations["ksail.devantler.tech/image-upgrade-cordon"] = "true"'
clear 'a round that goes on' "${moved}"
jq -e '.left[0] == "prod-worker-4" and (.left | length) == 5 and .finish == false' "${tmp_dir}/output" >/dev/null || fail 'the next server is wrong'
clear 'an autoscaler server that comes and goes' '.nodes += [.nodes[4] | .metadata.name = "autoscale-a-1" | .metadata.annotations = {}]'

says wrong 'not the approved ones' 'a missing server' 'del(.nodes[5])'
says wrong 'not the approved ones' 'another server' '.nodes += [.nodes[5] | .metadata.name = "prod-worker-7"]'
says wrong 'neither the old nor the new' 'an unknown image' '.nodes[0].metadata.annotations = {}'
says wrong 'no public address' 'no address' '.nodes[0].status.addresses = []'
says wrong 'not by KSail' 'a server somebody closed' '.nodes[4].spec.unschedulable = true'
says wrong 'more than one server' 'two servers held' ".nodes[4] |= (${held}) | .nodes[3] |= (${held})"
for list in volumes databases backups; do says wrong 'is empty' "no ${list}" ".${list} = []"; done
says wrong 'V2 engine' 'a V1 volume' '.volumes[1].spec.dataEngine = "v1"'
says wrong 'engine fixed' 'a fixed engine' '.volumes[0].spec.engineNodeID = "prod-worker-4"'
says wrong 'V2-only' 'the mode is not named' '.managers[0].spec.template.spec.containers[0].command = ["longhorn-manager"]'
says wrong 'V2-only' 'another mode' '.managers[0].spec.template.spec.containers[0].command[2] = "v1-capable"'
says wrong 'V2-only' 'no manager' '.managers = []'

says sick 'server(s) are not ready' 'a server is down' '.nodes[0].status.conditions[0].status = "Unknown"'
says sick 'no working storage' 'storage is down on a server' '.storageNodes[0].status.conditions[0].status = "False"'
says sick 'Longhorn is still starting' 'a manager is missing' '.managers[0].status.numberAvailable = 2'
for state in degraded faulted unknown; do says sick 'in use are not healthy' "a volume is ${state}" ".volumes[0].status.robustness = \"${state}\""; done
says sick 'fewer than three' 'a detached volume lacks a copy' '.replicas[5].spec.failedAt = "x"'
says sick 'fewer than three' 'a copy was never complete' '.replicas[5].spec.healthyAt = ""'
says sick 'fewer than three' 'the disk of a copy does not work' '.storageNodes[0].status.diskStatus.main.conditions[0].status = "False"'
says sick 'fewer than three' 'a copy is on a disk that was replaced' '.storageNodes[0].status.diskStatus.main.diskUUID = "disk-new"'
says sick 'snapshot removed' 'a snapshot is marked for removal' '.snapshots[0].status.markRemoved = true'
says sick 'snapshot removed' 'a snapshot is being deleted' '.snapshots[0].metadata.deletionTimestamp = "2026-12-31T00:00:00Z"'
says sick 'snapshot removed' 'an engine still removes a snapshot' '.engines[0].status.purgeStatus = {"tcp://a": {isPurging: true}}'
clear 'the removal of a snapshot has ended' '.engines[0].status.purgeStatus = {"tcp://a": {isPurging: false}}'
says sick 'fewer than three' 'a copy is not in use any more' '.replicas[3].spec.active = false'
says sick 'fewer than three' 'a copy of an earlier engine' '.replicas[3].spec.engineName = "pvc-idle-e-old"'
says sick 'fewer than three' 'no engine is current' '.engines[1].spec.active = false'
says sick 'fewer than three' 'a copy is being deleted' '.replicas[0].metadata.deletionTimestamp = "x"'
says sick 'fewer than three' 'two copies on one server' '.replicas[5].spec.nodeID = "prod-worker-4"'
database='database(s) are not complete'
says sick "${database}" 'a standby is not ready' '.pods[1].status.conditions = []'
says sick "${database}" 'a standby is gone' 'del(.pods[1])'
says sick "${database}" 'a standby does not follow' '.streaming[0].value[1] = "0"'
says sick "${database}" 'nothing is known about a standby' '.streaming = []'
says sick "${database}" 'no main one' '.pods[0].metadata.labels["cnpg.io/instanceRole"] = "replica"'
says sick "${database}" 'the role is moving' '.databases[0].status.targetPrimary = "db-2"'
says sick "${database}" 'another phase' '.databases[0].status.phase = "Failing over"'

# Room: by count, processor and memory.
room='find no room'
# shellcheck disable=SC2016 # jq's variable
clear 'six programs of one worker on two others' '.pods += [range(5) as $n | .pods[3] | .metadata.name = "web-\($n)" | .spec.containers[0].resources = {}]'
says sick "${room}" 'too many programs' '.nodes[].status.allocatable.pods = "2"'
says sick "${room}" 'too little memory' '.pods[3].spec.containers[0].resources.requests.memory = "7Gi"'
says sick "${room}" 'too little processor' '.pods[3].spec.containers[0].resources.requests.cpu = "3"'
says sick "${room}" 'a large start step' '.pods[3].spec.initContainers = [{resources: {requests: {memory: "7168Mi"}}}]'
says sick "${room}" 'the fullest worker is not the next one' '.pods[2].spec.containers[0].resources.requests.memory = "7Gi"'
clear 'a full worker that has restarted already' "${moved} | .pods[3].spec.containers[0].resources.requests.memory = \"7Gi\""

# A run that was stopped while a server was closed. Its database member cannot start there.
cut=".pods[1].status.conditions = [] | .databases[0].status.phase = \"Waiting\" | .nodes[4] |= (${held})"
clear 'the same server goes on' "${cut}"
clear 'the others count on the closed server' "${cut} | .pods[2].spec.containers[0].resources.requests.memory = \"4Gi\" | .pods[0].spec.containers[0].resources.requests.memory = \"4Gi\""
lost="${cut} | .volumes[0].status.robustness = \"degraded\" | (.replicas[] | select(.spec.nodeID == \"prod-worker-5\")).spec.failedAt = \"x\""
clear 'the closed server has lost its copies' "${lost}"
clear 'the closed server has lost its copies and has the new image' "${lost} | ${moved}"
pool='.nodes += [.nodes[4] | .metadata.name = "autoscale-a-1" | .metadata.annotations = {} | .spec = {}] | .storageNodes += [.storageNodes[0] | .metadata.name = "autoscale-a-1" | .status.diskStatus = {}]'
clear 'an autoscaler server while a worker is closed' "${lost} | ${pool}"
says sick 'fewer than three' 'a copy on an autoscaler server does not count' "${pool} | .storageNodes[-1].status.diskStatus = {main: {diskUUID: \"disk-a\", conditions: .nodes[0].status.conditions}} | .replicas[5].spec |= (.nodeID = \"autoscale-a-1\" | .diskID = \"disk-a\")"
says sick 'fewer than three' 'a copy is missing elsewhere too' "${lost} | .replicas[5].spec.failedAt = \"x\""
says sick 'in use are not healthy' 'no copy works' "${lost} | .volumes[0].status.robustness = \"faulted\""
says sick 'fewer than three' 'the closed server opened again without its copies' "${lost} | .nodes[4].spec.unschedulable = false | .nodes[4].metadata.annotations |= del(.[\"ksail.devantler.tech/image-upgrade-cordon\"])"
control="(.nodes[1]) |= (${held})"
says sick "${database}" 'a closed control plane is no reason' "${control} | .pods[1].status.conditions = []"
says sick 'fewer than three' 'a closed control plane is no reason' "${control} | .replicas[5].spec.failedAt = \"x\""
clear 'a closed server that has the new image already' "${cut} | ${moved}"
[[ "$(jq .finish "${tmp_dir}/output")" == true ]] || fail 'the closed server is not finished first'
says sick "${database}" 'a member is missing elsewhere, and the closed server still has one' ".pods[2].status.conditions = [] | .nodes[4] |= (${held})"
says sick "${database}" 'a standby elsewhere does not follow, and the closed server still has one' ".streaming[1].value[1] = \"0\" | .nodes[4] |= (${held})"
says sick "${database}" 'the main one is on the closed server, and a standby is missing' ".pods[2].status.conditions = [] | .nodes[3] |= (${held})"
says sick "${database}" 'two members are missing' "${cut} | .pods[2].status.conditions = []"

# Programs that everything else needs.
for space in openbao private-mail customer-identity; do
  vital=".pods += [.pods[3] | .metadata.namespace = \"${space}\" | .metadata.uid = \"uid-vital\" | .metadata.ownerReferences[0].kind = \"StatefulSet\"]"
  clear "${space} is ready" "${vital}"
  says sick 'OpenBao, mail or sign-in' "${space} is not ready" "${vital} | .pods[-1].status.conditions = []"
  says sick 'OpenBao, mail or sign-in' "${space} finds no place" "${vital} | .pods[-1].status = {phase: \"Pending\"} | del(.pods[-1].spec.nodeName)"
  clear "${space} waits for the closed server" "${vital} | .pods[-1].status = {phase: \"Pending\"} | del(.pods[-1].spec.nodeName) | .nodes[4] |= (${held})"
  says sick 'OpenBao, mail or sign-in' "${space} is not ready elsewhere" "${vital} | .pods[-1].status.conditions = [] | .pods[-1].spec.nodeName = \"prod-worker-6\" | .nodes[4] |= (${held})"
done
clear 'another program is not ready' '.pods[3].status.conditions = []'

# Backups: only what the next server holds has to be copied first. The next one is worker 5.
active='.backups[0].status.phase = "InProgress"'
copy() { printf '.fileCopies += [{metadata: {labels: {"velero.io/backup-uid": "b0"}}, spec: {pod: {uid: "uid-db-%s"}, volume: "pgdata"}, status: {phase: "%s"}}]' "$1" "$2"; }
says busy 'copied by the running backup' 'nothing is copied yet' "${active}"
says busy 'copied by the running backup' 'the copy runs' "${active} | $(copy 2 InProgress)"
says busy 'copied by the running backup' 'the copy failed' "${active} | $(copy 2 Failed)"
says busy 'copied by the running backup' 'only another server is copied' "${active} | $(copy 1 Completed)"
clear 'the program leaves the volume out' "${active} | .pods[1].metadata.annotations[\"backup.velero.io/backup-volumes-excludes\"] = \"tmp,pgdata\""
says busy 'copied by the running backup' 'it leaves out another volume' "${active} | .pods[1].metadata.annotations[\"backup.velero.io/backup-volumes-excludes\"] = \"tmp\""
clear 'the backup leaves the claim out' "${active} | .claims[1].metadata.labels = {kind: \"logs\", part: \"x\", more: \"y\"}"
says busy 'copied by the running backup' 'only one label fits' "${active} | .claims[1].metadata.labels.kind = \"logs\""
says busy 'copied by the running backup' 'the rule is for another storage class' "${active} | .claims[1].metadata.labels.kind = \"mirrored\""
says busy 'copied by the running backup' 'another claim is left out' "${active} | .claims[0].metadata.labels = {kind: \"logs\", part: \"x\"}"
moved_since="${active} | $(copy 2 Completed) | .pods[1].metadata.uid = \"uid-new\""
clear 'the program moved after it was copied' "${moved_since} | .fileCopies[0].spec.tags = {\"pvc-uid\": \"claim-2\"}"
says busy 'copied by the running backup' 'the claim was made anew after the copy' "${moved_since} | .fileCopies[0].spec.tags = {\"pvc-uid\": \"claim-old\"}"
says busy 'copied by the running backup' 'the moved program is being copied again' "${moved_since} | .fileCopies[0].spec.tags = {\"pvc-uid\": \"claim-2\"} | .fileCopies += [{metadata: {labels: {}}, spec: {pod: {uid: \"uid-new\"}, volume: \"pgdata\"}, status: {phase: \"InProgress\"}}]"
clear 'the next server is copied' "${active} | $(copy 2 Completed)"
main='.pods[0].metadata.labels["cnpg.io/instanceRole"] = "replica" | .pods[1].metadata.labels["cnpg.io/instanceRole"] = "primary" | .streaming[0].metric.address = "10.1.0.1:5432"'
clear 'another main database' "${main}"
says busy '2 program(s) still have to be copied' 'its main database moves, and two members are not copied' "${active} | ${main} | $(copy 2 Completed)"
clear 'all members are copied' "${active} | ${main} | $(copy 1 Completed) | $(copy 2 Completed) | $(copy 3 Completed)"
says busy 'database backup(s)' 'a database backup' '.databaseBackups[0].status.phase = "running"'
says busy 'uploaded' 'an upload from the next server' '.dataUploads = [{status: {phase: "InProgress", node: "prod-worker-5"}}]'
clear 'an upload from another server' '.dataUploads = [{status: {phase: "InProgress", node: "prod-worker-6"}}]'
for list in restores fileRestores dataDownloads; do says busy 'restore(s)' "${list}" ".${list} = [{status: {}}]"; done
clear 'finished restores' '.restores = [{status: {phase: "PartiallyFailed"}}] | .dataDownloads = [{status: {phase: "Canceled"}}]'
judge '.volumes[0].metadata.name = "pvc-private" | .volumes[0].status.robustness = "degraded"'
if grep -Eq 'pvc|"db' <<<"$(jq -c '[.wrong, .sick, .busy]' "${tmp_dir}/output")"; then fail 'a reason names a volume or a database'; fi

# The run. Each fake reads and changes the state above.
cat >"${tmp_dir}/bin/kubectl" <<'FAKE'
#!/usr/bin/env bash
[[ ! -e "${STATE}/away" ]] || { echo 'Unable to connect to 192.0.2.1' >&2; exit 1; }
if [[ "$*" == '--context admin@prod -n observability port-forward --address=127.0.0.1 service/coroot-prometheus :9090' ]]; then
  [[ ! -e "${STATE}/no-forward" ]] || exit 1
  echo 'Forwarding from 127.0.0.1:45678 -> 9090'
  echo "$$" >>"${STATE}/forwards"
  exec sleep 600
fi
[[ "$1 $2 $3 $4" == "--context admin@prod --request-timeout=30s get" ]] || exit 91
case " $* " in
  *" nodes.longhorn.io "*) list=storageNodes ;; *" nodes "*) list=nodes ;; *" pods -A "*) list=pods ;; *" -A persistentvolumeclaims "*) list=claims ;; *" volumes.longhorn.io "*) list=volumes ;;
  *" replicas.longhorn.io "*) list=replicas ;; *" snapshots.longhorn.io "*) list=snapshots ;; *" engines.longhorn.io "*) list=engines ;; *" daemonsets.apps -l app=longhorn-manager "*) list=managers ;;
  *" clusters.postgresql.cnpg.io "*) list=databases ;; *" backups.postgresql.cnpg.io "*) list=databaseBackups ;; *" backups.velero.io "*) list=backups ;;
  *" restores.velero.io "*) list=restores ;; *" podvolumebackups.velero.io "*) list=fileCopies ;; *" podvolumerestores.velero.io "*) list=fileRestores ;;
  *" datauploads.velero.io "*) list=dataUploads ;; *" datadownloads.velero.io "*) list=dataDownloads ;; *) exit 93 ;;
esac
jq --arg list "${list}" '{items: .[$list]}' "${STATE}/all.json"
FAKE
cat >"${tmp_dir}/bin/curl" <<'FAKE'
#!/usr/bin/env bash
[[ "${*: -1}" == 'http://127.0.0.1:45678/api/v1/query?query=pg_wal_receiver_status' ]] || exit 92
[[ ! -e "${STATE}/no-prometheus" ]] || exit 22
jq '{status: "success", data: {result: .streaming}}' "${STATE}/all.json"
FAKE
# The layout that talosctl 1.13 prints.
cat >"${tmp_dir}/bin/talosctl" <<'FAKE'
#!/usr/bin/env bash
[[ "$*" == '--endpoints 192.0.2.9,192.0.2.10,192.0.2.3 --nodes 192.0.2.9,192.0.2.10,192.0.2.3 etcd status' ]] || exit 94
cat "${STATE}/etcd"
FAKE
printf '#!/usr/bin/env bash\nshift\nexec "$@"\n' >"${tmp_dir}/bin/timeout"
# Takes the next server, as KSail does. EVENT_<server> is a change of the state after it.
cat >"${tmp_dir}/bin/ksail" <<'FAKE'
#!/usr/bin/env bash
[[ "$*" == '--config ksail.prod.yaml cluster update --yes' ]] || exit 95
if grep -Eq '^ *storageHealthTimeout:' ksail.prod.yaml; then exit 96; fi
[[ "$(yq '.spec.cluster.talos.drainTimeout' ksail.prod.yaml)" == 65m ]] || exit 97
change() { jq "$@" "${STATE}/all.json" >"${STATE}/next.json" && mv "${STATE}/next.json" "${STATE}/all.json"; }
echo start >>"${STATE}/calls"
echo '⏳ Load config...'
note='ksail.devantler.tech/image-upgrade-cordon'
closed="$(jq -r --arg note "${note}" '.nodes[] | select(.metadata.annotations[$note] == "true") | .metadata.name' "${STATE}/all.json")"
n=0
for server in prod-worker-5 prod-worker-4 prod-worker-6 prod-control-plane-2 prod-control-plane-3 prod-control-plane-1; do
  n=$((n + 1))
  if jq -e --arg s "${server}" --arg i "${KSAIL_PLANNED_IMAGE}" '.nodes[] | select(.metadata.name == $s) | .metadata.annotations["extensions.talos.dev/schematic"] == $i' "${STATE}/all.json" >/dev/null; then
    if [[ "${closed}" == "${server}" ]]; then
      echo "  ${server} already runs the target image but is still cordoned; finishing its upgrade..."
      echo "    Uncordoning ${server}..."
      change --arg s "${server}" --arg note "${note}" '(.nodes[] | select(.metadata.name == $s)) |= (del(.spec.unschedulable) | del(.metadata.annotations[$note]))'
      echo "finished ${server}" >>"${STATE}/calls"
    fi
    continue
  fi
  echo "  [${n}/6] Upgrading ${server} (worker)..."
  sleep 0.3
  echo "    Draining ${server}..."
  echo 'evicting pod secret-space/secret-db-1'
  echo 'error when evicting pods/"secret-db-1" -n "secret-space" (will retry after 5s): Cannot evict pod'
  echo 'Warning: ignoring DaemonSet-managed Pods: secret-space/secret-agent, secret-space/secret-b'
  echo '    Waiting for storage volumes to rebuild before next node: app/pvc-0a1b2c3d-1111'
  sleep 0.3
  echo "closed ${server}" >>"${STATE}/calls"
  if [[ "${FAIL_AT:-}" == "${server}" ]]; then echo "Error: storage health gate: volumes unhealthy after 1h0m0s: app/pvc-0a1b2c3d-1111, app/claim"; exit 1; fi
  change --arg s "${server}" --arg i "${KSAIL_PLANNED_IMAGE}" '(.nodes[] | select(.metadata.name == $s)).metadata.annotations["extensions.talos.dev/schematic"] = $i'
  if [[ "${BREAK_AT:-}" == "${server}" ]]; then change "${BREAK_WITH}"; fi
  change --arg s "${server}" --arg note "${note}" '(.nodes[] | select(.metadata.name == $s)) |= (del(.spec.unschedulable) | del(.metadata.annotations[$note]))'
  echo "    Uncordoning ${server}..."
  if [[ "${server}" == *worker* ]]; then
    echo '    Waiting for storage volumes to rebuild before next node: app/pvc-0a1b2c3d-1111'
    sleep 0.3
  fi
  # FAST: KSail has closed that server before anyone reads that this one is finished.
  if [[ "${FAST_AFTER:-}" == "${server}" ]]; then
    change --arg s "${FAST}" --arg note "${note}" '(.nodes[] | select(.metadata.name == $s)) |= (.spec.unschedulable = true | .metadata.annotations[$note] = "true")'
    echo "early ${FAST}" >>"${STATE}/calls"
    printf '  ✓ Node %s (worker) upgraded successfully\n  [5/6] Upgrading %s (worker)...\n    Draining %s...\n' "${server}" "${FAST}" "${FAST}"
    sleep 5
  fi
  echo "  ✓ Node ${server} (worker) upgraded successfully"
done
echo done >>"${STATE}/calls"
FAKE
# shellcheck disable=SC2016 # the script's own variables
printf '#!/usr/bin/env bash\necho plan >>"${STATE}/calls"\nexit "${PLAN_EXIT:-0}"\n' >"${tmp_dir}/scripts/guard-ksail-plan.sh"
chmod +x "${tmp_dir}/bin/"* "${tmp_dir}/scripts/"*.sh

etcd() { # <leader named by the third member> [<rest of its row>]
  {
    echo 'NODE         MEMBER             DB SIZE   IN USE            LEADER             RAFT INDEX   RAFT TERM   RAFT APPLIED INDEX   LEARNER   PROTOCOL   STORAGE   ERRORS'
    echo '192.0.2.9    0a00000000000001   200 MB    90 MB (45.00%)    0a00000000000002   100          7           100                  false     3.6.0      3.6.0     '
    echo '192.0.2.10   0a00000000000002   200 MB    90 MB (45.00%)    0a00000000000002   100          7           100                  false     3.6.0      3.6.0     '
    [[ "$1" == none ]] || echo "192.0.2.3    0a00000000000003   200 MB    90 MB (45.00%)    $1   100          7           100                  ${2-false     3.6.0      3.6.0     }"
  } >"${STATE}/etcd"
}
# run [<change of the healthy state>]
run() {
  jq "${1:-.}" "${tmp_dir}/healthy.json" >"${STATE}/all.json"
  : >"${STATE}/calls"
  code=0
  (cd "${tmp_dir}" && KSAIL_PLANNED_IMAGE="${new}" MOVE_INTERVAL_SECONDS=0 MOVE_SICK_SECONDS="${SICK:-2}" MOVE_UNREAD_SECONDS=1 MOVE_BUSY_SECONDS=3 \
    MOVE_LAST_START_SECONDS="${LAST_START:-15000}" ./scripts/move-servers-to-image.sh) >"${tmp_dir}/output" 2>&1 || code=$?
}
calls() { [[ "$(paste -sd ' ' "${STATE}/calls")" == "$1" ]] || fail "$2: $(paste -sd ' ' "${STATE}/calls")"; }

leader=0a00000000000002
etcd "${leader}"
run
[[ "${code}" == 0 ]] || fail 'the whole round was stopped'
calls 'plan start closed prod-worker-5 plan start closed prod-worker-4 plan start closed prod-worker-6 plan start closed prod-control-plane-2 plan start closed prod-control-plane-3 plan start closed prod-control-plane-1 done' \
  'KSail did not start once for each server'
if grep -Eq 'pvc-|192\.0\.2|secret' "${tmp_dir}/output"; then fail 'the log names a volume, an address or a program'; fi
grep -Fq 'will retry after 5s' "${tmp_dir}/output" || fail 'the log hides that a program could not be moved'

run "${moved} | (.nodes[3], .nodes[5]).metadata.annotations[\"extensions.talos.dev/schematic\"] = \"${new}\""
[[ "${code}" == 0 ]] || fail 'a second start was stopped'
calls 'plan start closed prod-control-plane-2 plan start closed prod-control-plane-3 plan start closed prod-control-plane-1 done' 'a second start did not go on with the rest'
run ".nodes[].metadata.annotations[\"extensions.talos.dev/schematic\"] = \"${new}\""
[[ "${code}" == 0 ]] || fail 'a finished round was stopped'
calls 'plan start done' 'a finished round restarted a server'
run "${cut} | ${moved} | (.nodes[0], .nodes[1], .nodes[2], .nodes[5]).metadata.annotations[\"extensions.talos.dev/schematic\"] = \"${new}\" | .pods[1].status.conditions = .pods[0].status.conditions | .databases[0].status.phase = \"Cluster in healthy state\""
[[ "$(sed -n 1,3p "${STATE}/calls" | paste -sd ' ' -)" == 'plan start finished prod-worker-5' && "$(sed -n 4p "${STATE}/calls")" == plan ]] ||
  fail "the next server restarted right after a closed one was finished: $(paste -sd ' ' "${STATE}/calls")"

# KSail is faster than the script: the next server is closed, and gets every check before it goes on.
export FAST_AFTER=prod-control-plane-2 FAST=prod-control-plane-3
run "(.nodes[3], .nodes[4], .nodes[5]).metadata.annotations[\"extensions.talos.dev/schematic\"] = \"${new}\""
unset FAST_AFTER FAST
[[ "${code}" == 0 ]] || fail 'a server that was closed early stopped the round'
calls 'plan start closed prod-control-plane-2 early prod-control-plane-3 plan start closed prod-control-plane-3 plan start closed prod-control-plane-1 done' 'a server that was closed early was not checked first'
grep -Fq 'had closed the next server already' "${tmp_dir}/output" || fail 'the early closing was not reported'

# Something stays broken after the first server: no second one.
export BREAK_AT=prod-worker-5
for broken in '.volumes[0].status.robustness = "degraded"' '.replicas[5].spec.failedAt = "x"' '.streaming = []' '.nodes[4].status.conditions = []'; do
  BREAK_WITH="${broken}" run
  [[ "${code}" != 0 ]] || fail "went on after: ${broken}"
  calls 'plan start closed prod-worker-5' "a second server restarted after: ${broken}"
  grep -Fq 'Nothing got better' "${tmp_dir}/output" || fail 'the stop was not explained'
done
unset BREAK_AT

for bad in none 0a00000000000001; do
  etcd "${bad}"
  run
  [[ "${code}" != 0 && ! -s "${STATE}/calls" ]] || fail "started with etcd: ${bad}"
  grep -Fq 'etcd does not have three healthy members' "${tmp_dir}/output" || fail 'etcd was not the reason'
done
for row in 'true      3.6.0      3.6.0     ' 'false     3.6.0      3.6.0     etcdserver: no space'; do
  etcd "${leader}" "${row}"
  run
  [[ "${code}" != 0 && ! -s "${STATE}/calls" ]] || fail "started with an etcd member: ${row}"
done
etcd "${leader}"

run 'del(.nodes[5])'
[[ "${code}" != 0 && ! -s "${STATE}/calls" ]] || fail 'started with a missing server'
run '.restores = [{status: {phase: "InProgress"}}]'
[[ "${code}" != 0 && ! -s "${STATE}/calls" ]] || fail 'started during a restore'
touch "${STATE}/away"
run
rm "${STATE}/away"
[[ "${code}" != 0 && ! -s "${STATE}/calls" ]] || fail 'started without reading the cluster'
if grep -Fq 192.0.2 "${tmp_dir}/output"; then fail 'the log shows an address'; fi
grep -Eq 'cannot be read: .*databases' "${tmp_dir}/output" || fail 'it does not say what cannot be read'
for broken in no-forward no-prometheus; do
  touch "${STATE}/${broken}"
  SICK=600 run
  rm "${STATE}/${broken}"
  [[ "${code}" != 0 && ! -s "${STATE}/calls" ]] || fail "started without an answer about the standbys: ${broken}"
  grep -Fq 'cannot be read: the standbys in Prometheus' "${tmp_dir}/output" || fail "it does not name Prometheus: ${broken}"
done
while read -r forward; do
  if kill -0 "${forward}" 2>/dev/null; then fail 'a forwarded port stays open'; fi
done <"${STATE}/forwards"
PLAN_EXIT=1 run
[[ "${code}" != 0 ]] || fail 'went on after the plan check stopped'
calls plan 'KSail started although its plan was refused'
yq -i '.spec.cluster.talos.requireStorageHealth = true' "${tmp_dir}/ksail.prod.yaml"
run
cp "${repo_root}/ksail.prod.yaml" "${tmp_dir}/"
[[ "${code}" != 0 && ! -s "${STATE}/calls" ]] || fail "started although KSail's own wait for storage was still on"
LAST_START=0 run
[[ "${code}" != 0 && ! -s "${STATE}/calls" ]] || fail 'started a server without enough time left'
FAIL_AT=prod-worker-4 run
[[ "${code}" != 0 ]] || fail 'went on after KSail failed'
calls 'plan start closed prod-worker-5 plan start closed prod-worker-4' 'another server restarted after KSail failed'
if grep -Eq 'pvc-|app/claim' "${tmp_dir}/output"; then fail 'the error names a volume'; fi

# The workflow: one image in all places, the checks in order, and nobody else uses it.
workflow="${repo_root}/.github/workflows/remove-iscsi-from-servers.yaml"
[[ "$(yq -r '.jobs.restart.env.KSAIL_PLANNED_IMAGE' "${workflow}")" == "${new}" ]] || fail 'the workflow names another image'
grep -Fq "approved_image=${new}" "${repo_root}/scripts/guard-ksail-plan.sh" || fail 'the plan check approves another image'
yq -e '.jobs.restart.concurrency.group == "prod-deploy" and .jobs.restart.concurrency["cancel-in-progress"] == false' "${workflow}" >/dev/null || fail 'a deploy could run meanwhile'
yq -r '[.jobs.restart.steps[].run // "-" | split("\n") | .[0]] | .[]' "${workflow}" >"${tmp_dir}/output"
[[ "$(grep -E '^\./scripts/' "${tmp_dir}/output" | paste -sd ' ' -)" == "./scripts/verify-prod-recovery-source.sh \"\${GITHUB_SHA}\" ./scripts/register-talos-factory-schematic.sh ./scripts/use-prod-stable-api-endpoint.sh ./scripts/move-servers-to-image.sh ./scripts/verify-talos-schematic-readback.sh" ]] ||
  fail 'the steps of the workflow changed'
others="$(grep -rlE 'KSAIL_PLANNED_IMAGE|move-servers-to-image\.sh' "${repo_root}/.github/workflows" "${repo_root}/.github/actions" | grep -vE '/(remove-iscsi-from-servers|ci)\.yaml$' || true)"
[[ -z "${others}" ]] || fail "something else uses the image: ${others}"

# The step that takes iSCSI out of the checkout.
checkout="${tmp_dir}/checkout"
mkdir -p "${checkout}/talos"
yq -r '.jobs.restart.steps[] | select(.run // "" | contains("officialExtensions")) | .run' "${workflow}" >"${tmp_dir}/step.sh"
step() { (cd "${checkout}" && KSAIL_PLANNED_IMAGE="${new}" bash -e "${tmp_dir}/step.sh") >"${tmp_dir}/output" 2>&1; }
cp "${repo_root}/ksail.prod.yaml" "${checkout}/"
cp "${repo_root}/talos/factory-schematic.yaml" "${checkout}/talos/"
step || fail 'iSCSI cannot be taken out of the files'
step || fail 'files without iSCSI are refused'
if grep -rq 'siderolabs/iscsi-tools$' "${checkout}"; then fail 'iSCSI is still in the files'; fi
yq -i 'del(.spec.cluster.talos.storageHealthTimeout)' "${checkout}/ksail.prod.yaml"
if step; then fail 'went on without storageHealthTimeout'; fi
cp "${repo_root}/ksail.prod.yaml" "${checkout}/"
yq -i '.spec.cluster.talos.extensions += "siderolabs/other"' "${checkout}/ksail.prod.yaml"
if step; then fail 'went on with different extensions'; fi
cp "${repo_root}/ksail.prod.yaml" "${checkout}/"
echo '# x' >>"${checkout}/talos/factory-schematic.yaml"
if step; then fail 'went on with another image'; fi

printf 'PASS: the servers restart one at a time, and only while everything else is healthy\n'
