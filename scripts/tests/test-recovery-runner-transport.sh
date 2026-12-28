#!/usr/bin/env bash
# Linux socket-activation fixture using the real relay and request grammar.
set -Eeuo pipefail
umask 077
stage=configuration
fail() {
  printf 'Recovery transport fixture failed during %s at line %s\n' "$stage" "$1" >&2
  exit 1
}
trap 'fail "$LINENO"' ERR
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
runtime=${RECOVERY_TEST_RUNTIME_ROOT:-$root}
examples="$runtime/docs/dr/examples/independent-recovery"
netcat=${RECOVERY_TEST_NETCAT:-/usr/bin/nc}
wireguard=no
fixture_root=/tmp
if [[ $# == 1 && $1 == --wireguard ]]; then
  wireguard=yes
  fixture_root=/run
else
  [[ $# == 0 ]]
fi
fixture=$(mktemp -d "$fixture_root/recovery-transport.XXXXXXXX")
runner_namespace=() caller_namespace=()
if [[ "$wireguard" == yes ]]; then
  # Join only the network namespaces. The socket listener and SSH relay use
  # the same private runtime mount, as they do on the deployed runner.
  runner_namespace=(nsenter --net=/run/netns/runner)
  caller_namespace=(nsenter --net=/run/netns/caller)
fi
listener='' peer='' ssh_listener='' signer='' issuer_signer='' tls_listener=''
cleanup() {
  if [[ -n "$peer" ]]; then kill "$peer" 2>/dev/null || true; fi
  if [[ -n "$listener" ]]; then kill "$listener" 2>/dev/null || true; fi
  if [[ -n "$ssh_listener" ]]; then kill "$ssh_listener" 2>/dev/null || true; fi
  if [[ -n "$signer" ]]; then kill "$signer" 2>/dev/null || true; fi
  if [[ -n "$issuer_signer" ]]; then kill "$issuer_signer" 2>/dev/null || true; fi
  if [[ -n "$tls_listener" ]]; then kill "$tls_listener" 2>/dev/null || true; fi
  rm -rf -- "$fixture"
}
trap cleanup EXIT
wait_for() {
  local test=$1 path=$2
  for _ in {1..300}; do
    test "$test" "$path" && return 0
    sleep .05
  done
  printf 'Timed out waiting for fixture state %s\n' "${path##*/}" >&2
  return 1
}

issue_fixture_certificates() {
  local issuer_fingerprint caller_fingerprint result enrollment
  local helper="$examples/issue-trigger-certificate.sh"
  mkdir -- "$fixture/issued"
  issuer_fingerprint=$(ssh-keygen -l -E sha256 -f "$fixture/issuer.pub" | awk '{print $2}')
  caller_fingerprint=$(ssh-keygen -l -E sha256 -f "$fixture/caller.pub" | awk '{print $2}')
  jq -n --arg issuer "$issuer_fingerprint" --arg caller "$caller_fingerprint" \
    '{issuer_fingerprint:$issuer,caller_fingerprint:$caller,caller_ipv4:"10.76.0.3"}' >"$fixture/enrollment.json"
  jq '.caller_ipv4 = "10.76.0.4"' "$fixture/enrollment.json" >"$fixture/other-source.json"

  /usr/bin/ssh-agent -D -a "$fixture/issuer.sock" >"$fixture/issuer.log" 2>&1 &
  issuer_signer=$!
  wait_for -S "$fixture/issuer.sock"
  SSH_AUTH_SOCK="$fixture/issuer.sock" ssh-add -q -k "$fixture/issuer"
  rm -- "$fixture/issuer"
  if result=$(SSH_AUTH_SOCK="$fixture/issuer.sock" bash "$helper" "$fixture/issuer.pub" "$fixture/issuer.pub" \
    "$fixture/enrollment.json" "$fixture/issued/rejected.pub" 2>&1); then fail "$LINENO"; fi
  [[ "$result" == 'RECOVERY_TRIGGER_CERT=REFUSED reason=caller_key' && ! -e "$fixture/issued/rejected.pub" ]]
  if result=$(SSH_AUTH_SOCK="$fixture/absent.sock" bash "$helper" "$fixture/issuer.pub" "$fixture/caller.pub" \
    "$fixture/enrollment.json" "$fixture/issued/rejected.pub" 2>&1); then fail "$LINENO"; fi
  [[ "$result" == 'RECOVERY_TRIGGER_CERT=REFUSED reason=signer' && ! -e "$fixture/issued/rejected.pub" ]]
  for enrollment in other-source enrollment; do
    result=$(SSH_AUTH_SOCK="$fixture/issuer.sock" bash "$helper" "$fixture/issuer.pub" "$fixture/caller.pub" \
      "$fixture/$enrollment.json" "$fixture/issued/candidate.pub")
    [[ "$result" == 'RECOVERY_TRIGGER_CERT=ISSUED' ]]
    if [[ "$enrollment" == other-source ]]; then
      cp "$fixture/issued/candidate.pub" "$fixture/wrong-source-cert.pub"
    fi
  done
  mv "$fixture/issued/candidate.pub" "$fixture/caller-cert.pub"
  install -d -m 755 "$fixture/public"
  result=$(SSH_AUTH_SOCK="$fixture/issuer.sock" bash "$helper" "$fixture/issuer.pub" "$fixture/caller.pub" \
    "$fixture/enrollment.json" "$fixture/public/trigger-cert.pub" --publish-public)
  [[ "$result" == 'RECOVERY_TRIGGER_CERT=ISSUED' &&
    $(stat -c %a "$fixture/public/trigger-cert.pub") == 644 ]]
  kill "$issuer_signer"
  wait "$issuer_signer" 2>/dev/null || true
  issuer_signer=''
}

configure_ssh() {
  local ssh_user ssh_uid ssh_gid ssh_shell key
  IFS=: read -r ssh_user _ ssh_uid ssh_gid _ _ ssh_shell < <(getent passwd "${SUDO_USER:-1000}")
  [[ "$ssh_user" =~ ^[a-z_][a-z0-9_-]*$ && $ssh_uid -gt 0 && $ssh_gid -gt 0 && -x "$ssh_shell" ]]
  grep -Fxq -- "$ssh_shell" /etc/shells
  chmod 0711 "$fixture"
  # Match the deployed socket's root owner and the SSH relay's group access.
  chown "0:$ssh_gid" "$fixture/request.sock"
  chmod 0660 "$fixture/request.sock"
  printf 'platform-recovery-trigger\n' >"$fixture/principals"
  chmod 0644 "$fixture/principals" "$fixture/agent-session.sh" "$fixture/recovery-protocol.shlib"
  for key in host issuer caller; do
    ssh-keygen -q -t ed25519 -N '' -f "$fixture/$key"
  done
  ssh-keygen -q -s "$fixture/issuer" -I wrong -n other-fixture -V -1m:+5m "$fixture/caller.pub"
  mv "$fixture/caller-cert.pub" "$fixture/wrong-cert.pub"
  ssh-keygen -q -s "$fixture/issuer" -I expired -n platform-recovery-trigger -V -10m:-5m "$fixture/caller.pub"
  mv "$fixture/caller-cert.pub" "$fixture/expired-cert.pub"
  issue_fixture_certificates
  printf 'platform-recovery %s\n' "$(<"$fixture/host.pub")" >"$fixture/known_hosts"
  printf 'platform-recovery %s\n' "$(<"$fixture/issuer.pub")" >"$fixture/wrong_known_hosts"

  {
    printf 'HostKey %s/host\nPidFile %s/sshd.pid\n' "$fixture" "$fixture"
    sed -e 's/^ListenAddress .*/ListenAddress 10.76.0.1/' \
      -e "s/^AllowUsers .*/AllowUsers $ssh_user/" \
      -e "s|/etc/platform-recovery/agent-ca.pub|$fixture/issuer.pub|" \
      -e "s|/etc/platform-recovery/agent.principals|$fixture/principals|" \
      -e "s|/etc/platform-recovery/agent-session.sh|$fixture/agent-session.sh|" "$examples/agent-sshd.conf"
  } >"$fixture/sshd.conf"
  sed -e 's/^  HostName .*/  HostName 10.76.0.1/' \
    -e "s/^  User .*/  User $ssh_user/" \
    -e "s|/etc/platform-recovery-agent/known_hosts|$fixture/known_hosts|" \
    -e "s|/etc/platform-recovery-agent/trigger.pub|$fixture/caller.pub|" \
    -e "s|/run/platform-recovery-agent/|$fixture/|" "$examples/agent-ssh.conf" >"$fixture/ssh_config"

  "${caller_namespace[@]}" /usr/bin/ssh-agent -D -a "$fixture/identity.sock" >"$fixture/signer.log" 2>&1 &
  signer=$!
  wait_for -S "$fixture/identity.sock"
  SSH_AUTH_SOCK="$fixture/identity.sock" ssh-add -q -k "$fixture/caller"
  rm -- "$fixture/caller"
  "${runner_namespace[@]}" /usr/sbin/sshd -D -e -f "$fixture/sshd.conf" >"$fixture/sshd.log" 2>&1 &
  ssh_listener=$!
  wait_for -f "$fixture/sshd.pid"
}

ssh_refuses() {
  local code=0 before=absent after=absent
  if [[ -e "$fixture/provider-writes" ]]; then before=$(sha256sum "$fixture/provider-writes"); fi
  timeout 10s "${caller_namespace[@]}" ssh -F "$fixture/ssh_config" -o "CertificateFile=$fixture/caller-cert.pub" "$@" platform-recovery \
    <"$fixture/request" >"$fixture/ssh.stdout" 2>"$fixture/ssh.stderr" || code=$?
  if [[ -e "$fixture/provider-writes" ]]; then after=$(sha256sum "$fixture/provider-writes"); fi
  [[ "$code" == 255 && ! -s "$fixture/ssh.stdout" && "$before" == "$after" ]]
}

exercise_certificate_fetch() {
  local result expected='{"status":"target_staged","generation_sha256":"'"$generation"'"}'
  local url=https://127.0.0.1:24443/trigger-cert.pub
  mkdir "$fixture/caller-runtime" "$fixture/caller-config"
  cp "$fixture/ssh_config" "$fixture/caller-config/ssh_config"
  sed -e "s|^config=.*|config=$fixture/caller-config|" -e "s|^runtime=.*|runtime=$fixture/caller-runtime|" \
    "$examples/request-recovery.sh" >"$fixture/request-recovery.sh"
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=fixture \
    -addext subjectAltName=IP:127.0.0.1 -keyout "$fixture/tls.key" \
    -out "$fixture/tls.pem" >"$fixture/https.log" 2>&1
  (
    cd "$fixture/public"
    exec "${caller_namespace[@]}" openssl s_server -accept 127.0.0.1:24443 -WWW -quiet \
      -cert "$fixture/tls.pem" -key "$fixture/tls.key"
  ) >>"$fixture/https.log" 2>&1 &
  tls_listener=$!
  for _ in {1..100}; do
    if "${caller_namespace[@]}" "$netcat" -z -w 1 127.0.0.1 24443; then break; fi
    sleep .05
  done
  printf '%s\n' "$url" >"$fixture/caller-config/issuer-url"
  cp "$fixture/tls.pem" "$fixture/caller-config/issuer-ca.pem"
  local -a caller=("${caller_namespace[@]}" /bin/bash "$fixture/request-recovery.sh")
  [[ $("${caller[@]}" <"$fixture/request") == "$expected" ]]
  [[ $("${caller[@]}" <"$fixture/request") == "$expected" ]]
  mv "$fixture/caller-config/issuer-ca.pem" "$fixture/unused-ca.pem"
  if result=$("${caller[@]}" <"$fixture/request"); then fail "$LINENO"; fi
  [[ "$result" == '{"status":"refused","reason":"trigger_certificate_unavailable"}' ]]
  mv "$fixture/unused-ca.pem" "$fixture/caller-config/issuer-ca.pem"
  printf 'invalid certificate\n' >"$fixture/public/trigger-cert.pub"
  if result=$("${caller[@]}" <"$fixture/request"); then fail "$LINENO"; fi
  [[ "$result" == '{"status":"refused","reason":"trigger_certificate_unavailable"}' ]]
  printf '%s\n' 'http://127.0.0.1:24443/trigger-cert.pub' >"$fixture/caller-config/issuer-url"
  if result=$("${caller[@]}" <"$fixture/request"); then fail "$LINENO"; fi
  [[ "$result" == '{"status":"refused","reason":"caller_configuration"}' &&
    $(<"$fixture/provider-writes") == create && -z $(ls -A "$fixture/caller-runtime") ]]
  printf 'The caller fetched a public certificate over private TLS, then replayed one digest without another write.\n'
}

mkdir -- "$fixture/install" "$fixture/install/scripts" "$fixture/config"
printf '2026-01-02T03:04:05Z\n' >"$fixture/config/incident-cutoff-utc"
sed -e "s|/run/platform-recovery-agent/request.sock|$fixture/request.sock|" \
  -e "s|/usr/bin/nc|$netcat|" "$examples/agent-session.sh" >"$fixture/agent-session.sh"
sed -e "s|^config=.*|config=$fixture/config|" \
  -e "s|^install=.*|install=$fixture/install|" \
  -e "s|^incident=.*|incident=$fixture/incident|" "$examples/runner-session.sh" >"$fixture/runner-session.sh"
cp -- "$examples/recovery-protocol.shlib" "$fixture/"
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
  for _ in {1..600}; do
    [[ -e "$fixture/resume" ]] && break
    sleep .05
  done
  [[ -e "$fixture/resume" ]]
  touch "$fixture/completed"
fi
if [[ -f "$fixture/review-reason" ]]; then
  printf '{"status":"operator_review_required","generation_sha256":"%s","reason":"%s"}\n' "$6" "$(<"$fixture/review-reason")"
  exit 1
elif [[ -e "$fixture/unknown-refusal" ]]; then
  printf '%s\n' '{"status":"refused","reason":"synthetic_private_diagnostic"}'
  exit 1
elif [[ -e "$fixture/unsafe-response" ]]; then
  printf 'synthetic unsafe content\n'
else
  printf '{"status":"target_staged","generation_sha256":"%s"}\n' "$6"
fi
WORKER
stage=socket_admission
# The socket listener and its SSH relay share the runner network namespace.
"${runner_namespace[@]}" systemd-socket-activate --listen="$fixture/request.sock" --accept --inetd \
  /usr/bin/env -i PATH=/usr/bin:/bin HOME=/var/empty /bin/bash "$fixture/runner-session.sh" \
  >"$fixture/listener.log" 2>&1 &
listener=$!
wait_for -S "$fixture/request.sock"
invalid='{"status":"refused","reason":"invalid_request"}'
probe=''
for _ in {1..100}; do
  # A bound socket can exist before the activation process starts listening.
  probe_status=0
  probe=$(printf 'invalid\n' |
    timeout 1s "${runner_namespace[@]}" "$netcat" -N -U "$fixture/request.sock" 2>"$fixture/probe.stderr") || probe_status=$?
  if [[ "$probe" == "$invalid" ]]; then break; fi
  sleep .05
done
if [[ "$probe" != "$invalid" ]]; then
  printf 'Socket admission probe exit status %d\n' "$probe_status" >&2
  if [[ -z "$probe" ]]; then
    printf 'Socket admission probe received no receipt\n' >&2
  elif [[ "$probe" == '{"status":"refused","reason":"runner_configuration"}' ]]; then
    printf 'Socket admission probe rejected runner configuration\n' >&2
  else
    printf 'Socket admission probe received an unexpected receipt\n' >&2
  fi
  grep -Eioh 'permission denied|access denied|connection refused|no such file or directory|operation not permitted' \
    "$fixture/probe.stderr" "$fixture/listener.log" | sort -u >&2 || :
  fail "$LINENO"
fi

generation=$(printf '%064d' 1)
printf '%s\n' "$generation" >"$fixture/request"

stage=oversized_request
# Probe the worker with its original socket owner before handing the socket to SSH.
# Leave the write side open and require a reply before the worker's read timeout.
printf '%s\nx' "$generation" >"$fixture/oversize"
oversized=$(timeout 4s "${runner_namespace[@]}" "$netcat" -U "$fixture/request.sock" <"$fixture/oversize")
[[ "$oversized" == "$invalid" ]]
[[ ! -e "$fixture/provider-writes" ]]

relay=(bash "$fixture/agent-session.sh")
disconnect=("$netcat" -N -U "$fixture/request.sock")
if [[ "$wireguard" == yes ]]; then
  stage=ssh_setup
  configure_ssh
  stage=ssh_forwarding
  ssh_refuses -W 10.76.0.1:2222
  grep -Fq 'administratively prohibited' "$fixture/ssh.stderr"
  if ip netns exec target "$netcat" -z -w 2 10.76.0.1 2222 ||
    ip netns exec caller "$netcat" -z -w 2 198.51.100.1 2222; then fail "$LINENO"; fi
  relay=("${caller_namespace[@]}" ssh -F "$fixture/ssh_config" -o "CertificateFile=$fixture/caller-cert.pub" platform-recovery)
  disconnect=("${relay[@]}")
fi
request() { timeout 10s "${relay[@]}" <"$fixture/request"; }
stage=request_admission
if result=$(printf 'invalid\n' | timeout 10s "${relay[@]}"); then fail "$LINENO"; fi
[[ "$result" == "$invalid" ]]

stage=disconnect_replay
"${disconnect[@]}" <"$fixture/request" >"$fixture/disconnect.stdout" 2>"$fixture/disconnect.stderr" &
peer=$!
if ! wait_for -s "$fixture/provider-writes"; then
  grep -Eo '^(\{"status":"refused","reason":"(invalid_request|runner_unavailable|runner_receipt_unavailable)"\})$' \
    "$fixture/disconnect.stdout" >&2 || :
  grep -Eio 'permission denied|connection refused|connection timed out|host key verification failed' \
    "$fixture/disconnect.stderr" | sort -u >&2 || :
  fail "$LINENO"
fi
kill "$peer"
wait "$peer" 2>/dev/null || true
peer=
if result=$(request); then fail "$LINENO"; fi
[[ "$result" == '{"status":"in_progress","generation_sha256":"'"$generation"'"}' ]]
touch "$fixture/resume"
wait_for -f "$fixture/completed"
flock -w 5 "$fixture/worker.lock" true
[[ $(request) == '{"status":"target_staged","generation_sha256":"'"$generation"'"}' ]]
[[ $(<"$fixture/provider-writes") == create ]]

if [[ "$wireguard" == yes ]]; then
  stage=certificate_fetch
  exercise_certificate_fetch
fi

stage=review_receipt
for reason in flux_operator_rollout flux_controller_readiness; do
  printf '%s\n' "$reason" >"$fixture/review-reason"
  if result=$(request); then fail "$LINENO"; fi
  [[ "$result" == '{"status":"operator_review_required","generation_sha256":"'"$generation"'","reason":"'"$reason"'"}' ]]
done
printf '%s\n' synthetic_private_diagnostic >"$fixture/review-reason"
if result=$(request); then fail "$LINENO"; fi
[[ "$result" == '{"status":"refused","reason":"runner_receipt_unavailable"}' ]]
rm -- "$fixture/review-reason"
touch "$fixture/unknown-refusal"
if result=$(request); then fail "$LINENO"; fi
[[ "$result" == '{"status":"refused","reason":"runner_receipt_unavailable"}' ]]
rm -- "$fixture/unknown-refusal"
touch "$fixture/unsafe-response"
if result=$(request); then fail "$LINENO"; fi
[[ "$result" == '{"status":"refused","reason":"runner_receipt_unavailable"}' ]]
printf 'Socket-activated recovery finished after disconnect and replayed the receipt without another write.\n'

if [[ "$wireguard" == yes ]]; then
  # Finish authorized requests before successive denials trigger per-source SSH throttling.
  stage=ssh_host_key
  ssh_refuses -o "UserKnownHostsFile=$fixture/wrong_known_hosts"
  grep -Fq 'Host key verification failed' "$fixture/ssh.stderr"
  for certificate in wrong expired wrong-source; do
    stage="ssh_certificate_$certificate"
    # Use the same signer with only the candidate certificate available.
    mv "$fixture/caller-cert.pub" "$fixture/valid-cert.pub"
    cp "$fixture/$certificate-cert.pub" "$fixture/caller-cert.pub"
    ssh_refuses
    grep -Fq 'Permission denied (publickey)' "$fixture/ssh.stderr"
    mv "$fixture/valid-cert.pub" "$fixture/caller-cert.pub"
  done
  printf 'Private SSH rejected the wrong host key, invalid certificates, forwarding and direct access.\n'
fi
