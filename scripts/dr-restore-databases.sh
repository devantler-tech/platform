#!/usr/bin/env bash
# prepare: reserves a new archive for each database in restored-databases.yaml and
# lets it start from its old one, before Flux creates it.
# verify: waits until each database came back and backed up to its new archive.
set +x
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/dr-rebuild-context.shlib
source "$root/scripts/dr-rebuild-context.shlib"
# shellcheck source=scripts/restore-databases.shlib
source "$root/scripts/restore-databases.shlib"
rv_kube() { dr_kube "$@"; }
rv_fail() { dr_fail "$@"; }

[[ $# == 1 && "$1" =~ ^(prepare|verify)$ ]] || dr_fail 'Expected prepare or verify for the databases.'
dr_require_fresh_cluster
databases="$(yq -o=json -I=0 '.' "$root/scripts/restored-databases.yaml")"
jq -e 'length > 0 and all(to_entries[]; (.key | test("\\A[a-z0-9-]+/[a-z0-9-]+\\z")) and
  (.value.archive | test("\\A[a-z0-9-]+\\z")) and (.value.variable | test("\\A[a-z0-9_]+\\z")))' <<<"$databases" >/dev/null ||
  dr_fail 'The list of restored databases cannot be read.'
archives="$(jq -c 'map_values(.archive)' <<<"$databases")"

if [[ "$1" == prepare ]]; then
  dr_require_held_flux
  jq -n --argjson databases "$databases" --arg run "$dr_run" '
    {apiVersion: "v1", kind: "ConfigMap", metadata: {name: "restored-database-archives", namespace: "flux-system",
      labels: {"reconcile.fluxcd.io/watch": "Enabled"}},
      data: ($databases | with_entries({key: .value.variable, value: "\(.key | split("/")[1])-dr-\($run)"}))}' |
    dr_kube create -f - >/dev/null
  use_archives "$dr_run" "$archives"
  exit 0
fi

while IFS=$'\t' read -r database archive; do
  recover_database "$dr_run" "$database" "$archive"
done < <(jq -r 'to_entries[] | [.key, .value.archive] | @tsv' <<<"$databases")
release_databases "$dr_run" "$archives"
jq -r --arg run "$dr_run" 'keys[] | "::warning::\(.) now writes to the archive \(split("/")[1])-dr-\($run). Write that name in scripts/restored-databases.yaml and in its manifest."' <<<"$archives"
