#!/usr/bin/env bash
# Covers scripts/require-orderable-server-type.sh with made-up prices, and its place in the resize workflow.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
work=$(mktemp -d)
trap 'rm -rf "${work}"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# types <available in fsn1> <price in fsn1>
types() {
  jq -n --argjson available "$1" --arg price "$2" '{server_types: [
    {name: "cpx62",
      locations: [{name: "fsn1", available: $available}, {name: "nbg1", available: true}],
      prices: [{location: "fsn1", price_monthly: {net: $price}}, {location: "nbg1", price_monthly: {net: "1.00"}}]}
  ]}' >"${work}/types.json"
}
check() { bash scripts/require-orderable-server-type.sh "${work}/types.json" "$@" >"${work}/output" 2>&1; }

types true 129.9900000000
check cpx62 fsn1 129.99 || fail 'a type in stock at the highest price was refused'
grep -qF 'cpx62 can be ordered in fsn1 for EUR 129.99' "${work}/output" || fail 'the price is not shown'
! check cpx62 fsn1 129.98 || fail 'a price that is too high was accepted'
! check cpx62 fsn1 '' || fail 'a missing highest price was accepted'
! check cpx62 fsn1 many || fail 'a highest price that is no number was accepted'
! check cpx52 fsn1 129.99 || fail 'a type that is not listed was accepted'
! check cpx62 hel1 129.99 || fail 'a location without the type was accepted'
types false 129.99
! check cpx62 fsn1 129.99 || fail 'a type that is in stock only elsewhere was accepted'
types null 129.99
! check cpx62 fsn1 129.99 || fail 'an unknown stock was accepted'
types true 0
! check cpx62 fsn1 129.99 || fail 'a price of zero was accepted'
echo '{}' >"${work}/types.json"
! check cpx62 fsn1 129.99 || fail 'an answer without types was accepted'

# The step keeps workers in one location, and runs before anything reads the plan.
workflow=.github/workflows/resize-permanent-servers.yaml
# shellcheck disable=SC2016 # yq's variables, not the shell's
yq -e '[.jobs.resize.steps[] | (.run // "")] | to_entries
  | (map(select(.value | contains("require-orderable-server-type.sh"))) | .[0].key) as $check
  | (map(select(.value | contains("guard-ksail-plan.sh"))) | .[0].key) as $plan
  | $check < $plan' "${workflow}" >/dev/null || fail 'the resize does not check the server type first'
yq -r '.jobs.resize.steps[] | select(.run | contains("require-orderable-server-type.sh")) | .run' "${workflow}" >"${work}/step.sh"
mkdir -p "${work}/repo/scripts" "${work}/bin"
cp scripts/require-orderable-server-type.sh "${work}/repo/scripts/"
cp ksail.prod.yaml "${work}/repo/"
types true 129.99
# shellcheck disable=SC2016 # expands in the made-up curl
printf '#!/usr/bin/env bash\ncat >/dev/null\nwhile (($#)); do [[ "$1" == --output ]] && cp "%s" "$2"; shift; done\n' "${work}/types.json" >"${work}/bin/curl"
chmod +x "${work}/bin/curl"
(cd "${work}/repo" && PATH="${work}/bin:${PATH}" RUNNER_TEMP="${work}/repo" HCLOUD_TOKEN=made-up SERVER_TYPE=cpx62 \
  HIGHEST_PRICE=129.99 bash -e "${work}/step.sh") >"${work}/output" 2>&1 || fail "the step failed: $(cat "${work}/output")"
home=$(yq -er '.spec.provider.hetzner.location' ksail.prod.yaml)
[[ "$(yq -o=json -I=0 '.spec.provider.hetzner.fallbackLocations' "${work}/repo/ksail.prod.yaml")" == "[\"${home}\"]" ]] ||
  fail 'a worker can still be created in another location'
diff <(yq -o=json 'del(.spec.provider.hetzner.fallbackLocations)' ksail.prod.yaml) \
  <(yq -o=json 'del(.spec.provider.hetzner.fallbackLocations)' "${work}/repo/ksail.prod.yaml") >/dev/null ||
  fail 'the step changes another setting'

printf 'PASS: workers are replaced only with a type that is in stock at home for the agreed price\n'
