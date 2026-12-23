#!/usr/bin/env bash
set +x
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/stage-rehearsal-workflow.shlib
source scripts/stage-rehearsal-workflow.shlib
if [[ $# != 2 || ! $2 =~ ^(seed|restore|verify-upgrade|verify-fresh)$ ]] || ! require_stage_rehearsal_workflow; then
  echo 'The Umami rehearsal requires the protected Stage workflow.' >&2
  exit 1
fi

umask 077
work=$(cd -- "$1" && pwd -P)
phase=$2
custody="/dev/shm/platform-stage-fixture-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
cluster_phase=upgrade
if [[ $phase == restore || $phase == verify-fresh ]]; then cluster_phase=fresh; fi
identity=$(bash scripts/verify-stage-rehearsal-cluster.sh "$work" "$cluster_phase")
unset HCLOUD_TOKEN
if ! jq -e --argjson actual "$identity" '. == $actual' "$work/cluster.json" >/dev/null ||
  [[ ! -d $custody || -L $custody ]]; then
  echo 'The Umami rehearsal has no verified Stage cluster or fixture storage.' >&2
  exit 1
fi

cluster_name=$(jq -er '.name' <<<"$identity")
run_id="$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
go_restore=scripts/restore-umami-rebuild
kube=(kubectl --kubeconfig "$work/kubeconfig.yaml" --context "admin@$cluster_name")

forward_pid=
cleanup_forward() {
  if [[ -n $forward_pid ]]; then
    kill "$forward_pid" 2>/dev/null || true
    wait "$forward_pid" 2>/dev/null || true
  fi
  rm -f -- "$work/umami-curl.conf"
}
trap cleanup_forward EXIT

install_umami() {
  local chart_pin image_pin
  chart_pin=$(yq -er '.spec.chart.spec.version' k8s/bases/infrastructure/umami/helm-release.yaml)
  image_pin=$(yq -er '.spec.values.image.tag' k8s/bases/infrastructure/umami/helm-release.yaml)
  [[ $image_pin =~ @sha256:[a-f0-9]{64}$ ]]
  openssl rand -hex 32 >"$work/umami-app-key"
  jq -n --rawfile key "$work/umami-app-key" '{
    apiVersion:"v1", kind:"Secret", metadata:{name:"stage-umami-app",namespace:"umami"},
    data:{"app-secret":($key | rtrimstr("\n") | @base64)}
  }' | "${kube[@]}" create -f - >/dev/null
  rm -f -- "$work/umami-app-key"
  helm upgrade --install umami umami --repo https://repo.helmforge.dev --version "$chart_pin" \
    --kubeconfig "$work/kubeconfig.yaml" --kube-context "admin@$cluster_name" --namespace umami \
    --wait --timeout 5m --set-string "image.tag=$image_pin" \
    --set postgresql.enabled=false --set database.external.host=umami-db-rw \
    --set-string database.external.port=5432 --set database.external.name=umami \
    --set database.external.username=umami --set database.external.existingSecret=umami-db-app \
    --set database.external.existingSecretPasswordKey=password --set umami.existingSecret=stage-umami-app \
    --set umami.existingSecretKey=app-secret --set umami.disableTelemetry=true --set umami.disableUpdates=true \
    >"$work/umami-helm.log" 2>&1
}

authenticate_fixture() {
  local service port
  service=$("${kube[@]}" -n umami get service -l app.kubernetes.io/instance=umami -o json |
    jq -er '[.items[] | select(any(.spec.ports[]; .port==80))] | select(length==1) | .[0].metadata.name')
  "${kube[@]}" -n umami port-forward --address 127.0.0.1 "service/$service" :80 >"$work/umami-forward.log" 2>&1 &
  forward_pid=$!
  for _ in {1..20}; do
    kill -0 "$forward_pid" 2>/dev/null || break
    port=$(awk '/^Forwarding from 127[.]0[.]0[.]1:[0-9]+ -> [0-9]+$/ { sub(/^.*:/, "", $3); print $3 }' "$work/umami-forward.log")
    if [[ $port =~ ^[0-9]{1,5}$ ]]; then
      url="http://127.0.0.1:$port"
      curl --disable --noproxy '*' --fail --silent --show-error --max-time 10 \
        --json '{"username":"admin","password":"umami"}' "$url/api/auth/login" |
        jq -er '.token | select(length < 4096 and test("\\A[A-Za-z0-9._~+/=-]+\\z")) | "header = \"Authorization: Bearer \(.)\""' \
          >"$work/umami-curl.conf"
      return
    fi
    sleep 1
  done
  echo 'Could not connect to the isolated Umami fixture.' >&2
  return 1
}

team_receipts() {
  umami_api "$url/api/teams" |
    jq -ec '
      (if type=="object" then .data else . end) |
      select(map(.name) | sort == ["Synthetic recovery A", "Synthetic recovery B"]) |
      map({id, name}) | select(all(.[]; .id | test("^[a-f0-9-]{36}$"))) | sort_by(.id)
    '
}

umami_api() {
  curl --disable --config "$work/umami-curl.conf" --noproxy '*' --fail --silent --show-error --max-time 10 "$@"
}

backup() {
  local name="$1" database_uid="$2"
  jq -n --arg name "$name" '{
    apiVersion:"postgresql.cnpg.io/v1", kind:"Backup", metadata:{name:$name,namespace:"umami"},
    spec:{cluster:{name:"umami-db"},method:"plugin",pluginConfiguration:{name:"barman-cloud.cloudnative-pg.io"}}
  }' | "${kube[@]}" create -f - >/dev/null
  "${kube[@]}" -n umami wait --for=jsonpath='{.status.phase}'=completed "backup/$name" --timeout=10m >&2
  "${kube[@]}" -n umami get "backup/$name" -o json |
    jq -ec --arg uid "$database_uid" '
      .status | select(.phase == "completed" and .method == "plugin" and .pluginMetadata.clusterUID == $uid)
      | {backupId, endWal} |
      select((.backupId | test("^[0-9]{8}T[0-9]{6}$")) and (.endWal | test("^[A-F0-9]{24}$")))
    '
}

primary() {
  local name="$1" uid="$2"
  "${kube[@]}" -n umami get "cluster/$name" -o json |
    jq -er --arg name "$name" --arg uid "$uid" '
      select(.metadata.uid == $uid and .metadata.deletionTimestamp == null) |
      .status.currentPrimary | select(startswith($name+"-"))
    '
}

psql_at() {
  local pod="$1" database="$2"
  shift 2
  "${kube[@]}" -n umami exec -i "$pod" -c postgres -- \
    psql -X -w -U postgres -d "$database" -qtAv ON_ERROR_STOP=1 "$@"
}

catalogue() {
  local server="$1" job="umami-catalogue-$run_id"
  "$work/restore" catalogue "$cutoff" "$run_id" "$server" "$sidecar" <"$work/umami-observation.json" |
    "${kube[@]}" create -f - >/dev/null
  "${kube[@]}" -n umami wait --for=condition=Complete "job/$job" --timeout=4m >&2
  "${kube[@]}" -n umami logs "job/$job" >"$work/umami-catalogue.json"
  "${kube[@]}" -n umami delete "job/$job" --wait=true --timeout=2m >/dev/null
}

if [[ $phase == verify-* ]]; then
  authenticate_fixture
  [[ "$(team_receipts)" == "$(<"$custody/umami-teams.json")" ]]
  if [[ $phase == verify-fresh ]]; then
    "${kube[@]}" -n umami get cluster/umami-db -o json >"$work/umami-live-database.json"
    "${kube[@]}" -n umami get objectstore/umami-db -o json >"$work/umami-live-store.json"
    if ! jq -en --slurpfile before "$work/umami-observation.json" \
      --slurpfile cluster "$work/umami-live-database.json" --slurpfile store "$work/umami-live-store.json" \
      -f scripts/verify-stage-umami-archive.jq >/dev/null; then
      echo 'The verified Umami database or archive binding changed during Flux reconciliation.' >&2
      exit 1
    fi
    jq -e 'select(.newArchiveVerified == true) | . + {archiveConfigurationVerifiedAfterFlux: true}' \
      "$work/umami-recovery.json" >"$work/umami-recovery.complete.json"
    mv "$work/umami-recovery.complete.json" "$work/umami-recovery.json"
  fi
  echo 'Umami still returned both Stage fixture teams after Flux reconciled the graph.'
  exit 0
fi

bash scripts/render-stage-rehearsal-umami.sh "$phase" | "${kube[@]}" create -f - >/dev/null
"${kube[@]}" -n umami wait --for=condition=Ready cluster/umami-db --timeout=10m
"${kube[@]}" -n umami get cluster/umami-db -o json >"$work/umami-database.json"
database_uid=$(jq -er '.metadata.uid' "$work/umami-database.json")
if [[ $phase == seed ]]; then
  install_umami
  authenticate_fixture
  for team in 'Synthetic recovery A' 'Synthetic recovery B'; do
    request=$(jq -cn --arg name "$team" '{name:$name}')
    umami_api --json "$request" "$url/api/teams" >/dev/null
  done
  team_receipts >"$custody/umami-teams.json"
  backup stage-umami-base "$database_uid" >"$custody/umami-backup.json"
  sleep 2
  date -u '+%Y-%m-%dT%H:%M:%SZ' >"$custody/umami-cutoff"
  echo 'Umami archived both Stage fixture teams.'
  exit 0
fi

read -r cutoff <"$custody/umami-cutoff"
go build -o "$work/restore" "./$go_restore"
"${kube[@]}" -n umami get objectstore/umami-db -o json >"$work/umami-store.json"
jq -n --slurpfile cluster "$work/umami-database.json" --slurpfile store "$work/umami-store.json" \
  '{cluster:$cluster[0],store:$store[0]}' >"$work/umami-observation.json"
sidecar=$("${kube[@]}" -n cnpg-system get deployment plugin-barman-cloud -o json |
  jq -er '[.spec.template.spec.containers[].env[]? | select(.name == "SIDECAR_IMAGE") | .value] | select(length==1) | .[0]')
catalogue umami-db
source_backup=$(jq -n --slurpfile catalogue "$work/umami-catalogue.json" '[{server:"umami-db",catalogue:$catalogue[0]}]' |
  "$work/restore" source "$cutoff" | jq -er '.backup')
[[ "$source_backup" == "$(jq -er '.backupId' "$custody/umami-backup.json")" ]]

recovered="umami-recovered-$run_id"
"$work/restore" cluster "$cutoff" "$run_id" umami-db "$source_backup" <"$work/umami-observation.json" |
  "${kube[@]}" create -f - >/dev/null
"${kube[@]}" -n umami wait --for=condition=Ready "cluster/$recovered" --timeout=15m
recovered_uid=$("${kube[@]}" -n umami get "cluster/$recovered" -o jsonpath='{.metadata.uid}')
source_primary=$(primary "$recovered" "$recovered_uid")
target_primary=$(primary umami-db "$database_uid")
psql_at "$target_primary" postgres -c 'CREATE DATABASE umami_stage_recovery OWNER umami TEMPLATE template0;'
"${kube[@]}" -n umami exec "$source_primary" -c postgres -- pg_dump -w -U postgres -Fc --no-tablespaces umami |
  "${kube[@]}" -n umami exec -i "$target_primary" -c postgres -- \
    pg_restore -w -U postgres --single-transaction --exit-on-error -d umami_stage_recovery

[[ "$target_primary" == "$(primary umami-db "$database_uid")" ]]
original_oid=$(psql_at "$target_primary" postgres -c "SELECT oid FROM pg_database WHERE datname='umami'")
recovered_oid=$(psql_at "$target_primary" postgres -c "SELECT oid FROM pg_database WHERE datname='umami_stage_recovery'")
[[ $original_oid =~ ^[0-9]+$ && $recovered_oid =~ ^[0-9]+$ && $original_oid != "$recovered_oid" ]]
psql_at "$target_primary" umami -v original_oid="$original_oid" <"$go_restore/fence-cold-database.sql" >/dev/null
psql_at "$target_primary" postgres -v original_oid="$original_oid" -v recovered_oid="$recovered_oid" \
  -v recovered_name=umami_stage_recovery -v retained_name=umami_stage_original <"$go_restore/swap-databases.sql" >/dev/null

install_umami
authenticate_fixture
[[ "$(team_receipts)" == "$(<"$custody/umami-teams.json")" ]]
writer="umami-db-dr-$run_id"
psql_at "$target_primary" postgres -c 'SELECT pg_switch_wal()' >/dev/null
proof=$(backup stage-umami-new-wal "$database_uid")
proof_id=$(jq -er '.backupId' <<<"$proof")
wal=$(jq -er '.endWal' <<<"$proof")
catalogue "$writer"
jq -e --arg backup "$proof_id" 'any(.backups_list[]; .backup_id == $backup and .status == "DONE")' \
  "$work/umami-catalogue.json" >/dev/null
"$work/restore" wal "$cutoff" "$run_id" "$writer" "$wal" <"$work/umami-observation.json" \
  3< <("${kube[@]}" -n umami get secret umami-db-backup-r2 -o json)

jq -n --arg source "$source_backup" --arg writer "$writer" --arg wal "$wal" \
  '{sourceBackup:$source, newArchive:$writer, wal:$wal, bothTeamsRecovered:true, newArchiveVerified:true}' \
  >"$work/umami-recovery.json"
echo 'Umami returned both Stage fixture teams and wrote WAL to its new archive.'
