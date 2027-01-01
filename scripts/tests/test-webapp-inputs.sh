#!/usr/bin/env bash
# Exercise the real publication input boundary; never print candidate values.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
check="$root/scripts/validate-webapp-inputs.sh"
valid='{"apiVersion":"kro.run/v1alpha1","kind":"WebApp","metadata":{"name":"fixture"},"spec":{"name":"fixture","image":"registry.k8s.io/pause:3.10.2","host":"fixture.invalid"}}'
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT
passed=0
expect() {
  local wanted="$1" input="$2" rc=0
  bash "$check" <<<"$input" >"$work/out" 2>"$work/error" || rc=$?
  if { [ "$wanted" = valid ] && [ "$rc" -ne 0 ]; } || { [ "$wanted" = invalid ] && [ "$rc" -eq 0 ]; }; then
    echo "FAIL: input-boundary control $passed expected $wanted (exit $rc)" >&2
    exit 1
  fi
  # Refusals reveal no payload, even for malformed input.
  ! grep -q 'PRIVATE-FIXTURE-VALUE' "$work/out" "$work/error" || exit 1
  passed=$((passed + 1))
}
expect_mutation() {
  local wanted="$1" expression="$2" input="$3" candidate
  if ! candidate="$(jq "$expression" <<<"$input")"; then
    echo 'FAIL: input-boundary control mutation did not evaluate' >&2
    exit 1
  fi
  expect "$wanted" "$candidate"
}
expect valid "$valid"
enabled="$(jq '.spec += {args:["--public","/app/public","--public"],runAsUser:65532,runAsGroup:65532,readOnlyRootFilesystem:true,secretProjections:[{secretName:"public-disclosure",items:[{key:"address",path:"company-address"}]}]}' <<<"$valid")"
expect valid "$enabled"
company="$(jq '.spec.name = "business-site" |
  .spec.secretProjections = [{secretName:"business-site-runtime",items:([range(0;8)|{key:("k"+tostring),path:("p"+tostring)}] +
    [{key:"portal-company-stripe-key",path:"portal-company-stripe-key"},
     {key:"portal-company-stripe-webhook-secret",path:"portal-company-stripe-webhook-secret"}])}]' <<<"$valid")"
expect valid "$company"
expect_mutation invalid '.spec.secretProjections[0].secretName = "another-secret"' "$company"
expect_mutation invalid '.spec.secretProjections[0].items |= .[:9]' "$company"
expect_mutation invalid '.spec.secretProjections[0].items[8].path = "another-path"' "$company"
# The portal's Numina invoice key is the only eleventh runtime file on its own.
invoicing="$(jq '.spec.secretProjections[0].items += [{key:"numina-api-key",path:"numina-api-key"}]' <<<"$company")"
expect valid "$invoicing"
expect_mutation invalid '.spec.secretProjections[0].items[10] = {key:"another-key",path:"another-key"}' "$invoicing"
expect_mutation invalid '.spec.secretProjections[0].items[10].path = "another-path"' "$invoicing"
expect_mutation invalid '.spec.secretProjections[0].secretName = "another-secret"' "$invoicing"
expect_mutation invalid '.spec.secretProjections[0].items += [{key:"k8",path:"p8"}]' "$invoicing"
expect_mutation invalid '.spec.secretProjections[0].items |= del(.[8])' "$invoicing"
# The two live Stripe files come together, and only beside the invoice key.
cards="$(jq '.spec.secretProjections[0].items += [{key:"stripe-api-key",path:"stripe-api-key"},{key:"stripe-webhook-secret",path:"stripe-webhook-secret"}]' <<<"$invoicing")"
expect valid "$cards"
expect_mutation invalid '.spec.secretProjections[0].items |= del(.[12])' "$cards"
expect_mutation invalid '.spec.secretProjections[0].items |= del(.[10])' "$cards"
expect_mutation invalid '.spec.secretProjections[0].items[10] = {key:"another-key",path:"another-key"}' "$cards"
expect_mutation invalid '.spec.secretProjections[0].items[11] = {key:"another-key",path:"another-key"}' "$cards"
expect_mutation invalid '.spec.secretProjections[0].items[12].path = "another-path"' "$cards"
expect_mutation invalid '.spec.secretProjections[0].secretName = "another-secret"' "$cards"
expect_mutation invalid '.spec.secretProjections[0].items += [{key:"k8",path:"p8"}]' "$cards"
# A smaller selection cannot hold a live Stripe file either.
expect_mutation invalid '.spec.secretProjections[0].items |= .[11:12]' "$cards"
expect_mutation invalid '.spec.secretProjections[0].items |= .[11:13]' "$cards"
expect_mutation invalid '.spec.secretProjections[0].items[0] = {key:"stripe-api-key",path:"stripe-api-key"}' "$company"
expect_mutation invalid '.spec.secretProjections[0].items[0] = {key:"stripe-webhook-secret",path:"p0"}' "$invoicing"
expect_mutation valid '.spec.secretProjections[0].secretName = "another-secret" | .spec.secretProjections[0].items |= .[11:13]' "$cards"
# The file of our GitHub App is the fourteenth, and only beside all the others.
repositories="$(jq '.spec.secretProjections[0].items += [{key:"portal-github-app",path:"portal-github-app"}]' <<<"$cards")"
expect valid "$repositories"
expect_mutation invalid '.spec.secretProjections[0].items[13].path = "another-path"' "$repositories"
expect_mutation invalid '.spec.secretProjections[0].items[12] = {key:"another-key",path:"another-key"}' "$repositories"
expect_mutation invalid '.spec.secretProjections[0].items |= del(.[12])' "$repositories"
expect_mutation invalid '.spec.secretProjections[0].items |= .[13:14]' "$repositories"
expect_mutation invalid '.spec.secretProjections[0].secretName = "another-secret"' "$repositories"
expect_mutation invalid '.spec.secretProjections[0].items += [{key:"k8",path:"p8"}]' "$repositories"
removal="$(jq '.spec.secretProjections[0].items += (["portal-removal-guard","portal-removal-writer","portal-removal-journal"] | map({key:.,path:.}))' <<<"$repositories")"
expect valid "$removal"
expect_mutation invalid '.spec.secretProjections[0].secretName = "another-secret"' "$removal"
expect_mutation invalid '.spec.secretProjections[0].items[0] = {key:"portal-removal-writer",path:"p0"}' "$cards"
expect_mutation invalid '.spec.secretProjections[0].items |= .[14:17]' "$removal"
expect_mutation invalid '.spec.secretProjections[0].items[11] = {key:"other",path:"other"}' "$removal"
expect_mutation invalid '.spec.secretProjections[0].items[13] = {key:"other",path:"other"}' "$removal"
expect_mutation invalid '.spec.secretProjections[0].items[0] = {key:"portal-removal-writer",path:"portal-removal-writer"}' "$repositories"
for index in 14 15 16; do
  expect_mutation invalid "del(.spec.secretProjections[0].items[$index])" "$removal"
  expect_mutation invalid ".spec.secretProjections[0].items[$index].path = \"another-path\"" "$removal"
  expect_mutation invalid ".spec.secretProjections[0].items[$index].key = \"another-key\"" "$removal"
done
for mutation in \
  '.spec.args = null' \
  '.spec.args = [true]' \
  '.spec.args = ["\u0024(PRIVATE-FIXTURE-VALUE)"]' \
  '.spec.args = ["before\u0000after"]' \
  '.spec.args = [range(0;33)|"a"]' \
  '.spec.args = ["x" * 257]' \
  '.spec.args = ["é" * 129]' \
  '.spec.runAsUser = 0' \
  '.spec.runAsGroup = -1' \
  '.spec.runAsUser = 1.5' \
  '.spec.runAsGroup = 2147483648' \
  '.spec.readOnlyRootFilesystem = "true"' \
  '.spec.command = ["sh"]' \
  '.spec.secretProjections += .spec.secretProjections' \
  '.spec.secretProjections[0].secretName = "../private"' \
  '.spec.secretProjections[0].namespace = "other"' \
  '.spec.secretProjections[0].optional = true' \
  '.spec.secretProjections[0].items = []' \
  '.spec.secretProjections[0].items += .spec.secretProjections[0].items' \
  '.spec.secretProjections[0].items += [{key:"address",path:"different"}]' \
  '.spec.secretProjections[0].items += [{key:"different",path:"company-address"}]' \
  '.spec.secretProjections[0].items[0] |= del(.key)' \
  '.spec.secretProjections[0].items[0] |= del(.path)' \
  '.spec.secretProjections[0].items[0].path = "../private"' \
  '.spec.secretProjections[0].items[0].path = ".hidden"' \
  '.spec.secretProjections[0].items[0].mode = 511' \
  '.spec.secretProjections[0].items[0].key = "a/b"' \
  '.spec.secretProjections[0].items = [range(0;9)|{key:("k"+tostring),path:("p"+tostring)}]' \
  '.spec.secretProjections[0].items[0].path = ("x" * 65)' \
  '.spec.secretProjections[0] |= del(.items)' \
  '.spec.secretProjections[0] |= del(.secretName)' \
  '.spec.secretProjections = null'; do
  expect_mutation invalid "$mutation" "$enabled"
done
expect_mutation valid '.spec.args=["é" * 128]' "$enabled"
expect_mutation valid '.spec.args=[range(0;32)|("x" * 256)]' "$enabled"
expect invalid "$valid $enabled"
expect invalid "$valid {PRIVATE-FIXTURE-VALUE"
expect invalid '{PRIVATE-FIXTURE-VALUE'
expect_mutation invalid '.unexpected="PRIVATE-FIXTURE-VALUE"' "$valid"
expect invalid "${valid%\}} ,\"spec\":{\"name\":\"fixture\",\"image\":\"registry.k8s.io/pause:3.10.2\",\"host\":\"fixture.invalid\"}}"
expect invalid '{"apiVersion":"kro.run/v1alpha1","kind":"WebApp","metadata":{"name":"fixture"},"spec":{"name":"fixture","image":"registry.k8s.io/pause:3.10.2","host":"fixture.invalid","runAsUser":0,"runAsUser":65532}}'
# Exercise the real Go launcher from a different physical working directory.
caller="$work/caller with spaces"
mkdir "$caller"
printf '%s\n' "$valid" >"$caller/fixture.json"
printf '%s\n' "$valid" >"$caller/input with spaces.json"
printf '%s\n' "$valid" >"$caller/-"
expect_path() {
  local wanted="$1" input="$2" rc=0
  (cd -- "$caller" && bash "$check" "$input" <<<"$valid") >"$work/out" 2>"$work/error" || rc=$?
  if { [ "$wanted" = valid ] && [ "$rc" -ne 0 ]; } || { [ "$wanted" = invalid ] && [ "$rc" -eq 0 ]; }; then
    echo "FAIL: caller-path control $passed expected $wanted (exit $rc)" >&2
    exit 1
  fi
  passed=$((passed + 1))
}
expect_path valid fixture.json
expect_path valid ./fixture.json
expect_path valid 'input with spaces.json'
expect_path valid "$caller/fixture.json"
expect_path valid ./-
expect_path valid -
expect_path invalid missing.json
echo "WebApp strict source inputs: $passed actual boundary controls passed."
