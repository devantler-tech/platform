#!/usr/bin/env bash
# Restores a made-up hosted project, with its files and its database, into a new
# cluster inside a GitHub runner, in the order of dr-rebuild.yaml. All data is made
# up; no secret, no production.
#
# It adds the project to the restore lists as docs/TENANTS.md says, runs the list
# checks, creates the project through Flux, backs everything up and deletes the
# cluster. In a new cluster it runs the scripts of the rebuild unchanged. At the end
# every file and row is compared, and so are the volumes with the backup.
#
# Replaced here: the guard in dr-rebuild-context.shlib, the renewal of Velero's
# credentials, and the mail server, which is an empty stage. Not covered:
# production's storage, its other applications, controllers installed by Flux, and
# scripts/dr-rebuild-flux.sh.
set -euo pipefail
export LC_ALL=C

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=scripts/tests/lib/pinned-download.shlib
source "$root/scripts/tests/lib/pinned-download.shlib"
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}
step() { printf '\n[%4ss] %s\n' "$SECONDS" "$*"; }

[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_TEMP:-} == /* ]] || fail 'run the trial only inside a GitHub Actions runner'
work="$(mktemp -d "$RUNNER_TEMP/restore-project.XXXXXXXX")"
export KUBECONFIG="$work/kubeconfig"
controllers="$root/k8s/bases/infrastructure/controllers"
shop=made-up-shop store=made-up-store
access_key=made-up-key secret_key=made-up-password
cluster='' volumes=''

finish() {
  local rc=$?
  if ((rc != 0)) && [[ -n $cluster ]]; then
    kubectl get kustomizations.kustomize.toolkit.fluxcd.io,buckets.source.toolkit.fluxcd.io -A || true
    kubectl get pods,pvc -A -o wide | head -60 || true
    kubectl get clusters.postgresql.cnpg.io,backups.postgresql.cnpg.io -A || true
    kubectl -n velero get backups.velero.io,podvolumebackups.velero.io,datadownloads.velero.io,restores.velero.io || true
    kubectl -n "$shop" get events --sort-by=.lastTimestamp | tail -25 || true
    kubectl -n flux-system logs deployment/kustomize-controller --tail=200 | grep '"level":"error"' | cut -c1-600 | tail -8 || true
    kubectl -n velero logs daemonset/node-agent --tail=-1 | grep -E 'level=(error|warning)' | cut -c1-500 | tail -10 || true
  fi
  docker rm -f made-up-storage >/dev/null 2>&1 || true
  [[ -z $cluster ]] || kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
  exit "$rc"
}
trap finish EXIT

s3() {
  curl --silent --show-error --fail --aws-sigv4 aws:amz:us-east-1:s3 --user "$access_key:$secret_key" "$@"
}

start_storage() {
  local image name
  image=$(yq -e '.spec.template.spec.containers[0].image' "$root/k8s/providers/docker/infrastructure/controllers/minio/deployment.yaml")
  printf '{"identities":[{"name":"made-up","credentials":[{"accessKey":"%s","secretKey":"%s"}],"actions":["Admin","Read","List","Tagging","Write"]}]}' \
    "$access_key" "$secret_key" >"$work/s3.json"
  docker_download pull --quiet "$image" >/dev/null
  docker run --pull=never -d --name made-up-storage --network kind -v "$work/s3.json:/etc/s3.json:ro" --entrypoint /usr/bin/weed "$image" \
    server -dir=/data -filer -s3 -s3.port=9000 -s3.config=/etc/s3.json -master.telemetry=false \
    -master.volumeSizeLimitMB=64 -volume.max=100 >/dev/null
  address="$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' made-up-storage):9000"
  for name in backups "$shop-db-backups" platform "$shop"; do
    s3 --retry 30 --retry-delay 2 --retry-all-errors --output /dev/null -X PUT "http://$address/$name"
  done
}

# start_cluster <name>: its volumes are folders of this runner, new for each cluster.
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
    fail 'this is not the cluster created here'
  # Velero copies files from local volumes, not from hostPath ones.
  kubectl annotate storageclass standard defaultVolumeType=local
}

# --- The made-up project, as docs/TENANTS.md describes one ------------------------

# application <namespace> <claim>: notes at each start whether its files were there.
application() {
  jq -n --arg namespace "$1" --arg claim "$2" '{apiVersion: "v1", kind: "List", items: [
    {apiVersion: "v1", kind: "PersistentVolumeClaim", metadata: {name: $claim, namespace: $namespace},
      spec: {accessModes: ["ReadWriteOnce"], resources: {requests: {storage: "100Mi"}}}},
    {apiVersion: "apps/v1", kind: "Deployment", metadata: {name: "web", namespace: $namespace},
      spec: {strategy: {type: "Recreate"}, selector: {matchLabels: {app: "web"}}, template: {metadata: {labels: {app: "web"}},
        spec: {containers: [{name: "web", image: "busybox:1.37.0", volumeMounts: [{name: "data", mountPath: "/data"}],
          command: ["sh", "-c", "if [ -e /data/nested/file-0 ]; then echo files-were-there; else echo started-empty; fi; exec sleep 86400"]}],
          volumes: [{name: "data", persistentVolumeClaim: {claimName: $claim}}]}}}}]}'
}

# project_folder <folder>: what the platform holds about the project.
project_folder() {
  mkdir -p "$1"
  jq -n --arg shop "$shop" --arg access "$access_key" --arg secret "$secret_key" --arg address "$address" '
    {name: $shop, namespace: $shop} as $meta |
    {apiVersion: "v1", kind: "List", items: [
      {apiVersion: "v1", kind: "Namespace", metadata: {name: $shop}},
      {apiVersion: "v1", kind: "ServiceAccount", metadata: $meta},
      {apiVersion: "rbac.authorization.k8s.io/v1", kind: "RoleBinding", metadata: $meta,
        roleRef: {apiGroup: "rbac.authorization.k8s.io", kind: "ClusterRole", name: "cluster-admin"},
        subjects: [{kind: "ServiceAccount", name: $shop, namespace: $shop}]},
      {apiVersion: "v1", kind: "Secret", metadata: {name: "storage", namespace: $shop},
        stringData: {accesskey: $access, secretkey: $secret, ACCESS_KEY_ID: $access, SECRET_ACCESS_KEY: $secret, REGION: "us-east-1"}},
      {apiVersion: "barmancloud.cnpg.io/v1", kind: "ObjectStore", metadata: {name: "\($shop)-db", namespace: $shop},
        spec: {retentionPolicy: "21d", configuration: {destinationPath: "s3://\($shop)-db-backups/\($shop)-db", endpointURL: "${r2_endpoint}",
          s3Credentials: {accessKeyId: {name: "storage", key: "ACCESS_KEY_ID"}, secretAccessKey: {name: "storage", key: "SECRET_ACCESS_KEY"},
            region: {name: "storage", key: "REGION"}}, wal: {compression: "gzip"}, data: {compression: "gzip"}}}},
      {apiVersion: "source.toolkit.fluxcd.io/v1", kind: "Bucket", metadata: $meta,
        spec: {interval: "1m", provider: "generic", bucketName: $shop, endpoint: $address, region: "us-east-1", insecure: true, secretRef: {name: "storage"}}},
      {apiVersion: "kustomize.toolkit.fluxcd.io/v1", kind: "Kustomization", metadata: $meta,
        spec: {interval: "1m", retryInterval: "20s", timeout: "5m", path: ".", prune: true, wait: true, serviceAccountName: $shop,
          targetNamespace: $shop, sourceRef: {kind: "Bucket", name: $shop},
          healthCheckExprs: [{apiVersion: "postgresql.cnpg.io/v1", kind: "Cluster",
            current: "has(status.readyInstances) && status.readyInstances >= 1 && has(status.currentPrimary) && size(status.currentPrimary) > 0"}],
          patches: [{target: {group: "postgresql.cnpg.io", kind: "Cluster", name: "\($shop)-db"},
            patch: "- op: add\n  path: /spec/plugins/0/parameters/serverName\n  value: ${made_up_shop_db_archive:=\($shop)-db}\n"}]}}]}' |
    yq -P '.items[] | split_doc' >"$1/project.yaml"
  printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - project.yaml\n' >"$1/kustomization.yaml"
}

# project_repository: what the project's own repository holds.
project_repository() {
  application "$shop" photos | yq -P '.items[] | split_doc'
  printf -- '---\n'
  jq -n --arg shop "$shop" --arg image "$(yq -e .spec.imageName "$root/k8s/bases/apps/tenants/business-site/cluster-portal-db.yaml")" '
    {apiVersion: "v1", kind: "List", items: [
      {apiVersion: "postgresql.cnpg.io/v1", kind: "Cluster", metadata: {name: "\($shop)-db"},
        spec: {instances: 2, imageName: $image, storage: {size: "1Gi"}, bootstrap: {initdb: {database: "orders", owner: "clerk"}},
          plugins: [{name: "barman-cloud.cloudnative-pg.io", isWALArchiver: true, parameters: {barmanObjectName: "\($shop)-db"}}]}},
      {apiVersion: "postgresql.cnpg.io/v1", kind: "ScheduledBackup", metadata: {name: "\($shop)-db-daily"},
        spec: {schedule: "0 0 3 * * *", immediate: true, backupOwnerReference: "self", method: "plugin",
          pluginConfiguration: {name: "barman-cloud.cloudnative-pg.io"}, cluster: {name: "\($shop)-db"}}}]}' |
    yq -P '.items[] | split_doc'
}

# prepare_lists: puts the project on the lists of a copy of this repository, as the
# guide says, runs the checks, and then keeps only what exists in this trial.
prepare_lists() {
  local lists="$copy/scripts" check
  mkdir "$copy"
  git -C "$root" archive HEAD | tar -x -C "$copy"
  project_folder "$copy/k8s/bases/apps/tenants/$shop"
  name="$shop/" yq -i '.resources += [strenv(name)]' "$copy/k8s/bases/apps/tenants/kustomization.yaml"
  ! (cd "$copy" && go test -count=1 ./scripts/check-restored-projects) >"$work/forgotten" 2>&1 ||
    fail 'a project on no list was not noticed'
  for check in 'nobody decided about its files' "backs up to $shop-db, but"; do
    grep -q "$shop: $check" "$work/forgotten" || fail "refused for another reason: $(tail -5 "$work/forgotten")"
  done

  printf '%s/%s-db:\n  archive: %s-db\n  variable: made_up_shop_db_archive\n' "$shop" "$shop" "$shop" >>"$lists/restored-databases.yaml"
  claim="$shop/photos" yq -i '.["after-mail"] += [strenv(claim)]' "$lists/restored-volumes.yaml"
  sed -i.bak "s|^charts='{|&\"$shop/photos\": \"apps\", |" "$lists/tests/test-restored-volumes-list.sh"
  claim="$shop/$shop-db-*" yq -i '(.[] | select(.claims[] == "wedding-app/wedding-db-*") | .claims) += [strenv(claim)]' "$lists/restored-volumes-left-out.yaml"
  (cd "$copy" && go test -count=1 ./scripts/check-restored-projects)
  for check in databases volumes; do bash "$lists/tests/test-restored-$check-list.sh"; done

  database="$shop/$shop-db" yq -i 'with_entries(select(.key == strenv(database)))' "$lists/restored-databases.yaml"
  before="$store/files" after="$shop/photos" yq -i '.["before-mail"] = [strenv(before)] | .["after-mail"] = [strenv(after)]' "$lists/restored-volumes.yaml"

  # The guard of the rebuild accepts only the production workflow. Here it accepts
  # only the cluster of this trial.
  cat >>"$lists/dr-rebuild-context.shlib" <<'SH'
dr_kube() { kubectl --context "kind-${TRIAL_CLUSTER:?}" "$@"; }
dr_require_workflow() { dr_run="${GITHUB_RUN_ID:?}-${GITHUB_RUN_ATTEMPT:?}"; }
dr_require_held_flux() {
  [[ "$(dr_kube get kustomizations.kustomize.toolkit.fluxcd.io -A -o json | jq '.items | length')" == 0 ]] ||
    dr_fail 'Flux has already applied workloads.'
}
SH
  printf '#!/usr/bin/env bash\necho "The credentials of this trial do not change."\n' >"$lists/resync-velero-external-secrets.sh"
}

# --- Flux and the controllers -----------------------------------------------------

install_flux() {
  local chart="$controllers/flux-operator/oci-repository.yaml"
  helm install flux-operator "$(yq -e .spec.url "$chart")" --version "$(yq -e .spec.ref.tag "$chart")" \
    --namespace flux-system --create-namespace --wait --timeout 5m >/dev/null
  yq -e -o=json '.' "$root/k8s/bases/bootstrap/flux-instance/flux-instance.yaml" | jq -e '{apiVersion, kind,
    metadata: (.metadata | {name, namespace}), spec: {distribution: .spec.distribution,
      components: ["source-controller", "kustomize-controller"], cluster: {networkPolicy: false}}}' | kubectl create -f - >/dev/null
  kubectl -n flux-system wait fluxinstance/flux --for=condition=Ready --timeout=5m
  kubectl -n flux-system create secret generic storage --from-literal="accesskey=$access_key" --from-literal="secretkey=$secret_key"
  kubectl -n flux-system create configmap variables-base --from-literal="r2_endpoint=http://$address"
}

# publish: the manifests Flux reads. The stages are production's own, with their
# order, health checks and variables; only their contents are made up.
publish() {
  local stage
  mkdir -p "$work/platform"/{infrastructure,infrastructure-services,apps}
  {
    printf 'apiVersion: v1\nkind: Namespace\nmetadata: {name: %s}\n---\n' "$store"
    application "$store" files | yq -P '.items[] | split_doc'
  } >"$work/platform/infrastructure/store.yaml"
  cat >"$work/platform/infrastructure-services/mail.yaml" <<'YAML'
apiVersion: v1
kind: Namespace
metadata: {name: made-up-mail}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: mail, namespace: made-up-mail}
spec:
  selector: {matchLabels: {app: mail}}
  template:
    metadata: {labels: {app: mail}}
    spec: {containers: [{name: mail, image: "busybox:1.37.0", command: [sleep, "86400"]}]}
YAML
  cp "$copy/k8s/bases/apps/tenants/$shop/project.yaml" "$work/platform/apps/project.yaml"
  project_repository >"$work/shop.yaml"
  for stage in infrastructure/store infrastructure-services/mail apps/project; do
    s3 --output /dev/null -T "$work/platform/$stage.yaml" "http://$address/platform/$stage.yaml"
  done
  s3 --output /dev/null -T "$work/shop.yaml" "http://$address/$shop/shop.yaml"

  kubectl kustomize "$root/k8s/clusters/prod" | yq -o=json -I=0 'select(.kind == "Kustomization")' | jq -s --arg address "$address" '
    ["infrastructure", "infrastructure-services", "apps"] as $names |
    {infrastructure: [], "infrastructure-services": [{name: "infrastructure"}], apps: [{name: "infrastructure-services"}]} as $needs |
    {apiVersion: "v1", kind: "List", items: ([
      {apiVersion: "source.toolkit.fluxcd.io/v1", kind: "Bucket", metadata: {name: "flux-system", namespace: "flux-system"},
        spec: {interval: "1m", provider: "generic", bucketName: "platform", endpoint: $address, region: "us-east-1", insecure: true, secretRef: {name: "storage"}}}] +
      [.[] | select(.metadata.name | IN($names[])) | {apiVersion, kind, metadata: {name: .metadata.name, namespace: "flux-system"},
        spec: (.spec | del(.decryption) | .retryInterval = "20s" |
          .sourceRef = {kind: "Bucket", name: "flux-system"} |
          .postBuild.substituteFrom |= map(select(.name | IN("restored-database-archives", "variables-base"))))} |
        .spec.path = "./\(.metadata.name)" | .spec.dependsOn = $needs[.metadata.name]])}' >"$work/stages.json"
  [[ $(jq '.items | length' "$work/stages.json") == 4 ]] || fail 'production no longer has these stages'
}

install() { # <component> <namespace> [helm arguments]
  local release="$controllers/$1/helm-release.yaml" repository="$1" component=$1 namespace=$2
  shift 2
  [[ $component != plugin-barman-cloud ]] || repository=cloudnative-pg
  helm install "$component" "$(yq -e .spec.chart.spec.chart "$release")" \
    --repo "$(yq -e .spec.url "$controllers/$repository/helm-repository.yaml")" \
    --version "$(yq -e .spec.chart.spec.version "$release")" --namespace "$namespace" --create-namespace --wait --timeout 8m "$@" >/dev/null
}

install_controllers() {
  local name
  install cert-manager cert-manager --set crds.enabled=true
  install cloudnative-pg cnpg-system
  install plugin-barman-cloud cnpg-system \
    --set-string "image.tag=$(yq -e .spec.values.image.tag "$controllers/plugin-barman-cloud/helm-release.yaml")"
  storage_url="http://$address" yq -e '.spec.values |
    .schedules = {} | .replicaCount = 1 |
    .configuration.backupStorageLocation[0].bucket = "backups" |
    .configuration.backupStorageLocation[0].prefix = "velero" |
    .configuration.backupStorageLocation[0].config.region = "us-east-1" |
    .configuration.backupStorageLocation[0].config.s3Url = strenv(storage_url) |
    .nodeAgent.extraArgs = ["--data-mover-prepare-timeout=2h"] |
    del(.priorityClassName, .nodeAgent.priorityClassName)' "$controllers/velero/helm-release.yaml" >"$work/values.yaml"
  # shellcheck disable=SC2016 # A Flux variable, not a shell one.
  ! grep -vE '^ *#' "$work/values.yaml" | grep '\${' || fail 'a production setting has no value here'
  kubectl create namespace velero
  printf '[default]\naws_access_key_id=%s\naws_secret_access_key=%s\n' "$access_key" "$secret_key" >"$work/cloud"
  for name in velero-r2-credentials velero-repo-credentials; do
    kubectl -n velero create secret generic "$name" --from-file=cloud="$work/cloud" --from-literal=repository-password=made-up-password
  done
  # The rebuild waits for this object before it renews the credentials.
  kubectl create -f - >/dev/null <<'YAML'
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: externalsecrets.external-secrets.io}
spec:
  group: external-secrets.io
  scope: Namespaced
  names: {kind: ExternalSecret, plural: externalsecrets, singular: externalsecret}
  versions: [{name: v1, served: true, storage: true, schema: {openAPIV3Schema: {type: object, x-kubernetes-preserve-unknown-fields: true}}}]
YAML
  kubectl wait crd/externalsecrets.external-secrets.io --for=condition=Established --timeout=1m
  kubectl create -f - <<<'{"apiVersion": "external-secrets.io/v1", "kind": "ExternalSecret", "metadata": {"name": "velero-repo-credentials", "namespace": "velero"}}'
  install velero velero --values "$work/values.yaml"
  kubectl -n velero wait backupstoragelocation/default --for=jsonpath='{.status.phase}'=Available --timeout=3m
}

wait_stages() {
  local stage
  for stage in infrastructure infrastructure-services apps; do
    kubectl -n flux-system wait "kustomization/$stage" --for=condition=Ready --timeout=15m
  done
  kubectl -n "$shop" wait "kustomization/$shop" --for=condition=Ready --timeout=15m
  kubectl -n "$shop" wait "cluster.postgresql.cnpg.io/$shop-db" --for=condition=Ready --timeout=10m
}

# --- Files and rows ---------------------------------------------------------------

folder() { # <namespace/claim>: where this runner sees its files.
  local path
  path="$(kubectl get pv "$(kubectl -n "${1%/*}" get pvc "${1#*/}" -o 'jsonpath={.spec.volumeName}')" -o json |
    jq -er '.spec.local.path // .spec.hostPath.path')"
  [[ "$path" == /var/local-path-provisioner/pvc-* ]] || fail "unexpected folder of $1"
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
    chmod 750 nested && chmod 640 nested/file-1 && chmod 700 empty
    chown 1000:2000 . && chmod 2770 .' _ "$(folder "$1")" "$1"
}

list() {
  local claim
  for claim in "$store/files" "$shop/photos"; do
    sudo bash -euc '
      cd "$1"
      find . -path ./.velero -prune -o -printf "$2 %P %y %m %U:%G %l\n"
      find . -path ./.velero -prune -o -type f -printf "%P\0" | xargs -0 -r sha256sum | sed "s|^|$2 sha256 |"' _ "$(folder "$claim")" "$claim"
  done | sort
}

sql() {
  local primary
  primary="$(kubectl -n "$shop" get "cluster.postgresql.cnpg.io/$shop-db" -o 'jsonpath={.status.currentPrimary}')"
  kubectl -n "$shop" exec -i "$primary" -c postgres -- psql -X -U postgres -d orders -qtAv ON_ERROR_STOP=1 -c "$1"
}

archived() {
  local segment deadline=$((SECONDS + 300))
  segment="$(sql "SELECT pg_walfile_name(pg_switch_wal())" | tail -1)"
  [[ "$segment" =~ ^[0-9A-F]{24}$ ]] || fail 'the write-ahead log could not be switched'
  until [[ "$(sql "SELECT coalesce(last_archived_wal, '') >= '$segment' FROM pg_stat_archiver")" == t ]]; do
    ((SECONDS < deadline)) || fail 'the last rows did not reach the archive'
    sleep 3
  done
}

fingerprint="SELECT count(*) || ' ' || md5(string_agg(id || what, ',' ORDER BY id)) || ' ' || (SELECT tableowner FROM pg_tables WHERE tablename = 'sold') FROM sold"

# --- The trial --------------------------------------------------------------------

copy="$work/repository"
start_cluster source
start_storage
step 'Put the project on the restore lists, as the guide says'
prepare_lists
publish

step 'Create the project through Flux, then its files and rows'
install_flux
kubectl create -f "$work/stages.json"
install_controllers
wait_stages
fill "$store/files"
fill "$shop/photos"
sql "CREATE TABLE sold (id int PRIMARY KEY, what text); ALTER TABLE sold OWNER TO clerk; INSERT INTO sold SELECT n, md5(n::text) FROM generate_series(1, 5000) n"
kubectl -n "$shop" create -f - >/dev/null <<YAML
apiVersion: postgresql.cnpg.io/v1
kind: Backup
metadata: {name: base}
spec: {cluster: {name: $shop-db}, method: plugin, pluginConfiguration: {name: barman-cloud.cloudnative-pg.io}}
YAML
kubectl -n "$shop" wait backup.postgresql.cnpg.io/base --for=jsonpath='{.status.phase}'=completed --timeout=10m
sql "INSERT INTO sold SELECT n, md5(n::text) FROM generate_series(5001, 7000) n"
archived
rows="$(sql "$fingerprint")"
[[ "$rows" == 7000\ *\ clerk ]] || fail "unexpected rows: $rows"
list >"$work/before"
[[ $(wc -l <"$work/before") -gt 80 ]] || fail 'the made-up files were not created'
# Only the backup and the archive bring this back, no manifest does.
kubectl -n "$shop" create configmap written-by-hand --from-literal=note=kept

step 'Back everything up, as the nightly backup does'
nightly="$root/k8s/providers/hetzner/infrastructure/controllers/velero"
kubectl create -f "$nightly/config-maps/config-map-daily-volumes.yaml"
yq -e -o=json '.spec.values.schedules.daily-full.template' "$controllers/velero/helm-release.yaml" "$nightly/patches/enable-csi-snapshots.yaml" |
  jq -e -s '.[0] * .[1] | {apiVersion: "velero.io/v1", kind: "Backup", spec: .,
    metadata: {name: "full", namespace: "velero", labels: {"velero.io/schedule-name": "velero-daily-full"}}}' | kubectl create -f -
kubectl -n velero wait backups.velero.io/full --for=jsonpath='{.status.phase}'=Completed --timeout=20m
sleep 2
export DR_RECOVERY_CUTOFF
DR_RECOVERY_CUTOFF="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
sleep 2

step 'Delete the cluster, and prepare a new one before Flux applies anything'
kind delete cluster --name "$cluster"
start_cluster target
export TRIAL_CLUSTER=$cluster
rebuild() { (cd "$copy" && bash "$@"); }
install_flux
rebuild scripts/dr-restore-volumes.sh prepare
rebuild scripts/dr-restore-databases.sh prepare

step 'Let Flux apply the stages, then restore in the order of the rebuild'
kubectl create -f "$work/stages.json"
install_controllers
rebuild scripts/dr-restore-volumes.sh before-mail
kubectl -n flux-system wait kustomization/infrastructure-services --for=condition=Ready --timeout=15m
rebuild scripts/dr-restore-volumes.sh after-mail
rebuild scripts/dr-restore-databases.sh verify
wait_stages

step 'Restore everything else, with the command of the rebuild'
BACKUP=full BACKUP_UID="$(kubectl -n velero get backups.velero.io full -o 'jsonpath={.metadata.uid}')"
export BACKUP BACKUP_UID
yq -e '.jobs.rebuild.steps[] | select(.id == "restore_velero") | .run' "$root/.github/workflows/dr-rebuild.yaml" >"$work/restore-velero.sh"
bash "$work/restore-velero.sh"

step 'Compare the volumes with the backup, as the rebuild does'
rebuild scripts/verify-restored-volumes.sh "$BACKUP" "$BACKUP_UID"
# Without its entry on the list, the volumes of the database must be reported.
cp "$copy/scripts/restored-volumes-left-out.yaml" "$work/left-out.yaml"
claim="$shop/$shop-db-*" yq -i '(.[].claims) -= [strenv(claim)]' "$copy/scripts/restored-volumes-left-out.yaml"
! rebuild scripts/verify-restored-volumes.sh "$BACKUP" "$BACKUP_UID" >"$work/reported" 2>&1 || fail 'a volume nobody decided about was not reported'
grep -q "Files not restored::$shop/$shop-db-" "$work/reported" || fail "reported for another reason: $(tail -3 "$work/reported")"
cp "$work/left-out.yaml" "$copy/scripts/restored-volumes-left-out.yaml"

step 'Compare every file and row'
wait_stages
list >"$work/after"
diff "$work/before" "$work/after" || fail 'the files differ from the backup'
[[ "$(sql "$fingerprint")" == "$rows" ]] || fail 'the rows differ from the backup'
[[ "$(kubectl -n "$shop" get configmap written-by-hand -o 'jsonpath={.data.note}')" == kept ]] || fail 'the general restore brought nothing back'
for namespace in "$store" "$shop"; do
  [[ "$(kubectl -n "$namespace" logs deployment/web)" == files-were-there ]] || fail "$namespace started before its files were back"
done
sql "INSERT INTO sold VALUES (-1, 'new')"
archived
archive="$(kubectl -n "$shop" get "cluster.postgresql.cnpg.io/$shop-db" -o 'jsonpath={.spec.plugins[0].parameters.serverName}')"
[[ "$archive" == "$shop-db-dr-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT" ]] || fail "the database writes to $archive"
printf '### A whole project comes back\n\nFiles, database and settings of a made-up project, in the order of the rebuild: %s file entries and 7,000 rows compared, no difference. It took %s minutes.\n' \
  "$(wc -l <"$work/before")" "$((SECONDS / 60))" | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
