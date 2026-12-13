#!/usr/bin/env bash
# Linux socket-activation fixture using the real relay and request grammar.
set -euo pipefail
umask 077
trap 'printf "Recovery transport fixture failed at line %s\n" "$LINENO" >&2' ERR
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
runtime=${RECOVERY_TEST_RUNTIME_ROOT:-$root}
examples="$runtime/docs/dr/examples/independent-recovery"
netcat=${RECOVERY_TEST_NETCAT:-/usr/bin/nc}
fixture=$(mktemp -d /tmp/recovery-transport.XXXXXXXX)
listener='' peer=''
cleanup() {
  if [[ -n "$peer" ]]; then kill "$peer" 2>/dev/null || true; fi
  if [[ -n "$listener" ]]; then kill "$listener" 2>/dev/null || true; fi
  rm -rf -- "$fixture"
}
trap cleanup EXIT
wait_for() {
  local test=$1 path=$2
  for _ in {1..100}; do
    test "$test" "$path" && return 0
    sleep .05
  done
  printf 'Timed out waiting for fixture state %s\n' "${path##*/}" >&2
  return 1
}

mkdir -- "$fixture/install" "$fixture/install/scripts" "$fixture/config"
printf '2026-01-02T03:04:05Z\n' >"$fixture/config/incident-cutoff-utc"
sed -e "s|/run/platform-recovery-agent/request.sock|$fixture/request.sock|" \
  -e "s|/usr/bin/nc|$netcat|" "$examples/agent-session.sh" >"$fixture/agent-session.sh"
sed -e "s|^config=.*|config=$fixture/config|" \
  -e "s|^install=.*|install=$fixture/install|" \
  -e "s|^incident=.*|incident=$fixture/incident|" "$examples/runner-session.sh" >"$fixture/runner-session.sh"
cp -- "$runtime/scripts/recovery-request.sh" "$fixture/install/scripts/"
cat >"$fixture/install/scripts/dispatch-recovery.sh" <<'WORKER'
#!/usr/bin/env bash
set -euo pipefail
fixture="${BASH_SOURCE[0]%/*}/../.."
[[ $# == 6 && "$3" == 2026-01-02T03:04:05Z && "$RECOVERY_HETZNER_CALLS_APPROVED" == no &&
  "$RECOVERY_AWS_CALLS_APPROVED" == no && "$RECOVERY_ARCHIVE_READ_APPROVED" == no &&
  "$RECOVERY_MANAGED_TOOLS" == yes && ! -v RECOVERY_MIRROR_LOOPBACK ]]
if (: <&4) 2>/dev/null; then exit 2; fi
exec 9>"$fixture/worker.lock"
if ! flock -n 9; then
  printf '{"status":"in_progress","generation_sha256":"%s"}\n' "$6"
  exit 1
fi
if [[ ! -e "$fixture/completed" ]]; then
  printf 'create\n' >>"$fixture/provider-writes"
  for _ in {1..100}; do
    [[ -e "$fixture/resume" ]] && break
    sleep .05
  done
  [[ -e "$fixture/resume" ]]
  touch "$fixture/completed"
fi
if [[ -e "$fixture/unsafe-response" ]]; then
  printf 'synthetic unsafe content\n'
else
  printf '{"status":"target_staged","generation_sha256":"%s"}\n' "$6"
fi
WORKER
systemd-socket-activate --listen="$fixture/request.sock" --accept --inetd \
  /usr/bin/env -i PATH=/usr/bin:/bin HOME=/var/empty /bin/bash "$fixture/runner-session.sh" \
  >"$fixture/listener.log" 2>&1 &
listener=$!
wait_for -S "$fixture/request.sock"
invalid='{"status":"refused","reason":"invalid_request"}'
probe=''
for _ in {1..100}; do
  # A bound socket can exist before the activation process starts listening.
  if probe=$(printf 'invalid\n' | timeout 1s "$netcat" -N -U "$fixture/request.sock" 2>/dev/null) &&
    [[ "$probe" == "$invalid" ]]; then break; fi
  sleep .05
done
[[ "$probe" == "$invalid" ]]

generation=$(printf '%064d' 1)
printf '%s\n' "$generation" >"$fixture/request"
request() { timeout 10s bash "$fixture/agent-session.sh" <"$fixture/request"; }
if result=$(printf 'invalid\n' | bash "$fixture/agent-session.sh"); then exit 1; fi
[[ "$result" == "$invalid" ]]
# One byte beyond the valid frame exercises the size limit without leaving
# unread input for the socket to discard when the worker closes.
[[ $(printf '%s\nx' "$generation" | "$netcat" -N -U "$fixture/request.sock") == "$result" ]]
[[ ! -e "$fixture/provider-writes" ]]

"$netcat" -N -U "$fixture/request.sock" <"$fixture/request" >/dev/null &
peer=$!
wait_for -s "$fixture/provider-writes"
kill "$peer"
wait "$peer" 2>/dev/null || true
peer=
if result=$(request); then exit 1; fi
[[ "$result" == '{"status":"in_progress","generation_sha256":"'"$generation"'"}' ]]
touch "$fixture/resume"
wait_for -f "$fixture/completed"
flock -w 5 "$fixture/worker.lock" true
[[ $(request) == '{"status":"target_staged","generation_sha256":"'"$generation"'"}' ]]
[[ $(<"$fixture/provider-writes") == create ]]
touch "$fixture/unsafe-response"
if result=$(request); then exit 1; fi
[[ "$result" == '{"status":"refused","reason":"runner_receipt_unavailable"}' ]]
printf 'Socket-activated recovery finished after disconnect and replayed the receipt without another write.\n'
