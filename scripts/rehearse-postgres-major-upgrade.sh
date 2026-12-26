#!/usr/bin/env bash
# Rehearses a PostgreSQL major upgrade of a Barman-backed CloudNativePG database
# on a disposable kind cluster (platform#6525). It never contacts production.
#
# The database copies coroot-db: same instances, parameters, synchronous
# replication, monitoring role and Barman plugin. The operator, plugin, sidecar,
# cert-manager and S3 store are the versions this repository pins. The upgrade
# goes from the oldest PostgreSQL major its Clusters pin to the newest one, so a
# pull request that moves a pin rehearses that image. While every Cluster is on
# one major, `next_image` or `previous_image` below supplies the other side.
#
# Order: back up and restore the old major, refuse the image-only change,
# upgrade with a separate archive, back up and restore the new major, and
# restore the old archive again. A probe writes and reads once per second as
# the application role throughout, which gives the interruption.
#
# Usage: KUBE_CONTEXT=kind-<name> rehearse-postgres-major-upgrade.sh
#        rehearse-postgres-major-upgrade.sh render <directory>
#        (`render` writes the manifests and contacts no cluster)
# Optional: REPORT_FILE, a file that receives the Markdown report.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/tests/lib/helm-pull.shlib
source "$root/scripts/tests/lib/helm-pull.shlib"

# The target while no Cluster pins a newer major. The digest is the tag's index
# digest at ghcr.io, and the one #6523 pins for the Umami jobs.
readonly next_image='ghcr.io/cloudnative-pg/postgresql:19.0-system-trixie@sha256:9bcb0686d78d4e9cd31e704c30356364d705233284e88c30f219460edf2257bf'
# The source once every Cluster has left it.
readonly previous_image='ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie@sha256:c3c5892ccc22ed7767e3ba27dedfe6befe460d4b2a8aaa4b0371c1041b2dc701'
# The WAL segment open at the upgrade may never reach the archive.
readonly max_lost_writes=60
readonly namespace=postgres-rehearsal database=coroot-db plugin=barman-cloud.cloudnative-pg.io
readonly controllers="$root/k8s/bases/infrastructure/controllers"
readonly source_database="$root/k8s/providers/hetzner/infrastructure/coroot"
readonly store="$root/k8s/providers/docker/infrastructure/controllers/minio"
export namespace plugin

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

step() {
  printf '\n[%4ss] %s\n' "$SECONDS" "$*"
}

k() {
  kubectl --context "$KUBE_CONTEXT" "$@"
}

# poll <seconds> <what> <command...>: retry until the command succeeds.
poll() {
  local deadline=$((SECONDS + $1)) what="$2"
  shift 2
  until "$@" >/dev/null 2>&1; do
    [[ "$SECONDS" -lt "$deadline" ]] || fail "timed out waiting for $what"
    sleep 2
  done
}

major_of() {
  [[ "$1" =~ ^[^@]+:([0-9]+)\. ]] || fail "no PostgreSQL major in image $1"
  printf '%s\n' "${BASH_REMATCH[1]}"
}

# with_digest <image>: adds the digest the repository records for the tag, if any.
with_digest() {
  local pinned
  pinned="$(grep -rhoE --include='*.yaml' "${1//./\\.}@sha256:[a-f0-9]{64}" "$root/k8s" | sort -u)" || true
  [[ "$(grep -c . <<<"$pinned")" -le 1 ]] || fail "the repository pins several digests for $1"
  printf '%s\n' "${pinned:-$1}"
}

# Images: the oldest and newest PostgreSQL the platform's Clusters pin.
read_images() {
  local pins
  pins="$(grep -rhoE --include='*.yaml' '^  imageName: ghcr\.io/cloudnative-pg/postgresql:[0-9]+\.[^[:space:]@]+' "$root/k8s" |
    sed 's/^  imageName: //' | sort -uV)"
  [[ -n "$pins" ]] || fail 'no PostgreSQL image pin was found'
  old_image="$(head -n 1 <<<"$pins")"
  new_image="$(tail -n 1 <<<"$pins")"
  old_major="$(major_of "$old_image")"
  new_major="$(major_of "$new_image")"
  old_image="$(with_digest "$old_image")"
  new_image="$(with_digest "$new_image")"
  if [[ "$old_major" == "$new_major" && "$(major_of "$next_image")" -gt "$old_major" ]]; then
    new_image="$next_image"
    new_major="$(major_of "$new_image")"
  elif [[ "$old_major" == "$new_major" ]]; then
    old_image="$previous_image"
    old_major="$(major_of "$old_image")"
  fi
  [[ "$new_major" -gt "$old_major" ]] || fail "nothing to rehearse: $old_image to $new_image"
  # PostgreSQL 18 archives have no suffix; the guard requires one from 19.
  old_archive="$database"
  [[ "$old_major" -lt 19 ]] || old_archive="$database-pg$old_major"
  new_archive="$database-pg$new_major"
  export old_image new_image old_archive new_archive
}

# Manifests: production's files with only the disposable cluster's differences.
render() {
  mkdir -p "$work"
  # The local storage class, no priority class, and the old major's archive.
  yq e '.metadata.namespace = strenv(namespace) | del(.metadata.annotations) |
    .spec.imageName = strenv(old_image) |
    del(.spec.priorityClassName, .spec.env, .spec.storage.storageClass) |
    .spec.plugins[0].parameters.serverName = strenv(old_archive)' \
    "$source_database/cluster.yaml" >"$work/cluster-old.yaml"
  yq e '.spec.imageName = strenv(new_image)' "$work/cluster-old.yaml" >"$work/cluster-image-only.yaml"
  yq e '.spec.plugins[0].parameters.serverName = strenv(new_archive)' \
    "$work/cluster-image-only.yaml" >"$work/cluster-new.yaml"
  # shellcheck disable=SC2016 # Flux variables, not shell ones.
  yq e '.metadata.namespace = strenv(namespace) |
    .spec.configuration.destinationPath |= sub("\$\{r2_bucket\}", "platform-backups") |
    .spec.configuration.endpointURL = "http://minio.minio.svc.cluster.local:9000"' \
    "$source_database/object-store.yaml" >"$work/object-store.yaml"
  render_restore restore-old-before "$old_archive" "$old_image"
  render_restore restore-old-after "$old_archive" "$old_image"
  render_restore restore-new "$new_archive" "$new_image"
  render_backup backup-old
  render_backup backup-new
  render_probe
  # The pinned client from the bucket Job lists what each archive holds.
  yq e '.metadata.name = "list-archives" | .spec.template.spec.containers[0].command[2] =
    "mc alias import local /etc/minio-credentials/credentials.json >/dev/null && mc ls --recursive local/platform-backups"' \
    "$store/job.yaml" >"$work/list-archives.yaml"
}

# render_restore <name> <archive> <image>: one instance that recovers to the end
# of the archive and archives nothing itself.
render_restore() {
  restore="$1" archive="$2" image="$3" yq e '.metadata.name = strenv(restore) |
    .spec.imageName = strenv(image) | .spec.instances = 1 | .spec.enablePDB = false |
    del(.spec.plugins, .spec.managed, .spec.inheritedMetadata, .spec.postgresql.synchronous) |
    .spec.bootstrap = {"recovery": {"source": "archive", "database": "coroot", "owner": "coroot"}} |
    .spec.externalClusters = [{"name": "archive", "plugin": {"name": strenv(plugin),
      "parameters": {"barmanObjectName": "coroot-db", "serverName": strenv(archive)}}}]' \
    "$work/cluster-old.yaml" >"$work/$1.yaml"
}

render_backup() {
  cat >"$work/$1.yaml" <<YAML
apiVersion: postgresql.cnpg.io/v1
kind: Backup
metadata:
  name: $1
  namespace: $namespace
spec:
  method: plugin
  pluginConfiguration:
    name: $plugin
  cluster:
    name: $database
YAML
}

# The probe connects through the read-write Service as the application role.
render_probe() {
  cat >"$work/probe.yaml" <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: probe
  namespace: $namespace
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  terminationGracePeriodSeconds: 1
  securityContext:
    runAsNonRoot: true
    runAsUser: 26
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: probe
      image: $old_image
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: ["ALL"]
      env:
        - {name: PGHOST, value: $database-rw}
        - {name: PGDATABASE, value: coroot}
        - {name: PGUSER, value: coroot}
        - {name: PGSSLMODE, value: require}
        - {name: PGCONNECT_TIMEOUT, value: "2"}
        - name: PGPASSWORD
          valueFrom:
            secretKeyRef: {name: $database-app, key: password}
      command: ["/bin/bash", "-c"]
      args:
        - |
          until psql -Xqc 'CREATE TABLE IF NOT EXISTS probe (at timestamptz NOT NULL DEFAULT clock_timestamp())'; do sleep 1; done
          while :; do
            if timeout 5 psql -Xq -o /dev/null -c 'INSERT INTO probe DEFAULT VALUES' -c 'SELECT max(at) FROM probe' 2>/dev/null; then result=ok; else result=failed; fi
            printf '%(%s)T %s\n' -1 "\$result"
            sleep 1
          done
YAML
}

# install <release> <namespace> <HelmRelease> <HelmRepository> [helm arguments]:
# the chart, version and values the repository deploys. Flux variables take their
# declared defaults.
install() {
  local release="$1" target="$2" helm_release="$3" repository="$4" chart version
  shift 4
  chart="$(yq e '.spec.chart.spec.chart' "$helm_release")"
  version="$(yq e '.spec.chart.spec.version' "$helm_release")"
  yq e '.spec.values // {}' "$helm_release" | sed -E 's/\$\{[A-Za-z0-9_]+:=([^}]*)\}/\1/g' >"$work/$release-values.yaml"
  mkdir -p "$work/charts-$release"
  helm_pull "$chart" --repo "$(yq e '.spec.url' "$repository")" --version "$version" --destination "$work/charts-$release"
  helm upgrade --install "$release" "$work/charts-$release/"*.tgz --kube-context "$KUBE_CONTEXT" \
    --namespace "$target" --create-namespace "$@" --wait --timeout 4m >/dev/null
  printf 'installed %s %s\n' "$chart" "$version"
}

install_platform() {
  local access secret sidecar used
  used="$(k get namespace cert-manager cnpg-system minio "$namespace" --ignore-not-found -o name)"
  [[ -z "$used" ]] ||
    fail "$KUBE_CONTEXT is already in use; the rehearsal needs a new kind cluster"
  install cert-manager cert-manager "$controllers/cert-manager/helm-release.yaml" \
    "$controllers/cert-manager/helm-repository.yaml" --set crds.enabled=true
  install cloudnative-pg cnpg-system "$controllers/cloudnative-pg/helm-release.yaml" \
    "$controllers/cloudnative-pg/helm-repository.yaml" --values "$work/cloudnative-pg-values.yaml"
  install plugin-barman-cloud cnpg-system "$controllers/plugin-barman-cloud/helm-release.yaml" \
    "$controllers/cloudnative-pg/helm-repository.yaml" --values "$work/plugin-barman-cloud-values.yaml"
  # The sidecar digest production's post-renderer sets on the plugin.
  sidecar="$(grep -oE 'ghcr\.io/cloudnative-pg/plugin-barman-cloud-sidecar:[^[:space:]@]+@sha256:[a-f0-9]{64}' \
    "$controllers/plugin-barman-cloud/helm-release.yaml")"
  k -n cnpg-system set env deployment/plugin-barman-cloud "SIDECAR_IMAGE=$sidecar" >/dev/null
  k -n cnpg-system rollout status deployment/plugin-barman-cloud --timeout=2m >/dev/null

  # Credentials exist only for this cluster's lifetime.
  access="$(openssl rand -hex 16)"
  secret="$(openssl rand -hex 32)"
  k apply -f "$store/namespace.yaml" >/dev/null
  k create namespace "$namespace" >/dev/null
  k -n minio create secret generic minio-root-credentials --from-literal=rootUser="$access" \
    --from-literal=rootPassword="$secret" --from-literal=credentials.json="$(printf \
      '{"url":"http://minio.minio.svc.cluster.local:9000","accessKey":"%s","secretKey":"%s","api":"s3v4","path":"auto"}' \
      "$access" "$secret")" >/dev/null
  k -n "$namespace" create secret generic coroot-db-backup-r2 --from-literal=ACCESS_KEY_ID="$access" \
    --from-literal=SECRET_ACCESS_KEY="$secret" --from-literal=REGION=auto >/dev/null
  k -n "$namespace" create secret generic coroot-db-coroot-monitor --type=kubernetes.io/basic-auth \
    --from-literal=username=coroot_monitor --from-literal=password="$(openssl rand -hex 32)" >/dev/null
  k apply -f "$store/service.yaml" -f "$store/deployment.yaml" -f "$store/job.yaml" >/dev/null
  k -n minio wait --for=condition=complete job/minio-create-bucket --timeout=3m >/dev/null
  # The plugin's webhook can answer a moment after its Deployment is ready.
  poll 90 'the ObjectStore to be accepted' k apply -f "$work/object-store.yaml"
  poll 90 'the Cluster webhook' k apply --dry-run=server -f "$work/cluster-old.yaml"
}

# serving <cluster> <instances> <major>
serving() {
  k -n "$namespace" get cluster.postgresql.cnpg.io "$1" -o json | jq -e --argjson count "$2" --argjson major "$3" '
    .status.phase == "Cluster in healthy state" and .status.readyInstances == $count and
    .status.pgDataImageInfo.majorVersion == $major'
}

# sql <cluster> <statement>: runs on the current primary as the superuser.
sql() {
  local primary
  primary="$(k -n "$namespace" get cluster.postgresql.cnpg.io "$1" -o jsonpath='{.status.currentPrimary}')"
  k -n "$namespace" exec "$primary" -c postgres -- psql -XAtq -v ON_ERROR_STOP=1 -d coroot -c "$2"
}

archived() {
  [[ "$(sql "$database" "SELECT last_archived_wal >= '$1' FROM pg_stat_archiver")" == t ]]
}

# archive_wal: closes the current WAL segment and waits until it is archived.
archive_wal() {
  local segment
  segment="$(sql "$database" 'SELECT pg_walfile_name(pg_switch_wal())')"
  poll 120 "WAL segment $segment to be archived" archived "$segment"
}

backup_phase() {
  k -n "$namespace" get backup.postgresql.cnpg.io "$1" -o jsonpath='{.status.phase}'
}

# take_backup <name>
take_backup() {
  local deadline=$((SECONDS + 240)) phase=''
  k apply -f "$work/$1.yaml" >/dev/null
  until [[ "$phase" == completed ]]; do
    [[ "$phase" != failed && "$SECONDS" -lt "$deadline" ]] || fail "base backup $1 did not complete (phase: ${phase:-none})"
    sleep 2
    phase="$(backup_phase "$1")" || phase=''
  done
}

# known <cluster>: count and checksum of the rows written before the upgrade.
known() {
  sql "$1" "SELECT count(*) || ' ' || encode(digest(string_agg(id || note, ',' ORDER BY id), 'sha256'), 'hex')
    FROM known WHERE era = 'before'"
}

new_rows() {
  sql "$1" "SELECT count(*) FROM known WHERE era = 'after'"
}

# expect_restore <cluster> <major> <rows written after the upgrade>
expect_restore() {
  poll 300 "the restore $1" serving "$1" 1 "$2"
  [[ "$(known "$1")" == "$known_rows" ]] || fail "$1 lost or changed rows written before the upgrade"
  [[ "$(new_rows "$1")" == "$3" ]] || fail "$1 does not hold exactly $3 rows written after the upgrade"
}

probe_log() {
  k -n "$namespace" logs probe
}

# probe_ok_after <epoch>: the probe wrote a row after the given time.
probe_ok_after() {
  probe_log | awk -v from="$1" '$2 == "ok" && $1 > from { found = 1 } END { exit !found }'
}

diagnose() {
  local result=$?
  trap - EXIT
  if [[ "$result" != 0 ]]; then
    printf '\n--- diagnostics ---\n' >&2
    {
      k -n "$namespace" get cluster.postgresql.cnpg.io,backup.postgresql.cnpg.io,pods,jobs,pvc -o wide
      k -n "$namespace" get cluster.postgresql.cnpg.io -o json |
        jq '.items[] | {name: .metadata.name, phase: .status.phase, reason: .status.phaseReason, conditions: .status.conditions}'
      k -n "$namespace" get events --sort-by=.lastTimestamp | tail -n 40
      k -n "$namespace" logs -l cnpg.io/jobRole --all-containers --prefix --tail=80
      k -n "$namespace" logs -l "cnpg.io/cluster=$database" --all-containers --prefix --tail=40
      k -n cnpg-system logs deployment/cloudnative-pg --tail=60
      k -n cnpg-system logs deployment/plugin-barman-cloud --tail=40
      k -n minio logs deployment/minio --tail=40
    } >&2 || true
  fi
  rm -rf "$work"
  exit "$result"
}

rehearse() {
  local started upgrade_started writable_at redundant_at gap gap_start restore_started
  local before_restore after_restore new_backup_ready image lost_writes probe_before probe_restored extension image_only=0

  step "Installing the operator, the Barman plugin and the S3 store"
  install_platform

  step "Starting $database on $old_image"
  started=$SECONDS
  k apply -f "$work/cluster-old.yaml" >/dev/null
  poll 420 "$database on PostgreSQL $old_major" serving "$database" 3 "$old_major"
  printf 'three instances ready after %ss\n' "$((SECONDS - started))"
  sql "$database" "CREATE EXTENSION pgcrypto;
    CREATE TABLE known (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, era text NOT NULL, note text NOT NULL);
    INSERT INTO known (era, note) SELECT 'before', 'row ' || n FROM generate_series(1, 20000) AS n;"
  known_rows="$(known "$database")"
  [[ "$known_rows" == '20000 '* ]] || fail "unexpected known rows: $known_rows"
  k apply -f "$work/probe.yaml" >/dev/null
  poll 120 'the first probe write' probe_ok_after 0

  step "Backing up PostgreSQL $old_major to archive $old_archive"
  take_backup backup-old
  # Written after the base backup, so only WAL replay can restore them.
  sql "$database" "INSERT INTO known (era, note) SELECT 'before', 'row ' || n FROM generate_series(20001, 20500) AS n"
  known_rows="$(known "$database")"
  [[ "$known_rows" == '20500 '* ]] || fail "unexpected known rows: $known_rows"
  archive_wal

  step "Restoring PostgreSQL $old_major from its archive before the upgrade"
  restore_started=$SECONDS
  k apply -f "$work/restore-old-before.yaml" >/dev/null
  expect_restore restore-old-before "$old_major" 0
  before_restore=$((SECONDS - restore_started))
  k -n "$namespace" delete -f "$work/restore-old-before.yaml" >/dev/null

  step 'Checking both upgrade candidates before rollout'
  bash "$root/scripts/guard-postgres-major-archive.sh" "$work/cluster-image-only.yaml" || image_only=$?
  [[ "$image_only" == 1 ]] || fail "the image-only candidate was not refused (exit $image_only)"
  bash "$root/scripts/guard-postgres-major-archive.sh" "$work/cluster-new.yaml"

  step "Upgrading to $new_image with archive $new_archive"
  archive_wal
  upgrade_started="$(date +%s)"
  k apply -f "$work/cluster-new.yaml" >/dev/null
  poll 480 "$database on PostgreSQL $new_major" serving "$database" 3 "$new_major"
  redundant_at="$(date +%s)"
  poll 60 'the probe to write again' probe_ok_after "$redundant_at"
  # The longest time between two successful writes is the interruption.
  gap="$(probe_log | awk '$2 == "ok" { if (last && $1 - last > longest) { longest = $1 - last; start = last; end = $1 } last = $1 }
    END { print longest, start, end }')"
  read -r gap gap_start writable_at <<<"$gap"
  [[ "$gap_start" -ge $((upgrade_started - 5)) && "$gap" -gt 5 ]] || fail 'the probe did not record the upgrade interruption'

  [[ "$(sql "$database" 'SHOW server_version_num')" == "$new_major"* ]] || fail "the server is not PostgreSQL $new_major"
  [[ "$(known "$database")" == "$known_rows" ]] || fail 'the upgrade lost or changed rows'
  sql "$database" "INSERT INTO known (era, note) SELECT 'after', 'row ' || n FROM generate_series(1, 500) AS n"
  extension="$(sql "$database" "SELECT string_agg(name || ' ' || installed_version || ' of ' || default_version, ', ' ORDER BY name)
    FROM pg_available_extensions WHERE installed_version IS NOT NULL")"

  step "Backing up PostgreSQL $new_major to archive $new_archive"
  take_backup backup-new
  # Written after the base backup, so only WAL replay can restore them.
  sql "$database" "INSERT INTO known (era, note) SELECT 'after', 'row ' || n FROM generate_series(501, 1000) AS n"
  archive_wal
  new_backup_ready="$(date +%s)"

  step 'Restoring each archive with its own major'
  restore_started=$SECONDS
  k apply -f "$work/restore-new.yaml" -f "$work/restore-old-after.yaml" >/dev/null
  expect_restore restore-new "$new_major" 1000
  after_restore=$((SECONDS - restore_started))
  expect_restore restore-old-after "$old_major" 0
  # Writes acknowledged on the old major that its archive does not hold.
  probe_before="$(sql "$database" "SELECT count(*) FROM probe WHERE at < to_timestamp($gap_start + 1)")"
  probe_restored="$(sql restore-old-after 'SELECT count(*) FROM probe')"
  lost_writes=$((probe_before - probe_restored))
  [[ "$probe_restored" -gt 0 && "$lost_writes" -ge -1 && "$lost_writes" -le "$max_lost_writes" ]] ||
    fail "the $old_major archive holds $probe_restored of $probe_before probe writes"

  step 'Listing both archives'
  k apply -f "$work/list-archives.yaml" >/dev/null
  k -n minio wait --for=condition=complete job/list-archives --timeout=2m >/dev/null
  k -n minio logs job/list-archives

  image="$(k -n "$namespace" get pods -l "cnpg.io/cluster=$database" -o json |
    jq -r '[.items[].status.containerStatuses[]? | select(.name == "postgres") | .imageID] | unique | join(", ")')"
  cat >"$work/report.md" <<REPORT
### PostgreSQL $old_major to $new_major upgrade rehearsal: passed

| Measure | Result |
| --- | --- |
| From | \`$old_image\` |
| To | \`$new_image\` |
| Running image | \`$image\` |
| Longest write interruption | $gap s (includes pulling the new image) |
| All three instances back | $((redundant_at - upgrade_started)) s after the change |
| New base backup and WAL archived | $((new_backup_ready - writable_at)) s after writes resumed |
| Restore from the $old_major archive before the upgrade | $before_restore s |
| Restore from the $new_major archive | $after_restore s |
| Restore from the $old_major archive after the upgrade | passed |
| Last writes on $old_major missing from its archive | $lost_writes (one write per second) |
| Image-only change | refused before rollout |
| Extensions (installed of available) | $extension |
REPORT
  printf '\n'
  cat "$work/report.md"
  [[ -z "${REPORT_FILE:-}" ]] || cat "$work/report.md" >>"$REPORT_FILE"
}

read_images
if [[ "${1:-}" == render && $# == 2 ]]; then
  work="$2"
  render
  exit 0
fi
[[ $# == 0 ]] || fail 'usage: rehearse-postgres-major-upgrade.sh [render <directory>]'
[[ "${KUBE_CONTEXT:-}" == kind-?* ]] || fail 'KUBE_CONTEXT must name a disposable kind cluster (kind-<name>)'
work="$(mktemp -d)"
trap diagnose EXIT
render
rehearse
