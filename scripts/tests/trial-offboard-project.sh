#!/usr/bin/env bash
# Offboards a made-up hosted project from a throwaway cluster inside a GitHub runner,
# next to a second one with almost the same name that must stay as it is (#7926).
# All data is made up; no secret, no production.
#
# It follows docs/operations/offboard-hosted-project.md with the scripts of this
# repository unchanged: end the hosting, record the customer's request, remove the
# project from Git, list, delete, check. One deletion is stopped halfway. At the end
# the files, the database, the backups, the storage and every object of the second
# project are compared with before.
#
# Real here: Cilium, Longhorn, CloudNativePG, Velero, Flux and kro, with the versions
# of production, and the Tenant that kro turns into a namespace. Made up: the object
# store, the expiry rules of its buckets, and the keys. Not covered: that a bucket
# really empties itself after 29 days, visitors through the gateway, several nodes,
# and a project that is not a kro Tenant.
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
work="$(mktemp -d "$RUNNER_TEMP/offboard-project.XXXXXXXX")"
export KUBECONFIG="$work/kubeconfig"
repo="$work/repository"
tenants="$repo/k8s/bases/apps/tenants"
record="$repo/scripts/offboard-hosted-project/ended.yaml"
controllers="$root/k8s/bases/infrastructure/controllers"
shop=made-up-shop other=made-up-shop-two
storage_admin=made-up-admin storage_password=made-up-password

finish() {
  local rc=$?
  if ((rc != 0)) && [[ -s $KUBECONFIG ]]; then
    printf '\n--- state at the failure ---\n'
    kubectl get nodes,resourcegraphdefinitions.kro.run -A -o wide || true
    # The Tenant kind exists only once kro has accepted the template. When it has not,
    # the template's conditions and kro's log say why.
    kubectl get tenants.kro.run -A -o wide || true
    kubectl get resourcegraphdefinition/tenant.kro.run -o yaml | yq '.status.conditions' || true
    kubectl -n kro-system logs deployment/kro --tail=60 || true
    kubectl get pods,pvc -A -o wide | grep -vE ' (Running|Completed|Bound) ' | head -40 || true
    kubectl get pv,volumes.longhorn.io -A || true
    kubectl -n flux-system get kustomizations.kustomize.toolkit.fluxcd.io,buckets.source.toolkit.fluxcd.io -o wide || true
    kubectl get clusters.postgresql.cnpg.io,backups.postgresql.cnpg.io -A || true
    kubectl -n velero get backups.velero.io,podvolumebackups.velero.io || true
    for namespace in "$shop" "$other"; do kubectl -n "$namespace" get events --sort-by=.lastTimestamp | tail -15 || true; done
  fi
  exit "$rc"
}
trap finish EXIT

# --- The cluster ------------------------------------------------------------------

start_cluster() {
  local version=v1.36.4+k3s1 sum=835873f37245fc615f547a2fe2af9402a347875f13fa64a1f136de644955ea3f
  # Longhorn attaches its volumes over iSCSI.
  sudo systemctl stop multipathd.socket multipathd.service 2>/dev/null || true
  sudo modprobe iscsi_tcp || { sudo apt-get update -qq && sudo apt-get install -y -qq "linux-modules-extra-$(uname -r)" && sudo modprobe iscsi_tcp; }
  command -v iscsiadm >/dev/null || { sudo apt-get update -qq && sudo apt-get install -y -qq open-iscsi; }
  sudo systemctl enable --now iscsid

  pinned_download "https://github.com/k3s-io/k3s/releases/download/${version/+/%2B}/k3s" "$sum" "$work/k3s"
  sudo install -m 755 "$work/k3s" /usr/local/bin/k3s
  sudo systemd-run --unit made-up-cluster --property Delegate=yes --property KillMode=process --property LimitNOFILE=1048576 \
    /usr/local/bin/k3s server --write-kubeconfig-mode 0600 --flannel-backend=none --disable-network-policy \
    --disable=traefik,servicelb,metrics-server,local-storage >/dev/null
  until sudo test -s /etc/rancher/k3s/k3s.yaml; do
    ((SECONDS < 180)) || fail 'the cluster did not start'
    sleep 2
  done
  # The program accepts only this context name, so the throwaway cluster gets it.
  sudo cat /etc/rancher/k3s/k3s.yaml | yq '.contexts[0].name = "admin@prod" | .current-context = "admin@prod"' >"$KUBECONFIG"
  chmod 600 "$KUBECONFIG"
  [[ $(kubectl config view --minify -o 'jsonpath={.clusters[0].cluster.server}') == https://127.0.0.1:6443 ]] ||
    fail 'this is not the cluster created here'
  until [[ -n "$(kubectl get nodes -o name 2>/dev/null)" ]]; do
    ((SECONDS < 240)) || fail 'the node did not register'
    sleep 2
  done
}

# start_storage: each project's key opens only its own bucket.
start_storage() {
  local image name
  image=$(yq -e '.spec.template.spec.containers[0].image' "$root/k8s/providers/docker/infrastructure/controllers/minio/deployment.yaml")
  jq -n --arg admin "$storage_admin" --arg password "$storage_password" '
    {identities: ([{name: "admin", credentials: [{accessKey: $admin, secretKey: $password}], actions: ["Admin", "Read", "List", "Tagging", "Write"]}] +
      [$ARGS.positional[] | . as $project | {name: $project, credentials: [{accessKey: "key-\($project)", secretKey: "password-\($project)"}],
        actions: (["Read", "List", "Tagging", "Write"] | map("\(.):\($project)-db-backups"))}])}' --args "$shop" "$other" >"$work/s3.json"
  # Pods must reach the container itself, as an address outside the cluster.
  docker network create -o com.docker.network.bridge.gateway_mode_ipv4=nat-unprotected made-up-storage >/dev/null
  docker_download pull --quiet "$image" >/dev/null
  docker run --pull=never -d --name made-up-storage --network made-up-storage -v "$work/s3.json:/etc/s3.json:ro" --entrypoint /usr/bin/weed "$image" \
    server -dir=/data -filer -s3 -s3.port=9000 -s3.config=/etc/s3.json -master.telemetry=false \
    -master.volumeSizeLimitMB=64 -volume.max=100 >/dev/null
  storage_host="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' made-up-storage)"
  address="$storage_host:9000"
  for name in platform velero "$shop-db-backups" "$other-db-backups"; do
    s3 --retry 30 --retry-delay 2 --retry-all-errors --output /dev/null -X PUT "http://$address/$name"
  done
}
s3() {
  curl --silent --show-error --fail --aws-sigv4 aws:amz:us-east-1:s3 --user "$storage_admin:$storage_password" "$@"
}

install_chart() { # <component> <namespace> [helm arguments]
  local component=$1 namespace=$2 directory="$controllers/$1"
  shift 2
  [[ $component != longhorn ]] || directory="$root/k8s/providers/hetzner/infrastructure/controllers/longhorn"
  local release="$directory/helm-release.yaml" repository_file="$directory/helm-repository.yaml"
  [[ $component != plugin-barman-cloud ]] || repository_file="$controllers/cloudnative-pg/helm-repository.yaml"
  helm install "$component" "$(yq -e .spec.chart.spec.chart "$release")" --repo "$(yq -e .spec.url "$repository_file")" \
    --version "$(yq -e .spec.chart.spec.version "$release")" --namespace "$namespace" --create-namespace --wait --timeout 10m "$@" >/dev/null
}

install_controllers() {
  helm install cilium cilium --repo https://helm.cilium.io --version 1.20.5 --namespace kube-system --wait --timeout 8m \
    --set ipam.mode=kubernetes --set operator.replicas=1 --set envoy.enabled=false --set hubble.enabled=false >/dev/null
  kubectl wait node --all --for=condition=Ready --timeout=3m
  # Production keeps a volume when its claim goes. One node holds one copy.
  install_chart longhorn longhorn-system --set defaultSettings.defaultReplicaCount=1 --set persistence.defaultClass=false --set longhornUI.replicas=0 \
    --set csi.attacherReplicaCount=1 --set csi.provisionerReplicaCount=1 --set csi.resizerReplicaCount=1 --set csi.snapshotterReplicaCount=1
  # The V2 engine needs huge pages and a disk of its own, which this node does not have.
  yq '.parameters.numberOfReplicas = "1" | .parameters.dataEngine = "v1"' \
    "$root/k8s/providers/hetzner/infrastructure/controllers/longhorn/storage-class-longhorn-v2.yaml" | kubectl create -f -
  install_chart cert-manager cert-manager --set crds.enabled=true
  install_chart cloudnative-pg cnpg-system
  install_chart plugin-barman-cloud cnpg-system \
    --set-string "image.tag=$(yq -e .spec.values.image.tag "$controllers/plugin-barman-cloud/helm-release.yaml")"

  storage_url="http://$address" yq -e '.spec.values |
    .schedules = {} | .replicaCount = 1 |
    .configuration.backupStorageLocation[0].bucket = "velero" |
    .configuration.backupStorageLocation[0].prefix = "velero" |
    .configuration.backupStorageLocation[0].config.region = "us-east-1" |
    .configuration.backupStorageLocation[0].config.s3Url = strenv(storage_url) |
    del(.priorityClassName, .nodeAgent.priorityClassName, .nodeAgent.extraArgs)' "$controllers/velero/helm-release.yaml" >"$work/velero.yaml"
  kubectl create namespace velero
  printf '[default]\naws_access_key_id=%s\naws_secret_access_key=%s\n' "$storage_admin" "$storage_password" >"$work/cloud"
  for name in velero-r2-credentials velero-repo-credentials; do
    kubectl -n velero create secret generic "$name" --from-file=cloud="$work/cloud" --from-literal=repository-password=made-up-password
  done
  install_chart velero velero --values "$work/velero.yaml"
  kubectl -n velero wait backupstoragelocation/default --for=jsonpath='{.status.phase}'=Available --timeout=3m

  helm install flux-operator oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator --version 0.65.0 \
    --namespace flux-system --create-namespace --wait --timeout 5m >/dev/null
  kubectl create -f - >/dev/null <<'YAML'
apiVersion: fluxcd.controlplane.io/v1
kind: FluxInstance
metadata: {name: flux, namespace: flux-system}
spec:
  distribution: {version: 2.9.6, registry: ghcr.io/fluxcd}
  components: [source-controller, kustomize-controller]
  cluster: {networkPolicy: false}
YAML
  kubectl -n flux-system wait fluxinstance/flux --for=condition=Ready --timeout=5m

  # What exists in production but has no controller here.
  for kind in 'cloudflare.m.crossplane.io v1alpha1 R2BucketLifecycle r2bucketlifecycles' 'external-secrets.io v1 ExternalSecret externalsecrets'; do
    read -r group version name plural <<<"$kind"
    kubectl create -f - <<YAML
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: $plural.$group}
spec:
  group: $group
  scope: Namespaced
  names: {kind: $name, plural: $plural, singular: ${name,,}}
  versions: [{name: $version, served: true, storage: true, schema: {openAPIV3Schema: {type: object, x-kubernetes-preserve-unknown-fields: true}}}]
YAML
    kubectl wait "crd/$plural.$group" --for=condition=Established --timeout=1m
  done
  kubectl create namespace cloudflare

  kubectl kustomize "$root/k8s/bases/infrastructure/cluster-roles" | yq 'select(.metadata.name == "tenant*" or .metadata.labels["rbac.authorization.k8s.io/aggregate-to-*"] != null)' | kubectl apply -f - >/dev/null
  # kro refuses the Tenant template without production's DeletionPolicy setting.
  yq -e '.spec.values | .deployment.replicaCount = 1' "$controllers/kro/helm-release.yaml" >"$work/kro.yaml"
  helm install kro "$(yq -e .spec.url "$controllers/kro/oci-repository.yaml")" --version "$(yq -e .spec.ref.tag "$controllers/kro/oci-repository.yaml")" \
    --namespace kro-system --create-namespace --wait --timeout 5m --values "$work/kro.yaml" >/dev/null
  kubectl apply -f "$root/k8s/bases/infrastructure/resource-graph-definitions/tenant/cluster-role.yaml" >/dev/null
  kubectl apply -f "$root/k8s/bases/infrastructure/resource-graph-definitions/tenant/resource-graph-definition.yaml" >/dev/null
  kubectl wait resourcegraphdefinition/tenant.kro.run --for=jsonpath='{.status.state}'=Active --timeout=5m
}

# --- The two projects, as docs/TENANTS.md describes them --------------------------

save() { git -C "$repo" add --all . && git -C "$repo" -c user.name=trial -c user.email=trial@example.com -c commit.gpgsign=false commit -qm "$1"; }
head_commit() { git -C "$repo" rev-parse HEAD; }
guard() { bash "$repo/scripts/guard-hosted-project-removal.sh" "$1"; }

make_repository() {
  mkdir "$repo"
  git -C "$root" archive HEAD | tar -x -C "$repo"
  git -C "$repo" init -q
}

add_project() { # <project>
  local project=$1 folder="$repo/k8s/providers/hetzner/apps"
  bash "$repo/scripts/new-hosted-backup.sh" "$project" "$repo" >"$work/$project.next"
  mkdir "$tenants/$project"
  mv "$folder/tenants/$project"/*.yaml "$tenants/$project/"
  rmdir "$folder/tenants/$project"
  file="policy-app-$project-readonly.yaml" yq -i '.resources += [strenv(file)]' "$folder/openbao/kustomization.yaml"
  image="$(yq -e .spec.imageName "$root/k8s/bases/apps/tenants/business-site/cluster-portal-db.yaml")"
  printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - tenant.yaml\n  - web.yaml\n  - network.yaml\n  - cluster.yaml\n  - object-store.yaml\n  - scheduled-backup.yaml\n  - external-secret-db-backup.yaml\n' >"$tenants/$project/kustomization.yaml"
  name="$project/" yq -i '.resources += [strenv(name)]' "$tenants/kustomization.yaml"
  cat >"$tenants/$project/tenant.yaml" <<YAML
apiVersion: kro.run/v1alpha1
kind: Tenant
metadata: {name: $project, namespace: flux-system}
spec:
  name: $project
  externalDns: true
  # The made-up project has no published package.
  source: {reconcileApplication: false}
YAML
  cat >"$tenants/$project/web.yaml" <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: uploads, namespace: $project}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 128Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: $project}
spec: {selector: {app: web}, ports: [{port: 8080}]}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: $project}
spec:
  strategy: {type: Recreate}
  selector: {matchLabels: {app: web}}
  template:
    metadata:
      labels: {app: web}
      annotations: {backup.velero.io/backup-volumes: uploads}
    spec:
      terminationGracePeriodSeconds: 5
      securityContext: {runAsNonRoot: true, runAsUser: 1000, runAsGroup: 1000, fsGroup: 1000, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: web
          image: busybox:1.37.0
          command: [httpd, -f, -p, "8080", -h, /uploads]
          securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
          volumeMounts: [{name: uploads, mountPath: /uploads}]
      volumes: [{name: uploads, persistentVolumeClaim: {claimName: uploads}}]
YAML
  # The Tenant denies everything. What a project may do, it says itself.
  cat >"$tenants/$project/network.yaml" <<YAML
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata: {name: made-up-traffic, namespace: $project}
spec:
  endpointSelector: {}
  ingress: [{fromEntities: [all]}]
  egress: [{toEntities: [all]}]
YAML
  cat >"$tenants/$project/cluster.yaml" <<YAML
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: $project-db, namespace: $project}
spec:
  instances: 1
  imageName: $image
  storage: {size: 1Gi}
  bootstrap: {initdb: {database: orders, owner: clerk}}
  plugins:
    - name: barman-cloud.cloudnative-pg.io
      isWALArchiver: true
      parameters: {barmanObjectName: $project-db}
YAML
}

# The rule as the operator is told to write it, with the state that Cloudflare reports.
expiry_rule() { # <project>
  sed -n '/^---$/,/^2\. /p' "$work/$1.next" | sed '/^ *and this/d; /^2\. /d' |
    yq -o=json -I=0 'select(.kind == "R2BucketLifecycle")' | jq -c '.metadata.namespace = "cloudflare" |
      .status = {atProvider: {ruleIds: [.spec.forProvider.rules[].id]}, conditions: [{type: "Synced", status: "True"}, {type: "Ready", status: "True"}]}' |
    kubectl create -f -
}

# publish [kind]: gives Flux what Git says about the two projects. Flux cannot place anything
# in a namespace that kro has yet to make, so the Tenants come first.
publish() {
  bash "$repo/scripts/render-hosted-apps.sh" "$repo" | shop="$shop" other="$other" kind="${1:-}" yq '
    select((.metadata.namespace == strenv(shop) or .metadata.namespace == strenv(other) or
      (.kind == "Tenant" and (.spec.name == strenv(shop) or .spec.name == strenv(other)))) and
      (strenv(kind) == "" or .kind == strenv(kind)))' >"$work/apps.yaml"
  [[ -s "$work/apps.yaml" ]] || fail 'nothing to publish'
  s3 --output /dev/null -T "$work/apps.yaml" "http://$address/platform/apps/apps.yaml"
  local stamp
  stamp="$(date +%s%N)"
  kubectl -n flux-system annotate --overwrite bucket.source.toolkit.fluxcd.io/platform "reconcile.fluxcd.io/requestedAt=$stamp" >/dev/null
  kubectl -n flux-system wait bucket.source.toolkit.fluxcd.io/platform --for="jsonpath={.status.lastHandledReconcileAt}=$stamp" --timeout=2m >/dev/null
  kubectl -n flux-system annotate --overwrite kustomization.kustomize.toolkit.fluxcd.io/apps "reconcile.fluxcd.io/requestedAt=$stamp" >/dev/null
  kubectl -n flux-system wait kustomization.kustomize.toolkit.fluxcd.io/apps --for="jsonpath={.status.lastHandledReconcileAt}=$stamp" --timeout=5m >/dev/null
  kubectl -n flux-system wait kustomization.kustomize.toolkit.fluxcd.io/apps --for=condition=Ready --timeout=3m
}

start_flux() {
  kubectl -n flux-system create secret generic storage --from-literal="accesskey=$storage_admin" --from-literal="secretkey=$storage_password"
  kubectl -n flux-system create configmap variables-base --from-literal="r2_endpoint=http://$address"
  kubectl create -f - <<YAML
apiVersion: source.toolkit.fluxcd.io/v1
kind: Bucket
metadata: {name: platform, namespace: flux-system}
spec: {interval: 1h, provider: generic, bucketName: platform, endpoint: "$address", region: us-east-1, insecure: true, secretRef: {name: storage}}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: apps, namespace: flux-system}
spec:
  interval: 1h
  retryInterval: 10s
  path: ./apps
  prune: true
  sourceRef: {kind: Bucket, name: platform}
  postBuild: {substituteFrom: [{kind: ConfigMap, name: variables-base}]}
YAML
}

# --- Files, rows and what else belongs to a project -------------------------------

in_web() { kubectl -n "$1" exec deployment/web -c web -- sh -euc "$2"; }
reaches() { in_web "$1" "nc -z -w 5 $2 $3" 2>/dev/null; }
sql() { # <project> <statement>
  local primary
  primary="$(kubectl -n "$1" get "cluster.postgresql.cnpg.io/$1-db" -o 'jsonpath={.status.currentPrimary}')"
  kubectl -n "$1" exec "$primary" -c postgres -- psql -X -U postgres -d orders -qtAv ON_ERROR_STOP=1 -c "$2"
}
backup_database() { # <project> <name>
  kubectl create -f - <<YAML
apiVersion: postgresql.cnpg.io/v1
kind: Backup
metadata: {name: $2, namespace: $1}
spec: {cluster: {name: $1-db}, method: plugin, pluginConfiguration: {name: barman-cloud.cloudnative-pg.io}}
YAML
  kubectl -n "$1" wait "backup.postgresql.cnpg.io/$2" --for=jsonpath='{.status.phase}'=completed --timeout=10m
}

fill() { # <project>
  # shellcheck disable=SC2016 # Expands in the container.
  in_web "$1" 'cd /uploads; mkdir -p nested/deep; i=0
    while [ $i -lt 20 ]; do head -c 100000 /dev/urandom >"nested/file-$i"; i=$((i + 1)); done
    echo "a file of '"$1"'" >"nested/deep/name with spaces"; ln -s nested/file-0 link; chmod 640 nested/file-1; sync'
  sql "$1" "CREATE TABLE sold (id int PRIMARY KEY, what text); INSERT INTO sold SELECT n, md5('$1' || n) FROM generate_series(1, 5000) n"
}
files() { in_web "$1" 'cd /uploads; find . -path ./lost+found -prune -o -exec stat -c "%n %F %a %u:%g %Y" {} + | sort; find . -type f -exec sha256sum {} + | sort'; }
rows() { sql "$1" "SELECT count(*) || ' ' || md5(string_agg(id || what, ',' ORDER BY id)) FROM sold"; }
stored() { # <bucket/prefix>: every object with its checksum
  local bucket="${1%%/*}" prefix="${1#*/}" token='' page
  while :; do
    page="$(s3 --get --data-urlencode list-type=2 --data-urlencode "prefix=$prefix" ${token:+--data-urlencode "continuation-token=$token"} "http://$address/$bucket" | yq -p=xml -o=json -I=0 .ListBucketResult)"
    jq -r '[.Contents // empty] | flatten[] | "\(.Key) \(.ETag) \(.Size)"' <<<"$page"
    token="$(jq -r '.NextContinuationToken // empty' <<<"$page")"
    [[ -n $token ]] || break
  done | sort
}
# What a project's folder of volumes on this node holds, independent of any program.
on_disk() { sudo ls -1 /var/lib/longhorn/replicas; }
volume_names() { kubectl get pv -o json | jq -r --arg project "$1" '.items[] | select(.spec.claimRef.namespace == $project) | .metadata.name' | sort; }

# objects <project>: everything in its namespace, with its access rules, and what names it outside.
objects() {
  local kind
  {
    kubectl api-resources --verbs=list --namespaced -o name | sort -u | grep -vE '^(events|leases\.|endpoints$|endpointslices\.|ciliumendpoints\.|backups\.postgresql|pods\.metrics)' |
      while read -r kind; do kubectl -n "$1" get "$kind" -o json; done
    kubectl get namespace "$1" -o json
    kubectl get tenants.kro.run -A -o json
    kubectl get clusterrolebindings,rolebindings -A -o json
    kubectl get pv -o json
    kubectl -n longhorn-system get volumes.longhorn.io -o json
    kubectl -n velero get backuprepositories.velero.io -o json
  } | jq -c --arg project "$1" '(.items // [.])[] | select(
      .metadata.namespace == $project or
      (.kind == "Namespace") or
      (.kind == "Tenant" and .spec.name == $project) or
      ([.subjects[]? | .namespace] | index($project)) or
      .spec.claimRef.namespace == $project or
      .status.kubernetesStatus.namespace == $project or
      .spec.volumeNamespace == $project) |
    {kind, namespace: .metadata.namespace, name: .metadata.name, uid: .metadata.uid, labels: .metadata.labels, annotations: .metadata.annotations,
      owners: .metadata.ownerReferences, deleted: .metadata.deletionTimestamp, spec, data, roleRef, subjects, rules,
      restarts: [.status.containerStatuses[]? | .restartCount]} |
    if .kind == "BackupRepository" then del(.annotations) else . end' | sort -u
}

snapshot() { # <folder>: the second project as it is now
  mkdir "$1"
  files "$other" >"$1/files"
  rows "$other" >"$1/rows"
  objects "$other" >"$1/objects"
  stored "$other-db-backups/" >"$1/database-backups"
  stored "velero/velero/kopia/$other/" >"$1/volume-backups"
  on_disk | grep -F "$(volume_names "$other")" >"$1/disk"
}
untouched() { # <when>: compares with before. Backups may be added, never lost or changed.
  local now part
  now="$work/now-$SECONDS"
  snapshot "$now"
  for part in files rows objects disk; do
    diff "$work/before/$part" "$now/$part" >"$work/difference" || {
      cut -c1-1500 "$work/difference" >&2
      fail "$1: the $part of the other project changed"
    }
  done
  for part in database-backups volume-backups; do
    [[ -z "$(comm -23 "$work/before/$part" "$now/$part")" ]] || fail "$1: the $part of the other project lost something"
  done
  printf 'The other project is unchanged %s: %s lines about files, %s objects, %s backup objects.\n' "$1" \
    "$(wc -l <"$now/files")" "$(wc -l <"$now/objects")" "$(cat "$now"/*-backups | wc -l)"
}

# program <list|delete|check> ...: as the workflow runs it, from the root of the repository.
program() { (cd "$repo" && "$work/offboard" "$@"); }
refused() { # <text> <command> ...
  local text=$1
  shift
  ! "$@" >"$work/out" 2>&1 || fail "went through: $*"
  grep -qF -- "$text" "$work/out" || {
    cat "$work/out" >&2
    fail "refused for another reason: $*"
  }
  printf 'Refused, as it should: %s\n' "$text"
}
code() { sed -n 's/.*give delete the code \([0-9a-f]*\).*/\1/p' "$work/list"; }
days_ago() { TZ=Europe/Copenhagen date -d "$1 days ago" +%F; }

# --- The trial --------------------------------------------------------------------

step 'Start the cluster and the controllers'
start_cluster
start_storage
install_controllers

step 'Create two projects with files, rows and backups'
make_repository
add_project "$shop"
add_project "$other"
save 'two projects'
start_flux
publish Tenant
for project in "$shop" "$other"; do
  kubectl wait --for=create "namespace/$project" --timeout=3m
  expiry_rule "$project"
  kubectl -n "$project" create secret generic "$project-db-backup-r2" --from-literal="ACCESS_KEY_ID=key-$project" \
    --from-literal="SECRET_ACCESS_KEY=password-$project" --from-literal=REGION=us-east-1
done
publish
for project in "$shop" "$other"; do
  kubectl -n "$project" rollout status deployment/web --timeout=10m
  kubectl -n "$project" wait "cluster.postgresql.cnpg.io/$project-db" --for=condition=Ready --timeout=10m
  fill "$project"
  backup_database "$project" first
done
kubectl create -f - <<YAML
apiVersion: velero.io/v1
kind: Backup
metadata: {name: nightly, namespace: velero}
spec: {includedNamespaces: ["*"], excludedNamespaces: [kube-system, longhorn-system], ttl: 336h, snapshotVolumes: false}
YAML
kubectl -n velero wait backup.velero.io/nightly --for=jsonpath='{.status.phase}'=Completed --timeout=15m
for project in "$shop" "$other"; do
  [[ "$(stored "velero/velero/kopia/$project/" | wc -l)" -gt 3 ]] || fail "the files of $project are in no backup"
  [[ "$(stored "$project-db-backups/" | wc -l)" -gt 3 ]] || fail "the database of $project is in no backup"
done
snapshot "$work/before"
[[ "$(wc -l <"$work/before/files")" -gt 40 && "$(wc -l <"$work/before/disk")" == 2 && "$(cat "$work/before/rows")" == 5000\ * ]] ||
  fail 'the second project is not complete'
(cd "$repo" && go build -o "$work/offboard" ./scripts/offboard-hosted-project)

step 'Too early: nothing may go while the project is hosted'
refused "$shop" program list "$shop"
reaches "$shop" "$storage_host" 9000 || fail 'the project was offline before its end'
reaches "$shop" "web.$other" 8080 || fail 'the project could not reach another one before its end'

step 'End the hosting: offline, but everything kept'
base="$(head_commit)"
rows "$shop" >"$work/shop-rows"
files "$shop" >"$work/shop-files"
bash "$repo/scripts/end-hosted-project.sh" "$shop" "$(days_ago 5)" "$repo"
yq -i '.resources += ["cilium-network-policy-hosting-ended.yaml"]' "$tenants/$shop/kustomization.yaml"
guard "$base"
save 'end the hosting'
publish
deadline=$((SECONDS + 90))
while reaches "$shop" "$storage_host" 9000; do
  ((SECONDS < deadline)) || fail 'the project still reaches the internet'
  sleep 3
done
! reaches "$shop" "web.$other" 8080 || fail 'the project still reaches another namespace'
in_web "$shop" 'nslookup kubernetes.default.svc.cluster.local' >/dev/null || fail 'the project cannot look up names'
reaches "$other" "$storage_host" 9000 || fail 'the other project went offline too'
rows "$shop" | diff "$work/shop-rows" - || fail 'ending the hosting changed the rows'
files "$shop" | diff "$work/shop-files" - || fail 'ending the hosting changed the files'
backup_database "$shop" after-the-end
untouched 'after the end of the hosting'

step 'The customer asks for the deletion'
base="$(head_commit)"
cp -R "$tenants" "$work/tenants"
remove_from_git() {
  rm -r "${tenants:?}/$shop" "$repo/k8s/providers/hetzner/apps/openbao/policy-app-$shop-readonly.yaml"
  name="$shop/" yq -i '.resources -= [strenv(name)]' "$tenants/kustomization.yaml"
  file="policy-app-$shop-readonly.yaml" yq -i '.resources -= [strenv(file)]' "$repo/k8s/providers/hetzner/apps/openbao/kustomization.yaml"
}
remove_from_git
refused 'the customer can ask for a copy until' guard "$base"
git -C "$repo" checkout -q -- .
day="$(days_ago 2)" yq -i '.projects[0].deletionRequested = strenv(day)' "$record"
guard "$base"
save 'the customer asked for the deletion'

step 'Remove the project from Git, and let Flux and kro remove it from the cluster'
base="$(head_commit)"
volume_names "$shop" >"$work/shop-volumes"
[[ "$(wc -l <"$work/shop-volumes")" == 2 ]] || fail 'the project does not have two volumes'
remove_from_git
guard "$base"
save 'remove the project'
refused 'removal from Git is not deployed' program list "$shop"
publish
kubectl wait --for=delete "namespace/$shop" --timeout=10m
[[ "$(volume_names "$shop")" == "$(cat "$work/shop-volumes")" ]] || fail 'the volumes did not outlive the namespace'
[[ "$(on_disk | grep -cF "$(cat "$work/shop-volumes")")" == 2 ]] || fail 'the storage did not outlive the namespace'
untouched 'after the removal from Git'

step 'List what is left, and stop a deletion halfway'
program list "$shop" | tee "$work/list"
! grep -F "$other" <(sed '/^Git has names/,/^[^ ]/d' "$work/list") || fail 'the list names the other project'
refused 'this is not the list that was shown' program delete "$shop" 0123456789abcdef
untouched 'after a wrong code'
(cd "$repo" && exec "$work/offboard" delete "$shop" "$(code)") >"$work/halfway" 2>&1 &
halfway=$!
deadline=$((SECONDS + 300))
until (($(volume_names "$shop" | wc -l) < 2)); do
  ((SECONDS < deadline)) || fail 'the deletion removed nothing'
  sleep 0.2
done
kill -TERM "$halfway" 2>/dev/null || true
if wait "$halfway"; then stopped=no; else stopped=yes; fi
cat "$work/halfway"
if [[ "$(program list "$shop" | tee "$work/list" | grep -c 'pvc-')" != 0 ]]; then
  [[ $stopped == yes ]] || fail 'the stopped deletion reported success'
  refused "$shop" program check "$shop" "$(days_ago 0)"
fi
[[ $stopped == yes ]] || fail 'the deletion was too fast to be stopped'
untouched 'after the stopped deletion'

step 'Delete the rest with a new list, then do it all again'
program delete "$shop" "$(code)" | tee "$work/deleted"
date="$(sed -n 's/.*Deletion date: //p' "$work/deleted")"
program check "$shop" "$date" | tee "$work/checked"
program delete "$shop" "$(code)" | tee "$work/again"
grep -q 'Nothing was changed' "$work/again" || fail 'the second deletion did not say that nothing was left'

step 'Compare'
# Read directly from the cluster and the disk, not through the program.
kubectl get namespaces,pv,clusterrolebindings,tenants.kro.run -A -o json >"$work/left.json"
kubectl get rolebindings -A -o json >>"$work/left.json"
kubectl -n longhorn-system get volumes.longhorn.io,replicas.longhorn.io,engines.longhorn.io -o json >>"$work/left.json"
left="$(jq -r --arg shop "$shop" '.items[] | select(.metadata.name == $shop or .metadata.namespace == $shop or .spec.name? == $shop or
  .spec.claimRef?.namespace? == $shop or .status.kubernetesStatus?.namespace? == $shop or ([.subjects[]? | .namespace] | index($shop))) | "\(.kind) \(.metadata.name)"' "$work/left.json")"
[[ -z "$left" ]] || fail "left behind: $left"
! on_disk | grep -F "$(cat "$work/shop-volumes")" || fail 'the storage of the project is still on the disk'
untouched 'at the end'
reaches "$other" "$storage_host" 9000 || fail 'the other project went offline'
backup_database "$other" afterwards
sql "$other" "INSERT INTO sold VALUES (-1, 'new')"
[[ "$(rows "$other")" == 5001\ * ]] || fail 'the other project cannot write any more'
[[ "$(stored "$shop-db-backups/" | wc -l)" -gt 3 ]] || fail 'the backups went at once instead of expiring'
grep -E 'Last backup copy gone' "$work/checked"

printf '### One project is offboarded, the other is untouched\n\nThe made-up project, its files, its database and its storage are gone. Of the second one, %s lines about files, 5,000 rows, %s objects with their access rules and all backups are the same as before. It took %s minutes.\n' \
  "$(wc -l <"$work/before/files")" "$(wc -l <"$work/before/objects")" "$((SECONDS / 60))" | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
