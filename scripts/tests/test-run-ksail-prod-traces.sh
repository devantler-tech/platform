#!/usr/bin/env bash
# The deploy sends KSail's traces to Coroot. That must never change what the deploy
# does: the command still runs, and its exit code still counts, when Coroot is away.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${repo_root}/scripts/run-ksail-prod.sh"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT

cat >"${tmp_dir}/ksail" <<'EOF'
#!/usr/bin/env bash
# The plan check has its own test; here the plan is always empty.
if [[ "$*" == *--dry-run* ]]; then
  printf '{"totalChanges":0,"inPlaceChanges":[],"rebootRequired":[],"recreateRequired":[],"rollingRecreate":[],"wipeRequired":[],"unknownBaseline":[],"requiresConfirmation":false}'
  exit 0
fi
printf 'ran %s\n' "$*"
printf 'endpoint=%s\n' "${OTEL_EXPORTER_OTLP_TRACES_ENDPOINT:-none}"
[[ "${OTEL_EXPORTER_OTLP_TRACES_HEADERS:-}" != 'x-api-key=fixture-value' ]] || printf 'header set\n'
exit "${FAKE_KSAIL_EXIT:-0}"
EOF
cat >"${tmp_dir}/kubectl" <<'EOF'
#!/usr/bin/env bash
# The plan check reads the servers' versions; it has its own test.
if [[ "$*" == *'get nodes -o json' ]]; then
  printf '{"items":[{"status":{"nodeInfo":{"osImage":"Talos (%s)"}}}]}' "$(yq -r .spec.cluster.talos.version ksail.prod.yaml)"
  exit 0
fi
printf '%s\n' "$*" >>"${FAKE_CALLS}"
case "$*" in
  *"get secret coroot-api-key"*"{{.data.${EXPECTED_FIELD} | base64decode}}"*)
    [[ "${FAKE_SECRET:-present}" == present ]] || exit 1
    printf 'fixture-value'
    ;;
  *"port-forward service/coroot-coroot :8080")
    [[ "${FAKE_FORWARD:-up}" == up ]] || exit 1
    printf '%s\n' "$$" >"${FAKE_FORWARD_PID}"
    printf 'Forwarding from 127.0.0.1:43210 -> 8080\nForwarding from [::1]:43210 -> 8080\n'
    exec sleep 60
    ;;
  *) exit 91 ;;
esac
EOF
chmod +x "${tmp_dir}/ksail" "${tmp_dir}/kubectl"
# The field name comes from the manifest that gives Coroot the same key.
EXPECTED_FIELD="$(yq -er '.spec.apiKeySecret.key' \
  "${repo_root}/k8s/providers/hetzner/infrastructure/coroot/patches/enable-ha.yaml")"
export EXPECTED_FIELD
export PATH="${tmp_dir}:${PATH}" FAKE_CALLS="${tmp_dir}/calls" FAKE_FORWARD_PID="${tmp_dir}/pid"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

run() {
  : >"${FAKE_CALLS}"
  rm -f "${FAKE_FORWARD_PID}"
  (cd "${repo_root}" && bash "${script}" cluster update)
}

# Off unless the deploy asks for it.
output="$(run)"
[[ "${output}" == *'ran --config ksail.prod.yaml cluster update'*'endpoint=none'* ]] || fail 'the plain command changed'
[[ ! -s "${FAKE_CALLS}" ]] || fail 'kubectl was called without the switch'

export KSAIL_PROD_TRACES=true
output="$(run)"
[[ "${output}" == *'endpoint=http://127.0.0.1:43210/v1/traces'*'header set'* ]] || fail 'the trace address or key is missing'
[[ "${output%%fixture-value*}" == *'::add-mask::' ]] || fail 'the key is not masked first'
if kill -0 "$(<"${FAKE_FORWARD_PID}")" 2>/dev/null; then fail 'the connection outlived the command'; fi

code=0
FAKE_KSAIL_EXIT=7 run >/dev/null || code=$?
[[ "${code}" == 7 ]] || fail "a failed command returned ${code}, expected 7"

for broken in FAKE_SECRET=gone FAKE_FORWARD=down; do
  output="$(export "${broken?}" && run)" || fail "${broken} failed the command"
  [[ "${output}" == *'No trace of this command'*'ran --config'*'endpoint=none'* ]] || fail "${broken} was not handled"
done

# The API wait is shortened only when KSail printed nothing but "No changes detected".
cat >"${tmp_dir}/ksail" <<'EOF'
#!/usr/bin/env bash
# The plan check has its own test; here the plan is always empty.
if [[ "$*" == *--dry-run* ]]; then
  printf '{"totalChanges":0,"inPlaceChanges":[],"rebootRequired":[],"recreateRequired":[],"rollingRecreate":[],"wipeRequired":[],"unknownBaseline":[],"requiresConfirmation":false}'
  exit 0
fi
printf '%b' "${FAKE_KSAIL_OUTPUT}"
[[ -z "${FAKE_KSAIL_STDERR:-}" ]] || printf '%b' "${FAKE_KSAIL_STDERR}" >&2
exit "${FAKE_KSAIL_EXIT:-0}"
EOF
export GITHUB_OUTPUT="${tmp_dir}/github-output"
config="⏳ Load config...\n► loading ksail config\n► '/work/ksail.prod.yaml' found\n✔ config loaded\n\n  ✓ No stray floating IPs labelled for this cluster\n"
none='\033[36mℹ No changes detected\033[0m\n'
unchanged() {
  : >"${GITHUB_OUTPUT}"
  code=0
  FAKE_KSAIL_OUTPUT="$1" run >/dev/null 2>&1 || code=$?
  grep -Fxq 'unchanged=true' "${GITHUB_OUTPUT}"
}
unchanged "${config}${none}" || fail 'an update without changes was not recognised'
if unchanged "${config}ℹ Detected 1 configuration changes:\n✔ applied 1 changes successfully\n"; then fail 'a change was missed'; fi
if unchanged "${config}✔ distribution upgraded to pinned version v1.2.3\n${none}"; then fail 'an upgrade before the last line was missed'; fi
if unchanged "${config}"; then fail 'missing output counted as no change'; fi
if FAKE_KSAIL_STDERR='⚠ something\n' unchanged "${config}${none}"; then fail 'a warning was ignored'; fi
if FAKE_KSAIL_EXIT=7 unchanged "${config}${none}"; then fail 'a failed update counted as no change'; fi
[[ "${code}" == 7 ]] || fail "a failed update returned ${code}, expected 7"

printf 'PASS: tracing never changes the deploy, and only a real no-change update shortens the API wait\n'
