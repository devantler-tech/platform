#!/usr/bin/env bash
set -euo pipefail

umask 077
scratch=$(mktemp -d)
api=https://api.github.com
repository=devantler-tech/platform
policy=.github/chainguard/github-broker-smoke.sts.yaml
broker="https://sts.platform.devantler.tech/sts/exchange?scope=$repository"
body="$scratch/response"
installation="$scratch/installation-header"
request=(curl --silent --show-error --connect-timeout 4 --max-time 10 --output "$body" --write-out '%{http_code}')

fail() {
  printf 'GITHUB_BROKER_SMOKE=FAIL check=%s\n' "$1" >&2
  exit 1
}

revoke() {
  local code
  code=$("${request[@]}" --request DELETE --header "@$installation" "$api/installation/token") || return
  [[ "$code" == 204 ]] || return 1
  rm -f "$installation"
}

cleanup() {
  local status=$?
  if [[ -s "$installation" ]] && ! revoke; then
    printf '%s\n' 'GITHUB_BROKER_SMOKE=FAIL check=revoke' >&2
    status=1
  fi
  rm -rf "$scratch"
  exit "$status"
}
trap cleanup EXIT

remember_token() {
  local token
  token=$(jq -er '.token | strings | select(test("^[A-Za-z0-9._-]+$"))' "$body" 2>/dev/null) || return
  printf 'Authorization: Bearer %s\n' "$token" >"$installation"
}

oidc=$(cat "$1")
[[ "$oidc" =~ ^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$ ]] || fail missing-identity
printf 'Authorization: Bearer %s\n' "$oidc" >"$scratch/oidc-header"

code=$("${request[@]}" --header "@$scratch/oidc-header" "$broker&identity=github-broker-smoke") || fail exchange
remember_token || fail exchange-token
[[ "$code" == 200 ]] || fail exchange-status

code=$("${request[@]}" --header "@$installation" "$api/repos/$repository/contents/$policy") || fail policy-read
[[ "$code" == 200 ]] || fail policy-read
jq -e --arg policy "$policy" '.path == $policy' "$body" >/dev/null || fail policy-read
code=$("${request[@]}" --header "@$installation" "$api/installation/repositories") || fail repository-scope
[[ "$code" == 200 ]] || fail repository-scope
jq -e --arg repository "$repository" '
  .total_count == 1 and [.repositories[].full_name] == [$repository]
' "$body" >/dev/null || fail repository-scope
code=$("${request[@]}" --header "@$installation" "$api/repos/$repository/actions/secrets/public-key") || fail permission-scope
[[ "$code" == 403 ]] || fail permission-scope
revoke || fail revoke
printf '%s\n' 'GITHUB_BROKER_SMOKE=PASS scope=policy'

code=$("${request[@]}" --header "@$scratch/oidc-header" "$broker&identity=github-broker-smoke-unmatched") || fail unmatched-policy
if remember_token; then
  fail issued-without-policy
fi
[[ "$code" == 404 ]] || fail unmatched-policy
jq -e '
  .message | strings | startswith("unable to find trust policy for ")
' "$body" >/dev/null || fail unmatched-policy
printf '%s\n' 'GITHUB_BROKER_SMOKE=PASS refusal=unmatched'

# Preserve the existing request-shape checks. The gateway's refusal has an
# empty body, unlike the broker's JSON policy refusal.
expect_gateway_refusal() {
  local code
  code=$("${request[@]}" "$@" "$broker&identity=github-broker-smoke") || fail gateway-refusal
  if remember_token; then
    fail unexpected-credential
  fi
  [[ "$code" == 404 && ! -s "$body" ]] || fail gateway-refusal
}
printf 'Authorization: x Bearer %s\n' "$oidc" >"$scratch/oidc-prefix"
printf 'Authorization: Bearer  %s\n' "$oidc" >"$scratch/oidc-spacing"
expect_gateway_refusal --header "@$scratch/oidc-prefix"
expect_gateway_refusal --header "@$scratch/oidc-spacing"
expect_gateway_refusal --header "@$scratch/oidc-header" --header 'Grpc-Metadata-Authorization: Bearer x.y.z'
printf '%s\n' 'GITHUB_BROKER_SMOKE=PASS refusal=shape'
