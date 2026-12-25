#!/usr/bin/env bash
# Regressions for scripts/guard-postgres-major-archive.sh.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
guard="$root/scripts/guard-postgres-major-archive.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
failures=0

# expect <exit code> <description> <yq edit of the archiving PostgreSQL 18 Cluster>
expect() {
  local want="$1" what="$2" edit="$3" got=0
  yq e "$edit" "$work/base.yaml" >"$work/case.yaml"
  bash "$guard" "$work/case.yaml" >"$work/output" 2>&1 || got=$?
  if [[ "$got" == "$want" ]]; then
    printf 'ok: %s\n' "$what"
  else
    printf 'FAIL: %s: exit %s, want %s\n' "$what" "$got" "$want" >&2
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
expect 1 'an image-only upgrade' "$to19"
expect 1 'an image-only upgrade pinned by digest' ".spec.imageName = \"ghcr.io/cloudnative-pg/postgresql:19.0-system-trixie$digest\""
expect 1 'an upgrade that names the old archive explicitly' "$to19 | $server = \"demo-db\""
expect 0 'an upgrade with its own archive' "$to19 | $server = \"demo-db-pg19\""
expect 0 'an upgrade with its own archive, pinned by digest' ".spec.imageName = \"ghcr.io/cloudnative-pg/postgresql:19.0-system-trixie$digest\" | $server = \"demo-db-pg19\""
expect 1 'an unchanged Flux default' "$to19 | $server = \"\${demo_server:=demo-db}\""
expect 0 'a changed Flux default' "$to19 | $server = \"\${demo_server:=demo-db-pg19}\""
expect 1 'a Flux variable without a default' "$to19 | $server = \"\${demo_server}\""
expect 1 'a rollback of the image alone' "$server = \"demo-db-pg19\""
expect 1 'the next major on the previous archive' ".spec.imageName = \"ghcr.io/cloudnative-pg/postgresql:20.0-system-trixie\" | $server = \"demo-db-pg19\""
expect 1 'an archiving Cluster on the operator default image' 'del(.spec.imageName)'
expect 1 'an image catalog upgrade' 'del(.spec.imageName) | .spec.imageCatalogRef.major = 19'
expect 0 'an upgrade without WAL archiving' "$to19 | del(.spec.plugins)"
expect 2 'a file without a Cluster' '.kind = "Backup"'
expect 2 'a file without CloudNativePG' '.apiVersion = "v1"'

# An archiving Cluster hidden behind a passing one is still refused.
yq e "$to19" "$work/base.yaml" >"$work/second.yaml"
if bash "$guard" "$work/base.yaml" "$work/second.yaml" >/dev/null 2>&1; then
  printf 'FAIL: a refused Cluster after a passing one was accepted\n' >&2
  failures=$((failures + 1))
fi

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
