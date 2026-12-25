#!/usr/bin/env bash
# Measures a full Velero restore on throwaway clusters inside this runner
# (platform#8675): how much memory Velero needs, and whether everything comes back.
#
# All data is made up. The script needs no secret and cannot reach production.
# Velero runs with the chart version and settings this repository deploys. Only
# the storage address, the credentials and the server's memory limit differ.
#
# Order: create objects and volumes, list them, back them up, delete the
# cluster, restore into an empty one and compare with the list. Then empty the
# volumes and restore twice more, over applications that already exist: once with
# the pods from the backup, once with new ones.
#
# Not covered: volume snapshots, admission policies, and how long a restore takes
# with production's volumes. The volumes here are small.
#
# Usage: OBJECTS=25000 RESTORE_MEMORY_LIMIT=8Gi measure-full-restore.sh
#        measure-full-restore.sh objects <count>   (prints the objects, contacts nothing)
#        measure-full-restore.sh values <limit>    (prints Velero's settings, contacts nothing)
set -euo pipefail
export LC_ALL=C

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly controllers="$root/k8s/bases/infrastructure/controllers"
readonly namespaces=50 kinds=200 apps=20
readonly bucket=made-up-backups access_key=made-up-key secret_key=made-up-password

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

step() {
  printf '\n[%4ss] %s\n' "$SECONDS" "$*"
}

# One JSON document per line. Of 25,000 objects, 10,000 are custom resources of
# 200 kinds, 6,000 are ConfigMaps (40 of them large), 5,000 are Secrets, and
# 4,000 are accounts, roles, bindings, Services and Deployments.
objects() {
  local total=$1
  if [[ ! $total =~ ^[0-9]{5,6}$ ]] || ((total % 25000 != 0)); then fail 'the object count must be a multiple of 25000'; fi
  jq -nc --argjson scale "$((total / 25000))" --argjson namespaces "$namespaces" --argjson kinds "$kinds" '
    def pad: tostring | (3 - length) as $n | (if $n > 0 then "0" * $n else "" end) + .;
    def ns: "made-up-" + (. % $namespaces | pad);
    def text($size): "made-up text " * ($size / 13 | ceil);
    def meta($name): {name: ($name + "-" + tostring), namespace: ns,
      labels: {"app.kubernetes.io/part-of": "made-up", "example.test/group": (. % 10 | tostring)},
      annotations: {"example.test/note": text(200)}};
    (range($namespaces) | {apiVersion: "v1", kind: "Namespace", metadata: {name: ns, labels: {"example.test/made-up": "true"}}}),
    (range($kinds) | pad as $k | {apiVersion: "apiextensions.k8s.io/v1", kind: "CustomResourceDefinition",
      metadata: {name: "kind\($k)s.example.test"},
      spec: {group: "example.test", scope: "Namespaced",
        names: {plural: "kind\($k)s", singular: "kind\($k)", kind: "Kind\($k)"},
        versions: [{name: "v1", served: true, storage: true, schema: {openAPIV3Schema: {type: "object",
          properties: {spec: {type: "object", properties: ([range(100) | {key: "field\(.)", value: {type: "string", description: text(200)}}] | from_entries)}}}}}]}}),
    (range(5960 * $scale) | {apiVersion: "v1", kind: "ConfigMap", metadata: meta("config"), data: {text: text(1000)}}),
    (range(40 * $scale) | {apiVersion: "v1", kind: "ConfigMap", metadata: meta("large"), data: {text: text(700000)}}),
    (range(5000 * $scale) | {apiVersion: "v1", kind: "Secret", type: "Opaque", metadata: meta("fake"), data: {text: (text(1000) | @base64)}}),
    (range(2000 * $scale) | {apiVersion: "v1", kind: "ServiceAccount", metadata: meta("account")}),
    (range(500 * $scale) | {apiVersion: "rbac.authorization.k8s.io/v1", kind: "Role", metadata: meta("role"),
      rules: [{apiGroups: [""], resources: ["configmaps"], verbs: ["get"]}]}),
    (range(500 * $scale) | {apiVersion: "rbac.authorization.k8s.io/v1", kind: "RoleBinding", metadata: meta("binding"),
      roleRef: {apiGroup: "rbac.authorization.k8s.io", kind: "Role", name: "role-\(.)"},
      subjects: [{kind: "ServiceAccount", name: "account-\(.)", namespace: ns}]}),
    (range(500 * $scale) | {apiVersion: "v1", kind: "Service", metadata: meta("service"),
      spec: {selector: {app: "none"}, ports: [{port: 80}]}}),
    (range(500 * $scale) | {apiVersion: "apps/v1", kind: "Deployment", metadata: meta("app"),
      spec: {replicas: 0, selector: {matchLabels: {app: "app-\(.)"}}, template: {metadata: {labels: {app: "app-\(.)"}},
        spec: {containers: [{name: "app", image: "registry.k8s.io/pause:3.10"}]}}}}),
    (range(10000 * $scale) | (. % $kinds | pad) as $k | {apiVersion: "example.test/v1", kind: "Kind\($k)",
      metadata: (meta("resource") + {finalizers: ["example.test/keep"]}),
      spec: ([range(10) | {key: "field\(.)", value: text(150)}] | from_entries)})'
}

# Twenty running applications with two volumes each.
applications() {
  jq -nc --argjson apps "$apps" '
    range($apps) | ("made-up-" + (if . < 10 then "00" else "0" end) + tostring) as $ns | "stateful-\(.)" as $app |
    ("data", "files" | {apiVersion: "v1", kind: "PersistentVolumeClaim", metadata: {name: "\($app)-\(.)", namespace: $ns},
      spec: {accessModes: ["ReadWriteOnce"], resources: {requests: {storage: "100Mi"}}}}),
    {apiVersion: "apps/v1", kind: "Deployment", metadata: {name: $app, namespace: $ns, labels: {"example.test/stateful": "true"}},
      spec: {replicas: 1, strategy: {type: "Recreate"}, selector: {matchLabels: {app: $app}}, template: {metadata: {labels: {app: $app}},
        spec: {containers: [{name: "app", image: "registry.k8s.io/pause:3.10",
            volumeMounts: [{name: "data", mountPath: "/data"}, {name: "files", mountPath: "/files"}]}],
          volumes: [("data", "files") | {name: ., persistentVolumeClaim: {claimName: "\($app)-\(.)"}}]}}}}'
}

# The settings production deploys, with only this test's differences.
values() {
  memory_limit=$1 storage_url=${2:-http://storage.invalid:9000} storage_bucket=$bucket yq -e '.spec.values |
    .resources.limits.memory = strenv(memory_limit) |
    .schedules = {} |
    .configuration.backupStorageLocation[0].bucket = strenv(storage_bucket) |
    .configuration.backupStorageLocation[0].prefix = "velero" |
    .configuration.backupStorageLocation[0].config.region = "us-east-1" |
    .configuration.backupStorageLocation[0].config.s3Url = strenv(storage_url) |
    .replicaCount = 1 |
    .nodeAgent.extraArgs = ["--data-mover-prepare-timeout=2h"] |
    del(.priorityClassName, .nodeAgent.priorityClassName)' "$controllers/velero/helm-release.yaml"
}

case ${1:-} in
  objects)
    objects "${2:-25000}"
    exit
    ;;
  applications)
    applications
    exit
    ;;
  values)
    values "${2:-8Gi}"
    exit
    ;;
  '') ;;
  *) fail "unknown argument $1" ;;
esac

[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_TEMP:-} == /* ]] || fail 'run the measurement only inside a GitHub Actions runner'
readonly work="$RUNNER_TEMP/full-restore"
readonly object_count=${OBJECTS:?} limit=${RESTORE_MEMORY_LIMIT:?}
export KUBECONFIG="$work/kubeconfig"
mkdir -p "$work"
report="${GITHUB_STEP_SUMMARY:-/dev/null}"
cluster='' watcher=''

finish() {
  local rc=$?
  [[ -z $watcher ]] || kill "$watcher" 2>/dev/null || true
  if ((rc != 0)) && [[ -n $cluster ]]; then
    kubectl get pods -A --field-selector=status.phase!=Succeeded -o wide | grep -vE ' Running ' | head -30 || true
    kubectl -n velero get backups,restores,backupstoragelocations,podvolumebackups,podvolumerestores -o wide | head -60 || true
    kubectl -n velero logs -l name=velero --tail=-1 | grep -E 'level=(error|warning|fatal)|panic' | cut -c1-600 | tail -25 || true
  fi
  docker rm -f made-up-storage >/dev/null 2>&1 || true
  for name in source target; do kind delete cluster --name "$name" >/dev/null 2>&1 || true; done
  exit "$rc"
}
trap finish EXIT

# start_cluster <name>: its volumes are folders of this runner, so the files can
# be written and compared from outside.
start_cluster() {
  cluster=$1
  mkdir -p "$work/volumes-$cluster"
  kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --wait 120s \
    --image kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed --config - <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraMounts:
      - hostPath: $work/volumes-$cluster
        containerPath: /var/local-path-provisioner
YAML
  [[ $(kubectl config view --minify -o 'jsonpath={.clusters[0].cluster.server}') == https://127.0.0.1:* ]] ||
    fail 'this is not the cluster created here'
  # Velero copies files from local volumes, not from hostPath ones.
  kubectl annotate storageclass standard defaultVolumeType=local
}

start_storage() {
  local image
  image=$(yq -e '.spec.template.spec.containers[0].image' "$root/k8s/providers/docker/infrastructure/controllers/minio/deployment.yaml")
  printf '{"identities":[{"name":"made-up","credentials":[{"accessKey":"%s","secretKey":"%s"}],"actions":["Admin","Read","List","Tagging","Write"]}]}' \
    "$access_key" "$secret_key" >"$work/s3.json"
  docker pull --quiet "$image"
  docker run -d --name made-up-storage --network kind -v "$work/s3.json:/etc/s3.json:ro" --entrypoint /usr/bin/weed "$image" \
    server -dir=/data -filer -s3 -s3.port=9000 -s3.config=/etc/s3.json -master.telemetry=false \
    -master.volumeSizeLimitMB=256 -volume.max=60 >/dev/null
  endpoint="http://$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' made-up-storage):9000"
  curl --silent --show-error --fail --retry 30 --retry-delay 2 --retry-all-errors --output /dev/null \
    --aws-sigv4 aws:amz:us-east-1:s3 --user "$access_key:$secret_key" -X PUT "$endpoint/$bucket"
}

# install_velero <memory limit>
install_velero() {
  local release="$controllers/velero/helm-release.yaml" name
  values "$1" "$endpoint" >"$work/values.yaml"
  # shellcheck disable=SC2016 # A Flux variable, not a shell one.
  ! grep -vE '^ *#' "$work/values.yaml" | grep '\${' || fail 'a production setting has no value here'
  kubectl create namespace velero
  printf '[default]\naws_access_key_id=%s\naws_secret_access_key=%s\n' "$access_key" "$secret_key" >"$work/cloud"
  # The second key encrypts the copied files. Production keeps both in one Secret too.
  for name in velero-r2-credentials velero-repo-credentials; do
    kubectl -n velero create secret generic "$name" --from-file=cloud="$work/cloud" \
      --from-literal=repository-password=made-up-password
  done
  helm install velero velero --repo "$(yq -e .spec.url "$controllers/velero/helm-repository.yaml")" \
    --version "$(yq -e .spec.chart.spec.version "$release")" --namespace velero --values "$work/values.yaml" \
    --wait --timeout 8m >/dev/null
  kubectl -n velero wait backupstoragelocation/default --for=jsonpath='{.status.phase}'=Available --timeout=3m
}

# The kernel's own peak of each Velero container, read from this runner. The
# program's memory (anon) is sampled once per second, because the kernel's peak
# also counts file cache, which it can drop.
watch_memory() {
  local file=$1 name id group
  : >"$file"
  while true; do
    while read -r name id; do
      group=$(sudo find /sys/fs/cgroup -type d -name "*${id}*" -print -quit 2>/dev/null) || true
      [[ -n $group ]] || continue
      printf '%s %s %s\n' "$name" "$(sudo cat "$group/memory.peak" 2>/dev/null || echo 0)" \
        "$(sudo awk '$1 == "anon" {print $2}' "$group/memory.stat" 2>/dev/null || echo 0)" >>"$file"
    done < <(kubectl -n velero get pods -o json 2>/dev/null | jq -r '.items[].status.containerStatuses[]? |
      select(.state.running) | [(if .name == "velero" or .name == "node-agent" then .name else "helper" end), (.containerID | sub(".*//"; ""))] | join(" ")')
    sleep 1
  done
}

start_watch() {
  memory_file="$work/memory-$1"
  watch_memory "$memory_file" &
  watcher=$!
}

stop_watch() {
  kill "$watcher" 2>/dev/null || true
  wait "$watcher" 2>/dev/null || true
  watcher=''
}

# peak <container> <column>: MiB
peak() {
  awk -v name="$1" -v column="$2" '$1 == name && $column > max {max = $column} END {printf "%d", max / 1048576}' "$memory_file"
}

# One line per object: its name, then everything the owner wrote. The cluster's
# own fields and Velero's labels are left out.
list_objects() {
  local path
  {
    kubectl get --raw /api/v1/namespaces
    for path in configmaps secrets serviceaccounts services persistentvolumeclaims; do kubectl get --raw "/api/v1/$path"; done
    for path in roles rolebindings; do kubectl get --raw "/apis/rbac.authorization.k8s.io/v1/$path"; done
    kubectl get --raw /apis/apps/v1/deployments
    kubectl get --raw /apis/apiextensions.k8s.io/v1/customresourcedefinitions
    for path in $(kubectl get --raw /apis/example.test/v1 | jq -r '.resources[].name'); do kubectl get --raw "/apis/example.test/v1/$path"; done
  } | jq -crS '(.kind | sub("List$"; "")) as $kind | .items[] |
    select((.metadata.namespace // .metadata.name) | test("^made-up-|[.]example[.]test$")) |
    select(.metadata.name != "kube-root-ca.crt" and .metadata.name != "default") |
    [$kind, .metadata.namespace // "", .metadata.name] as $key |
    del(.status, .secrets, .spec.clusterIP, .spec.clusterIPs, .spec.volumeName) |
    .metadata |= (with_entries(select(.key == "labels" or .key == "annotations" or .key == "finalizers")) |
      if .labels then .labels |= with_entries(select(.key | test("velero[.]io/") | not)) else . end |
      if .annotations then .annotations |= with_entries(select(.key | test("velero[.]io/|kubernetes[.]io/") | not)) else . end |
      with_entries(select(.value | length > 0))) |
    ($key | join("/")) + "\t" + tojson' | sort
}

# The folder of a claim in this runner.
volume() {
  find "$work/volumes-$cluster" -mindepth 1 -maxdepth 1 -name "pvc-*_$1_$2"
}

each_volume() {
  local index app claim folder
  for ((index = 0; index < apps; index++)); do
    app="stateful-$index"
    for claim in data files; do
      folder=$(sudo bash -c "$(declare -f volume); work='$work' cluster='$cluster'; volume $(printf 'made-up-%03d' "$index") $app-$claim")
      [[ -n $folder && $folder != *$'\n'* ]] || fail "expected one folder for $app-$claim, found: ${folder:-none}"
      "$1" "$folder" "$app-$claim"
    done
  done
}

fill_volume() {
  sudo bash -euc '
    cd "$1"
    mkdir -p nested/deep empty
    for ((i = 0; i < 20; i++)); do head -c 250000 /dev/urandom >"nested/file-$i"; done
    printf "%s\n" "$2" >"nested/deep/name with spaces"
    : >no-content
    ln -s nested/file-0 link
    chown -R 1000:2000 nested
    chmod 750 nested && chmod 640 nested/file-1 && chmod 700 empty' _ "$1" "$2"
}

empty_volume() {
  sudo find "$1" -mindepth 1 -delete
}

# What an application that started before the restore may have written: one file
# with a name from the backup, one with a new name.
write_own_files() {
  sudo bash -euc '
    cd "$1"
    mkdir -p nested
    printf "written before the restore\n" | tee nested/file-0 >own-file' _ "$1"
}

list_volume() {
  sudo bash -euc '
    cd "$1"
    find . -mindepth 1 -path ./.velero -prune -o -printf "$2/%P\t%y %m %U:%G %l\n"
    find . -path ./.velero -prune -o -type f -printf "%P\0" | xargs -0 -r sha256sum | sed -E "s|^([0-9a-f]{64})  (.*)|$2/\2 (content)\t\1|"' _ "$1" "$2"
}

list_files() {
  each_volume list_volume | sort
}

# compare <before> <after>: sets listed, missing, changed and extra.
compare() {
  cut -f1 "$1" | sort >"$1.names"
  cut -f1 "$2" | sort >"$2.names"
  listed=$(wc -l <"$1.names")
  missing=$(comm -23 "$1.names" "$2.names" | wc -l)
  extra=$(comm -13 "$1.names" "$2.names" | wc -l)
  changed=$(comm -23 "$1" "$2" | cut -f1 | sort | comm -12 - "$2.names" | wc -l)
  comm -23 "$1.names" "$2.names" | cut -d/ -f1 | sort | uniq -c | sort -rn | head -10
  comm -23 "$1" "$2" | cut -f1 | cut -d/ -f1 | sort | uniq -c | sort -rn | head -10
}

# run_restore <name> <minutes>: sets phase, warnings, errors, restarts, seconds.
run_restore() {
  local name=$1 deadline=$((SECONDS + $2 * 60)) began=$SECONDS
  kubectl create -f - <<YAML
apiVersion: velero.io/v1
kind: Restore
metadata:
  name: $name
  namespace: velero
spec:
  backupName: full
  itemOperationTimeout: 4h0m0s
YAML
  phase=''
  until [[ $phase =~ ^(Completed|PartiallyFailed|Failed|FailedValidation)$ ]] || ((SECONDS > deadline)); do
    sleep 5
    phase=$(kubectl -n velero get restore "$name" -o 'jsonpath={.status.phase}' 2>/dev/null) || true
  done
  seconds=$((SECONDS - began))
  warnings=$(kubectl -n velero get restore "$name" -o json | jq '.status.warnings // 0')
  errors=$(kubectl -n velero get restore "$name" -o json | jq '.status.errors // 0')
  restarts=$(kubectl -n velero get pods -l name=velero -o json |
    jq -r '[.items[].status.containerStatuses[]?] | "\(map(.restartCount) | add // 0) \(map(.lastState.terminated.reason // empty) | join(","))"')
  count_restored "$name"
}

# run_restore's count of volumes, and of the pods it created that still exist.
count_restored() {
  volumes=$(kubectl -n velero get podvolumerestores -l "velero.io/restore-name=$1" -o json |
    jq -r '"\([.items[] | select(.status.phase == "Completed")] | length) of \(.items | length) started"')
  pods=$(kubectl get pods -A -l "velero.io/restore-name=$1,app" -o json |
    jq -r '"\([.items[] | select(.status.phase == "Running")] | length) running of \(.items | length)"')
}

# record <what>: one table row, after compare for objects and files.
record() {
  printf '| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n' "$1" \
    "${phase:-no end} ($warnings warnings, $errors errors)" "$seconds" \
    "$(peak velero 3)" "$(peak velero 2)" "$(peak node-agent 2)" "$(peak helper 2)" "$restarts" \
    "$object_result" "$file_result" "${volumes:--}" "${pods:--}" | tee -a "$report"
}

printf '### %s objects, restore with a limit of %s\n\n' "$object_count" "$limit" | tee -a "$report"
{
  printf '| Run | Velero says | Seconds | Server, program MiB | Server, peak MiB | Node agent, peak MiB | Helpers, peak MiB | Restarts | Objects missing / changed / listed | File entries missing / changed / extra / listed | Volumes restored | Restored pods still there |\n'
  printf '|---|---|---|---|---|---|---|---|---|---|---|---|\n'
} | tee -a "$report"

step 'Start the first cluster and the storage'
start_cluster source
start_storage

step "Create $object_count objects"
objects "$object_count" >"$work/objects.json"
head -n "$((namespaces + kinds))" "$work/objects.json" | kubectl create --validate=false -f - >/dev/null
kubectl wait crd --all --for=condition=Established --timeout=3m >/dev/null
tail -n "+$((namespaces + kinds + 1))" "$work/objects.json" | split -l 500 - "$work/chunk-"
find "$work" -name 'chunk-*' -print0 | xargs -0 -P 8 -n 1 kubectl create --validate=false -f >/dev/null
applications | kubectl create -f - >/dev/null
kubectl wait deployment -A -l example.test/stateful=true --for=condition=Available --timeout=5m >/dev/null
each_volume fill_volume

step 'List everything before the backup'
list_objects >"$work/objects-before"
list_files >"$work/files-before"
wc -l "$work/objects-before" "$work/files-before"

step 'Back up'
install_velero 8Gi
start_watch backup
schedule=$(yq -o json '.spec.values.schedules.daily-full.template | {"includedNamespaces": .includedNamespaces,
  "excludedNamespaces": .excludedNamespaces, "defaultVolumesToFsBackup": .defaultVolumesToFsBackup, "storageLocation": .storageLocation}' \
  "$controllers/velero/helm-release.yaml")
began=$SECONDS
jq -n --argjson spec "$schedule" '{apiVersion: "velero.io/v1", kind: "Backup", metadata: {name: "full", namespace: "velero"}, spec: $spec}' |
  kubectl create -f -
kubectl -n velero wait backup/full --for=jsonpath='{.status.completionTimestamp}' --timeout=60m
stop_watch
phase=$(kubectl -n velero get backup full -o 'jsonpath={.status.phase}') seconds=$((SECONDS - began)) restarts=0
warnings=$(kubectl -n velero get backup full -o json | jq '.status.warnings // 0')
errors=$(kubectl -n velero get backup full -o json | jq '.status.errors // 0')
object_result=$(kubectl -n velero get backup full -o json | jq -r '"\(.status.progress.itemsBackedUp) backed up"')
file_result="$(kubectl -n velero get podvolumebackups -o json | jq '[.items[] | select(.status.phase == "Completed")] | length') volumes"
record 'Backup, limit 8Gi'
[[ $phase == Completed ]] || fail "the backup ended as $phase"
[[ $file_result == "$((apps * 2)) volumes" ]] || fail "the backup holds $file_result"

step 'Restore into an empty cluster'
kind delete cluster --name source
start_cluster target
install_velero "$limit"
kubectl -n velero wait --for=create backup/full --timeout=5m
start_watch empty
run_restore empty 60
stop_watch
kubectl wait deployment -A -l example.test/stateful=true --for=condition=Available --timeout=5m >/dev/null || true
list_objects >"$work/objects-after" || true
compare "$work/objects-before" "$work/objects-after"
object_result="$missing / $changed / $listed" lost=$((missing + changed))
if ((missing == 0)); then
  list_files >"$work/files-after"
  compare "$work/files-before" "$work/files-after"
  file_result="$missing / $changed / $extra / $listed" lost=$((lost + missing + changed))
else
  file_result='not compared'
fi
record 'Restore, empty cluster'
first_phase=$phase

# restore_over_existing <name> <what> [function]: the volumes are empty, everything
# else exists. The function can write to each volume first.
restore_over_existing() {
  each_volume empty_volume
  [[ -z ${3:-} ]] || each_volume "$3"
  kubectl -n velero rollout restart deployment/velero
  kubectl -n velero rollout status deployment/velero --timeout=5m
  start_watch "$1"
  run_restore "$1" 20
  stop_watch
  list_objects >"$work/objects-after"
  compare "$work/objects-before" "$work/objects-after"
  object_result="$missing / $changed / $listed"
  list_files >"$work/files-after"
  compare "$work/files-before" "$work/files-after"
  file_result="$missing / $changed / $extra / $listed"
  record "$2"
}

if [[ $first_phase == Completed && $lost == 0 ]]; then
  step 'Empty the volumes and restore over the same running pods'
  restore_over_existing same-pods 'Restore, applications exist, same pods'

  # A Deployment that was created again has pods with other names.
  step 'Replace the pods, empty the volumes and restore again'
  kubectl delete pods -A -l app --wait
  kubectl wait deployment -A -l example.test/stateful=true --for=condition=Available --timeout=5m >/dev/null
  restore_over_existing new-pods 'Restore, applications exist, new pods and own files' write_own_files
fi

if [[ ${EXPECT_TOO_SMALL:-false} == true ]]; then
  [[ $first_phase != Completed ]] || ((lost == 0)) || fail 'Velero reported success although something is missing'
else
  [[ $first_phase == Completed ]] || fail "the restore ended as ${first_phase:-no end}"
  ((lost == 0)) || fail 'the restore did not bring everything back unchanged'
fi
