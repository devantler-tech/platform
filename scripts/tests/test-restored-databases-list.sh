#!/usr/bin/env bash
# Every database in production's manifests that has an archive must start from it
# in a restore, and the volumes of every database must have a decision in
# restored-volumes-left-out.yaml.
#
# Not covered: a database that only a tenant's own repository declares and nothing
# here patches. The restore itself reports its volumes as missing
# (scripts/verify-restored-volumes.sh).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
umami=umami/umami-db

kubectl kustomize "$root/k8s/clusters/prod" >"$work/cluster.yaml"
yq -o=json -I=0 'select(.kind == "Kustomization")' "$work/cluster.yaml" | jq -s . >"$work/stages.json"
while IFS=$'\t' read -r stage path; do
  kubectl kustomize "$root/k8s/$path" >"$work/rendered.yaml"
  yq -o=json -I=0 'select(.kind == "Cluster" or .kind == "Kustomization")' "$work/rendered.yaml" | jq -c --arg stage "$stage" '
    if .kind == "Cluster" and (.apiVersion | startswith("postgresql.cnpg.io/")) then
      {stage: $stage, database: "\(.metadata.namespace)/\(.metadata.name)",
        name: ([.spec.plugins[]? | select(.isWALArchiver) | .parameters.serverName // "(none)"] | first)}
    else
      .metadata.namespace as $namespace | .spec.patches[]? | select(.target.kind == "Cluster") |
      {stage: $stage, database: "\($namespace)/\(.target.name)",
        name: (.patch | capture("/parameters/serverName\\n\\s*value: (?<name>\\S+)").name)}
    end'
done < <(jq -r '.[] | [.metadata.name, .spec.path] | @tsv' "$work/stages.json") | jq -s 'unique' >"$work/databases.json"
# Require each database, including the tenant whose archive we patch.
jq -e '
  [ "ate-system/substrate-db", "business-site/business-site-portal-db",
    "customer-identity/customer-identity-db", "kagent/kagent-db",
    "mattermost/mattermost-db", "observability/coroot-db", "testkube/testkube-db",
    "umami/umami-db", "wedding-app/wedding-db" ] - [.[].database] == []
' "$work/databases.json" >/dev/null || {
  echo 'FAIL: a production database is missing from the rendered manifests' >&2
  exit 1
}

# problems <restored> <volumes left out> [stages]: one line per problem.
problems() {
  jq -r --argjson restored "$1" --argjson left "$2" --arg umami "$umami" --slurpfile stages "${3:-$work/stages.json}" '
    . as $databases |
    def reads_names($stage): any($stages[0][] | select(.metadata.name == $stage) | .spec.postBuild.substituteFrom[0];
      . == {kind: "ConfigMap", name: "restored-database-archives", optional: true});
    ($databases[] | select(.name != null and .database != $umami) | . as $d | $restored[.database] as $r |
      if $r == null then "\(.database): has an archive, but the restore does not use it"
      elif .name != "${\($r.variable):=\($r.archive)}" then "\(.database): its manifest names the archive \(.name), not the one on the list"
      elif reads_names(.stage) | not then "\(.database): the stage \(.stage) does not get the new archive names"
      else empty end),
    ($restored | keys[] | . as $k | select(any($databases[]; .database == $k and .name != null) | not) |
      "\(.): on the list, but no manifest gives it an archive"),
    ($restored | [.[].variable] | select(length != (unique | length)) | "two databases share a variable"),
    ($databases[].database | . as $d | select(any($left[]; . == "\($d)-*") | not) |
      "\(.): nobody decided about its volumes")' "$work/databases.json"
}

restored="$(yq -o=json -I=0 '.' "$root/scripts/restored-databases.yaml")"
left="$(yq -o=json -I=0 '[.[].claims[]]' "$root/scripts/restored-volumes-left-out.yaml")"
found="$(problems "$restored" "$left")"
[[ -z "$found" ]] || {
  printf 'FAIL: the restore does not fit the databases:\n%s\n' "$found" >&2
  exit 1
}

# The new names exist before Flux starts, and the databases are verified before
# the comparison counts their volumes as covered.
yq -o=json '.jobs.rebuild.steps' "$root/.github/workflows/dr-rebuild.yaml" | jq -e '
  . as $steps | def at($id): map(.id) | index($id); def runs($id): $steps[] | select(.id == $id) | .run;
  [at("reserve_databases"), at("enable_workloads"), at("restore_stalwart"), at("restore_databases"),
    at("reconcile"), at("restore_velero"), at("verify_restored_volumes")] as $order |
  all($order[]; . != null) and $order == ($order | sort) and
  runs("reserve_databases") == "bash scripts/dr-restore-databases.sh prepare" and
  runs("restore_databases") == "bash scripts/dr-restore-databases.sh verify"' >/dev/null || {
  echo 'FAIL: the workflow does not restore the databases in the right order' >&2
  exit 1
}

# The check must notice each kind of mistake.
mistakes=0
expect() {
  local got
  got="$(problems "$2" "$3" "${4:-}")"
  [[ "$got" == *"$1"* ]] || {
    printf 'FAIL: expected "%s", got "%s"\n' "$1" "$got" >&2
    exit 1
  }
  mistakes=$((mistakes + 1))
}
coroot=observability/coroot-db
expect "$coroot: has an archive, but" "$(jq -c 'del(.["observability/coroot-db"])' <<<"$restored")" "$left"
expect "$coroot: its manifest names" "$(jq -c '.["observability/coroot-db"].archive = "older"' <<<"$restored")" "$left"
expect 'wedding-app/wedding-db: its manifest names' "$(jq -c '.["wedding-app/wedding-db"].variable = "other"' <<<"$restored")" "$left"
expect 'made-up/db: on the list, but' "$(jq -c '.["made-up/db"] = {archive: "db", variable: "db"}' <<<"$restored")" "$left"
expect 'testkube/testkube-db: on the list, but' "$(jq -c '.["testkube/testkube-db"] = {archive: "db", variable: "db"}' <<<"$restored")" "$left"
expect 'two databases share a variable' "$(jq -c '.["made-up/db"] = {archive: "db", variable: "coroot_db_archive"}' <<<"$restored")" "$left"
expect 'kagent/kagent-db: nobody decided' "$restored" "$(jq -c '. - ["kagent/kagent-db-*"]' <<<"$left")"
jq 'map(if .metadata.name == "apps" then .spec.postBuild.substituteFrom |= map(select(.name != "restored-database-archives")) else . end)' \
  "$work/stages.json" >"$work/other-stages.json"
expect 'wedding-app/wedding-db: the stage apps does not get' "$restored" "$left" "$work/other-stages.json"
# Read last, it could replace the other settings of the stage.
jq 'map(if .metadata.name == "apps" then .spec.postBuild.substituteFrom |= (.[1:] + .[:1]) else . end)' "$work/stages.json" >"$work/other-stages.json"
expect 'wedding-app/wedding-db: the stage apps does not get' "$restored" "$left" "$work/other-stages.json"
printf 'All %s databases start from their archive or are left out for a reason, and %s mistakes are noticed.\n' \
  "$(jq length "$work/databases.json")" "$mistakes"
