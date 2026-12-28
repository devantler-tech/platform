#!/usr/bin/env bash
# Exercise both installed entry points with local, credential-free transports.
set -Eeuo pipefail
umask 077
root=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd -P)
examples="$root/docs/dr/examples/independent-recovery"
fixture=$(mktemp -d)
trap 'rm -rf -- "$fixture"' EXIT
cd "$fixture"
mkdir caller runtime
printf 'https://issuer.invalid/trigger-cert.pub\n' >caller/issuer-url
touch socket
# Replace Linux path and file checks only in the two disposable wrappers.
sed -e 's|^config=.*|config=caller|' -e 's|^runtime=.*|runtime=runtime|' \
  -e 's|/usr/bin/curl|/bin/bash ./issuer|' -e 's|/usr/bin/ssh-keygen|/usr/bin/true|' \
  -e 's|/usr/bin/ssh|/bin/bash ./transport|' \
  "$examples/request-recovery.sh" >caller.sh
# shellcheck disable=SC2016 # Match the literal socket variable in the installed relay.
sed -e 's|^socket=.*|socket=socket|' -e 's|-S "$socket"|-f "$socket"|' \
  -e 's|/usr/bin/nc|/bin/bash ./transport|' "$examples/agent-session.sh" >relay.sh
if grep -Eq '/usr/bin/(ssh|nc|curl)' caller.sh relay.sh; then exit 1; fi
cp "$examples/recovery-protocol.shlib" .
cat >stat <<'STAT'
#!/bin/sh
case "$*" in
  '-c %a -- runtime') echo 700 ;;
  '-f -c %T -- runtime') echo tmpfs ;;
  '-c %s -- '*) echo 40 ;;
  *) exit 1 ;;
esac
STAT
chmod 700 stat
export PATH="$fixture:$PATH"
cat >issuer <<'ISSUER'
set -eu
touch contacted
while [[ $# -gt 1 ]]; do
  if [[ $1 == --output ]]; then printf 'fixture\n' >"$2"; exit; fi
  shift
done
exit 1
ISSUER
cat >transport <<'TRANSPORT'
set -eu
touch contacted
cat >received
printf 'synthetic diagnostic\n' >&2
cat response
exit "$(<code)"
TRANSPORT
generation=$(printf '%064d' 1)
other=$(printf '%064d' 2)
printf '%s\n' "$generation" >valid
passed=0
check() {
  local mode=$1 want=$2 expected=$3 rc=0
  rm -f contacted received
  printf '%s\n' "$expected" >expected
  bash "./$mode.sh" <request >observed 2>diagnostics || rc=$?
  if [[ $rc != "$want" || -s diagnostics ]] || ! cmp -s observed expected; then
    printf 'Recovery protocol failure on %s at fixture line %s\n' "$mode" "${BASH_LINENO[0]}" >&2
    exit 1
  fi
  if [[ $expected == '{"status":"refused","reason":"invalid_request"}' ]]; then
    [[ ! -e contacted && ! -e received ]]
  else
    cmp -s valid received
  fi
  [[ -z $(ls -A runtime) ]]
  passed=$((passed + 1))
}
exchange() {
  local expected=$1 status=$2
  printf '0\n' >code
  check relay "$status" "$expected"
  printf '%s\n' "$status" >code
  check caller "$status" "$expected"
}
bad='{"status":"refused","reason":"runner_receipt_unavailable"}'
ok='{"status":"target_staged","generation_sha256":"'"$generation"'"}'
cp valid request
printf '%s\n' '{"status":"refused","reason":"synthetic_private_diagnostic"}' >response
exchange "$bad" 1
for status in bootstrap_verified target_staged images_staged restored_held private_workloads_ready private_workloads_stopped in_progress operator_review_required; do
  rc=0
  case "$status" in in_progress | operator_review_required) rc=1 ;; esac
  receipt='{"status":"'"$status"'","generation_sha256":"'"$generation"'"}'
  printf '%s\n' "$receipt" >response
  exchange "$receipt" "$rc"
done
for reason in flux_operator_rollout flux_controller_readiness; do
  receipt='{"status":"operator_review_required","generation_sha256":"'"$generation"'","reason":"'"$reason"'"}'
  printf '%s\n' "$receipt" >response
  exchange "$receipt" 1
done
for reason in authorization archive_read_approval_required worker_receipt runner_configuration bootstrap_link_unavailable; do
  receipt='{"status":"refused","reason":"'"$reason"'"}'
  printf '%s\n' "$receipt" >response
  exchange "$receipt" 1
done
for value in "${ok/$generation/$other}" "${ok/target_staged/unexpected}" \
  "${ok%?},\"extra\":true}" 'synthetic diagnostic' "$ok"$'\n'"$ok" "$ok"$'\n' "$ok"$'\r'; do
  printf '%s\n' "$value" >response
  exchange "$bad" 1
done
printf '%s' "$ok" >response
exchange "$bad" 1
printf '%s\0\n' "$ok" >response
exchange "$bad" 1
printf '%512s\n' x >response
exchange "$bad" 1
: >response
exchange "$bad" 1
printf '%s\n' "$ok" >response
printf '1\n' >code
check caller 1 "$bad"
printf '255\n' >code
check caller 1 '{"status":"refused","reason":"runner_unavailable"}'
printf '0\n' >code
printf '%s\n' '{"status":"refused","reason":"authorization"}' >response
check caller 1 "$bad"
for mode in relay caller; do
  for format in '%s' '%s\n\n' '%s\0\n' '%s\nx' 'x%s\n'; do
    # shellcheck disable=SC2059
    printf "$format" "$generation" >request
    check "$mode" 1 '{"status":"refused","reason":"invalid_request"}'
  done
done
printf '%d isolated recovery protocol checks passed.\n' "$passed"
