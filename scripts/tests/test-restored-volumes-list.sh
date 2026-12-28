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

# The mail store has its own script. A chart creates the other claim, in
# the stage named here.
mail=private-mail/email-data-encrypted-1x
charts='{"fleetdm/data-fleetdm-mysql-0": "infrastructure"}'
groups="$(yq -o=json -I=0 '.' "$root/scripts/restored-volumes.yaml")"
left="$(yq -o=json -I=0 '[.[].claims[]]' "$root/scripts/restored-volumes-left-out.yaml")"
grep -Fq "claim=${mail#*/}" "$root/scripts/dr-restore-stalwart.sh" || {
  echo "FAIL: scripts/dr-restore-stalwart.sh no longer restores $mail" >&2
  exit 1
}

# The Flux stages that must be ready before the stage of the mail server, and the
# ones that wait for it, as production declares them.
kubectl kustomize "$root/k8s/clusters/prod" >"$work/cluster.yaml"
yq -o=json -I=0 'select(.kind == "Kustomization")' "$work/cluster.yaml" | jq -s '
  map({key: .metadata.name, value: {path: .spec.path, needs: [.spec.dependsOn[]?.name]}}) | from_entries' >"$work/stages.json"

for stage in infrastructure-controllers infrastructure infrastructure-tenants infrastructure-services apps; do
  path="$(jq -er --arg stage "$stage" '.[$stage].path' "$work/stages.json")"
  kubectl kustomize "$root/k8s/$path" >"$work/rendered.yaml"
  yq -o=json -I=0 'select(.kind == "PersistentVolumeClaim")' "$work/rendered.yaml" |
    jq -c --arg stage "$stage" 'select(.metadata.labels["velero.io/exclude-from-backup"] != "true") |
      {stage: $stage, claim: "\(.metadata.namespace)/\(.metadata.name)"}'
done | jq -s . >"$work/declared.json"
[[ "$(jq length "$work/declared.json")" -ge 7 ]] || {
  echo 'FAIL: too few claims found; the test no longer reads the manifests' >&2
  exit 1
}

# problems <groups> <left out> [stages]: one line per problem.
problems() {
  jq -r --argjson groups "$1" --argjson left "$2" --argjson charts "$charts" --arg mail "$mail" --slurpfile stages "${3:-$work/stages.json}" '
    def left_out: . as $claim | any($left[]; . as $p | $claim |
      test("\\A" + ($p | gsub("(?<c>[.])"; "\\\(.c)") | gsub("[*]"; "[a-z0-9.-]+")) + "\\z"));
    # Every stage that must be ready before this one.
    def needs: [$stages[0][.].needs[]? | ., needs[]] | unique;
    . as $declared | [.[].claim] as $names | ($groups | add) as $restored |
    ([$declared[] | select(.claim == $mail) | .stage] | first) as $mail_stage |
    def stage: . as $claim | first(($declared[] | select(.claim == $claim) | .stage), ($charts[$claim] // empty));
    ($names[] | select(. != $mail and (IN($restored[]) or left_out | not)) | "\(.): not on a list"),
    ($restored[] | select(IN($names[], ($charts | keys[])) | not) | "\(.): restored, but no manifest declares it"),
    ($restored[] | select(left_out or . == $mail) | "\(.): on two lists"),
    ($groups["before-mail"][] | stage as $stage | select($mail_stage | needs | index($stage) | not) |
      "\(.): copied before mail, but its stage does not come before the mail stage"),
    ($groups["after-mail"][] | stage as $stage | select($mail_stage | needs + [$mail_stage] | index($stage)) |
      "\(.): copied after mail, but the mail stage waits for its application")' "$work/declared.json"
}

found="$(problems "$groups" "$left")"
[[ -z "$found" ]] || {
  printf 'FAIL: decide for each claim whether and when its files are restored:\n%s\n' "$found" >&2
  exit 1
}

# The workflow follows the same order: every claim is held before Flux starts, and
# mail is restored between the two groups.
yq -o=json '.jobs.rebuild.steps' "$root/.github/workflows/dr-rebuild.yaml" | jq -e '
  . as $steps | def at($id): map(.id) | index($id); def runs($id): $steps[] | select(.id == $id) | .run;
  [at("reserve_volumes"), at("enable_workloads"), at("restore_umami"), at("restore_volumes_before_mail"),
    at("restore_stalwart"), at("restore_volumes_after_mail"), at("reconcile"), at("verify_restored_volumes")] as $order |
  all($order[]; . != null) and $order == ($order | sort) and
  runs("reserve_volumes") == "bash scripts/dr-restore-volumes.sh prepare" and
  runs("restore_volumes_before_mail") == "bash scripts/dr-restore-volumes.sh before-mail" and
  runs("restore_stalwart") == "bash scripts/dr-restore-stalwart.sh restore" and
  runs("restore_volumes_after_mail") == "bash scripts/dr-restore-volumes.sh after-mail"' >/dev/null || {
  echo 'FAIL: the workflow does not restore the volumes in the order the stages need' >&2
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
budget=actual-budget/actual-budget-data-v2
expect 'agentic-engineer/portfolio-memory: not on a list' "$(jq -c '.["before-mail"] -= ["agentic-engineer/portfolio-memory"]' <<<"$groups")" "$left"
expect 'kubescape/kubescape-storage-v2: not on a list' "$groups" "$(jq -c 'map(select(startswith("kubescape/") | not))' <<<"$left")"
expect 'made-up/claim: restored, but no manifest declares it' "$(jq -c '.["after-mail"] += ["made-up/claim"]' <<<"$groups")" "$left"
expect 'ate-system/rustfs-data-v2: on two lists' "$groups" "$(jq -c '. + ["ate-system/rustfs-*"]' <<<"$left")"
expect "$mail: on two lists" "$(jq -c --arg mail "$mail" '.["after-mail"] += [$mail]' <<<"$groups")" "$left"
expect "$budget: copied before mail, but" "$(jq -c --arg claim "$budget" '.["before-mail"] += [$claim] | .["after-mail"] = []' <<<"$groups")" "$left"
expect 'fleetdm/data-fleetdm-mysql-0: copied after mail, but' "$(jq -c '.["after-mail"] += ["fleetdm/data-fleetdm-mysql-0"]' <<<"$groups")" "$left"
# The order comes from the stages, so it is noticed when those change.
jq '.["infrastructure-services"].needs += ["apps"] | .apps.needs = ["infrastructure"]' "$work/stages.json" >"$work/other-stages.json"
expect "$budget: copied after mail, but" "$groups" "$left" "$work/other-stages.json"
printf 'All %s claims in the manifests are restored in the right order or left out for a reason, and %s mistakes are noticed.\n' \
  "$(jq length "$work/declared.json")" "$mistakes"
