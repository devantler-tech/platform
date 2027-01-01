#!/usr/bin/env bash
# Runs the script of the gateway-controller-recovery CronJob with a fake kubectl.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
source_dir="${repo_root}/k8s/providers/hetzner/infrastructure/controllers/gateway-controller-recovery"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT
mkdir "${tmp_dir}/bin"

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

yq -er '.spec.jobTemplate.spec.template.spec.containers[0].command[2]' \
  "${source_dir}/cron-job.yaml" >"${tmp_dir}/recovery.sh"
deployed_restart="$(yq -er \
  '.spec.jobTemplate.spec.template.spec.containers[0].env[] | select(.name == "RESTART" and (.value | tag == "!!str")) | .value' \
  "${source_dir}/cron-job.yaml")" || fail 'the job must declare RESTART as a string'

cat >"${tmp_dir}/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "${BOUNDED:-}" == true ]] || { printf 'unbounded kubectl call: %s\n' "$*" >&2; exit 91; }
# With this flag the real kubectl ignores the service account of the pod.
[[ "$*" != *--request-timeout* ]] || { printf 'kubectl would look for the API server on localhost\n' >&2; exit 93; }
case "$*" in
  "-n kube-system get pods -l io.cilium/app=operator --field-selector=status.phase=Running -o jsonpath="*)
    [[ "${9}" == 'jsonpath={range .items[*]}{.metadata.name}{":"}{.metadata.uid}{"\n"}{end}' ]] ||
      { printf 'pod list must return a name and UID for each pod\n' >&2; exit 95; }
    [[ "${FAIL_PODS:-}" != true ]] || exit 1
    cat "${CASE_DIR}/pods"
    ;;
  "-n kube-system logs "*" -c cilium-operator")
    cat "${CASE_DIR}/$4.log"
    ;;
  "get --raw /apis/gateway.networking.k8s.io/v1")
    [[ "${FAIL_API:-}" != true ]] || exit 1
    ;;
  "create --raw /api/v1/namespaces/kube-system/pods/"*"/eviction -f "*)
    name="${3#/api/v1/namespaces/kube-system/pods/}"
    name="${name%/eviction}"
    printf '%s\n' "${name}" >>"${CASE_DIR}/eviction-requests"
    requested_uid="$(jq -er '.deleteOptions.preconditions.uid | strings | select(length > 0)' "$5")"
    printf '%s\n' "${requested_uid}" >>"${CASE_DIR}/eviction-uids"
    jq -e --arg name "${name}" --arg uid "${requested_uid}" \
      '. == {apiVersion: "policy/v1", kind: "Eviction", metadata: {name: $name, namespace: "kube-system"},
             deleteOptions: {preconditions: {uid: $uid}}}' "$5" >/dev/null
    current_uid="${CURRENT_POD_UID:-$(awk -F ':' -v name="${name}" '$1 == name {print $2}' "${CASE_DIR}/pods")}"
    if [[ "${requested_uid}" != "${current_uid}" ]]; then
      printf 'pod UID precondition refused\n' >&2
      exit 1
    fi
    [[ "${FAIL_EVICTION:-}" != true ]] || exit 1
    printf '%s\n' "${name}" >>"${CASE_DIR}/accepted-evictions"
    ;;
  *)
    printf 'unexpected kubectl arguments: %s\n' "$*" >&2
    exit 92
    ;;
esac
EOF
cat >"${tmp_dir}/bin/timeout" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == 20 ]] || { printf 'unexpected time limit: %s\n' "$1" >&2; exit 94; }
shift
BOUNDED=true exec "$@"
EOF
chmod +x "${tmp_dir}/bin/kubectl" "${tmp_dir}/bin/timeout"

readonly healthy='level=info msg="Starting Controller" controller=gateway controllerGroup=gateway.networking.k8s.io'
# Written by Cilium 1.20.5 when the API server answered after 12 seconds.
readonly line_start='time=2026-12-25T14:04:20.325Z level=error msg="Required GatewayAPI resources are not found, please refer to docs for installation instructions" module=operator.operator-controlplane.leader-lifecycle.gateway-api error='
readonly broken="${line_start}"'"Get \"https://api.test:6443/apis/apiextensions.k8s.io/v1/customresourcedefinitions/gatewayclasses.gateway.networking.k8s.io\": net/http: TLS handshake timeout"'

# check <name> <expected exit code> <expected eviction requests> [VAR=value]...
# The case directory holds the pods and their logs.
check() {
  local name="$1" want="$2" requests="$3" code=0 actual_requests
  shift 3
  : >"${CASE_DIR}/eviction-requests"
  : >"${CASE_DIR}/eviction-uids"
  : >"${CASE_DIR}/accepted-evictions"
  env RESTART="${deployed_restart}" "$@" CASE_DIR="${CASE_DIR}" HOME="${CASE_DIR}" PATH="${tmp_dir}/bin:${PATH}" \
    sh "${tmp_dir}/recovery.sh" >"${CASE_DIR}/output" 2>&1 || code=$?
  [[ "${code}" == "${want}" ]] || fail "${name}: exit ${code}, want ${want}: $(<"${CASE_DIR}/output")"
  actual_requests="$(<"${CASE_DIR}/eviction-requests")"
  [[ "${actual_requests}" == "${requests}" ]] || fail "${name}: eviction requests '${actual_requests}', want '${requests}'"
  printf 'ok: %s\n' "${name}"
}

CASE_DIR="${tmp_dir}/case"
mkdir "${CASE_DIR}"
readonly operator_a_uid='7d7a132c-ad79-4ead-8756-d45ec3500ff7'
readonly operator_b_uid='d76d14d5-f981-4065-8e37-8947258a7b5e'
printf 'operator-a:%s\noperator-b:%s\n' "${operator_a_uid}" "${operator_b_uid}" >"${CASE_DIR}/pods"
printf '%s\n' "${healthy}" >"${CASE_DIR}/operator-a.log"
printf 'level=info msg="Waiting for leader election"\n' >"${CASE_DIR}/operator-b.log"
check 'healthy operators stay' 0 ''

printf '%s\n' "${broken}" >"${CASE_DIR}/operator-b.log"
check 'the second operator is evicted with its own UID when it fails' 0 'operator-b'

printf '%s\n' "${broken}" "${broken}" 'level=info msg="Initialization complete"' >"${CASE_DIR}/operator-a.log"
printf '%s\n' "${healthy}" >"${CASE_DIR}/operator-b.log"
check 'the broken operator is evicted once and the healthy operator stays' 0 'operator-a'
check "a broken operator is only reported while restarts are off" 1 "" RESTART=false
check 'a refused eviction fails the job' 1 'operator-a' FAIL_EVICTION=true

readonly replacement_uid='c157aa30-ad50-48bc-9d6f-2a557e62de7c'
check 'the API refuses a replacement at the same name' 1 'operator-a' CURRENT_POD_UID="${replacement_uid}"
[[ "$(<"${CASE_DIR}/eviction-uids")" == "${operator_a_uid}" ]] ||
  fail 'the single eviction request must carry the UID observed at discovery'
[[ ! -s "${CASE_DIR}/accepted-evictions" ]] || fail 'the replacement eviction was accepted'
[[ "$(<"${CASE_DIR}/output")" == *'pod UID precondition refused'* ]] ||
  fail 'the eviction failed before the API compared the pod UIDs'

check 'no eviction while the Gateway API does not answer' 1 '' FAIL_API=true
check 'an unreadable pod list fails the job' 1 '' FAIL_PODS=true

# Cilium writes the same line for causes that a restart cannot fix.
for cause in \
  'customresourcedefinitions.apiextensions.k8s.io \"tlsroutes.gateway.networking.k8s.io\" not found' \
  'CRD \"TLSRoute.gateway.networking.k8s.io\" does not have version \"v1\"' \
  'net/http: TLS handshake timeout\ncustomresourcedefinitions.apiextensions.k8s.io \"tlsroutes.gateway.networking.k8s.io\" not found'; do
  printf '%s"%s"\n' "${line_start}" "${cause}" >"${CASE_DIR}/operator-a.log"
  check "no eviction for: ${cause}" 1 ''
done

# An API server that is starting can refuse a request for a moment.
for cause in \
  'Unauthorized' \
  'net/http: TLS handshake timeout\nUnauthorized' \
  'customresourcedefinitions.apiextensions.k8s.io \"tlsroutes.gateway.networking.k8s.io\" is forbidden: User cannot get resource: clusterrole.rbac.authorization.k8s.io \"cilium-operator\" not found'; do
  printf '%s"%s"\n' "${line_start}" "${cause}" >"${CASE_DIR}/operator-a.log"
  check "eviction for: ${cause}" 0 'operator-a'
done
printf '%s\n' "${broken}" >"${CASE_DIR}/operator-a.log"

rm "${CASE_DIR}/operator-b.log"
check 'an unreadable log fails the job and does not hide the other pod' 1 'operator-a'

printf 'operator-a:\n' >"${CASE_DIR}/pods"
check 'a broken operator without a UID is never sent for eviction' 1 ''

printf 'operator-a:%s:extra\n' "${operator_a_uid}" >"${CASE_DIR}/pods"
check 'a broken operator with a malformed identity is never sent for eviction' 1 ''

printf 'operator-a::%s\n' "${operator_a_uid}" >"${CASE_DIR}/pods"
check 'an extra field cannot fill an empty UID column' 1 ''

: >"${CASE_DIR}/pods"
check 'no running operator fails the job' 1 ''

[[ "${deployed_restart}" == true ]] || fail 'the job must enable restarts'
printf 'ok: the job enables restarts\n'

# The job may read and evict pods in kube-system, and nothing else.
# kubectl logs needs `get` on the pod itself as well as on its log.
yq -o=json '.rules' "${source_dir}/role.yaml" | jq -e '. == [
  {apiGroups: [""], resources: ["pods"], verbs: ["get", "list"]},
  {apiGroups: [""], resources: ["pods/log"], verbs: ["get"]},
  {apiGroups: [""], resources: ["pods/eviction"], verbs: ["create"]}
]' >/dev/null || fail 'the Role grants something else than reading and evicting pods'
printf 'ok: the Role is limited to reading and evicting pods\n'

# The deploy check must look for the same line, or one of them is out of date.
line="$(sed -n "s/^failed_start='\(.*\)'$/\1/p" "${tmp_dir}/recovery.sh")"
[[ -n "${line}" && "${broken}" == *"${line}"* ]] || fail 'the job does not look for the line Cilium writes'
grep -Fqx "readonly failed_start='${line}'" "${repo_root}/scripts/verify-gateway-routes-applied.sh" ||
  fail 'the job and the deploy check look for different lines'
printf 'ok: the job and the deploy check look for the same line\n'
