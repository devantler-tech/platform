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
# shellcheck disable=SC2016 # These are yq variables.
yq -e '
  .runs.steps | to_entries as $steps |
  ($steps[] | select(.value.run | test("(?m)^bash scripts/guard-attached-disk-settings\.sh \. \"\$\{KSAIL_VERSION\}\"$")) | .key) as $guard |
  ($steps[] | select(.value.run == "./scripts/run-ksail-prod.sh cluster update") | .key) as $update |
  $guard < $update and (.runs.steps[$guard] | has("if") | not) and
    (.runs.steps[$guard].env | has("KSAIL_VERSION"))
' "$root/.github/actions/deploy-prod/action.yml" >/dev/null || {
  echo 'a production deployment can update the servers without the guard' >&2
  exit 1
}

echo 'attached-disk settings guard: all cases passed'
