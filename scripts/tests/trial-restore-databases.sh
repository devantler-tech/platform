#!/usr/bin/env bash
# Tries scripts/restore-databases.shlib with a real CloudNativePG and Barman plugin
# on throwaway clusters inside a GitHub runner. All data is made up; no secret, no
# production.
#
# It writes rows before and after a base backup, deletes the cluster, and creates
# the same database twice, each time in a new cluster: all rows must be back, the
# old archive unchanged and the new one in use. The unchanged manifest is applied
# again afterwards, as Flux does. A database whose archive does not exist must
# not start, and one whose archive cannot be reached for some minutes must recover.
#
# Not covered: production's storage class and R2, a large database, and a
# recovery to a chosen time.
set -euo pipefail
export LC_ALL=C

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=scripts/restore-databases.shlib
source "$root/scripts/restore-databases.shlib"
# shellcheck source=scripts/tests/lib/pinned-download.shlib
source "$root/scripts/tests/lib/pinned-download.shlib"
rv_kube() { kubectl "$@"; }
rv_fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}
step() { printf '\n[%4ss] %s\n' "$SECONDS" "$*"; }

[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_TEMP:-} == /* ]] || rv_fail 'run the trial only inside a GitHub Actions runner'
work="$(mktemp -d "$RUNNER_TEMP/restore-databases.XXXXXXXX")"
export KUBECONFIG="$work/kubeconfig"
controllers="$root/k8s/bases/infrastructure/controllers"
bucket=made-up-archives access_key=made-up-key secret_key=made-up-password
cluster=''

finish() {
  local rc=$?
  if ((rc != 0)) && [[ -n $cluster ]]; then
    kubectl get pods,jobs,pvc -A -o wide | head -50 || true
    kubectl -n made-up get clusters.postgresql.cnpg.io,backups.postgresql.cnpg.io,objectstores.barmancloud.cnpg.io || true
    kubectl -n made-up get events --sort-by=.lastTimestamp | tail -25 || true
    kubectl -n made-up logs -l cnpg.io/cluster=orders --all-containers --tail=25 | cut -c1-500 || true
    kubectl -n cnpg-system logs deployment/cloudnative-pg --tail=300 | grep '"level":"error"' | cut -c1-500 | tail -8 || true
  fi
  docker rm -f made-up-storage >/dev/null 2>&1 || true
  [[ -z $cluster ]] || kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
  exit "$rc"
}
trap finish EXIT

# install <component>: the chart version production deploys.
install() {
  local component=$1 release
  shift
  release="$controllers/$component/helm-release.yaml"
  helm install "$component" "$(yq -e .spec.chart.spec.chart "$release")" --repo "$url" \
    --version "$(yq -e .spec.chart.spec.version "$release")" --namespace "$namespace" --create-namespace \
    --wait --timeout 8m "$@" >/dev/null
}

start_cluster() {
  local url namespace
  [[ -z $cluster ]] || kind delete cluster --name "$cluster"
  cluster=$1
  kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --wait 120s \
    --image kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed
  [[ $(kubectl config view --minify -o 'jsonpath={.clusters[0].cluster.server}') == https://127.0.0.1:* ]] ||
    rv_fail 'this is not the cluster created here'
  url="$(yq -e .spec.url "$controllers/cert-manager/helm-repository.yaml")" namespace=cert-manager install cert-manager --set crds.enabled=true
  url="$(yq -e .spec.url "$controllers/cloudnative-pg/helm-repository.yaml")" namespace=cnpg-system install cloudnative-pg
  url="$(yq -e .spec.url "$controllers/cloudnative-pg/helm-repository.yaml")" namespace=cnpg-system install plugin-barman-cloud \
    --set-string "image.tag=$(yq -e .spec.values.image.tag "$controllers/plugin-barman-cloud/helm-release.yaml")"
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
  s3 --retry 30 --retry-delay 2 --retry-all-errors --output /dev/null -X PUT "$endpoint/$bucket"
}

s3() {
  curl --silent --show-error --fail --aws-sigv4 aws:amz:us-east-1:s3 --user "$access_key:$secret_key" "$@"
}

# archive_files <archive>: every file in it, with its checksum.
archive_files() {
  s3 "$endpoint/$bucket?list-type=2&max-keys=1000&prefix=orders/$1/" >"$work/listing"
  ! grep -q '<IsTruncated>true' "$work/listing" || rv_fail 'the archive listing is not complete'
  grep -oE '<Key>[^<]*</Key>|<ETag>[^<]*</ETag>' "$work/listing" | paste - - | sort
}

# What Flux applies: a Secret with the logins, the archive's address, the database.
credentials() {
  jq -n --arg endpoint "$endpoint" --arg bucket "$bucket" --arg access "$access_key" --arg secret "$secret_key" '
    {accessKeyId: {name: "archive", key: "ACCESS_KEY_ID"}, secretAccessKey: {name: "archive", key: "SECRET_ACCESS_KEY"},
      region: {name: "archive", key: "REGION"}} as $keys |
    {apiVersion: "v1", kind: "List", items: [
      {apiVersion: "v1", kind: "Secret", metadata: {name: "archive", namespace: "made-up"},
        stringData: {ACCESS_KEY_ID: $access, SECRET_ACCESS_KEY: $secret, REGION: "us-east-1"}},
      {apiVersion: "v1", kind: "Secret", type: "kubernetes.io/basic-auth", metadata: {name: "orders-owner", namespace: "made-up"},
        stringData: {username: "clerk", password: "made-up"}},
      {apiVersion: "barmancloud.cnpg.io/v1", kind: "ObjectStore", metadata: {name: "orders", namespace: "made-up"},
        spec: {retentionPolicy: "30d", configuration: {destinationPath: "s3://\($bucket)/orders", endpointURL: $endpoint,
          s3Credentials: $keys, wal: {compression: "gzip"}, data: {compression: "gzip"}}}}]}' | apply
}

apply() {
  kubectl apply --server-side --force-conflicts --field-manager=kustomize-controller -f - >/dev/null
}

# database <name> <archive to write to>: with own_login=false, CloudNativePG makes
# the login of the owner.
own_login=true
database() {
  jq -n --arg name "$1" --arg archive "$2" --argjson own_login "$own_login" \
    --arg image "$(yq -e .spec.imageName "$root/k8s/bases/apps/tenants/business-site/cluster-portal-db.yaml")" '
    {apiVersion: "postgresql.cnpg.io/v1", kind: "Cluster", metadata: {name: $name, namespace: "made-up"},
      spec: {instances: 2, imageName: $image, storage: {size: "1Gi"},
        bootstrap: {initdb: {database: "orders", owner: "clerk", secret: {name: "orders-owner"},
          postInitApplicationSQL: ["REVOKE CREATE ON SCHEMA public FROM PUBLIC"]}},
        managed: {roles: [{name: "clerk", ensure: "present", login: true, passwordSecret: {name: "orders-owner"}}]},
        plugins: [{name: "barman-cloud.cloudnative-pg.io", isWALArchiver: true,
          parameters: {barmanObjectName: "orders", serverName: $archive}}]}} |
    if $own_login then . else del(.spec.managed, .spec.bootstrap.initdb.secret) end'
}

sql() {
  local primary
  primary="$(kubectl -n made-up get cluster.postgresql.cnpg.io orders -o 'jsonpath={.status.currentPrimary}')"
  kubectl -n made-up exec -i "$primary" -c postgres -- psql -X -U postgres -d orders -qtAv ON_ERROR_STOP=1 -c "$1"
}

# archived: waits until everything written so far is in the archive.
archived() {
  local segment deadline=$((SECONDS + 300))
  segment="$(sql "SELECT pg_walfile_name(pg_switch_wal())" | tail -1)"
  [[ "$segment" =~ ^[0-9A-F]{24}$ ]] || rv_fail 'the write-ahead log could not be switched'
  until [[ "$(sql "SELECT coalesce(last_archived_wal, '') >= '$segment' FROM pg_stat_archiver")" == t ]]; do
    ((SECONDS < deadline)) || rv_fail 'the last rows did not reach the archive'
    sleep 3
  done
}

step 'Create a database with rows before and after its backup'
start_cluster source
start_storage
kubectl create namespace made-up
credentials
database orders first | apply
kubectl -n made-up wait --for=condition=Ready cluster.postgresql.cnpg.io/orders --timeout=10m
sql "CREATE TABLE sold (id int PRIMARY KEY, what text); ALTER TABLE sold OWNER TO clerk; INSERT INTO sold SELECT n, md5(n::text) FROM generate_series(1, 5000) n"
kubectl create -f - <<'YAML'
apiVersion: postgresql.cnpg.io/v1
kind: Backup
metadata: {name: base, namespace: made-up}
spec: {cluster: {name: orders}, method: plugin, pluginConfiguration: {name: barman-cloud.cloudnative-pg.io}}
YAML
kubectl -n made-up wait backup.postgresql.cnpg.io/base --for=jsonpath='{.status.phase}'=completed --timeout=10m
sql "INSERT INTO sold SELECT n, md5(n::text) FROM generate_series(5001, 7000) n"
archived
fingerprint="SELECT count(*) || ' ' || md5(string_agg(id || what, ',' ORDER BY id)) || ' ' || (SELECT tableowner FROM pg_tables WHERE tablename = 'sold') FROM sold"
before="$(sql "$fingerprint")"
[[ "$before" == 7000\ *\ clerk ]] || rv_fail "unexpected rows: $before"

archives='{"made-up/orders":"first","made-up/lost":"not-there"}'
for round in 1 2; do
  step "Round $round: create the same database in a new cluster, before its logins exist"
  start_cluster "target-$round"
  archive_files first >"$work/first-before"
  [[ $(wc -l <"$work/first-before") -ge 4 ]] || rv_fail 'the first archive is almost empty'
  use_archives "trial-$round" "$archives"
  [[ $round == 1 ]] || own_login=false
  kubectl create namespace made-up
  sleep 5
  ! database orders first | apply 2>"$work/refused" || rv_fail 'a database could write to the archive it is read from'
  grep -q 'must write to a new archive' "$work/refused" || rv_fail "refused for another reason: $(cat "$work/refused")"
  # CloudNativePG gives a database without this part an empty start of its own.
  ! database lost "lost-$round" | jq 'del(.spec.bootstrap)' | apply 2>"$work/refused" ||
    rv_fail 'a database could start empty'
  grep -q 'must start from its archive' "$work/refused" || rv_fail "refused for another reason: $(cat "$work/refused")"
  # In the second round the archive also cannot be reached for the first minutes.
  [[ $round == 1 ]] || docker pause made-up-storage >/dev/null
  database orders "second-$round" | apply
  sleep 45
  credentials
  if [[ $round == 2 ]]; then
    sleep 180
    printf 'While the archive cannot be reached: '
    kubectl -n made-up get cluster.postgresql.cnpg.io orders -o 'jsonpath={.status.phase}{"\n"}'
    ! kubectl -n made-up wait --for=condition=Ready cluster.postgresql.cnpg.io/orders --timeout=1s 2>/dev/null ||
      rv_fail 'the database was ready before its archive could be reached'
    docker unpause made-up-storage >/dev/null
  fi
  recover_database "trial-$round" made-up/orders first
  [[ "$(sql "$fingerprint")" == "$before" ]] || rv_fail 'the rows differ'
  diff "$work/first-before" <(archive_files first) || rv_fail 'the first archive changed'
  login=orders-owner
  [[ $own_login == true ]] || login=orders-app
  password="$(kubectl -n made-up get secret "$login" -o 'jsonpath={.data.password}' | base64 -d)"
  primary="$(kubectl -n made-up get cluster.postgresql.cnpg.io orders -o 'jsonpath={.status.currentPrimary}')"
  [[ "$(kubectl -n made-up exec "$primary" -c postgres -- env "PGPASSWORD=$password" \
    psql -X -h 127.0.0.1 -U clerk -d orders -qtA -c 'SELECT count(*) FROM sold')" == 7000 ]] ||
    rv_fail 'the owner cannot log in to the restored database'

  step "Round $round: a database without an archive does not start empty"
  database lost "lost-$round" | apply
  ! kubectl -n made-up wait --for=condition=Ready cluster.postgresql.cnpg.io/lost --timeout=3m 2>/dev/null ||
    rv_fail 'a database started without its archive'
  # Its pod exists and retries the recovery; the database itself must never have run.
  kubectl -n made-up get pods -l cnpg.io/cluster=lost -o json | jq -e '[.items[].status.containerStatuses[]? | select(.name == "postgres")] |
    length > 0 and all(.[]; .restartCount == 0 and .state.waiting != null and .lastState == {})' >/dev/null ||
    rv_fail 'a database ran without its archive'
  s3 "$endpoint/$bucket?list-type=2&prefix=orders/lost-$round/" >"$work/listing"
  grep -q '<ListBucketResult' "$work/listing" || rv_fail 'the archive could not be listed'
  ! grep -q '<Key>' "$work/listing" || rv_fail 'a database without its archive wrote to a new one'
  printf 'What it reported: '
  kubectl -n made-up get cluster.postgresql.cnpg.io lost -o 'jsonpath={.status.phase}{"\n"}'
  kubectl -n made-up logs -l cnpg.io/cluster=lost -c bootstrap-instance --tail=40 | grep -i '"level":"error"' | tail -2 | cut -c1-400 || true
  kubectl -n made-up delete cluster.postgresql.cnpg.io lost --wait >/dev/null

  step "Round $round: the manifest is applied again while the policy is in force, and after it"
  members() { kubectl -n made-up get pods -l cnpg.io/cluster=orders,cnpg.io/podRole=instance -o json | jq -c '[.items[] | [.metadata.uid, .status.containerStatuses[].restartCount]] | sort'; }
  running="$(members)"
  database orders "second-$round" | apply
  require_recovered made-up/orders first || rv_fail 'an unchanged manifest undid the recovery setting too early'
  release_databases "trial-$round" '{"made-up/orders":"first"}'
  database orders "second-$round" | apply
  kubectl -n made-up get cluster.postgresql.cnpg.io orders -o json |
    jq -e '(.spec.bootstrap | keys) == ["initdb"] and (.spec | has("externalClusters") | not) and
      .spec.bootstrap.initdb.postInitApplicationSQL == ["REVOKE CREATE ON SCHEMA public FROM PUBLIC"]' >/dev/null ||
    rv_fail 'the database does not match its manifest'
  sleep 45
  kubectl -n made-up wait --for=condition=Ready cluster.postgresql.cnpg.io/orders --timeout=5m
  [[ "$(members)" == "$running" ]] || rv_fail 'a member restarted'
  [[ "$(sql "$fingerprint")" == "$before" ]] || rv_fail 'the rows differ afterwards'

  step "Round $round: new rows go to the new archive only"
  sql "INSERT INTO sold VALUES (-1, 'new')"
  archived
  archive_files "second-$round" >"$work/second"
  grep -q /base/ "$work/second" || rv_fail 'the new archive has no backup'
  grep -q /wals/ "$work/second" || rv_fail 'the new archive has no log'
  diff "$work/first-before" <(archive_files first) || rv_fail 'the first archive changed afterwards'
done
printf '### A database starts from its own archive\n\nTwo rounds with 7,000 rows, 2,000 of them written after the backup: all back, and the archive that was read did not change.\n' |
  tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
