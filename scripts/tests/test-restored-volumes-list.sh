#!/usr/bin/env bash
# Every claim in production's manifests must be restored, be left out for a
# reason, or carry the label that keeps it out of backups. So a new claim fails
# here until someone decides, instead of being missed after a restore.
#
# Not covered: claims that a Helm chart or an operator creates. The restore itself
# compares those with the backup (scripts/verify-restored-volumes.sh).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# The mail store has its own script. The database claim comes from a chart.
mail=private-mail/email-data-encrypted-1x
charts='["fleetdm/data-fleetdm-mysql-0"]'
restored="$(yq -o=json -I=0 '.' "$root/scripts/restored-volumes.yaml")"
left="$(yq -o=json -I=0 '[.[].claims[]]' "$root/scripts/restored-volumes-left-out.yaml")"
grep -Fq "claim=${mail#*/}" "$root/scripts/dr-restore-stalwart.sh" || {
  echo "FAIL: scripts/dr-restore-stalwart.sh no longer restores $mail" >&2
  exit 1
}

for stage in infrastructure/controllers infrastructure infrastructure/tenants infrastructure/services apps; do
  kubectl kustomize "$root/k8s/providers/hetzner/$stage" >"$work/rendered.yaml"
  yq -o=json -I=0 'select(.kind == "PersistentVolumeClaim")' "$work/rendered.yaml" |
    jq -c --arg stage "$stage" 'select(.metadata.labels["velero.io/exclude-from-backup"] != "true") |
      {stage: $stage, claim: "\(.metadata.namespace)/\(.metadata.name)"}'
done | jq -s . >"$work/declared.json"
[[ "$(jq length "$work/declared.json")" -ge 7 ]] || {
  echo 'FAIL: too few claims found; the test no longer reads the manifests' >&2
  exit 1
}

# problems <restored> <left out>: one line per problem.
problems() {
  jq -r --argjson restored "$1" --argjson left "$2" --argjson charts "$charts" --arg mail "$mail" '
    def left_out: . as $claim | any($left[]; . as $p | $claim |
      test("\\A" + ($p | gsub("(?<c>[.])"; "\\\(.c)") | gsub("[*]"; "[a-z0-9.-]+")) + "\\z"));
    . as $declared | [.[].claim] as $names |
    ($names[] | select(. != $mail and (IN($restored[]) or left_out | not)) | "\(.): not on a list"),
    ($restored[] | select(IN($names[], $charts[]) | not) | "\(.): restored, but no manifest declares it"),
    ($restored[] | select(left_out or . == $mail) | "\(.): on two lists"),
    ([$restored[] | . as $claim | first($declared[] | select(.claim == $claim) | .stage) // "infrastructure"] |
      select(. != sort_by(. == "apps")) | "a claim of the apps stage comes before one of an earlier stage")' "$work/declared.json"
}

found="$(problems "$restored" "$left")"
[[ -z "$found" ]] || {
  printf 'FAIL: decide for each claim whether its files are restored:\n%s\n' "$found" >&2
  exit 1
}

# The check must notice each kind of mistake.
expect() {
  local got
  got="$(problems "$2" "$3")"
  [[ "$got" == *"$1"* ]] || {
    printf 'FAIL: expected "%s", got "%s"\n' "$1" "$got" >&2
    exit 1
  }
}
expect 'agentic-engineer/portfolio-memory: not on a list' "$(jq -c 'map(select(. != "agentic-engineer/portfolio-memory"))' <<<"$restored")" "$left"
expect 'kubescape/kubescape-storage-v2: not on a list' "$restored" "$(jq -c 'map(select(startswith("kubescape/") | not))' <<<"$left")"
expect 'made-up/claim: restored, but no manifest declares it' "$(jq -c '. + ["made-up/claim"]' <<<"$restored")" "$left"
expect 'ate-system/rustfs-data-v2: on two lists' "$restored" "$(jq -c '. + ["ate-system/rustfs-*"]' <<<"$left")"
expect "$mail: on two lists" "$(jq -c --arg mail "$mail" '. + [$mail]' <<<"$restored")" "$left"
expect 'comes before one of an earlier stage' "$(jq -c reverse <<<"$restored")" "$left"
printf 'All %s claims in the manifests are restored or left out for a reason, and 6 mistakes are noticed.\n' "$(jq length "$work/declared.json")"
