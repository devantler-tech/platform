#!/usr/bin/env bash
set -euo pipefail
umask 077

base=http://runtime-fixture.runtime-fixture.svc.cluster.local
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
request=(curl --disable --noproxy '*' --proto '=http' --silent --show-error --connect-timeout 3 --max-time 10)

# Pages must be available at their final URL without following a redirect.
get_ok() {
  local status
  status=$("${request[@]}" --output "$2" --write-out '%{http_code}' "$base$1")
  if [[ "$status" != 200 ]]; then
    printf 'FAIL: %s returned HTTP %s\n' "$1" "$status" >&2
    return 1
  fi
}
get_ok /healthz "$work/health"
printf 'ok\n' >"$work/expected-health"
cmp -s "$work/health" "$work/expected-health"
echo 'PASS: the deployed WebApp answers through its Service'

for path in /company/ /da/company/; do
  get_ok "$path" "$work/page"
  grep -Fq 'Example &amp; Partners Road 1' "$work/page"
  grep -Fq '1234 Exampletown' "$work/page"
  if grep -Fq '__BUSINESS_ADDRESS_LINE_' "$work/page"; then
    echo "FAIL: $path contains an unresolved disclosure slot" >&2
    exit 1
  fi
  printf 'PASS: %s renders the fixture disclosure\n' "$path"
done

status=$("${request[@]}" --dump-header "$work/headers" --output /dev/null --write-out '%{http_code}' "$base/portal/")
if [[ "$status" != 404 ]] || ! grep -Eiq '^Cache-Control:[[:space:]]*no-store([[:space:]]*,|[[:space:]]*$)' "$work/headers" || grep -iq '^Location:' "$work/headers"; then
  echo 'FAIL: the deployed WebApp did not refuse the private path' >&2
  exit 1
fi
echo 'PASS: the private path is unavailable through the public WebApp Service'
