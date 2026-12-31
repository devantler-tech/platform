#!/usr/bin/env bash
# Tries scripts/restore-volumes.shlib with a real Velero on throwaway clusters
# inside a GitHub runner. All data is made up; no secret, no production.
#
# It backs up a Deployment and a StatefulSet with their files, deletes the
# cluster, and restores twice, each time into a new cluster: the claims are held,
# the applications are created without data, and their files must be back before
# their first start. File names, owners, modes, links and contents are compared.
#
# Not covered: production's storage class, several nodes, and applications that a
# Helm release installs.
set -euo pipefail
export LC_ALL=C

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=scripts/restore-volumes.shlib
source "$root/scripts/restore-volumes.shlib"
# shellcheck source=scripts/tests/lib/pinned-download.shlib
source "$root/scripts/tests/lib/pinned-download.shlib"
rv_kube() { kubectl "$@"; }
rv_fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}
step() { printf '\n[%4ss] %s\n' "$SECONDS" "$*"; }

[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_TEMP:-} == /* ]] || rv_fail 'run the trial only inside a GitHub Actions runner'
work="$(mktemp -d "$RUNNER_TEMP/restore-volumes.XXXXXXXX")"
export KUBECONFIG="$work/kubeconfig"
controllers="$root/k8s/bases/infrastructure/controllers"
bucket=made-up-backups access_key=made-up-key secret_key=made-up-password
claims='["made-up/files","made-up/data-database-0"]'
cluster='' volumes=''

finish() {
  local rc=$?
  if ((rc != 0)) && [[ -n $cluster ]]; then
    kubectl get pods,pvc,pv -A -o wide | head -40 || true
    kubectl -n velero get backups,podvolumebackups,datadownloads -o wide || true
    kubectl -n made-up describe pvc | tail -40 || true
    kubectl -n velero logs daemonset/node-agent --tail=-1 | grep -E 'level=(error|warning)' | cut -c1-500 | tail -20 || true
  fi
  docker rm -f made-up-storage >/dev/null 2>&1 || true
  [[ -z $cluster ]] || kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
  exit "$rc"
}
trap finish EXIT

# start_cluster <name>: its volumes are folders of this runner, new for each
# cluster, so files are written and compared from outside.
start_cluster() {
  cluster=$1
  volumes="$work/volumes-$1"
  mkdir "$volumes"
  kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --wait 120s \
    --image kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed --config - <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraMounts:
      - hostPath: $volumes
        containerPath: /var/local-path-provisioner
YAML
  [[ $(kubectl config view --minify -o 'jsonpath={.clusters[0].cluster.server}') == https://127.0.0.1:* ]] ||
    rv_fail 'this is not the cluster created here'
  # Velero copies files from local volumes, not from hostPath ones.
  kubectl annotate storageclass standard defaultVolumeType=local
}

start_storage() {
  local image
  image=$(yq -e '.spec.template.spec.containers[0].image' "$root/k8s/providers/docker/infrastructure/controllers/minio/deployment.yaml")
  printf '{"identities":[{"name":"made-up","credentials":[{"accessKey":"%s","secretKey":"%s"}],"actions":["Admin","Read","List","Tagging","Write"]}]}' \
    "$access_key" "$secret_key" >"$work/s3.json"
  docker_download pull --quiet "$image" >/dev/null
  docker run --pull=never -d --name made-up-storage --network kind -v "$work/s3.json:/etc/s3.json:ro" --entrypoint /usr/bin/weed "$image" \
    server -dir=/data -filer -s3 -s3.port=9000 -s3.config=/etc/s3.json -master.telemetry=false \
    -master.volumeSizeLimitMB=64 -volume.max=60 >/dev/null
  endpoint="http://$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' made-up-storage):9000"
  curl --silent --show-error --fail --retry 30 --retry-delay 2 --retry-all-errors --output /dev/null \
    --aws-sigv4 aws:amz:us-east-1:s3 --user "$access_key:$secret_key" -X PUT "$endpoint/$bucket"
}

# The chart version and settings production deploys, with this trial's storage.
install_velero() {
  local release="$controllers/velero/helm-release.yaml" name
  storage_url=$endpoint storage_bucket=$bucket yq -e '.spec.values |
    .schedules = {} | .replicaCount = 1 |
    .configuration.backupStorageLocation[0].bucket = strenv(storage_bucket) |
    .configuration.backupStorageLocation[0].prefix = "velero" |
    .configuration.backupStorageLocation[0].config.region = "us-east-1" |
    .configuration.backupStorageLocation[0].config.s3Url = strenv(storage_url) |
    .nodeAgent.extraArgs = ["--data-mover-prepare-timeout=2h"] |
    del(.priorityClassName, .nodeAgent.priorityClassName)' "$release" >"$work/values.yaml"
  # shellcheck disable=SC2016 # A Flux variable, not a shell one.
  ! grep -vE '^ *#' "$work/values.yaml" | grep '\${' || rv_fail 'a production setting has no value here'
  kubectl create namespace velero
  printf '[default]\naws_access_key_id=%s\naws_secret_access_key=%s\n' "$access_key" "$secret_key" >"$work/cloud"
  for name in velero-r2-credentials velero-repo-credentials; do
    kubectl -n velero create secret generic "$name" --from-file=cloud="$work/cloud" \
      --from-literal=repository-password=made-up-password
  done
  helm install velero velero --repo "$(yq -e .spec.url "$controllers/velero/helm-repository.yaml")" \
    --version "$(yq -e .spec.chart.spec.version "$release")" --namespace velero --values "$work/values.yaml" \
    --wait --timeout 8m >/dev/null
  kubectl -n velero wait backupstoragelocation/default --for=jsonpath='{.status.phase}'=Available --timeout=3m
}

# Each application notes at its first start whether its files were there.
create_applications() {
  kubectl create namespace made-up
  jq -n '
    {accessModes: ["ReadWriteOnce"], resources: {requests: {storage: "100Mi"}}} as $claim |
    {containers: [{name: "app", image: "busybox:1.37.0", volumeMounts: [{name: "data", mountPath: "/data"}],
      command: ["sh", "-c", "if [ -e /data/nested/file-0 ]; then echo files-were-there; else echo started-empty; fi; exec sleep 86400"]}]} as $pod |
    {apiVersion: "v1", kind: "List", items: [
      {apiVersion: "v1", kind: "PersistentVolumeClaim", metadata: {name: "files", namespace: "made-up"}, spec: $claim},
      {apiVersion: "apps/v1", kind: "Deployment", metadata: {name: "web", namespace: "made-up"},
        spec: {strategy: {type: "Recreate"}, selector: {matchLabels: {app: "web"}}, template: {metadata: {labels: {app: "web"}},
          spec: ($pod + {volumes: [{name: "data", persistentVolumeClaim: {claimName: "files"}}]})}}},
      {apiVersion: "apps/v1", kind: "StatefulSet", metadata: {name: "database", namespace: "made-up"},
        spec: {serviceName: "database", selector: {matchLabels: {app: "database"}}, template: {metadata: {labels: {app: "database"}}, spec: $pod},
          volumeClaimTemplates: [{metadata: {name: "data"}, spec: $claim}]}}]}' | kubectl create -f - >/dev/null
}

wait_applications() {
  kubectl -n made-up rollout status deployment/web --timeout=5m
  kubectl -n made-up rollout status statefulset/database --timeout=5m
}

# folder <claim>: where this runner sees its files.
folder() {
  local path
  path="$(kubectl get pv "$(kubectl -n made-up get pvc "$1" -o 'jsonpath={.spec.volumeName}')" -o json |
    jq -er '.spec.local.path // .spec.hostPath.path')"
  [[ "$path" == /var/local-path-provisioner/pvc-* ]] || rv_fail "unexpected folder of $1"
  printf '%s/%s' "$volumes" "${path##*/}"
}

fill() {
  sudo bash -euc '
    cd "$1"
    mkdir -p nested/deep empty
    for ((i = 0; i < 20; i++)); do head -c 250000 /dev/urandom >"nested/file-$i"; done
    printf "%s\n" "$2" >"nested/deep/name with spaces"
    : >no-content
    ln -s nested/file-0 link
    chown -R 1000:2000 nested
    chmod 750 nested && chmod 640 nested/file-1 && chmod 700 empty' _ "$(folder "$1")" "$1"
}

list() {
  local claim
  for claim in files data-database-0; do
    sudo bash -euc '
      cd "$1"
      find . -mindepth 1 -path ./.velero -prune -o -printf "$2 %P %y %m %U:%G %l\n"
      find . -path ./.velero -prune -o -type f -printf "%P\0" | xargs -0 -r sha256sum | sed "s/^/$2 sha256 /"' _ "$(folder "$claim")" "$claim"
  done | sort
}

step 'Create the applications and their files'
start_cluster source
start_storage
create_applications
wait_applications
fill files
fill data-database-0
list >"$work/before"
[[ $(wc -l <"$work/before") -gt 80 ]] || rv_fail 'the made-up files were not created'

step 'Back up'
install_velero
kubectl create -f - <<'YAML'
apiVersion: velero.io/v1
kind: Backup
metadata: {name: full, namespace: velero}
spec: {includedNamespaces: [made-up], defaultVolumesToFsBackup: true, storageLocation: default}
YAML
kubectl -n velero wait backup/full --for=jsonpath='{.status.phase}'=Completed --timeout=15m

for round in 1 2; do
  step "Round $round: hold the claims in a new cluster, then create the applications without data"
  kind delete cluster --name "$cluster"
  start_cluster "target-$round"
  hold_claims "trial-$round" "$claims"
  create_applications
  install_velero
  kubectl -n velero wait --for=create backup/full --timeout=5m
  uid=$(kubectl -n velero get backup full -o 'jsonpath={.metadata.uid}')
  deadline=$((SECONDS + 300))
  until kubectl -n velero get podvolumebackups -l "velero.io/backup-uid=$uid" -o json >"$work/volumes.json" &&
    [[ $(jq '.items | length' "$work/volumes.json") == 2 ]]; do
    ((SECONDS < deadline)) || rv_fail 'Velero did not read both volumes of the backup'
    sleep 5
  done
  [[ $(kubectl -n made-up get pvc -o json | jq '[.items[] | select(.status.phase == "Pending")] | length') == 2 ]] ||
    rv_fail 'an application started without its files'

  step "Round $round: copy the files"
  copy_volume "trial-$round" 1 made-up/files "$work/volumes.json"
  copy_volume "trial-$round" 2 made-up/data-database-0 "$work/volumes.json"
  release_claims "trial-$round"
  wait_applications
  list >"$work/after"
  diff "$work/before" "$work/after" || rv_fail 'the files differ from the backup'
  for app in deployment/web statefulset/database; do
    [[ $(kubectl -n made-up logs "$app") == files-were-there ]] || rv_fail "$app started before its files were back"
  done

  step "Round $round: the comparison agrees, and a volume in use is refused"
  kubectl -n velero get datadownloads -o json >"$work/downloads.json"
  kubectl get pvc -A -o json >"$work/claims.json"
  read_volume_record full "$work/record.json"
  result="$(jq -r --slurpfile downloads "$work/downloads.json" --slurpfile claims "$work/claims.json" \
    --slurpfile record "$work/record.json" --argjson left '[]' -f "$root/scripts/unrestored-volumes.jq" "$work/volumes.json")"
  [[ -z "$result" ]] || rv_fail "the comparison says: $result"
  if refused="$( (copy_volume "trial-$round" 3 made-up/files "$work/volumes.json") 2>&1)" || [[ "$refused" != *'already has a volume'* ]]; then
    rv_fail "a volume in use was not refused: $refused"
  fi
  # A claim created after the release gets its volume as usual.
  kubectl -n made-up delete deployment/web pvc/files --wait >/dev/null
  kubectl -n made-up create -f - >/dev/null <<'YAML'
{apiVersion: v1, kind: PersistentVolumeClaim, metadata: {name: files}, spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Mi}}}}
YAML
  [[ -z $(kubectl -n made-up get pvc files -o 'jsonpath={.spec.selector}') ]] || rv_fail 'claims are still held after the release'
done
printf '### Files come back before the applications start\n\nTwo rounds, two applications, %s entries compared each time: no difference.\n' \
  "$(wc -l <"$work/before")" | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
