#!/usr/bin/env bash
# Covers scripts/find-cheaper-control-plane-types.sh with made-up prices.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failures=0

cat >"$work/ksail.yaml" <<'YAML'
spec:
  provider:
    hetzner:
      controlPlaneServerType: cpx42
      workerServerType: cpx62
      location: fsn1
      fallbackLocations: [nbg1, hel1]
YAML

# type <name> <architecture> <cores> <memory> <disk> <price> <available> [location]
type() {
  jq -nc --arg name "$1" --arg arch "$2" --argjson cores "$3" --argjson memory "$4" --argjson disk "$5" \
    --arg price "$6" --argjson available "$7" --arg location "${8:-hel1}" '{
      name: $name, architecture: $arch, cores: $cores, memory: $memory, disk: $disk,
      prices: [{location: $location, price_monthly: {net: $price}}],
      locations: [{name: $location, available: $available}]
    }'
}

# list <type>...
list() {
  printf '%s\n' "$@" | jq -s '{server_types: ., meta: {pagination: {next_page: null}}}' >"$work/types.json"
}

# expect <description> <exit code> <output> [workers]
expect() {
  local status=0 output
  output=$(bash scripts/find-cheaper-control-plane-types.sh "$work/types.json" "$work/ksail.yaml" ${4:+"$4"} \
    2>"$work/stderr") || status=$?
  if [[ $status == "$2" && $output == "$3" ]]; then
    printf 'ok - %s\n' "$1"
  else
    printf 'not ok - %s: exit %s, output "%s"\n' "$1" "$status" "$output"
    failures=$((failures + 1))
  fi
}

current=$(type cpx42 x86 8 16 320 60.00 true fsn1)

list "$current" "$(type cx43 x86 8 16 160 16.00 true)" "$(type cx53 x86 16 32 320 30.00 true nbg1)"
expect 'lists cheaper types, cheapest first' 0 $'cx43 hel1 16 60\ncx53 nbg1 30 60'

list "$current" "$(type cx43 x86 8 16 160 16.00 false)"
expect 'leaves out a type that cannot be ordered' 0 ''

list "$current" "$(type cx43 x86 8 16 160 16.00 true ash)"
expect 'leaves out a location that is not configured' 0 ''

list "$current" "$(type cax31 arm 8 16 160 21.00 true)" "$(type cx33 x86 4 8 80 9.00 true)" \
  "$(type tiny x86 8 16 80 9.00 true)"
expect 'leaves out ARM and types that are too small' 0 ''

list "$current" "$(type ccx33 x86 8 32 240 118.00 true)"
expect 'leaves out a type that costs more' 0 ''

list "$(jq -nc --argjson home "$current" --argjson away "$(type cpx42 x86 8 16 320 50.00 true hel1)" \
  '$home | .prices += $away.prices | .locations += $away.locations')"
expect 'leaves out the current type in a cheaper location' 0 ''

list "$current" "$(type cx43 x86 8 16 160 16.00 true |
  jq -c '.locations[0].deprecation = {unavailable_after: "2027-03-01T00:00:00Z"}')"
expect 'leaves out a type that is being phased out' 0 ''

list "$(jq -c '.locations = []' <<<"$current")" "$(type cx43 x86 8 16 160 16.00 true | jq -c '.locations = []')"
expect 'refuses a list without locations' 2 ''

list "$current" "$(type cx43 x86 8 16 160 0 true)"
expect 'refuses a price of zero' 2 ''

list "$(type cpx42 x86 8 16 320 50.00 true hel1)"
expect 'refuses a current type without a price where the control planes run' 2 ''

list "$(type cx43 x86 8 16 160 16.00 true)"
expect 'refuses a list without the current type' 2 ''

list "$current" "$(type cx43 x86 8 16 160 16.00 null)"
expect 'refuses a list without availability' 2 ''

list "$current" "$(type cx43 x86 8 16 160 16.00 true | jq -c 'del(.cores)')"
expect 'refuses a type without a size' 2 ''

list "$current" "$(type cx43 x86 8 16 160 16.00 true | jq -c '.prices = []')"
expect 'refuses an orderable type without a price' 2 ''

list "$current"
jq '.meta.pagination.next_page = 2' "$work/types.json" >"$work/paged.json"
mv "$work/paged.json" "$work/types.json"
expect 'refuses an incomplete list' 2 ''

printf '{"error":{"code":"unauthorized"}}' >"$work/types.json"
expect 'refuses an error answer' 2 ''

list "$current"
sed -i.bak '/controlPlaneServerType/d' "$work/ksail.yaml"
expect 'refuses a configuration without a server type' 2 ''

list "$(type cpx62 x86 16 32 640 130.00 true fsn1)" "$(type cx53 x86 16 32 320 30.00 true nbg1)" \
  "$(type cx43 x86 8 16 160 16.00 true)" "$current"
expect 'lists only types large enough for the workers' 0 'cx53 nbg1 30 130' workers

expect 'refuses unknown servers' 2 '' runners

# The real configuration must stay readable, or the daily check fails.
for servers in control-planes:controlPlaneServerType workers:workerServerType; do
  list "$(type "$(yq -er ".spec.provider.hetzner.${servers#*:}" ksail.prod.yaml)" x86 16 32 640 60.00 true \
    "$(yq -er '.spec.provider.hetzner.location' ksail.prod.yaml)")"
  if bash scripts/find-cheaper-control-plane-types.sh "$work/types.json" ksail.prod.yaml "${servers%%:*}" >/dev/null; then
    printf 'ok - reads the production configuration for the %s\n' "${servers%%:*}"
  else
    printf 'not ok - cannot read the production configuration for the %s\n' "${servers%%:*}"
    failures=$((failures + 1))
  fi
done

((failures == 0))
