#!/usr/bin/env bash
# The backup bucket deletes every object in hosted-projects/ 29 days after it was
# written, for running projects too (deploy/r2-bucket-lifecycles.yaml in
# devantler-tech/cloudflare). So every database that backs up there must keep a
# recovery window of 1 to 21 days. Its oldest needed backup is then about a week
# from deletion, which is the time left to repair failing backups (#7926).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT

# retention_findings <directory>: prints one line per hosted database store whose
# window is missing, unreadable or too long. Returns 2 if a manifest cannot be
# read, so an error never counts as "no findings".
retention_findings() {
  local files file stores
  files="$(find "$1" -type f \( -name '*.yaml' -o -name '*.yml' \) -exec grep -l 'hosted-projects' {} + || true)"
  [[ -n "$files" ]] || return 0
  while IFS= read -r file; do
    stores="$(yq -o=json -I=0 'select(.kind == "ObjectStore")' "$file")" || return 2
    jq -r '
      select((.spec.configuration.destinationPath // "") | test("^s3://[^/]+/hosted-projects(/|$)"))
      | (.spec.retentionPolicy // "") as $window
      | select(($window | test("^[1-9][0-9]{0,2}d$") | not) or ($window | rtrimstr("d") | tonumber) > 21)
      | "\(.metadata.namespace)/\(.metadata.name): retentionPolicy is \"\($window)\", want 1d to 21d"
    ' <<<"$stores" || return 2
  done <<<"$files"
}

findings="$(retention_findings "$root/k8s")" || {
  printf 'FAIL: a manifest that names hosted-projects cannot be read\n' >&2
  exit 1
}
if [[ -n "$findings" ]]; then
  printf 'FAIL: the bucket would delete backups these databases still need:\n%s\n' "$findings" >&2
  exit 1
fi
printf 'PASS: every hosted database keeps a recovery window the bucket respects\n'

# expect <refused|allowed> <description> <destination> <retentionPolicy line>
expect() {
  local got=allowed out
  printf 'apiVersion: barmancloud.cnpg.io/v1\nkind: ObjectStore\nmetadata: {name: db, namespace: case}\nspec:\n  %s\n  configuration:\n    destinationPath: %s\n' \
    "$4" "$3" >"$work/case.yaml"
  out="$(retention_findings "$work")" || got=error
  [[ -z "$out" ]] || got=refused
  if [[ "$got" != "$1" ]]; then
    printf 'FAIL: %s: got %s, want %s\n' "$2" "$got" "$1" >&2
    exit 1
  fi
}
# shellcheck disable=SC2016 # Flux fills in the bucket name, not this script.
hosted='s3://${r2_bucket}/hosted-projects/case'
expect allowed 'the longest window' "$hosted" 'retentionPolicy: 21d'
expect allowed 'a short window' "$hosted" 'retentionPolicy: 7d'
expect refused 'one day too long' "$hosted" 'retentionPolicy: 22d'
expect refused "the platform databases' window" "$hosted" 'retentionPolicy: 30d'
expect refused 'no window' "$hosted" 'serverName: case'
expect refused 'no days' "$hosted" 'retentionPolicy: 0d'
expect refused 'a window in weeks' "$hosted" 'retentionPolicy: 4w'
# shellcheck disable=SC2016 # As above.
expect allowed 'a database outside the folder' 's3://${r2_bucket}/cnpg/case' 'retentionPolicy: 30d'
printf 'kind: ObjectStore # hosted-projects\n  bad: [\n' >"$work/case.yaml"
if retention_findings "$work" >/dev/null 2>&1; then
  printf 'FAIL: an unreadable manifest passed\n' >&2
  exit 1
fi
printf 'PASS: windows the bucket would cut short are refused\n'
