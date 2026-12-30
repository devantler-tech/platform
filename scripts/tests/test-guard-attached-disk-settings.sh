#!/usr/bin/env bash
# Proves that the guard accepts only the recorded server settings and KSail release.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
guard="$root/scripts/guard-attached-disk-settings.sh"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

fresh() {
  rm -rf "$scratch/repo"
  mkdir -p "$scratch/repo/scripts"
  cp -R "$root/talos" "$scratch/repo/talos"
  cp "$root/ksail.prod.yaml" "$scratch/repo/ksail.prod.yaml"
  bash "$guard" "$scratch/repo" 7.1.2 --print >"$scratch/repo/scripts/attached-disk-settings.sha256"
}

expect() {
  local want="$1" name="$2" version="${3:-7.1.2}" got=0
  bash "$guard" "$scratch/repo" "$version" >"$scratch/out" 2>&1 || got=$?
  if [[ "$got" != "$want" ]]; then
    echo "$name: expected exit $want, got $got" >&2
    cat "$scratch/out" >&2
    exit 1
  fi
}

fresh
expect 0 'unchanged settings'

fresh
printf '# only a comment\n' >>"$scratch/repo/talos/workers/reserve-ephemeral-space.yaml"
printf '# only a comment\n' >>"$scratch/repo/ksail.prod.yaml"
expect 0 'a changed comment'

fresh
expect 1 'another KSail release' 7.1.3

fresh
yq -i '.provisioning.minSize = "41GiB"' "$scratch/repo/talos/workers/reserve-ephemeral-space.yaml"
expect 1 'a changed worker setting'

fresh
printf 'machine: {}\n' >"$scratch/repo/talos/cluster/added.yaml"
expect 1 'an added cluster setting'

fresh
rm "$scratch/repo/talos/workers/label-nodes.yaml"
expect 1 'a removed worker setting'

fresh
yq -i '(.. | select(has("maxNodesTotal")).maxNodesTotal) = 10' "$scratch/repo/ksail.prod.yaml"
expect 1 'a changed autoscaler'

fresh
printf 'a: [\n' >"$scratch/repo/talos/workers/label-nodes.yaml"
expect 2 'an unreadable setting'

fresh
rm "$scratch/repo/scripts/attached-disk-settings.sha256"
expect 2 'a missing record'

fresh
: >"$scratch/repo/scripts/attached-disk-settings.sha256"
expect 2 'an empty record'

fresh
expect 2 'an unknown KSail release' latest

fresh
rm -r "$scratch/repo/talos"
expect 2 'missing settings'

# Every production deployment installs KSail in the shared action, so the guard there also
# covers the recovery and a manual run. It must use the release that deployment installs.
wired() {
  yq -o=json '.runs.steps' "$1" | jq -e '
    to_entries
    | map(select(.value.run // "" | split("\n")
        | index("bash scripts/guard-attached-disk-settings.sh . \"${KSAIL_VERSION}\""))) as $guards
    | map(select(.value.run // "" | contains("run-ksail-prod.sh cluster update"))) as $updates
    | ($guards | length) == 1 and ($updates | length) == 1
      and $guards[0].key < $updates[0].key
      and ($guards[0].value | has("if") | not)
      and ($guards[0].value.env | has("KSAIL_VERSION"))
  ' >/dev/null
}
action="$root/.github/actions/deploy-prod/action.yml"
guard_step='(.runs.steps[] | select(.run == "*guard-attached-disk-settings.sh*"))'
for change in \
  "del($guard_step)" \
  "$guard_step.if = \"false\"" \
  "del($guard_step.env.KSAIL_VERSION)" \
  '.runs.steps |= reverse'; do
  yq "$change" "$action" >"$scratch/action.yml"
  if cmp -s <(yq . "$action") "$scratch/action.yml" || wired "$scratch/action.yml"; then
    echo "a deployment without the guard was accepted: $change" >&2
    exit 1
  fi
done
wired "$action" || {
  echo 'a production deployment can update the servers without the guard' >&2
  exit 1
}

echo 'attached-disk settings guard: all cases passed'
