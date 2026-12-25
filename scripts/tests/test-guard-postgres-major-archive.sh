#!/usr/bin/env bash
# Regressions for scripts/guard-postgres-major-archive.sh.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
guard="$root/scripts/guard-postgres-major-archive.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
failures=0

# expect <exit code> <description> <yq edit of the archiving PostgreSQL 18 Cluster> [<text the guard must print>]
expect() {
  local want="$1" what="$2" edit="$3" text="${4:-refused 0}" got=0
  yq e "$edit" "$work/base.yaml" >"$work/case.yaml"
  bash "$guard" "$work/case.yaml" >"$work/output" 2>&1 || got=$?
  if [[ "$got" == "$want" ]] && grep -qF -- "$text" "$work/output"; then
    printf 'ok: %s\n' "$what"
  else
    printf 'FAIL: %s: exit %s, want %s with "%s"\n' "$what" "$got" "$want" "$text" >&2
    cat "$work/output" >&2
    failures=$((failures + 1))
  fi
}

cat >"$work/base.yaml" <<'YAML'
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: demo-db
spec:
  imageName: ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie
  storage:
    size: 1Gi
  plugins:
    - name: barman-cloud.cloudnative-pg.io
      isWALArchiver: true
      parameters:
        barmanObjectName: demo-db
YAML

server='.spec.plugins[0].parameters.serverName'
to19='.spec.imageName = "ghcr.io/cloudnative-pg/postgresql:19.0-system-trixie"'
digest="@sha256:$(printf '1%.0s' {1..64})"

expect 0 'PostgreSQL 18 keeps its archive' '.'
expect 1 'an image-only upgrade' "$to19" 'demo-db runs PostgreSQL 19 but archives to'
expect 1 'an image-only upgrade pinned by digest' ".spec.imageName = \"ghcr.io/cloudnative-pg/postgresql:19.0-system-trixie$digest\"" 'demo-db runs PostgreSQL 19 but archives to'
expect 1 'an upgrade that names the old archive explicitly' "$to19 | $server = \"demo-db\"" 'demo-db runs PostgreSQL 19 but archives to'
expect 0 'an upgrade with its own archive' "$to19 | $server = \"demo-db-pg19\""
expect 0 'an upgrade with its own archive, pinned by digest' ".spec.imageName = \"ghcr.io/cloudnative-pg/postgresql:19.0-system-trixie$digest\" | $server = \"demo-db-pg19\""
expect 1 'an unchanged Flux default' "$to19 | $server = \"\${demo_server:=demo-db}\"" 'demo-db runs PostgreSQL 19 but archives to'
expect 0 'a changed Flux default' "$to19 | $server = \"\${demo_server:=demo-db-pg19}\""
expect 1 'a Flux variable without a default' "$to19 | $server = \"\${demo_server}\"" 'demo-db runs PostgreSQL 19 but archives to'
expect 1 'a rollback of the image alone' "$server = \"demo-db-pg19\"" 'demo-db runs PostgreSQL 18 but archives to'
expect 1 'the next major on the previous archive' ".spec.imageName = \"ghcr.io/cloudnative-pg/postgresql:20.0-system-trixie\" | $server = \"demo-db-pg19\"" 'demo-db runs PostgreSQL 20 but archives to'
expect 1 'an archiving Cluster on the operator default image' 'del(.spec.imageName)' 'demo-db archives WAL but declares no PostgreSQL major'
expect 1 'an image catalog upgrade' 'del(.spec.imageName) | .spec.imageCatalogRef.major = 19' 'demo-db runs PostgreSQL 19 but archives to'
expect 0 'an upgrade without WAL archiving' "$to19 | del(.spec.plugins)"
expect 2 'a file without a Cluster' '.kind = "Backup"' 'No CloudNativePG Cluster found'
expect 2 'a file without CloudNativePG' '.apiVersion = "v1"' 'No CloudNativePG manifest found'

# An image the guard cannot judge together with its archive is refused.
expect 1 'an upgrade in a strategic-merge patch' "$to19 | del(.spec.plugins, .spec.storage)" 'sets the PostgreSQL image of demo-db in a patch'
expect 1 'an upgrade in a patch that also sets the instances' "$to19 | del(.spec.plugins, .spec.storage) | .spec.instances = 3" 'sets the PostgreSQL image of demo-db in a patch'
expect 1 'an upgrade in a patch that also sets the storage class' "$to19 | del(.spec.plugins) | .spec.storage = {\"storageClass\": \"x\"}" 'sets the PostgreSQL image of demo-db in a patch'
expect 1 'an archiver switched by a Flux variable' "$to19 | .spec.plugins[0].isWALArchiver = \"\${on:=true}\"" 'demo-db runs PostgreSQL 19 but archives to'
expect 1 'an upgrade in an inline JSON patch' "$to19 | {\"kind\": \"Kustomization\", \"spec\": {\"patches\": [{\"patch\": (. | to_json)}]}}" 'sets a PostgreSQL image in an inline patch'
expect 0 'a patch that leaves the image alone' 'del(.spec.plugins, .spec.storage, .spec.imageName) | .spec.priorityClassName = "x"'
expect 1 'a quoted API version' "$to19 | .apiVersion style=\"double\"" 'demo-db runs PostgreSQL 19 but archives to'
expect 1 'a later API version' "$to19 | .apiVersion = \"postgresql.cnpg.io/v2\"" 'demo-db runs PostgreSQL 19 but archives to'
expect 1 'a Cluster inside a List' "$to19 | {\"apiVersion\": \"v1\", \"kind\": \"List\", \"items\": [.]}" 'demo-db runs PostgreSQL 19 but archives to'
expect 1 'the in-tree archiver' "$to19 | del(.spec.plugins) | .spec.backup.barmanObjectStore.destinationPath = \"s3://x\"" 'demo-db runs PostgreSQL 19 but archives to'
# shellcheck disable=SC2016 # A Flux variable, not a shell one.
expect 1 'a catalog major that is not a number' 'del(.spec.imageName) | .spec.imageCatalogRef.major = "${pg_major:=19}"' 'declares no PostgreSQL major'
expect 1 'an upgrade in an inline Flux patch' "$to19 | {\"kind\": \"Kustomization\", \"spec\": {\"patches\": [{\"patch\": (. | to_yaml)}]}}" 'sets a PostgreSQL image in an inline patch'
cat >"$work/json-patch.yaml" <<'YAML'
patches:
  - target: {kind: Cluster, name: demo-db}
    patch: |
      - op: replace
        path: /spec/imageName
        value: ghcr.io/cloudnative-pg/postgresql:19.0-system-trixie
YAML

# A refusal in one file is not hidden by a file that passes.
yq e "$to19" "$work/base.yaml" >"$work/second.yaml"
for refused in second json-patch; do
  got=0
  bash "$guard" "$work/base.yaml" "$work/$refused.yaml" >"$work/output" 2>&1 || got=$?
  if [[ "$got" == 1 ]] && grep -qF 'refused 1' "$work/output"; then
    printf 'ok: %s is refused after a passing file\n' "$refused"
  else
    printf 'FAIL: %s after a passing file: exit %s\n' "$refused" "$got" >&2
    failures=$((failures + 1))
  fi
done
got=0
bash "$guard" "$work/base.yaml" "$work/missing.yaml" >/dev/null 2>&1 || got=$?
[[ "$got" == 2 ]] || {
  printf 'FAIL: a missing path: exit %s, want 2\n' "$got" >&2
  failures=$((failures + 1))
}

# The rehearsal judges its own candidates with the same guard, and must stay
# renderable from the production manifests it copies.
bash "$root/scripts/rehearse-postgres-major-upgrade.sh" render "$work/rehearsal"
for candidate in old:0 image-only:1 new:0; do
  got=0
  bash "$guard" "$work/rehearsal/cluster-${candidate%:*}.yaml" >/dev/null 2>&1 || got=$?
  if [[ "$got" == "${candidate#*:}" ]]; then
    printf "ok: the rehearsal %s Cluster\n" "${candidate%:*}"
  else
    printf "FAIL: the rehearsal %s Cluster: exit %s\n" "${candidate%:*}" "$got" >&2
    failures=$((failures + 1))
  fi
done

[[ "$failures" == 0 ]] || exit 1
printf 'PASS: PostgreSQL major upgrades need their own archive\n'
