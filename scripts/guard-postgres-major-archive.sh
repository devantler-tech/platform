#!/usr/bin/env bash
# Refuses a PostgreSQL major upgrade that would keep writing to the old major's
# backup archive.
#
# CloudNativePG upgrades a major in place with pg_upgrade, which starts a new
# database system on timeline 1. The Barman Cloud plugin does not separate the
# archives by itself, and neither it nor the operator refuses an image-only
# change, so the new major's WAL would land among the old major's backups. The
# upgrade must change `serverName` together with the image:
# https://cloudnative-pg.io/docs/1.31/postgres_upgrades/#backup-and-wal-archive-considerations
#
# So every CloudNativePG Cluster that archives WAL through the plugin and runs
# PostgreSQL 19 or later must name an archive that ends in `-pg<major>`. An
# archive with such a suffix must also match its image, which refuses a rollback
# that reverts only one of the two. Archives of PostgreSQL 18 predate the rule
# and keep their names.
#
# Usage: guard-postgres-major-archive.sh [<file or directory> ...]   (default: k8s/)
# Exit: 0 every Cluster passes; 1 a Cluster is refused; 2 nothing could be judged.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly first_major_with_suffix=19
[[ $# -gt 0 ]] || set -- "$root/k8s"

files="$(grep -rlE --include='*.yaml' --include='*.yml' '^apiVersion: postgresql\.cnpg\.io/' "$@")" || {
  printf 'No CloudNativePG manifest found in: %s\n' "$*" >&2
  exit 2
}

checked=0
refused=0
while IFS= read -r file; do
  # One line per Cluster: name|image|catalog major|archiver plugins|serverName.
  rows="$(yq -N e 'select(.apiVersion == "postgresql.cnpg.io/v1" and .kind == "Cluster") |
    [.metadata.name, .spec.imageName // "", .spec.imageCatalogRef.major // "",
     ([.spec.plugins[]? | select(.isWALArchiver == true)] | length),
     ([.spec.plugins[]? | select(.isWALArchiver == true) | .parameters.serverName // ""] | join(","))] |
    join("|")' "$file")" || {
    printf '%s: could not be read\n' "$file" >&2
    exit 2
  }
  while IFS='|' read -r name image major archivers server; do
    [[ -n "$name" ]] || continue
    checked=$((checked + 1))
    [[ "$archivers" != 0 ]] || continue
    # A Flux variable is judged by its default, the value Git declares.
    if [[ "$server" =~ ^\$\{[A-Za-z0-9_]+:=([^}]*)\}$ ]]; then
      server="${BASH_REMATCH[1]}"
    fi
    if [[ -z "$major" && "$image" =~ ^[^@]+:([0-9]+)[^/]*$ ]]; then
      major="${BASH_REMATCH[1]}"
    fi
    if [[ -z "$major" ]]; then
      printf '%s: %s archives WAL but declares no PostgreSQL major\n' "$file" "$name" >&2
      refused=$((refused + 1))
    elif [[ "$major" -ge "$first_major_with_suffix" || "$server" =~ -pg[0-9]+$ ]] && [[ "$server" != ?*"-pg$major" ]]; then
      printf '%s: %s runs PostgreSQL %s but archives to "%s"; set its serverName to end in -pg%s in the same change\n' \
        "$file" "$name" "$major" "${server:-$name}" "$major" >&2
      refused=$((refused + 1))
    fi
  done <<<"$rows"
done <<<"$files"

[[ "$checked" -gt 0 ]] || {
  printf 'No CloudNativePG Cluster found in: %s\n' "$*" >&2
  exit 2
}
printf 'Checked %s CloudNativePG Cluster(s), refused %s\n' "$checked" "$refused"
[[ "$refused" -eq 0 ]]
