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
# So every CloudNativePG Cluster in this repository that archives WAL and runs
# PostgreSQL 19 or later must name an archive that ends in `-pg<major>`. An
# archive with such a suffix must also match its image, which refuses a rollback
# that reverts only one of the two. Archives of PostgreSQL 18 predate the rule
# and keep their names.
#
# It reads files, not rendered output, so it refuses the usual ways to set an
# image by a patch: the image and the archive must be visible together in the
# Cluster itself, which is the document that has `storage.size`. It cannot see a
# Cluster that a tenant's own repository declares (`wedding-db`).
#
# Usage: guard-postgres-major-archive.sh [<file or directory> ...]   (default: k8s/)
# Exit: 0 every Cluster passes; 1 a Cluster is refused; 2 nothing could be judged.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly first_major_with_suffix=19
[[ $# -gt 0 ]] || set -- "$root/k8s"

checked=0
refused=0
refuse() {
  printf "%s: %s\n" "$1" "$2" >&2
  refused=$((refused + 1))
}

# A JSON patch does not say which kind it changes, so its path decides.
patches="$(grep -rlE --include='*.yaml' --include='*.yml' --include='*.json' '/spec/image(Name|CatalogRef)' "$@")" || [[ $? == 1 ]] || {
  printf 'Could not read: %s\n' "$*" >&2
  exit 2
}
while IFS= read -r file; do
  [[ -z "$file" ]] || refuse "$file" "sets a PostgreSQL image in a JSON patch; set it in the Cluster itself"
done <<<"$patches"

files="$(grep -rlE --include='*.yaml' --include='*.yml' 'postgresql\.cnpg\.io/' "$@")" || {
  printf 'No CloudNativePG manifest found in: %s\n' "$*" >&2
  exit 2
}

while IFS= read -r file; do
  inline="$(yq -N e '[.. | select(tag == "!!str" and test("kind\"?: *\"?Cluster\"?(\\s|,|}|$)") and test("image(Name|CatalogRef)"))] | length' "$file")" || {
    printf '%s: could not be read\n' "$file" >&2
    exit 2
  }
  [[ "$inline" != *[1-9]* ]] || refuse "$file" 'sets a PostgreSQL image in an inline patch; set it in the Cluster itself'
  # One line per Cluster: name|complete|image|catalog|catalog major|archivers|serverName.
  rows="$(yq -N e '(., .items[]?) | select(tag == "!!map") |
    select((.apiVersion // "" | test("^postgresql\.cnpg\.io/")) and .kind == "Cluster") |
    [.metadata.name // "unnamed", (.spec.storage.size // "" | tostring != ""), .spec.imageName // "",
     (.spec | has("imageCatalogRef")), .spec.imageCatalogRef.major // "",
     (([.spec.plugins[]? | select((.isWALArchiver // false | tostring) != "false")] | length) +
      ([.spec.backup.barmanObjectStore | select(. != null)] | length)),
     ([(.spec.plugins[]? | select((.isWALArchiver // false | tostring) != "false") | .parameters.serverName // ""),
       (.spec.backup.barmanObjectStore | select(. != null) | .serverName // "")] | join(","))] |
    join("|")' "$file")" || {
    printf '%s: could not be read\n' "$file" >&2
    exit 2
  }
  while IFS='|' read -r name complete image catalog major archivers server; do
    [[ -n "$name" ]] || continue
    checked=$((checked + 1))
    if [[ "$complete" != true && ( -n "$image" || "$catalog" == true ) ]]; then
      refuse "$file" "sets the PostgreSQL image of $name in a patch; set it in the Cluster itself"
      continue
    fi
    [[ "$archivers" != 0 ]] || continue
    # A Flux variable is judged by its default, the value Git declares.
    if [[ "$server" =~ ^\$\{[A-Za-z0-9_]+:=([^}]*)\}$ ]]; then
      server="${BASH_REMATCH[1]}"
    fi
    if [[ -z "$major" && "$image" =~ ^[^@]+:([0-9]+)[^/]*$ ]]; then
      major="${BASH_REMATCH[1]}"
    fi
    if [[ ! "$major" =~ ^[1-9][0-9]*$ ]]; then
      refuse "$file" "$name archives WAL but declares no PostgreSQL major"
    elif [[ "$major" -ge "$first_major_with_suffix" || "$server" =~ -pg[0-9]+$ ]] && [[ "$server" != ?*"-pg$major" ]]; then
      refuse "$file" "$name runs PostgreSQL $major but archives to \"${server:-$name}\"; set its serverName to end in -pg$major in the same change"
    fi
  done <<<"$rows"
done <<<"$files"

[[ "$checked" -gt 0 || "$refused" -gt 0 ]] || {
  printf 'No CloudNativePG Cluster found in: %s\n' "$*" >&2
  exit 2
}
printf 'Checked %s CloudNativePG Cluster(s), refused %s\n' "$checked" "$refused"
[[ "$refused" -eq 0 ]]
