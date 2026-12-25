#!/usr/bin/env bash
# Every hosted project backs up its database to its own bucket with its own key,
# so one project can never reach another project's backups (#8236). The common
# backup key opens every shared consumer's backups. That key and every other
# project's key must stay out of a project's directory. No cluster policy covers this: the platform applies these
# directories itself, and platform-applied secrets may read any path.
#
# The bucket deletes every object 29 days after it was written, for running
# projects too. So the database keeps a recovery window of 1 to 21 days: its
# oldest needed backup is then about a week from deletion, which is the time left
# to repair failing backups (#7926).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT

# backup_findings <directory>: prints one line per rule a project under any
# apps/tenants/ breaks. Returns 2 if a manifest cannot be read, so an error never
# counts as "no findings".
backup_findings() {
  local file project documents files
  files="$(find "$1" -type f -path '*/apps/tenants/*/*' \( -name '*.yaml' -o -name '*.yml' \))" || return 2
  [[ -n "$files" ]] || return 0
  while IFS= read -r file; do
    project="${file##*/apps/tenants/}"
    project="${project%%/*}"
    # Devantler Tech's own portal, not a customer's project.
    [[ "$project" != business-site ]] || continue
    documents="$(yq -o=json -I=0 '.' "$file")" || return 2
    jq -r --arg project "$project" '
      select(type == "object")
      | (.metadata.name // "") as $name
      # Every text value, so that inline patches count too.
      | [.. | strings] as $texts
      | [$texts[] | select(test("(^|\\n)[^#\\n]*retentionPolicy"))] as $patchedWindows
      | (
          select(
            ($texts | any(test("infrastructure/backup(/|\\b)|r2_recovery_credential")))
            or (.kind == "ExternalSecret" and ($texts | any(test("(^|/)infrastructure/?$"))))
          )
          | "\($project)/\($name): reads the common backup key, want apps/\($project)/backup/r2"
        ),
        (
          (if .kind == "ExternalSecret" then "apps/([^/\\s]+)" else "apps/([^/\\s]+)/backup" end) as $path
          | [$texts[] | scan($path)[0] | select(. != $project)]
          | unique[]
          | "\($project)/\($name): reads secrets of \(.), want apps/\($project)/"
        ),
        (
          # The Wedding bucket predates the naming rule and deletes nothing by age.
          (if $project == "wedding-app" then "wedding-db-backups" else "\($project)-db-backups" end) as $bucket
          | [$texts[] | scan("s3://([^/\\s\"\u0027]*)")[0] | select(. != $bucket)]
          | unique[]
          | "\($project)/\($name): backs up to the bucket \"\(.)\", want \($bucket)"
        ),
        (
          select($patchedWindows != [])
          | "\($project)/\($name): sets retentionPolicy in a patch, want it in the ObjectStore"
        ),
        (
          select(.kind == "ObjectStore" and $project != "wedding-app")
          | (
              select((.spec.configuration.destinationPath // "") | startswith("s3://") | not)
              | "\($project)/\($name): names no bucket, want s3://\($project)-db-backups/"
            ),
            (
              (.spec.retentionPolicy // "") as $window
              | select(($window | test("^[1-9][0-9]{0,2}d$") | not) or ($window | rtrimstr("d") | tonumber) > 21)
              | "\($project)/\($name): retentionPolicy is \"\($window)\", want 1d to 21d"
            )
        )
    ' <<<"$documents" || return 2
  done <<<"$files"
}

findings="$(backup_findings "$root/k8s")" || {
  printf 'FAIL: a manifest of a hosted project cannot be read\n' >&2
  exit 1
}
if [[ -n "$findings" ]]; then
  printf 'FAIL: hosted projects must back up on their own (docs/TENANTS.md, section 10):\n%s\n' "$findings" >&2
  exit 1
fi
printf 'PASS: every hosted project backs up with its own bucket, key and window\n'

# expect <refused|allowed|error> <description> <project>, with the manifest on stdin
expect() {
  local got=allowed out
  rm -rf -- "$work/k8s"
  mkdir -p "$work/k8s/bases/apps/tenants/$3"
  cat >"$work/k8s/bases/apps/tenants/$3/case.yaml"
  out="$(backup_findings "$work/k8s" 2>/dev/null)" || got=error
  [[ "$got" == error || -z "$out" ]] || got=refused
  if [[ "$got" != "$1" ]]; then
    printf 'FAIL: %s: got %s, want %s\n' "$2" "$got" "$1" >&2
    exit 1
  fi
}
store() { # <destination> <line under spec>
  printf 'kind: ObjectStore\nmetadata: {name: db}\nspec:\n  %s\n  configuration:\n    destinationPath: %s\n' "$2" "$1"
}
secret() { # <OpenBao path>
  printf 'kind: ExternalSecret\nmetadata: {name: backup}\nspec:\n  data:\n    - remoteRef: {key: "%s", property: access_key_id}\n' "$1"
}

own=s3://case-db-backups/case-db
store "$own" 'retentionPolicy: 21d' | expect allowed 'its own bucket and the longest window' case
store "$own" 'retentionPolicy: 7d' | expect allowed 'a short window' case
store "$own" 'retentionPolicy: 22d' | expect refused 'one day too long' case
store "$own" 'serverName: case' | expect refused 'no window' case
store "$own" 'retentionPolicy: 0d' | expect refused 'no days' case
store "$own" 'retentionPolicy: 4w' | expect refused 'a window in weeks' case
# shellcheck disable=SC2016 # Flux fills in the bucket name, not this script.
store 's3://${r2_bucket}/hosted-projects/case' 'retentionPolicy: 21d' | expect refused 'the common bucket' case
store s3://other-db-backups/case 'retentionPolicy: 21d' | expect refused "another project's bucket" case
store s3://case-db-backups-2/case 'retentionPolicy: 21d' | expect refused 'a longer bucket name' case
store s3://wedding-db-backups/cnpg/wedding-db 'retentionPolicy: 30d' | expect allowed 'the Wedding bucket' wedding-app
store s3://wedding-db-backups/cnpg/wedding-db 'retentionPolicy: 30d' | expect refused 'the Wedding bucket for another project' case

secret apps/case/backup/r2 | expect allowed 'its own key' case
printf 'kind: Kustomization\nspec:\n  dependsOn:\n    - name: infrastructure\n' | expect allowed 'a dependency on the platform' case
secret infrastructure/backup/r2 | expect refused 'the common key' case
secret apps/other/backup/r2 | expect refused "another project's key" case
secret secret/data/apps/other/backup/r2 | expect refused "another project's key by its full path" case
secret apps/case-2/backup/r2 | expect refused "a longer project name's key" case
secret apps/wedding-app/backup/r2 | expect refused 'the Wedding key left in a copied manifest' case
secret secret/data/infrastructure/backup/r2 | expect refused 'the common key by its full path' case
secret infrastructure | expect refused 'every platform secret' case
# shellcheck disable=SC2016 # As above.
secret '${r2_recovery_credential}' | expect refused 'the common key through its Flux variable' case
secret infrastructure/backup/r2 | expect refused 'the common key for Wedding' wedding-app
secret infrastructure/backup/r2 | expect allowed "Devantler Tech's own portal" business-site
{
  secret apps/case/backup/r2
  printf -- '---\n'
  secret infrastructure/backup/r2
} | expect refused 'the common key in a later document' case
patch() { # <value set by an inline patch> [field]
  printf 'kind: Kustomization\npatches:\n  - target: {kind: ExternalSecret}\n    patch: |\n      - op: replace\n        path: %s\n        value: %s\n' "${2:-/spec/value}" "$1"
}
patch apps/case/backup/r2 | expect allowed 'a patch to its own key' case
patch s3://case-db-backups/case-db | expect allowed 'a patch to its own bucket' case
patch infrastructure/backup/r2 | expect refused 'a patch to the common key' case
patch apps/other/backup/r2 | expect refused "a patch to another project's key" case
patch s3://other-db-backups/case | expect refused "a patch to another project's bucket" case
patch 30d /spec/retentionPolicy | expect refused 'a patched window' case
printf 'kind: ObjectStore\nmetadata: {name: db}\nspec: {retentionPolicy: 7d}\n' | expect refused 'no bucket' case
printf 'kind: ObjectStore\n  bad: [\n' | expect error 'an unreadable manifest' case
printf 'PASS: shared buckets, shared keys and windows the bucket would cut short are refused\n'
