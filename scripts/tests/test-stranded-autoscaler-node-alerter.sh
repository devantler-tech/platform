#!/usr/bin/env bash

# Exercise the deployed stranded-autoscaler-node sensor against stubbed API
# responses, and keep its declared pools equal to ksail.prod.yaml.
# Only network calls and in-cluster mount paths are replaced.
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
manifest="${root_dir}/k8s/providers/hetzner/infrastructure/coroot/cron-job-stranded-autoscaler-node-alerter.yaml"
role="${root_dir}/k8s/providers/hetzner/infrastructure/coroot/cluster-role-stranded-autoscaler-node-alerter.yaml"
kustomization="${root_dir}/k8s/providers/hetzner/infrastructure/kustomization.yaml"
coroot_kustomization="${root_dir}/k8s/providers/hetzner/infrastructure/coroot/kustomization.yaml"
ksail_config="${root_dir}/ksail.prod.yaml"
work_dir="$(mktemp -d)"
trap 'rm -rf "${work_dir}"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

container='.spec.jobTemplate.spec.template.spec.containers[] | select(.name == "alerter")'

# ---- The declared pools are exactly ksail.prod.yaml's pools --------------
# A pool removed from ksail.prod.yaml without updating this list would leave its
# nodes unreported, and a pool added there without it would page on every node
# the autoscaler legitimately creates. Either direction fails here.
config_pools="$(yq -r '.spec.cluster.autoscaler.node.pools[].name' "${ksail_config}" | sort | tr '\n' ' ' | sed 's/ $//')"
[ -n "${config_pools}" ] || fail 'no autoscaler pools found in ksail.prod.yaml; the query path is wrong'
declared_pools="$(yq -r "${container} | .env[] | select(.name == \"DECLARED_POOLS\") | .value" "${manifest}" |
  tr ' ' '\n' | sed '/^$/d' | sort | tr '\n' ' ' | sed 's/ $//')"
[ "${declared_pools}" = "${config_pools}" ] ||
  fail "DECLARED_POOLS (${declared_pools}) must equal the pools in ksail.prod.yaml (${config_pools})"
for pool in ${config_pools}; do
  case "${pool}" in
    autoscale-*) ;;
    *) fail "pool ${pool} does not start with autoscale-, so the sensor would never see its nodes" ;;
  esac
done

# ---- Wiring and least privilege -------------------------------------------
yq -e '.resources | any_c(. == "coroot/")' "${kustomization}" >/dev/null ||
  fail 'the Hetzner infrastructure overlay must include Coroot'
for file in cron-job service-account cluster-role cluster-role-binding; do
  MANIFEST="${file}-stranded-autoscaler-node-alerter.yaml" \
    yq -e '.resources | any_c(. == strenv(MANIFEST))' "${coroot_kustomization}" >/dev/null ||
    fail "${file} is not listed in the Coroot kustomization"
done
[ "$(yq -o=json '.rules' "${role}" | jq -c .)" = '[{"apiGroups":[""],"resources":["nodes","pods","events"],"verbs":["list"]},{"apiGroups":["longhorn.io"],"resources":["nodes"],"verbs":["list"]}]' ] ||
  fail 'the ClusterRole must grant list on nodes, pods, events and Longhorn nodes, and nothing else'
yq -e '.metadata.annotations."kustomize.toolkit.fluxcd.io/substitute" == "disabled"' "${manifest}" >/dev/null ||
  fail 'Flux substitution would blank the pod environment variables the script reads'
yq -e "${container} | .securityContext.readOnlyRootFilesystem == true" "${manifest}" >/dev/null ||
  fail 'the sensor must not need a writable root filesystem'
# curl restarts --max-time on every retry, so only --retry-max-time bounds a call.
script_body="$(yq -r "${container} | .command[2]" "${manifest}")"
curl_calls="$(grep -c 'curl -sS' <<<"${script_body}")"
bounded_calls="$(grep -c 'curl -sS.*--retry-max-time\|--max-time [0-9]* --retry-max-time' <<<"${script_body}")"
[ "${curl_calls}" -ge 2 ] && [ "${curl_calls}" = "${bounded_calls}" ] ||
  fail "every curl call must bound its whole retry sequence (${bounded_calls} of ${curl_calls})"
[ "$(yq -r '.spec.jobTemplate.spec.activeDeadlineSeconds' "${manifest}")" -ge 240 ] ||
  fail 'the Job deadline must cover the node read and both Alertmanager peers'
grep -Fq 'observability/stranded-autoscaler-node-alerter:' \
  "${root_dir}/k8s/bases/components/coroot-cronjob-failure-alert/cron-job-cronjob-failure-alert.yaml" ||
  fail 'the sensor must be on the CronJob failure detector watch list, or a broken sensor reads as a clean cluster'

# ---- Behaviour -------------------------------------------------------------
yq -r "${container} | .command[2]" "${manifest}" >"${work_dir}/sensor.sh"
image_wait="$(yq -r "${container} | .env[] | select(.name == \"IMAGE_WAIT_SECONDS\") | .value" "${manifest}")"
image_recent="$(yq -r "${container} | .env[] | select(.name == \"IMAGE_RECENT_SECONDS\") | .value" "${manifest}")"
[ "${image_wait}" = 900 ] || fail 'an image may be missing for 15 minutes before it is reported (#8667)'
# The schedule is every 15 minutes: a shorter window would lose the clock between runs.
[ "${image_recent}" -gt 900 ] || fail 'a replaced pod must still count at the next run'
mkdir -p "${work_dir}/sa" "${work_dir}/bin"
printf 'fixture-token\n' >"${work_dir}/sa/token"
printf 'fixture-ca\n' >"${work_dir}/sa/ca.crt"

cat >"${work_dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
output='' payload='' url=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) output="$2"; shift 2 ;;
    -d) payload="$2"; shift 2 ;;
    -w|--cacert|-H|-X|--retry|--retry-delay|--max-time|--retry-max-time) shift 2 ;;
    http*) url="$1"; shift ;;
    *) shift ;;
  esac
done
case "$url" in
  */api/v1/nodes\?limit=500)
    [ -n "$output" ] || exit 91
    cat "${CASE_DIR}/nodes.json" >"$output"
    cat "${CASE_DIR}/code" ;;
  */apis/longhorn.io/v1beta2/namespaces/longhorn-system/nodes\?limit=500)
    [ -n "$output" ] || exit 91
    [ ! -e "${CASE_DIR}/disk-unreachable" ] || exit 7
    cat "${CASE_DIR}/disks.json" >"$output"
    cat "${CASE_DIR}/disk-code" ;;
  http://coroot-prometheus.observability.*/api/v1/query)
    [ ! -e "${CASE_DIR}/store-unreachable" ] || exit 7
    cat "${CASE_DIR}/store.json" >"$output"
    cat "${CASE_DIR}/store-code" ;;
  */api/v1/pods\?fieldSelector=*\&limit=20)
    cat "${CASE_DIR}/pods.json" >"$output"
    cat "${CASE_DIR}/pods-code" ;;
  */api/v1/pods\?fieldSelector=*\&limit=20\&continue=next)
    cat "${CASE_DIR}/pods-2.json" >"$output"
    printf 200 ;;
  */api/v1/events\?fieldSelector=reason%3DFailed\&limit=20)
    cat "${CASE_DIR}/events.json" >"$output"
    cat "${CASE_DIR}/events-code" ;;
  *alertmanager-*/api/v2/alerts)
    printf '%s\n' "$payload" >>"${CASE_DIR}/alerts.jsonl"
    [ ! -e "${CASE_DIR}/reject-alerts" ] || exit 22 ;;
  *) exit 93 ;;
esac
STUB
chmod +x "${work_dir}/bin/curl"

node() { # name [control-plane]
  if [ "${2:-}" = cp ]; then
    jq -nc --arg n "$1" '{metadata:{name:$n,creationTimestamp:"2026-09-01T00:00:00Z",labels:{"node-role.kubernetes.io/control-plane":""}}}'
  else
    jq -nc --arg n "$1" '{metadata:{name:$n,creationTimestamp:"2026-09-01T00:00:00Z",labels:{}}}'
  fi
}

block() { # node free-percent
  jq -nc --arg n "$1" --argjson p "$2" '{metadata:{name:$n},spec:{disks:{"longhorn-v2":{diskType:"block"},"default-disk":{diskType:"filesystem"}}},status:{diskStatus:{
    "longhorn-v2":{diskType:"block",storageMaximum:1000,storageAvailable:($p*10),conditions:[{type:"Ready",status:"True"}]},
    "default-disk":{diskType:"filesystem",storageMaximum:1000,storageAvailable:10}}}}'
}

disks() { # Longhorn node...
  printf '%s\n' "$@" | jq -s '{kind:"NodeList",metadata:{},items:.}'
}

store() { # used-share
  jq -nc --arg v "$1" '{status:"success",data:{resultType:"vector",result:[{metric:{},value:[0,$v]}]}}'
}

list() { # kind item...
  local kind="$1"
  shift
  printf '%s\n' "$@" | jq -s --arg k "$kind" '{kind:$k,metadata:{},items:.}'
}
ago() { jq -nr --argjson s "$1" 'now - $s | floor | todate'; }
pod() { # namespace/workload pod-name owner-kind created-seconds-ago [waiting-reason] [init]
  jq -nc --arg t "$1" --arg n "$2" --arg k "$3" --arg c "$(ago "$4")" --arg r "${5:-}" --arg i "${6:-}" '
    ($t | split("/")) as [$ns, $w]
    | ([{name: "app", state: (if $r == "" then {running: {}} else {waiting: {reason: $r}} end)}]) as $state
    | ($n | split("-")[-2]) as $hash
    | {metadata: ({name: $n, namespace: $ns, creationTimestamp: $c}
        + (if $k == "Deployment" then {labels: {"pod-template-hash": $hash},
             ownerReferences: [{kind: "ReplicaSet", name: "\($w)-\($hash)", controller: true}]}
           elif $k == "none" then {}
           else {ownerReferences: [{kind: $k, name: $w, controller: true}]} end)),
       status: (if $i == "" then {phase: "Pending", containerStatuses: $state}
         else {phase: "Pending", initContainerStatuses: $state} end)}'
}
pull() { # namespace pod-name first-seconds-ago last-seconds-ago [message]
  jq -nc --arg ns "$1" --arg n "$2" --arg f "$(ago "$3")" --arg l "$(ago "$4")" --arg m "${5:-Error: ImagePullBackOff}" '
    {metadata: {creationTimestamp: $f}, involvedObject: {kind: "Pod", namespace: $ns, name: $n},
     reason: "Failed", message: $m, firstTimestamp: $f, lastTimestamp: $l}'
}

new_case() { # name node...
  case_dir="${work_dir}/$1"
  shift
  mkdir -p "${case_dir}/tmp"
  printf '200' >"${case_dir}/code"
  printf '200' >"${case_dir}/disk-code"
  printf '200' >"${case_dir}/store-code"
  store 0.3 >"${case_dir}/store.json"
  printf '200' >"${case_dir}/pods-code"
  printf '200' >"${case_dir}/events-code"
  list PodList "$(pod apps/web web-6d5f8b7c9d-x2k4p Deployment 90000)" >"${case_dir}/pods.json"
  list EventList >"${case_dir}/events.json"
  disks "$(block autoscale-longhorn-v1-48cc0248100315b5 90)" >"${case_dir}/disks.json"
  printf '%s\n' "$@" | jq -s '{kind:"NodeList",metadata:{},items:.}' >"${case_dir}/nodes.json"
  sed -e "s#/tmp/#${case_dir}/tmp/#g" \
    -e "s#/var/run/secrets/kubernetes.io/serviceaccount#${work_dir}/sa#g" \
    "${work_dir}/sensor.sh" >"${case_dir}/sensor.sh"
}

run_case() {
  result=0
  PATH="${work_dir}/bin:${PATH}" CASE_DIR="${case_dir}" DECLARED_POOLS="${pools:-autoscale-cx43 autoscale-cx53}" DISK_FREE_PERCENT=40 \
    DISK_CRITICAL_PERCENT=20 STORE_USED_PERCENT="${store_limit}" \
    IMAGE_WAIT_SECONDS="${image_wait}" IMAGE_RECENT_SECONDS="${image_recent}" \
    KUBERNETES_SERVICE_HOST=api.example.invalid KUBERNETES_SERVICE_PORT_HTTPS=443 \
    sh "${case_dir}/sensor.sh" >"${case_dir}/output.log" 2>&1 || result=$?
}

store_limit="$(yq -r "${container} | .env[] | select(.name == \"STORE_USED_PERCENT\") | .value" "${manifest}")"
[ "${store_limit}" -gt 0 ] && [ "${store_limit}" -le 80 ] || fail 'the snapshot storage alert must fire while there is still room (#9034)'

baseline=("$(node prod-control-plane-2 cp)" "$(node prod-worker-1)")

new_case healthy "${baseline[@]}" "$(node autoscale-cx43-43ba6e06c178f438)" "$(node autoscale-cx53-0123456789abcdef)"
run_case
[ "$result" = 0 ] || fail "declared-pool nodes must succeed: $(cat "${case_dir}/output.log")"
[ ! -e "${case_dir}/alerts.jsonl" ] || fail 'declared-pool nodes must not alert'
grep -q 'every autoscaler node belongs to a declared pool' "${case_dir}/output.log" || fail 'a clean result must say so'

# The #3178 shape: a node from a pool that ksail.prod.yaml no longer declares.
new_case stranded "${baseline[@]}" "$(node autoscale-cx43-43ba6e06c178f438)" "$(node autoscale-cx33-3132cc6ce1a4b0c9)"
run_case
[ "$result" = 0 ] || fail "a stranded node must be delivered: $(cat "${case_dir}/output.log")"
[ "$(wc -l <"${case_dir}/alerts.jsonl" | tr -d ' ')" = 2 ] || fail 'every Alertmanager peer must receive the alert'
head -n1 "${case_dir}/alerts.jsonl" | jq -e 'length == 1
  and .[0].labels.alertname == "StrandedAutoscalerNode"
  and .[0].labels.node == "autoscale-cx33-3132cc6ce1a4b0c9"
  and .[0].labels.pool == "autoscale-cx33"
  and (.[0].endsAt | test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$"))' >/dev/null ||
  fail 'the alert must name the stranded node and its pool, and only that node'

# A pool whose name is a prefix of a declared one must not hide behind it.
new_case prefix "${baseline[@]}" "$(node autoscale-cx4-0123456789abcdef)"
run_case
head -n1 "${case_dir}/alerts.jsonl" | jq -e '.[0].labels.pool == "autoscale-cx4"' >/dev/null ||
  fail 'pool matching must be exact, not by prefix'

# An autoscaler-prefixed name without the <pool>-<hex> shape is reported, not ignored.
new_case unparsed "${baseline[@]}" "$(node autoscale-manual)"
run_case
head -n1 "${case_dir}/alerts.jsonl" | jq -e '.[0].labels.pool == "unparsed"' >/dev/null ||
  fail 'an unparseable autoscaler node name must alert'

new_case rejected "${baseline[@]}" "$(node autoscale-cx33-3132cc6ce1a4b0c9)"
touch "${case_dir}/reject-alerts"
run_case
[ "$result" != 0 ] || fail 'an alert no peer accepted must fail the Job'

# A block disk below the floor alerts; a file-system disk below it does not.
floor="$(yq -r "${container} | .env[] | select(.name == \"DISK_FREE_PERCENT\") | .value" "${manifest}")"
[ "${floor}" -gt 25 ] || fail 'the disk alert must fire above the 25% floor where Longhorn stops placing replicas'
critical="$(yq -r "${container} | .env[] | select(.name == \"DISK_CRITICAL_PERCENT\") | .value" "${manifest}")"
[ "${critical}" -gt 0 ] && [ "${critical}" -lt "${floor}" ] || fail 'the critical disk alert must fire after the first one'
new_case disk-low "${baseline[@]}"
disks "$(block node-a 39)" "$(block node-b 40)" >"${case_dir}/disks.json"
run_case
[ "$result" = 0 ] || fail "a low disk must be delivered: $(cat "${case_dir}/output.log")"
[ "$(wc -l <"${case_dir}/alerts.jsonl" | tr -d ' ')" = 2 ] || fail 'every Alertmanager peer must receive the disk alert'
head -n1 "${case_dir}/alerts.jsonl" | jq -e 'length == 1
  and .[0].labels == {alertname: "LonghornDiskSpaceLow", severity: "warning", node: "node-a", disk: "longhorn-v2"}' >/dev/null ||
  fail 'only the block disk below the floor must alert'
grep -q 'every autoscaler node belongs' "${case_dir}/output.log" || fail 'a disk alert must not hide the node result'

# Much less space is a second alert beside the first, so it gets its own issue.
new_case disk-critical "${baseline[@]}"
disks "$(block node-a 19)" "$(block node-b 20)" >"${case_dir}/disks.json"
run_case
[ "$result" = 0 ] || fail "a critical disk must be delivered: $(cat "${case_dir}/output.log")"
head -n1 "${case_dir}/alerts.jsonl" | jq -e '[.[].labels | "\(.alertname) \(.severity) \(.node) \(.disk)"] == [
  "LonghornDiskSpaceLow warning node-a longhorn-v2", "LonghornDiskSpaceCritical critical node-a longhorn-v2",
  "LonghornDiskSpaceLow warning node-b longhorn-v2"] and (.[1].annotations.description | contains("below 20%"))' >/dev/null ||
  fail "a disk below 20% must raise both alerts, and one at 20% only the first: $(cat "${case_dir}/alerts.jsonl")"

new_case both "${baseline[@]}" "$(node autoscale-cx33-3132cc6ce1a4b0c9)"
disks "$(block node-a 25)" >"${case_dir}/disks.json"
run_case
head -n1 "${case_dir}/alerts.jsonl" | jq -e '[.[].labels.alertname] == ["StrandedAutoscalerNode", "LonghornDiskSpaceLow"]' >/dev/null ||
  fail 'a stranded node and a low disk must both alert'

# One corruption per kind of broken Longhorn read. Each is run alone and beside a
# stranded node, whose alert must still be delivered.
break_disks() { # problem
  case "$1" in
    http-error) printf '403' >"${case_dir}/disk-code" ;;
    wrong-kind) printf '{"kind":"Status","items":[]}' >"${case_dir}/disks.json" ;;
    paginated) disks "$(block node-a 90)" | jq '.metadata.continue = "next"' >"${case_dir}/disks.json" ;;
    empty) printf '{"kind":"NodeList","metadata":{},"items":[]}' >"${case_dir}/disks.json" ;;
    no-block-disk) disks "$(block node-a 90 | jq -c 'del(.spec.disks["longhorn-v2"]) | del(.status.diskStatus["longhorn-v2"])')" >"${case_dir}/disks.json" ;;
    no-capacity) disks "$(block node-a 90 | jq -c '.status.diskStatus["longhorn-v2"].storageMaximum = 0')" >"${case_dir}/disks.json" ;;
    text-size) disks "$(block node-a 90 | jq -c '.status.diskStatus["longhorn-v2"].storageAvailable = "900"')" >"${case_dir}/disks.json" ;;
    missing-status) disks "$(block node-a 90)" "$(block node-b 90 | jq -c 'del(.status.diskStatus["longhorn-v2"])')" >"${case_dir}/disks.json" ;;
    unreachable) touch "${case_dir}/disk-unreachable" ;;
    not-ready) disks "$(block node-a 90)" "$(block node-b 90 | jq -c '.status.diskStatus["longhorn-v2"].conditions = [{type:"Ready",status:"False"}]')" >"${case_dir}/disks.json" ;;
  esac
}
for problem in http-error wrong-kind paginated empty no-block-disk no-capacity text-size missing-status unreachable not-ready; do
  new_case "disk-$problem" "${baseline[@]}"
  break_disks "$problem"
  run_case
  [ "$result" != 0 ] || fail "${problem} disk data must fail the Job rather than claim free space"
  [ ! -e "${case_dir}/alerts.jsonl" ] || fail "${problem} disk data must not deliver a partial result"
  grep -q 'ERROR: ' "${case_dir}/output.log" || fail "${problem} disk data must be reported"
  new_case "disk-$problem-stranded" "${baseline[@]}" "$(node autoscale-cx33-3132cc6ce1a4b0c9)"
  break_disks "$problem"
  run_case
  [ "$result" != 0 ] || fail "${problem} disk data must fail the Job even when a node is stranded"
  head -n1 "${case_dir}/alerts.jsonl" | jq -e '[.[].labels.alertname] == ["StrandedAutoscalerNode"]' >/dev/null ||
    fail "${problem} disk data must not hide the stranded node"
done

# A disk that is not Ready fails the Job but must not hide a low disk elsewhere.
new_case disk-not-ready-low "${baseline[@]}"
disks "$(block node-a 30)" "$(block node-b 90 | jq -c '.status.diskStatus["longhorn-v2"].conditions = [{type:"Ready",status:"False"}]')" >"${case_dir}/disks.json"
run_case
[ "$result" != 0 ] || fail 'a disk that is not Ready must fail the Job'
head -n1 "${case_dir}/alerts.jsonl" | jq -e '[.[].labels | {alertname, node}] == [{alertname: "LonghornDiskSpaceLow", node: "node-a"}]' >/dev/null ||
  fail 'a disk that is not Ready must not hide a low disk elsewhere'
grep -q 'without usable data: node-b/longhorn-v2' "${case_dir}/output.log" || fail 'the unusable disk must be named'

# ---- The agents' snapshot storage (#9034) ----
new_case store-below "${baseline[@]}"
store "0.$((store_limit - 1))9" >"${case_dir}/store.json"
run_case
[ "$result" = 0 ] || fail "a store below its limit must succeed: $(cat "${case_dir}/output.log")"
[ ! -e "${case_dir}/alerts.jsonl" ] || fail 'a store below its limit must stay quiet'
grep -q "has used $((store_limit - 1))% of its volume" "${case_dir}/output.log" || fail 'the log must show the figure'

new_case store-full "${baseline[@]}" "$(node autoscale-cx33-3132cc6ce1a4b0c9)"
store "0.${store_limit}" >"${case_dir}/store.json"
disks "$(block node-a 30)" >"${case_dir}/disks.json"
run_case
[ "$result" = 0 ] || fail "a full store must be delivered: $(cat "${case_dir}/output.log")"
head -n1 "${case_dir}/alerts.jsonl" | jq -e '[.[].labels.alertname] == ["StrandedAutoscalerNode", "LonghornDiskSpaceLow", "SnapshotStorageSpaceLow"]
  and .[2].labels == {alertname: "SnapshotStorageSpaceLow", severity: "warning", namespace: "ate-system", volume: "rustfs-data-v2"}
  and (.[2].endsAt | fromdate) > now' >/dev/null || fail "a store at its limit must alert beside the others: $(cat "${case_dir}/alerts.jsonl")"
grep -q "SnapshotStorageSpaceLow: ate-system (rustfs-data-v2)" "${case_dir}/output.log" || fail 'the log must name the volume'

# No figure fails the run, after the other alerts were delivered.
for problem in http-error unreachable no-series two-series failed-query not-a-number too-large; do
  new_case "store-${problem}" "${baseline[@]}" "$(node autoscale-cx33-3132cc6ce1a4b0c9)"
  case "$problem" in
    http-error) printf '503' >"${case_dir}/store-code" ;;
    unreachable) touch "${case_dir}/store-unreachable" ;;
    no-series) store 0.3 | jq '.data.result = []' >"${case_dir}/store.json" ;;
    two-series) store 0.3 | jq '.data.result += .data.result' >"${case_dir}/store.json" ;;
    failed-query) store 0.3 | jq '.status = "error"' >"${case_dir}/store.json" ;;
    not-a-number) store NaN >"${case_dir}/store.json" ;;
    too-large) store 1.5 >"${case_dir}/store.json" ;;
  esac
  run_case
  [ "$result" != 0 ] || fail "${problem}: a store without a figure must fail the Job"
  head -n1 "${case_dir}/alerts.jsonl" | jq -e '[.[].labels.alertname] == ["StrandedAutoscalerNode"]' >/dev/null ||
    fail "${problem}: a store without a figure must not hide the stranded node"
  grep -q "ERROR: .*snapshot storage" "${case_dir}/output.log" || fail "${problem}: the log must name the store"
done

# Broken reads must fail, never report "nothing stranded".
for problem in http-error wrong-kind paginated empty no-control-plane no-pools; do
  new_case "$problem" "${baseline[@]}" "$(node autoscale-cx33-3132cc6ce1a4b0c9)"
  pools=''
  case "$problem" in
    http-error) printf '403' >"${case_dir}/code" ;;
    wrong-kind) printf '{"kind":"Status","items":[]}' >"${case_dir}/nodes.json" ;;
    paginated) jq '.metadata.continue = "next"' "${case_dir}/nodes.json" >"${case_dir}/n.json" && mv "${case_dir}/n.json" "${case_dir}/nodes.json" ;;
    empty) printf '{"kind":"NodeList","metadata":{},"items":[]}' >"${case_dir}/nodes.json" ;;
    no-control-plane) jq '.items |= map(.metadata.labels = {})' "${case_dir}/nodes.json" >"${case_dir}/n.json" && mv "${case_dir}/n.json" "${case_dir}/nodes.json" ;;
    no-pools) pools=' ' ;;
  esac
  run_case
  unset pools
  [ "$result" != 0 ] || fail "${problem} must fail the Job rather than claim a clean cluster"
  [ ! -e "${case_dir}/alerts.jsonl" ] || fail "${problem} must not deliver a partial result"
  ! grep -q 'every autoscaler node belongs' "${case_dir}/output.log" || fail "${problem} reported a clean cluster"
done

# ---- Images a workload cannot download (#8667) ----
image_alerts() { if [ -e "${case_dir}/alerts.jsonl" ]; then head -n1 "${case_dir}/alerts.jsonl"; else printf '[]'; fi; }
expect_images() { # label workload...
  local label="$1"
  shift
  [ "$result" = 0 ] || fail "${label}: the run must succeed: $(cat "${case_dir}/output.log")"
  image_alerts | jq -e --arg want "$*" \
    'all(.[]; .labels.alertname == "ImagePullFailing") and ([.[] | "\(.labels.namespace)/\(.labels.workload)"] | join(" ")) == $want' >/dev/null ||
    fail "${label}: expected [$*], got $(image_alerts)"
}

# It fires after 15 minutes, for the workload and without a pod in its identity.
new_case image-stuck "${baseline[@]}"
list PodList "$(pod apps/web web-6d5f8b7c9d-x2k4p Deployment 1000 ImagePullBackOff)" >"${case_dir}/pods.json"
list EventList "$(pull apps web-6d5f8b7c9d-x2k4p 990 60)" >"${case_dir}/events.json"
run_case
expect_images 'an image missing for over 15 minutes alerts' apps/web
[ "$(wc -l <"${case_dir}/alerts.jsonl" | tr -d ' ')" = 2 ] || fail 'every Alertmanager peer must receive the image alert'
image_alerts | jq -e '.[0].labels == {alertname: "ImagePullFailing", severity: "warning", namespace: "apps", workload: "web"}
  and (.[0].endsAt | fromdate) > now' >/dev/null || fail 'the alert identity must be the workload, never a pod'

# ... and clears: once the image arrives, no run renews the alert, so it ends at endsAt.
rm "${case_dir}/alerts.jsonl"
list PodList "$(pod apps/web web-6d5f8b7c9d-x2k4p Deployment 1900)" >"${case_dir}/pods.json"
run_case
expect_images 'a workload that runs again must not be reported'
grep -q 'no workload has waited' "${case_dir}/output.log" || fail 'a clean result must say so'

new_case image-slow "${baseline[@]}"
list PodList "$(pod apps/web web-6d5f8b7c9d-x2k4p Deployment 800 ErrImagePull)" >"${case_dir}/pods.json"
list EventList "$(pull apps web-6d5f8b7c9d-x2k4p 790 60)" >"${case_dir}/events.json"
run_case
expect_images 'an image missing for under 15 minutes stays quiet'

# Replacing the pod neither restarts the clock nor changes the alert.
new_case image-replaced "${baseline[@]}"
list PodList "$(pod apps/web web-6d5f8b7c9d-b7b7b Deployment 120 ErrImagePull)" >"${case_dir}/pods.json"
list EventList "$(pull apps web-6d5f8b7c9d-b7b7b 110 60)" "$(pull apps web-6d5f8b7c9d-x2k4p 1320 125)" >"${case_dir}/events.json"
run_case
expect_images 'a replaced pod keeps the clock of its workload' apps/web

# A pod that failed long ago is another fault, and another workload has its own clock.
new_case image-old-fault "${baseline[@]}"
list PodList "$(pod apps/web web-6d5f8b7c9d-b7b7b Deployment 120 ErrImagePull)" >"${case_dir}/pods.json"
list EventList "$(pull apps web-6d5f8b7c9d-b7b7b 110 60)" "$(pull apps web-6d5f8b7c9d-x2k4p 3500 3000)" \
  "$(pull apps web-worker-6d5f8b7c9d-x2k4p 3500 60)" "$(pull other web-6d5f8b7c9d-x2k4p 3500 60)" >"${case_dir}/events.json"
run_case
expect_images 'an earlier fault or a similarly named workload must not start the clock'

# One copy that failed and has its image by now does not start the clock of another.
new_case image-recovered-copy "${baseline[@]}"
list PodList "$(pod apps/web web-6d5f8b7c9d-x2k4p Deployment 1100)" "$(pod apps/web web-6d5f8b7c9d-b7b7b Deployment 20 ErrImagePull)" >"${case_dir}/pods.json"
list EventList "$(pull apps web-6d5f8b7c9d-x2k4p 1080 600)" "$(pull apps web-6d5f8b7c9d-b7b7b 10 5)" >"${case_dir}/events.json"
run_case
expect_images 'a copy that has recovered must not start the clock of a new one'

# A DaemonSet called web-db is not a revision of the Deployment web.
new_case image-similar-name "${baseline[@]}"
list PodList "$(pod apps/web web-6d5f8b7c9d-b7b7b Deployment 120 ErrImagePull)" >"${case_dir}/pods.json"
list EventList "$(pull apps web-db-x2k4p 3500 60)" "$(pull apps web-x2k4p 3500 60)" >"${case_dir}/events.json"
run_case
expect_images 'a similarly named workload must not start the clock'

# Kubernetes may fold repeated events into one with a prefix.
new_case image-combined-events "${baseline[@]}"
list PodList "$(pod apps/agent agent-x2k4p DaemonSet 100 ImagePullBackOff)" >"${case_dir}/pods.json"
list EventList "$(pull apps agent-b7b7b 1000 60 '(combined from similar events): Error: ImagePullBackOff')" >"${case_dir}/events.json"
run_case
expect_images 'a folded event counts' apps/agent

# A container of a running pod that restarts on a missing image counts from its
# first failed pull, not from the age of the pod.
new_case image-restarted "${baseline[@]}"
list PodList "$(pod apps/db db-0 StatefulSet 900000 ImagePullBackOff)" >"${case_dir}/pods.json"
list EventList "$(pull apps db-0 300 60 'Failed to pull image "registry.example.invalid/db": timeout')" >"${case_dir}/events.json"
run_case
expect_images 'an old pod with a new fault stays quiet for 15 minutes'

# Kubernetes keeps the first time of a repeated event, so an earlier fault that
# ended when the container ran must not start the clock of a new one.
new_case image-second-fault "${baseline[@]}"
ran() { # pod-json stopped-seconds-ago
  jq -c --arg t "$(ago "$2")" '.status.containerStatuses[0].lastState = {terminated: {finishedAt: $t}}' <<<"$1"
}
list PodList "$(ran "$(pod apps/db db-0 StatefulSet 900000 ImagePullBackOff)" 60)" >"${case_dir}/pods.json"
list EventList "$(pull apps db-0 86400 20)" >"${case_dir}/events.json"
run_case
expect_images 'a second fault in an old pod gets its own 15 minutes'

new_case image-second-fault-lasts "${baseline[@]}"
list PodList "$(ran "$(pod apps/db db-0 StatefulSet 900000 ImagePullBackOff)" 1000)" >"${case_dir}/pods.json"
list EventList "$(pull apps db-0 86400 20)" >"${case_dir}/events.json"
run_case
expect_images 'a second fault that lasts alerts' apps/db

# A StatefulSet pod keeps its name when it is replaced. The fault goes on, so the
# clock must not restart with the new pod.
new_case image-replaced-same-name "${baseline[@]}"
list PodList "$(pod apps/db db-0 StatefulSet 120 ImagePullBackOff)" >"${case_dir}/pods.json"
list EventList "$(pull apps db-0 1320 130)" "$(pull apps db-0 110 20)" >"${case_dir}/events.json"
run_case
expect_images 'a replaced pod with the same name must not restart the clock' apps/db

# Without events, the pod that has waited longest decides.
new_case image-longest-wait "${baseline[@]}"
list PodList "$(pod apps/agent agent-x2k4p DaemonSet 1000 ImagePullBackOff)" \
  "$(pod apps/agent agent-b7b7b DaemonSet 10 ImagePullBackOff)" >"${case_dir}/pods.json"
run_case
expect_images 'a new pod must not restart the clock of its workload' apps/agent

# Every kind of owner, one alert per workload, and init containers.
new_case image-kinds "${baseline[@]}"
list PodList "$(pod apps/agent agent-x2k4p DaemonSet 1000 ImagePullBackOff)" \
  "$(pod apps/agent agent-b7b7b DaemonSet 1000 ImagePullBackOff)" "$(pod apps/db db-1 StatefulSet 1000 InvalidImageName init)" \
  "$(pod apps/lone lone none 1000 ErrImageNeverPull)" "$(pod apps/crash crash-x2k4p DaemonSet 1000 CrashLoopBackOff)" \
  "$(pod apps/gone gone-x2k4p DaemonSet 1000 ImagePullBackOff | jq -c '.metadata.deletionTimestamp = "2026-12-25T00:00:00Z"')" >"${case_dir}/pods.json"
run_case
expect_images 'each waiting workload alerts once, whoever owns it' apps/agent apps/db apps/lone

new_case image-pages "${baseline[@]}"
jq '.metadata.continue = "next"' "${case_dir}/pods.json" >"${case_dir}/n.json" && mv "${case_dir}/n.json" "${case_dir}/pods.json"
list PodList "$(pod apps/web web-6d5f8b7c9d-x2k4p Deployment 1000 ImagePullBackOff)" >"${case_dir}/pods-2.json"
run_case
expect_images 'every page of the pod list is judged' apps/web

# A broken read fails the run after the node alert was delivered.
for problem in pods-code events-code pods-shape events-shape no-pods; do
  new_case "image-${problem}" "${baseline[@]}" "$(node autoscale-cx33-3132cc6ce1a4b0c9)"
  case "$problem" in
    *-code) printf '403' >"${case_dir}/${problem}" ;;
    *-shape) printf '{"kind":"Status","items":[]}' >"${case_dir}/${problem%-shape}.json" ;;
    no-pods) list PodList >"${case_dir}/pods.json" ;;
  esac
  run_case
  [ "$result" != 0 ] || fail "${problem} must fail the Job rather than claim every image is there"
  image_alerts | jq -e '[.[].labels.alertname] == ["StrandedAutoscalerNode"]' >/dev/null || fail "${problem} must not hide the stranded node"
  ! grep -q 'no workload has waited' "${case_dir}/output.log" || fail "${problem} reported a clean cluster"
done

printf 'PASS: stranded autoscaler node alert\n'
