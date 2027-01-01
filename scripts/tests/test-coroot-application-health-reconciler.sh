#!/usr/bin/env bash

# Behaviour contract for Coroot's declarative Applications-view health policy.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly manifest="${root_dir}/k8s/providers/hetzner/infrastructure/coroot/cron-job-application-health-reconciler.yaml"
readonly kustomization="${root_dir}/k8s/providers/hetzner/infrastructure/kustomization.yaml"
readonly coroot_kustomization="${root_dir}/k8s/providers/hetzner/infrastructure/coroot/kustomization.yaml"
readonly controller_manager_patch="${root_dir}/talos/control-planes/gc-terminated-pods-sooner.yaml"
readonly scheduler_patch="${root_dir}/talos/control-planes/bind-scheduler-to-ipv6-loopback.yaml"
readonly ci_workflow="${root_dir}/.github/workflows/ci.yaml"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

pass() {
  printf 'ok — %s\n' "$1"
}

for tool in yq jq; do
  command -v "${tool}" >/dev/null 2>&1 || fail "${tool} is required"
done

[ -f "${manifest}" ] || fail "manifest not found: ${manifest}"
yq -e '.resources | any_c(. == "coroot/")' "${kustomization}" >/dev/null ||
  fail 'the production overlay must include Coroot'
yq -e '.resources | any_c(. == "cron-job-application-health-reconciler.yaml")' "${coroot_kustomization}" >/dev/null ||
  fail 'the Coroot overlay must render the application-health reconciler'
grep -Fq "'scripts/tests/test-coroot-application-health-reconciler.sh'" "${ci_workflow}" ||
  fail 'the application-health contract must trigger CI'
grep -Fq 'bash scripts/tests/test-coroot-application-health-reconciler.sh' "${ci_workflow}" ||
  fail 'CI must execute the application-health contract'

script_body="$(yq eval '.spec.jobTemplate.spec.template.spec.containers[0].command[2]' "${manifest}")"
if [ -z "${script_body}" ] || [ "${script_body}" = "null" ]; then
  fail 'could not extract the reconciler script'
fi
# shellcheck disable=SC2016
[[ "${script_body}" != *'${'* ]] ||
  fail 'the reconciler contains a Flux-consumable shell expansion'
# Every Coroot API caller must use an absolute Service name. Otherwise the
# pod resolver applies ndots:5 search suffixes before the intended DNS name.
for coroot_job in application-health-reconciler alert-autosuppressor \
  custom-cloud-pricing risk-acceptance-reconciler; do
  coroot_script="$(yq eval '.spec.jobTemplate.spec.template.spec.containers[0].command[2]' \
    "${root_dir}/k8s/providers/hetzner/infrastructure/coroot/cron-job-${coroot_job}.yaml")"
  [[ "${coroot_script}" == *'http://coroot-coroot.observability.svc.cluster.local.:8080'* ]] ||
    fail "${coroot_job} must use an absolute Coroot Service name"
done
# The embedded script must contain this literal variable reference.
# shellcheck disable=SC2016
[[ "${script_body}" == *'reconcile_threshold "$KUBELET" NetworkTCPConnections 0 inherit kubelet-probe-source-fixed'* ]] ||
  fail 'the reconciler must remove the obsolete kubelet item-check threshold'
[[ "${script_body}" != *'kubelet-static-pod-probes'* ]] ||
  fail 'item-based Coroot checks ignore thresholds; kubelet probe failures must be fixed at source'
[[ "${script_body}" == *'view:"messages"'* ]] ||
  fail 'the reconciler must validate raw log messages'
[[ "${script_body}" != *'view:"patterns"'* ]] ||
  fail 'representative Coroot patterns must not stand in for every raw error'
yq eval -e '.spec.schedule == "* * * * *"' "${manifest}" >/dev/null ||
  fail 'raw log evidence must be revalidated every minute'
yq eval -e '
  .spec.jobTemplate.spec.template.spec.containers[0].resources.requests.memory == "32Mi" and
  .spec.jobTemplate.spec.template.spec.containers[0].resources.limits.memory == "128Mi"
' "${manifest}" >/dev/null ||
  fail 'the reconciler must retain steady-state efficiency with bounded burst memory headroom'
yq eval -e '
  .spec.jobTemplate.spec.template.spec.containers[0].resources.requests.cpu == "10m" and
  .spec.jobTemplate.spec.template.spec.containers[0].resources.limits.cpu == "500m"
' "${manifest}" >/dev/null ||
  fail 'the reconciler needs enough burst CPU to finish within its one-minute window'
yq eval -e '
  .spec.concurrencyPolicy == "Forbid" and
  .spec.startingDeadlineSeconds <= 10 and
  .spec.jobTemplate.spec.activeDeadlineSeconds == 55 and
  .spec.jobTemplate.spec.template.spec.terminationGracePeriodSeconds == 2 and
  (
    .spec.jobTemplate.spec.activeDeadlineSeconds +
    .spec.jobTemplate.spec.template.spec.terminationGracePeriodSeconds
  ) < 60
' "${manifest}" >/dev/null ||
  fail 'reconciliations must neither overlap nor remain active at the next one-minute evidence pass'
# startingDeadlineSeconds is the controller's allowance for launching a missed
# schedule, not runtime added to the preceding Job. Keep the active deadline
# plus termination grace below the next minute, while giving the bounded
# four-worker batches fifty seconds for their worst-case query budget plus five
# seconds for PID lookup, threshold work, and shell scheduling overhead.
# A failed Coroot request must have enough time to remove the warm override
# before Kubernetes enforces the Job deadline. Reconciliations are independent
# per application/check, but the log queries are deliberately expensive. Keep
# a small bounded worker batch so the reconciler cannot overload Coroot and
# manufacture query failures while still finishing inside the minute.
[[ "${script_body}" == *'REQUEST_MAX_TIME=5'* ]] ||
  fail 'every Coroot request must use the reviewed five-second time budget'
# The literal variable reference is the rendered-script contract.
# shellcheck disable=SC2016
[[ "${script_body}" == *'--max-time "$REQUEST_MAX_TIME"'* ]] ||
  fail 'the Coroot curl policy must enforce the reviewed request time budget'
[[ "${script_body}" != *'--retry '* ]] ||
  fail 'per-attempt retries would exceed the reviewed fail-visible time budget'
queued_log_reconciliations="$(grep -c '^                  queue_reconciliation reconcile_logs ' "${manifest}" || true)"
[ "${queued_log_reconciliations}" -ge 10 ] ||
  fail 'application log policies must reconcile concurrently inside the Job deadline'
[[ "${script_body}" == *'wait_reconciliations'* ]] ||
  fail 'the reconciler must wait for every queued application policy'
yq eval -e '
  .spec.jobTemplate.spec.activeDeadlineSeconds > (5 * 6)
' "${manifest}" >/dev/null ||
  fail 'the Job deadline must exceed PID lookup plus the longest fail-visible request path'
pass 'bounded concurrent requests fail visible before the Job deadline'

# The Cilium application owns the cluster-wide DNS proxy, so Coroot attributes
# every workload's resolver search candidate to that DaemonSet. This exact,
# finite threshold complements the alert-side exemption without changing the
# Cilium agent's own resolver configuration (which does not rewrite proxied DNS
# packets). The current seven-node platform produces about 27,115 expected
# expansions per hour, so the cap keeps 84% headroom while remaining finite.
# shellcheck disable=SC2016
[[ "${script_body}" == *'reconcile_threshold "$CILIUM" DnsNxdomainErrors 0 50000 cilium-dns-search-expansion'* ]] ||
  fail 'the Cilium DNS proxy aggregation must have a finite app-level threshold'
pass 'the Cilium DNS proxy aggregation has a narrow application policy'

# Talos apid is a small host process whose short RPC/allocation bursts create a
# steep short-window regression while RSS repeatedly returns to baseline.
# Keep the exception exact and finite; the global threshold stays at ten.
# shellcheck disable=SC2016
[[ "${script_body}" == *'reconcile_threshold "$APID" MemoryLeakPercent 10 250 talos-apid-bounded-rpc-sawtooth'* ]] ||
  fail 'the exact Talos apid application must have a finite memory-growth threshold'
pass 'the Talos apid memory sawtooth has a narrow application policy'

# The Kubescape server performs one authored posture scan at 09:12 UTC. Its
# working set rises during that scan but remains far below the 1 GiB hard limit,
# with no OOM or pressure signal. Keep the exception exact and finite so an
# actual sustained near-tripling still warns.
# shellcheck disable=SC2016
[[ "${script_body}" == *'reconcile_threshold "$KUBESCAPE" MemoryLeakPercent 10 150 kubescape-daily-scan-working-set'* ]] ||
  fail 'the exact Kubescape scanner must have a finite post-scan memory threshold'
pass 'the Kubescape daily scan working set has a narrow application policy'

# Coroot stores second-based thresholds even though the UI formats this check in
# milliseconds. Bind the reconciler to the API contract so a millisecond-shaped
# fake cannot hide a live global-config refusal.
# shellcheck disable=SC2016
[[ "${script_body}" == *'reconcile_threshold "$ALERTMANAGER" DnsLatency 0.1 0.75 alertmanager-peer-dns-recovered-latency'* ]] ||
  fail 'the Alertmanager DNS latency policy must use Coroot second-based API units'
pass 'the Alertmanager DNS latency policy uses second-based API units'

# Coroot's node agent increments the application OOM counter for any process
# marked as an OOM victim inside the runtime cgroup, even when containerd keeps
# the same PID and the node has no memory pressure. Accept exactly one such
# child-process event for the Talos runtime: global zero remains the baseline,
# and a second event still breaches the finite per-application threshold.
# shellcheck disable=SC2016
[[ "${script_body}" == *'reconcile_threshold "$RUNTIME" MemoryOOM 0 1 talos-runtime-child-process-oom'* ]] ||
  fail 'the exact Talos runtime application must allow only one child-process OOM'
pass 'the Talos runtime OOM policy is exact and finite'

# The Longhorn engine-image container remained Ready with an unchanged
# container start time while Coroot recorded one OOM event for its cgroup. Its
# only recurring child processes are the readiness/liveness version probes.
# Accept that single retained probe-child event only for the exact engine image;
# the global zero baseline remains intact and a second event still warns.
# shellcheck disable=SC2016
[[ "${script_body}" == *'reconcile_threshold "$LONGHORN_ENGINE_IMAGE" MemoryOOM 0 1 longhorn-engine-image-probe-child-oom'* ]] ||
  fail 'the exact Longhorn engine image must allow only one probe-child OOM'
pass 'the Longhorn engine-image OOM policy is exact and finite'

yq eval -e '.kind == "KubeControllerManagerConfig" and .extraArgs."log-text-split-stream" == "false"' \
  "${controller_manager_patch}" >/dev/null ||
  fail 'the controller-manager patch must retain GC and force a static-pod refresh'
yq eval -e '.kind == "KubeControllerManagerConfig" and .extraArgs."terminated-pod-gc-threshold" == "100"' \
  "${controller_manager_patch}" >/dev/null ||
  fail 'the controller-manager refresh must preserve the tuned PodGC threshold'
yq eval -e '.kind == "KubeControllerManagerConfig" and .extraArgs."bind-address" == "::1"' \
  "${controller_manager_patch}" >/dev/null ||
  fail 'the controller-manager health endpoint must match the IPv6-first localhost probe'
yq eval -e '.kind == "KubeSchedulerConfig" and .extraArgs."bind-address" == "::1"' \
  "${scheduler_patch}" >/dev/null ||
  fail 'the scheduler health endpoint must match the IPv6-first localhost probe'
pass 'control-plane probe targets match loopback-only component listeners'

work_root="$(mktemp -d /tmp/tmp.XXXXXXXXXX)"
trap 'rm -rf "${work_root}"' EXIT

# Build isolated API stubs and state for one reconciler scenario.
setup_scenario() {
  local name="$1" dex_mode="$2" dex_current="$3"
  local state_error="${4:-context deadline exceeded}"
  local init_current="${5:-null}"
  local controller_mode="${6:-known}"
  local response_mode="${7:-complete}"
  local operator_mode="${8:-known}"
  local storage_mode="${9:-known}"
  local cnpg_mode="${10:-known}"
  local csi_controller_mode="${11:-known}"
  local csi_node_mode="${12:-known}"
  local runtime_attributes_mode="${13:-valid}"
  local sandbox_error="${14:-rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found}"
  local sandbox_attributes_mode="${15:-valid}"
  local sandbox_service="${16:-/talos/init}"
  local kustomize_mode="${17:-known}"
  local autoscaler_mode="${18:-known}"
  local autosuppressor_mode="${19:-present}"
  local leader_mode="${20:-known}"
  local cnpg_instance_mode="${21:-known}"
  local concurrency_limit="${COROOT_STUB_CONCURRENCY_LIMIT:-0}"
  local dir="${work_root}/${name}"
  mkdir -p "${dir}/bin"
  printf '%s' "${dex_mode}" >"${dir}/dex-mode"
  printf '%s' "${dex_current}" >"${dir}/dex-current"
  printf '%s' "${state_error}" >"${dir}/state-error"
  printf '%s' "${init_current}" >"${dir}/init-current"
  printf '%s' "${controller_mode}" >"${dir}/controller-mode"
  printf '%s' "${response_mode}" >"${dir}/response-mode"
  printf '%s' "${operator_mode}" >"${dir}/operator-mode"
  printf '%s' "${storage_mode}" >"${dir}/storage-mode"
  printf '%s' "${cnpg_mode}" >"${dir}/cnpg-mode"
  printf '%s' "${csi_controller_mode}" >"${dir}/csi-controller-mode"
  printf '%s' "${csi_node_mode}" >"${dir}/csi-node-mode"
  printf '%s' "${runtime_attributes_mode}" >"${dir}/runtime-attributes-mode"
  printf '%s' "${sandbox_error}" >"${dir}/sandbox-error"
  printf '%s' "${sandbox_attributes_mode}" >"${dir}/sandbox-attributes-mode"
  printf '%s' "${sandbox_service}" >"${dir}/sandbox-service"
  printf '%s' "${kustomize_mode}" >"${dir}/kustomize-mode"
  printf '%s' "${autoscaler_mode}" >"${dir}/autoscaler-mode"
  printf '%s' "${autosuppressor_mode}" >"${dir}/autosuppressor-mode"
  printf '%s' "${leader_mode}" >"${dir}/leader-mode"
  printf '%s' "${cnpg_instance_mode}" >"${dir}/cnpg-instance-mode"
  printf '%s' 'known' >"${dir}/coroot-mode"
  printf '%s' 'stale' >"${dir}/oauth2-mode"
  printf '%s' "${concurrency_limit}" >"${dir}/concurrency-limit"
  printf '%s' "${COROOT_STUB_MIN_OVERLAP:-0}" >"${dir}/minimum-query-overlap"
  printf '0' >"${dir}/active-queries"
  printf '0' >"${dir}/peak-queries"
  printf '%s' '192.0.2.10' >"${dir}/service-address"
  : >"${dir}/dns-requests"
  : >"${dir}/cached-requests"

  cat >"${dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
dir="${SCENARIO_DIR}"
url=""
payload=""
method="GET"
write_out=""
resolve=""
prev=""
for arg in "$@"; do
  [ "${prev}" = "-d" ] && payload="${arg}"
  [ "${prev}" = "-X" ] && method="${arg}"
  { [ "${prev}" = "-w" ] || [ "${prev}" = "--write-out" ]; } && write_out="${arg}"
  [ "${prev}" = "--resolve" ] && resolve="${arg}"
  case "${arg}" in http://*) url="${arg}" ;; esac
  prev="${arg}"
done
# A terminal DNS root dot keeps the in-cluster Service name absolute even
# when Kubernetes configures ndots:5 and namespace search suffixes. Fail the
# behavioral fixture if any request reintroduces search-expanded lookups.
case "${url}" in
  http://coroot-coroot.observability.svc.cluster.local.:8080/*) ;;
  *) printf 'non-absolute Coroot service URL: %s\n' "${url}" >&2; exit 64 ;;
esac
address="$(cat "${dir}/service-address")"
if [ -z "${resolve}" ]; then
  printf '%s\n' "${url}" >>"${dir}/dns-requests"
  [ "${address}" != "dns-failure" ] || exit 6
else
  case "${address}" in *:*) address="[${address}]" ;; esac
  [ "${resolve}" = "coroot-coroot.observability.svc.cluster.local.:8080:${address}" ] || {
    printf 'wrong cached service address: %s\n' "${resolve}" >&2
    exit 64
  }
  printf '%s\n' "${url}" >>"${dir}/cached-requests"
fi

# Notify the observer on every completed or rejected query, including exits.
release_query_slot() {
  [ "$(cat "${dir}/concurrency-limit")" -gt 0 ] || return 0
  printf 'end %s\n' "$$" >&6
  exec 7>&-
  trap - EXIT
}

# Wait for the observer's decision; rejected queries retain curl's failure path.
acquire_query_slot() {
  limit="$(cat "${dir}/concurrency-limit")"
  [ "${limit}" -gt 0 ] || return 0
  mkfifo "${dir}/query-$$.gate"
  exec 7<>"${dir}/query-$$.gate"
  printf 'start %s\n' "$$" >&6
  trap release_query_slot EXIT
  IFS= read -r -t 5 decision <&7 || exit 90
  [ "$decision" = go ] || exit 28
  sleep 0.1
}

case "${url}" in
  */api/user)
    printf '%s\n' '{"data":{"projects":[{"id":"95rsc5yp","name":"platform"}]}}'
    [[ "${write_out}" != *'%{remote_ip}'* ]] || printf '\n%s' "${address}"
    ;;
  */logs?query=*)
    acquire_query_slot
    severity="error"
    [[ "${url}" == *'%22value%22%3A%22fatal%22'* ]] && severity="fatal"
    if [[ "$url" == *'%3Aobservability%3ACronJob%3Acoroot-alert-autosuppressor'* ]]; then
      if [ "$(cat "${dir}/autosuppressor-mode")" = "absent" ]; then
        [ -z "${write_out}" ] || printf '404'
        exit 22
      elif [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"fatal","message":"suppressed 3 by-design alert(s)"},{"severity":"fatal","message":"no by-design alerts to suppress"}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      fi
    elif [[ "$url" == *'%3Adex%3ADeployment%3Adex'* ]]; then
      if [ "${severity}" = "fatal" ] || [ "$(cat "${dir}/dex-mode")" = "none" ]; then
        # Coroot serializes an empty messages result as null, not [].
        printf '%s\n' '{"data":{"status":"ok","entries":null}}'
      elif [ "$(cat "${dir}/dex-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"time=2026-09-19T16:24:05.370Z level=ERROR msg=\"failed to parse authorization request\" err=\"Invalid client_id (\\\"\\\").\" request_id=af4e2eb0-e04b-41cc-93f0-a5f8f808e2ef"}]}}'
      elif [ "$(cat "${dir}/dex-mode")" = "unknown" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"database connection refused"}]}}'
      fi
    elif [[ "$url" == *'%3Aoauth2-proxy%3ADeployment%3Aoauth2-proxy'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":null}}'
      else
        case "$(cat "${dir}/oauth2-mode")" in
          stale)
            printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"[2026/09/25 16:33:47] [error_page.go:91] Error proxying to upstream server: context canceled"}]}}'
            ;;
          fresh)
            jq -cn '{data:{status:"ok",entries:[{severity:"error",message:((now | strftime("[%Y/%m/%d %H:%M:%S]")) + " [error_page.go:91] Error proxying to upstream server: context canceled")} ]}}'
            ;;
          malformed)
            printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"[not-a-time] [error_page.go:91] Error proxying to upstream server: context canceled"}]}}'
            ;;
          mixed)
            printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"[2026/09/25 16:33:47] [error_page.go:91] Error proxying to upstream server: context canceled"},{"severity":"error","message":"[2026/09/25 16:33:48] [error_page.go:91] Error proxying to upstream server: connection refused"}]}}'
            ;;
          excess)
            jq -cn '{data:{status:"ok",entries:[range(0;11) | {severity:"error",message:"[2026/09/25 16:33:47] [error_page.go:91] Error proxying to upstream server: context canceled"}]}}'
            ;;
        esac
      fi
    elif [[ "$url" == *'%3A_%3AUnknown%3Ainit'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"fatal","message":"Observed pod startup duration"}]}}'
      elif [ "$(cat "${dir}/runtime-attributes-mode")" = "malformed" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[
          {"severity":"error","message":"UpdatePodSandboxResources from runtime service failed","attributes":"malformed"},
          {"severity":"error","message":"get state for fe039a7e0bb7e1ce7637b0e33da1c6776268dcb222f92e4c79374af54e5c569d","attributes":[]}
        ]}}'
      else
        jq -cn \
          --arg state_error "$(cat "${dir}/state-error")" \
          --arg sandbox_error "$(cat "${dir}/sandbox-error")" \
          --arg sandbox_attributes_mode "$(cat "${dir}/sandbox-attributes-mode")" \
          --arg sandbox_service "$(cat "${dir}/sandbox-service")" \
          '{data:{status:"ok",entries:[
          {severity:"error",message:"kern:     err: [2026-09-19T15:57:41.650693675Z]: audit: error in audit_log_subj_ctx"},
          {severity:"error",message:"ContainerStatus from runtime service failed"},
          {severity:"error",message:"DeleteContainer returned error"},
          {severity:"error",message:"UpdatePodSandboxResources from runtime service failed",attributes:{caller:"pkg/remote_runtime.go:755",err:"rpc error: code = Unimplemented desc = not implemented",podSandboxID:"bf0dda88c47fdbd22aa75719596b0426ac464c337a45a30bdf61404b598f4d2f","service.name":"/talos/init"}},
          {severity:"error",message:"ContainerStatus for \"234fe59bd2768b7b43eacd07506553819d88c4d05687ed2c9ab191bb0948e2e4\" failed"},
          {severity:"error",message:"time=\"2026-09-19T16:45:07.668204590Z\" level=error msg=\"failed sending message on channel\" error=\"write unix /run/containerd/s/id->@: write: broken pipe\" runtime=io.containerd.runc.v2"},
          {severity:"error",message:"collecting metrics for 8015f69b6b683d1b1c0eb5187bdfa57e1193bb07cc1e12eff8f3b61354312539"},
          {severity:"error",message:"get state for fe039a7e0bb7e1ce7637b0e33da1c6776268dcb222f92e4c79374af54e5c569d",attributes:{error:$state_error,"service.name":"/talos/init"}},
          {severity:"error",message:"PodSandboxStatus for \"108e361acaee281aa29db245fbb2672f111c881c05d81eb70ddc4ba3457a9ec4\" failed",attributes:(
            if $sandbox_attributes_mode=="scalar" then "malformed"
            elif $sandbox_attributes_mode=="array" then []
            else {error:$sandbox_error,"service.name":$sandbox_service}
            end
          )},
          {severity:"error",message:"ttrpc: received message on inactive stream"},
          {severity:"error",message:"Error while processing event (\"/sys/fs/cgroup/kubepods/burstable/pod9422b478-cafc-4a4d-83c2-94aea6221faa/3fc98769277298bd403f6e42666164c725bcb49636e81bd3b88ac102e481ce0d\": 0x40000100 == IN_CREATE|IN_ISDIR): inotify_add_watch /sys/fs/cgroup/kubepods/burstable/pod9422b478-cafc-4a4d-83c2-94aea6221faa/3fc98769277298bd403f6e42666164c725bcb49636e81bd3b88ac102e481ce0d: no such file or directory"}
        ]}}'
      fi
    elif [[ "$url" == *'%3Akube-system%3AStaticPods%3Akube-apiserver'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"fatal","message":"{\"kind\":\"Event\",\"apiVersion\":\"audit.k8s.io/v1\",\"level\":\"Metadata\",\"auditID\":\"1845fc58-1235-49f3-bb89-52dd44151383\",\"stage\":\"RequestReceived\",\"requestURI\":\"/api/v1/namespaces/kubescape/secrets/sh.helm.release.v1.alertmanager.v7\",\"verb\":\"get\",\"user\":{\"username\":\"system:serviceaccount:flux-system:helm-controller\"},\"objectRef\":{\"resource\":\"secrets\",\"namespace\":\"kubescape\",\"name\":\"sh.helm.release.v1.alertmanager.v7\",\"apiVersion\":\"v1\"}}"}]}}'
      elif [ "$(cat "${dir}/leader-mode")" = "client-get-near-miss" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0921 09:51:29.516317       1 timeout.go:140] \"Post-timeout activity\" logger=\"UnhandledError\" timeElapsed=\"187.703µs\" method=\"POST\" path=\"/apis/spdx.softwarecomposition.kubescape.io/v1beta1/namespaces/longhorn-system/containerprofiles/instancemanager-instance-manager-c210015368cfb1db9feb55fd74623baa-instance-manager-c90d-75ac\" result=null"}]}}'
      elif [ "$(cat "${dir}/leader-mode")" != "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0920 23:01:52.432265       1 status.go:71] \"Unhandled Error\" err=\"apiserver received an error that is not an metav1.Status: rpctypes.EtcdError{code:0x7, desc:\\\"permission denied\\\"}: permission denied\" logger=\"UnhandledError\""}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[
          {"severity":"error","message":"E0919 16:32:49.937385       1 status.go:71] \"Unhandled Error\" err=\"apiserver received an error that is not an metav1.Status: &errors.errorString{s:\\\"context canceled\\\"}: context canceled\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0920 01:01:17.166158       1 writers.go:123] \"Unhandled Error\" err=\"apiserver was unable to write a JSON response: http: Handler timeout\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0920 01:01:17.167192       1 status.go:71] \"Unhandled Error\" err=\"apiserver received an error that is not an metav1.Status: &errors.errorString{s:\\\"http: Handler timeout\\\"}: http: Handler timeout\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0920 01:01:17.167224       1 writers.go:136] \"Unhandled Error\" err=\"apiserver was unable to write a fallback JSON response: http: Handler timeout\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0919 16:32:49.939927       1 timeout.go:140] \"Post-timeout activity\" logger=\"UnhandledError\" timeElapsed=\"2.920993ms\" method=\"GET\" path=\"/apis/batch/v1/namespaces/openbao/jobs/vault-snapshot-init\" result=null"},
          {"severity":"error","message":"E0921 09:51:29.516317       1 timeout.go:140] \"Post-timeout activity\" logger=\"UnhandledError\" timeElapsed=\"187.703µs\" method=\"GET\" path=\"/apis/spdx.softwarecomposition.kubescape.io/v1beta1/namespaces/longhorn-system/containerprofiles/instancemanager-instance-manager-c210015368cfb1db9feb55fd74623baa-instance-manager-c90d-75ac\" result=null"},
          {"severity":"error","message":"E0919 22:57:04.882632       1 controller.go:123] \"Unhandled Error\" err=\"loading OpenAPI spec for \\\"v1beta1.metrics.k8s.io\\\" failed with: Error, could not get list of group versions for APIService\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0919 22:56:58.072707       1 wrap.go:53] \"Timeout or abort while handling\" logger=\"UnhandledError\" method=\"GET\" URI=\"/api/v1/namespaces/kube-system/configmaps/tetragon-operator-config\" auditID=\"e422a037-b8da-4b60-8982-52839b17c40a\""},
          {"severity":"error","message":"E0920 01:10:57.256030       1 wrap.go:53] \"Timeout or abort while handling\" logger=\"UnhandledError\" method=\"GET\" URI=\"/apis/spdx.softwarecomposition.kubescape.io/v1beta1/sbomsyfts?watch=true\" auditID=\"ad9ad3fe-66f1-41fd-a686-f6de2d3205fd\""},
          {"severity":"error","message":"E0920 00:24:30.657865       1 wrap.go:53] \"Timeout or abort while handling\" logger=\"UnhandledError\" method=\"GET\" URI=\"/apis/spdx.softwarecomposition.kubescape.io/v1beta1/containerprofiles?watch=true\" auditID=\"aaa60eeb-ca9d-4258-b1a1-d52481c619fb\""},
          {"severity":"error","message":"E0920 23:01:52.432265       1 status.go:71] \"Unhandled Error\" err=\"apiserver received an error that is not an metav1.Status: rpctypes.EtcdError{code:0xe, desc:\\\"etcdserver: request timed out, possibly due to previous leader failure\\\"}: etcdserver: request timed out, possibly due to previous leader failure\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0920 23:01:50.188069       1 finisher.go:175] \"Unhandled Error\" err=\"FinishRequest: post-timeout activity - time-elapsed: 5.921µs, panicked: false, err: context canceled, panic-reason: <nil>\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0920 23:01:50.188111       1 timeout.go:140] \"Post-timeout activity\" logger=\"UnhandledError\" timeElapsed=\"3.356µs\" method=\"PUT\" path=\"/apis/coordination.k8s.io/v1/namespaces/keda/leases/operator.keda.sh\" result=null"},
          {"severity":"error","message":"E0920 23:01:50.188017       1 wrap.go:53] \"Timeout or abort while handling\" logger=\"UnhandledError\" method=\"PUT\" URI=\"/apis/coordination.k8s.io/v1/namespaces/keda/leases/operator.keda.sh?timeout=5s\" auditID=\"7dc629e4-f106-4c97-a803-9ed0973b438e\""}
        ]}}'
      fi
    elif [[ "$url" == *'%3Akube-system%3AStaticPods%3Akube-controller-manager'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/response-mode")" = "invalid" ]; then
        printf '%s\n' '{"data":{"status":"ok"}}'
      elif [ "$(cat "${dir}/response-mode")" = "truncated" ]; then
        jq -cn '{data:{status:"ok",entries:[range(0;1000) | {
          severity:"error",
          message:"E0919 15:54:57.858842       1 replica_set.go:640] \"Unhandled Error\" err=\"sync \\\"flux-system/kustomize-controller-9895f7fb8\\\" failed with read version: 295731570 is not as new as written version: 295731572 for group resource replicasets.apps\" logger=\"UnhandledError\""
        }]}}'
      elif [ "$(cat "${dir}/controller-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[
          {"severity":"error","message":"E0919 15:54:02.455011       1 reflector.go:227] \"Failed to watch\" err=\"failed to list *v1.PartialObjectMetadata: the server could not find the requested resource\" logger=\"UnhandledError\" reflector=\"k8s.io/client-go/metadata/metadatainformer/informer.go:146\" type=\"*v1.PartialObjectMetadata\""},
          {"severity":"error","message":"E0919 15:54:57.858842       1 replica_set.go:640] \"Unhandled Error\" err=\"sync \\\"flux-system/kustomize-controller-9895f7fb8\\\" failed with read version: 295731570 is not as new as written version: 295731572 for group resource replicasets.apps\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0921 09:17:33.450182       1 daemon_controller.go:411] \"Unhandled Error\" err=\"longhorn-system/longhorn-csi-plugin failed with : read version: 299740972 is not as new as written version: 299741152 for group resource daemonsets.apps\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0919 23:15:11.248729       1 cronjob_controllerv2.go:179] \"Unhandled Error\" err=\"error syncing CronJobController observability/cluster-heartbeat, requeuing: Operation cannot be fulfilled on cronjobs.batch \\\"cluster-heartbeat\\\": the object has been modified; please apply your changes to the latest version and try again\" logger=\"UnhandledError\""}
        ]}}'
      elif [ "$(cat "${dir}/controller-mode")" = "daemonset-near-miss" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0921 09:17:33.450182       1 daemon_controller.go:411] \"Unhandled Error\" err=\"longhorn-system/different-daemonset failed with : read version: 299740972 is not as new as written version: 299741152 for group resource daemonsets.apps\" logger=\"UnhandledError\""}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0919 23:15:11.248729       1 cronjob_controllerv2.go:179] \"Unhandled Error\" err=\"error syncing CronJobController observability/cluster-heartbeat, requeuing: Operation cannot be fulfilled on cronjobs.batch \\\"different-job\\\": the object has been modified; please apply your changes to the latest version and try again\" logger=\"UnhandledError\""}]}}'
      fi
    elif [[ "$url" == *'%3Aobservability%3AStatefulSet%3Acoroot-coroot'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/coroot-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0921 08:55:24.070745       1 json.go:19] failed to encode: write tcp 10.244.21.37:8080->10.244.23.117:44542: write: broken pipe"}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0921 08:55:24.070745       1 json.go:19] failed to encode: write tcp 10.244.21.37:8080->10.244.23.117:44542: write: connection reset by peer"}]}}'
      fi
    elif [[ "$url" == *'%3Aflux-system%3ADeployment%3Akustomize-controller'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/kustomize-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[
          {"severity":"error","message":"Reconciliation failed after 269.860866ms, next try in 2m0s","attributes":{"Kustomization.name":"ascoachingogvaner","Kustomization.namespace":"ascoachingogvaner","controller":"kustomization","controllerGroup":"kustomize.toolkit.fluxcd.io","controllerKind":"Kustomization","error":"health check failed after 45.576415ms: context canceled","name":"ascoachingogvaner","namespace":"ascoachingogvaner","reconcileID":"a4f572ba-397d-4032-8576-5fda40821c14","revision":"1.13.7@sha256:1016aa926827717db1339dcc7abbe7b9e8fce1ccfe548f0396422b613c453501","service.name":"/k8s/flux-system/kustomize-controller"}},
          {"severity":"error","message":"Reconciler error","attributes":{"Kustomization.name":"ascoachingogvaner","Kustomization.namespace":"ascoachingogvaner","controller":"kustomization","controllerGroup":"kustomize.toolkit.fluxcd.io","controllerKind":"Kustomization","error":"context canceled","errorCauses":"[{\"error\":\"context canceled\",\"errorCauses\":[{\"error\":\"context canceled\",\"errorCauses\":[{\"error\":\"context canceled\"},{\"error\":\"context canceled\"}]}]}]","name":"ascoachingogvaner","namespace":"ascoachingogvaner","reconcileID":"a4f572ba-397d-4032-8576-5fda40821c14","service.name":"/k8s/flux-system/kustomize-controller"}}
        ]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[
          {"severity":"error","message":"Reconciliation failed after 269.860866ms, next try in 2m0s","attributes":{"Kustomization.name":"ascoachingogvaner","Kustomization.namespace":"ascoachingogvaner","controller":"kustomization","controllerGroup":"kustomize.toolkit.fluxcd.io","controllerKind":"Kustomization","error":"health check failed after 45.576415ms: context canceled","name":"ascoachingogvaner","namespace":"ascoachingogvaner","reconcileID":"a4f572ba-397d-4032-8576-5fda40821c14","service.name":"/k8s/flux-system/kustomize-controller"}},
          {"severity":"error","message":"Reconciler error","attributes":{"Kustomization.name":"ascoachingogvaner","Kustomization.namespace":"ascoachingogvaner","controller":"kustomization","controllerGroup":"kustomize.toolkit.fluxcd.io","controllerKind":"Kustomization","error":"context canceled","errorCauses":"[{\"error\":\"context canceled\"}]","name":"ascoachingogvaner","namespace":"ascoachingogvaner","reconcileID":"different-reconcile-id","service.name":"/k8s/flux-system/kustomize-controller"}}
        ]}}'
      fi
    elif [[ "$url" == *'%3Akube-system%3ADeployment%3Acluster-autoscaler-hetzner-cluster-autoscaler'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/autoscaler-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[
          {"severity":"error","message":"E0920 07:58:01.416402       1 controller.go:300] \"Unhandled Error\" err=\"capacity buffer controller error: Operation cannot be fulfilled on capacitybuffers.autoscaling.x-k8s.io \\\"overprovisioning\\\": the object has been modified; please apply your changes to the latest version and try again\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0920 07:58:01.416472       1 controller.go:250] \"Unhandled Error\" err=\"error syncing namespace \\\"overprovisioning\\\"\" logger=\"UnhandledError\""}
        ]}}'
      elif [ "$(cat "${dir}/autoscaler-mode")" = "lease-retry" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0921 01:39:10.563549       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"etcdserver: request timed out, possibly due to previous leader failure\" lock=\"kube-system/cluster-autoscaler\""}]}}'
      elif [ "$(cat "${dir}/autoscaler-mode")" = "lease-wrong-lock" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0921 01:39:10.563549       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"etcdserver: request timed out, possibly due to previous leader failure\" lock=\"kube-system/different-lock\""}]}}'
      elif [ "$(cat "${dir}/autoscaler-mode")" = "lease-permission" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0921 01:39:10.563549       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"permission denied\" lock=\"kube-system/cluster-autoscaler\""}]}}'
      elif [ "$(cat "${dir}/autoscaler-mode")" = "lease-mixed" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[
          {"severity":"error","message":"E0921 01:39:10.563549       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"etcdserver: request timed out, possibly due to previous leader failure\" lock=\"kube-system/cluster-autoscaler\""},
          {"severity":"error","message":"E0921 01:39:11.563549       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"permission denied\" lock=\"kube-system/cluster-autoscaler\""}
        ]}}'
      elif [ "$(cat "${dir}/autoscaler-mode")" = "lease-excess" ]; then
        jq -cn '{data:{status:"ok",entries:[range(0;11)|{severity:"error",message:"E0921 01:39:10.563549       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"etcdserver: request timed out, possibly due to previous leader failure\" lock=\"kube-system/cluster-autoscaler\""}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[
          {"severity":"error","message":"E0920 07:58:01.416402       1 controller.go:300] \"Unhandled Error\" err=\"capacity buffer controller error: Operation cannot be fulfilled on capacitybuffers.autoscaling.x-k8s.io \\\"overprovisioning\\\": the object has been modified; please apply your changes to the latest version and try again\" logger=\"UnhandledError\""},
          {"severity":"error","message":"E0920 07:58:02.416472       1 controller.go:250] \"Unhandled Error\" err=\"error syncing namespace \\\"overprovisioning\\\"\" logger=\"UnhandledError\""}
        ]}}'
      fi
    elif [[ "$url" == *'%3Avelero%3ADeployment%3Avelero'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"time=\"2026-09-20T01:59:13Z\" level=error msg=\"error encountered while scanning stdout\" backup-storage-location=velero/default cmd=/plugins/velero-plugin-for-aws controller=backup-storage-location error=\"read |0: file already closed\" logSource=\"pkg/plugin/clientmgmt/process/logrus_adapter.go:90\""},{"severity":"error","message":"time=\"2026-12-08T02:17:21Z\" level=error msg=\"error encountered while scanning stdout\" backupLocation=velero/previous cmd=/plugins/velero-plugin-for-aws controller=backup-sync error=\"read |0: file already closed\" logSource=\"pkg/plugin/clientmgmt/process/logrus_adapter.go:90\""}]}}'
      fi
    elif [[ "$url" == *'%3Aobservability%3ADatabaseCluster%3Acoroot-db'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/cnpg-instance-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Retention policy enforcement failed","attributes":{"error":"Operation cannot be fulfilled on objectstores.barmancloud.cnpg.io \"coroot-db\": the object has been modified; please apply your changes to the latest version and try again","logging_pod":"coroot-db-6","service.name":"/k8s/observability/coroot-db"}}]}}'
      elif [ "$(cat "${dir}/cnpg-instance-mode")" = "wrong-object" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Retention policy enforcement failed","attributes":{"error":"Operation cannot be fulfilled on objectstores.barmancloud.cnpg.io \"retired-demo-db\": the object has been modified; please apply your changes to the latest version and try again","logging_pod":"coroot-db-6","service.name":"/k8s/observability/coroot-db"}}]}}'
      elif [ "$(cat "${dir}/cnpg-instance-mode")" = "malformed" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Retention policy enforcement failed","attributes":"not-an-object"}]}}'
      elif [ "$(cat "${dir}/cnpg-instance-mode")" = "mixed" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Retention policy enforcement failed","attributes":{"error":"Operation cannot be fulfilled on objectstores.barmancloud.cnpg.io \"coroot-db\": the object has been modified; please apply your changes to the latest version and try again","logging_pod":"coroot-db-6","service.name":"/k8s/observability/coroot-db"}},{"severity":"error","message":"Retention policy enforcement failed","attributes":{"error":"access denied while deleting retained backup","logging_pod":"coroot-db-6","service.name":"/k8s/observability/coroot-db"}}]}}'
      elif [ "$(cat "${dir}/cnpg-instance-mode")" = "excess" ]; then
        jq -cn '{data:{status:"ok",entries:[range(0;11)|{severity:"error",message:"Retention policy enforcement failed",attributes:{error:"Operation cannot be fulfilled on objectstores.barmancloud.cnpg.io \"coroot-db\": the object has been modified; please apply your changes to the latest version and try again",logging_pod:"coroot-db-6","service.name":"/k8s/observability/coroot-db"}}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Retention policy enforcement failed","attributes":{"error":"access denied while deleting retained backup","logging_pod":"coroot-db-6","service.name":"/k8s/observability/coroot-db"}}]}}'
      fi
    elif [[ "$url" == *'%3Acnpg-system%3ADeployment%3Acloudnative-pg'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/cnpg-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Reconciler error","attributes":{"Backup.name":"coroot-db-daily-20260820033000","Backup.namespace":"observability","controller":"backup","controllerGroup":"postgresql.cnpg.io","controllerKind":"Backup","error":"terminal error: Backup.postgresql.cnpg.io \"coroot-db-daily-20260820033000\" not found","name":"coroot-db-daily-20260820033000","namespace":"observability","service.name":"/k8s/cnpg-system/cloudnative-pg"}}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Reconciler error","attributes":{"Backup.name":"coroot-db-daily-20260820033000","Backup.namespace":"observability","controller":"backup","controllerGroup":"postgresql.cnpg.io","controllerKind":"Backup","error":"terminal error: Backup.postgresql.cnpg.io \"a-different-backup\" not found","name":"coroot-db-daily-20260820033000","namespace":"observability","service.name":"/k8s/cnpg-system/cloudnative-pg"}}]}}'
      fi
    elif [[ "$url" == *'%3Acrossplane-system%3ADeployment%3Acrossplane-rbac-manager'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/leader-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Failed to update lease optimistically, falling back to slow path","attributes":{"error":"Put \"https://10.96.0.1:443/apis/coordination.k8s.io/v1/namespaces/crossplane-system/leases/crossplane-leader-election-rbac?timeout=5s\": net/http: request canceled (Client.Timeout exceeded while awaiting headers)","lock":"crossplane-system/crossplane-leader-election-rbac","service.name":"/k8s/crossplane-system/crossplane-rbac-manager"}}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Failed to update lease optimistically, falling back to slow path","attributes":{"error":"permission denied","lock":"crossplane-system/crossplane-leader-election-rbac","service.name":"/k8s/crossplane-system/crossplane-rbac-manager"}}]}}'
      fi
    elif [[ "$url" == *'%3Acrossplane-system%3ADeployment%3Acrossplane'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/leader-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Failed to update lease optimistically, falling back to slow path","attributes":{"error":"etcdserver: request timed out","lock":"crossplane-system/crossplane-leader-election-core","service.name":"/k8s/crossplane-system/crossplane"}}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"Failed to update lease optimistically, falling back to slow path","attributes":{"error":"etcdserver: request timed out","lock":"crossplane-system/different-lock","service.name":"/k8s/crossplane-system/crossplane"}}]}}'
      fi
    elif [[ "$url" == *'%3Akeda%3ADeployment%3Akeda-operator'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/leader-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0920 23:01:50.188353       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"Put \\\"https://10.96.0.1:443/apis/coordination.k8s.io/v1/namespaces/keda/leases/operator.keda.sh?timeout=5s\\\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)\" lock=\"keda/operator.keda.sh\""}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0920 23:01:50.188353       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"permission denied\" lock=\"keda/operator.keda.sh\""}]}}'
      fi
    elif [[ "$url" == *'%3Areloader%3ADeployment%3Areloader-reloader'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/leader-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0920 23:01:52.195947       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"etcdserver: request timed out\" lock=\"reloader/stakater-reloader-lock\""}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"E0920 23:01:52.195947       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"etcdserver: request timed out\" lock=\"reloader/different-lock\""}]}}'
      fi
    elif [[ "$url" == *'%3Akube-system%3ADeployment%3Ahcloud-csi-controller'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/csi-controller-mode")" = "known" ]; then
        if [ "$(cat "${dir}/leader-mode")" = "known" ]; then
          printf '%s\n' '{"data":{"status":"ok","entries":[
            {"severity":"error","message":"time=2026-09-20T03:30:15.774Z level=ERROR source=/home/runner/work/csi-driver/csi-driver/internal/app/app.go:321 msg=\"handler failed\" component=grpc-server err=\"rpc error: code = Internal desc = failed to publish volume: Get \\\"https://api.hetzner.cloud/v1/volumes/106045084\\\": context canceled\""},
            {"severity":"error","message":"E0920 23:01:51.648043       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"etcdserver: request timed out\" lock=\"kube-system/csi-hetzner-cloud\""},
            {"severity":"error","message":"E0920 23:01:51.661735       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"etcdserver: request timed out, possibly due to previous leader failure\" lock=\"kube-system/external-attacher-leader-csi-hetzner-cloud\""}
          ]}}'
        else
          printf '%s\n' '{"data":{"status":"ok","entries":[
            {"severity":"error","message":"time=2026-09-20T03:30:15.774Z level=ERROR source=/home/runner/work/csi-driver/csi-driver/internal/app/app.go:321 msg=\"handler failed\" component=grpc-server err=\"rpc error: code = Internal desc = failed to publish volume: Get \\\"https://api.hetzner.cloud/v1/volumes/106045084\\\": context canceled\""},
            {"severity":"error","message":"E0920 23:01:51.648043       1 leaderelection.go:445] \"Failed to update lease optimistically, falling back to slow path\" err=\"permission denied\" lock=\"kube-system/csi-hetzner-cloud\""}
          ]}}'
        fi
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"time=2026-09-20T03:30:15.774Z level=ERROR source=/home/runner/work/csi-driver/csi-driver/internal/app/app.go:321 msg=\"handler failed\" component=grpc-server err=\"rpc error: code = Internal desc = failed to publish volume: Get \\\"https://api.hetzner.cloud/v1/volumes/106045084\\\": connection reset by peer\""}]}}'
      fi
    elif [[ "$url" == *'%3Akube-system%3ADaemonSet%3Ahcloud-csi-node'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/csi-node-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"time=2026-09-20T03:30:18.447Z level=ERROR source=/home/runner/work/csi-driver/csi-driver/internal/app/app.go:321 msg=\"handler failed\" component=grpc-server err=\"rpc error: code = Internal desc = failed to publish volume: device \\\"/dev/disk/by-id/scsi-0HC_Volume_106045084\\\" not ready: no such file or directory\""}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"time=2026-09-20T03:30:18.447Z level=ERROR source=/home/runner/work/csi-driver/csi-driver/internal/app/app.go:321 msg=\"handler failed\" component=grpc-server err=\"rpc error: code = Internal desc = failed to publish volume: device \\\"/dev/disk/by-id/scsi-0HC_Volume_106045084\\\" not ready: permission denied\""}]}}'
      fi
    elif [[ "$url" == *'%3Akubescape%3ADeployment%3Aoperator'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/operator-mode")" = "daily-report" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"failed to send daily report","attributes":{"error":"failed to get latest version","service.name":"/k8s/kubescape/operator"}}]}}'
      elif [ "$(cat "${dir}/operator-mode")" = "daily-report-wrong-error" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"failed to send daily report","attributes":{"error":"failed to submit scan results","service.name":"/k8s/kubescape/operator"}}]}}'
      elif [ "$(cat "${dir}/operator-mode")" = "daily-report-wrong-service" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"failed to send daily report","attributes":{"error":"failed to get latest version","service.name":"/k8s/kubescape/kubevuln"}}]}}'
      elif [ "$(cat "${dir}/operator-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[
          {"severity":"error","message":"error in SBOMWatch","attributes":{"error":"missing WLID","service.name":"/k8s/kubescape/operator"}},
          {"severity":"error","message":"failed loading pod spec","attributes":{"error":"pods \"velero-daily-full-20260920021704-454s4\" not found","name":"podvolumebackup-velero-daily-full-20260920021704-454s4-d4083f6d-681a-42f6-9abf-27ee721bcf30-d5af-1a63","namespace":"velero","service.name":"/k8s/kubescape/operator","wlid":"wlid://cluster-prod/namespace-velero/pod-velero-daily-full-20260920021704-454s4"}},
          {"severity":"error","message":"failed loading pod spec","attributes":{"error":"pods \"velero-daily-full-20260920021704-kg7tt\" not found","name":"dataupload-velero-daily-full-20260920021704-kg7tt-7ffba5cb-38cf-404e-aa79-eeb6afbb2ff3-4776-a1e1","namespace":"velero","service.name":"/k8s/kubescape/operator","wlid":"wlid://cluster-prod/namespace-velero/pod-velero-daily-full-20260920021704-kg7tt"}}
        ]}}'
      elif [ "$(cat "${dir}/operator-mode")" = "malformed" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"failed loading pod spec","attributes":{"error":"pods \"velero-daily-full-20260920021704-454s4\" not found","name":null,"namespace":"velero","service.name":"/k8s/kubescape/operator","wlid":"wlid://cluster-prod/namespace-velero/pod-velero-daily-full-20260920021704-454s4"}}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"failed loading pod spec","attributes":{"error":"pods \"application-db-0\" not found","name":"containerprofile-application-db-0","namespace":"production","service.name":"/k8s/kubescape/operator","wlid":"wlid://cluster-prod/namespace-production/pod-application-db-0"}}]}}'
      fi
    elif [[ "$url" == *'%3Akubescape%3ADeployment%3Astorage'* ]]; then
      if [ "${severity}" = "fatal" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
      elif [ "$(cat "${dir}/storage-mode")" = "known" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"load metadata error","attributes":{"error":"failed to read metadata file: open /data/spdx.softwarecomposition.kubescape.io/vulnerabilitymanifests/kubescape/example-demo-image-993611.m: no such file or directory","service.name":"/k8s/kubescape/storage"}}]}}'
      elif [ "$(cat "${dir}/storage-mode")" = "malformed" ]; then
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"load metadata error","attributes":{"error":null,"service.name":"/k8s/kubescape/storage"}}]}}'
      else
        printf '%s\n' '{"data":{"status":"ok","entries":[{"severity":"error","message":"load metadata error","attributes":{"error":"failed to read metadata file: open /data/spdx.softwarecomposition.kubescape.io/vulnerabilitymanifests/kubescape/example-demo-image-993611.m: permission denied","service.name":"/k8s/kubescape/storage"}}]}}'
      fi
    else
      printf '%s\n' '{"data":{"status":"ok","entries":[]}}'
    fi
    ;;
  */inspection/*/config)
    if [ "${method}" = "POST" ]; then
      jq -cn --arg url "${url}" --argjson body "${payload}" '{url:$url,body:$body}' >>"${dir}/posts.ndjson"
    elif [[ "${url}" == *'/MemoryLeakPercent/'* ]]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":10},null,null]}}'
    elif [[ "${url}" == *'/DnsLatency/'* ]]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0.1},null,null]}}'
    elif [[ "${url}" == *'%3A_%3AUnknown%3Akubelet/inspection/NetworkTCPConnections/config'* ]]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":3}]}}'
    elif [[ "${url}" == *'%3A_%3AUnknown%3Ainit'* ]]; then
      current="$(cat "${dir}/init-current")"
      if [ "${current}" = "null" ]; then
        printf '%s\n' '{"form":{"configs":[{"threshold":0},null,null]}}'
      else
        printf '{"form":{"configs":[{"threshold":0},null,{"threshold":%s}]}}\n' "${current}"
      fi
    elif [[ "${url}" == *'%3Adex%3ADeployment%3Adex'* ]]; then
      current="$(cat "${dir}/dex-current")"
      if [ "${current}" = "null" ]; then
        printf '%s\n' '{"form":{"configs":[{"threshold":0},null,null]}}'
      else
        printf '{"form":{"configs":[{"threshold":0},null,{"threshold":%s}]}}\n' "${current}"
      fi
    elif [[ "${url}" == *'%3Akube-system%3AStaticPods%3Akube-controller-manager'* ]] &&
      { [ "$(cat "${dir}/controller-mode")" = "near-miss" ] ||
        [ "$(cat "${dir}/controller-mode")" = "daemonset-near-miss" ] ||
        [ "$(cat "${dir}/response-mode")" != "complete" ]; }; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":5000}]}}'
    elif [[ "${url}" == *'%3Aobservability%3AStatefulSet%3Acoroot-coroot'* ]] &&
      [ "$(cat "${dir}/coroot-mode")" != "known" ]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    elif [[ "${url}" == *'%3Aflux-system%3ADeployment%3Akustomize-controller'* ]] &&
      [ "$(cat "${dir}/kustomize-mode")" != "known" ]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    elif [[ "${url}" == *'%3Akube-system%3ADeployment%3Acluster-autoscaler-hetzner-cluster-autoscaler'* ]] &&
      { [ "$(cat "${dir}/autoscaler-mode")" = "near-miss" ] ||
        [ "$(cat "${dir}/autoscaler-mode")" = "lease-wrong-lock" ] ||
        [ "$(cat "${dir}/autoscaler-mode")" = "lease-permission" ] ||
        [ "$(cat "${dir}/autoscaler-mode")" = "lease-mixed" ]; }; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    elif [[ "${url}" == *'%3Avertical-pod-autoscaler%3ADeployment%3Avertical-pod-autoscaler-vpa-updater'* ]]; then
      # Reproduce the formerly reconciled finite exemption. The RBAC repair
      # must actively return it to inherited fail-visible behavior.
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    elif [[ "${url}" == *'%3Akubescape%3ADeployment%3Aoperator'* ]] &&
      [ "$(cat "${dir}/operator-mode")" != "known" ] &&
      [ "$(cat "${dir}/operator-mode")" != "daily-report" ]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":100}]}}'
    elif [[ "${url}" == *'%3Akubescape%3ADeployment%3Astorage'* ]] &&
      [ "$(cat "${dir}/storage-mode")" != "known" ]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    elif [[ "${url}" == *'%3Aobservability%3ADatabaseCluster%3Acoroot-db'* ]] &&
      [ "$(cat "${dir}/cnpg-instance-mode")" != "known" ] &&
      [ "$(cat "${dir}/cnpg-instance-mode")" != "excess" ]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    elif [[ "${url}" == *'%3Acnpg-system%3ADeployment%3Acloudnative-pg'* ]] &&
      [ "$(cat "${dir}/cnpg-mode")" != "known" ]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    elif { [[ "${url}" == *'%3Acrossplane-system%3ADeployment%3Acrossplane/inspection/LogErrors/config'* ]] ||
      [[ "${url}" == *'%3Acrossplane-system%3ADeployment%3Acrossplane-rbac-manager/inspection/LogErrors/config'* ]] ||
      [[ "${url}" == *'%3Akeda%3ADeployment%3Akeda-operator/inspection/LogErrors/config'* ]] ||
      [[ "${url}" == *'%3Areloader%3ADeployment%3Areloader-reloader/inspection/LogErrors/config'* ]] ||
      [[ "${url}" == *'%3Akube-system%3ADeployment%3Ahcloud-csi-controller/inspection/LogErrors/config'* ]] ||
      [[ "${url}" == *'%3Akube-system%3AStaticPods%3Akube-apiserver/inspection/LogErrors/config'* ]]; } &&
      [ "$(cat "${dir}/leader-mode")" != "known" ]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    elif [[ "${url}" == *'%3Akube-system%3ADeployment%3Ahcloud-csi-controller'* ]] &&
      [ "$(cat "${dir}/csi-controller-mode")" != "known" ]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    elif [[ "${url}" == *'%3Akube-system%3ADaemonSet%3Ahcloud-csi-node'* ]] &&
      [ "$(cat "${dir}/csi-node-mode")" != "known" ]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    elif [[ "${url}" == *'%3Aoauth2-proxy%3ADeployment%3Aoauth2-proxy'* ]] &&
      [ "$(cat "${dir}/oauth2-mode")" != "stale" ] &&
      [ "$(cat "${dir}/oauth2-mode")" != "excess" ]; then
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,{"threshold":10}]}}'
    else
      printf '%s\n' '{"form":{"configs":[{"threshold":0},null,null]}}'
    fi
    ;;
  *)
    printf 'unstubbed curl URL: %s\n' "${url}" >&2
    exit 1
    ;;
esac
STUB
  chmod +x "${dir}/bin/curl"
  printf '%s' "${dir}"
}

# Execute only the checked-in manifest script or a test-local mutation of it.
run_scenario() {
  local dir="$1"
  SCENARIO_DIR="${dir}" PATH="${dir}/bin:${PATH}" /bin/sh -c "${2:-${script_body}}"
}

# One observer owns the counters. A child must be observed before receiving
# its reply, and exceeding the capacity is rejected rather than queued.
observe_query_slots() {
  local dir="$1" limit overlap active=0 peak=0 event pid pending='' client decision
  limit="$(cat "${dir}/concurrency-limit")"
  overlap="$(cat "${dir}/minimum-query-overlap")"
  while IFS=' ' read -r -t 10 event pid <&6; do
    if [[ "$event" == finish && -z "$pid" ]]; then
      [[ "$active" == 0 && -z "$pending" ]] || return 1
      printf '%s' "$active" >"${dir}/active-queries"
      printf '%s' "$peak" >"${dir}/peak-queries"
      return 0
    fi
    [[ "$pid" =~ ^[1-9][0-9]*$ ]] || return 1
    case "$event" in
      start)
        [[ ! -e "${dir}/live-query-$pid" && -p "${dir}/query-$pid.gate" ]] || return 1
        : >"${dir}/live-query-$pid"
        active=$((active + 1))
        ((peak >= active)) || peak=$active
        decision=go
        ((active <= limit)) || decision=reject
        printf '%s' "$decision" >"${dir}/query-$pid.decision"
        pending="$pending $pid"
        printf 'start pid=%s active=%s decision=%s\n' "$pid" "$active" "$decision" >>"${dir}/query-events"
        if ((overlap == 0 || active >= overlap)); then
          for client in $pending; do
            exec 8<>"${dir}/query-$client.gate"
            printf '%s\n' "$(cat "${dir}/query-$client.decision")" >&8
            exec 8>&-
          done
          pending=''
          overlap=0
        fi
        ;;
      end)
        [[ -f "${dir}/live-query-$pid" && "$active" -gt 0 ]] || return 1
        rm "${dir}/live-query-$pid"
        active=$((active - 1))
        printf 'end pid=%s active=%s\n' "$pid" "$active" >>"${dir}/query-events"
        ;;
      *) return 1 ;;
    esac
  done
  return 1
}

# Run the scenario with one observer and require a complete event stream.
run_observed_scenario() {
  local dir="$1" observer_pid
  mkfifo "${dir}/query-events-pipe"
  exec 6<>"${dir}/query-events-pipe"
  observe_query_slots "$dir" &
  observer_pid=$!
  observed_scenario_status=0
  run_scenario "$dir" "${2:-${script_body}}" >"${dir}/output" 2>&1 || observed_scenario_status=$?
  printf 'finish\n' >&6
  wait "$observer_pid" || {
    dump_query_evidence "$dir"
    fail 'query observation was incomplete or inconsistent'
  }
  exec 6>&-
}

# Preserve captured output and counters when any observed assertion fails.
dump_query_evidence() {
  local dir="$1" evidence
  for evidence in output active-queries peak-queries query-events; do
    printf 'query evidence: %s\n' "$evidence" >&2
    if [[ -f "${dir}/${evidence}" ]]; then
      cat "${dir}/${evidence}" >&2
      printf '\n' >&2
    else
      printf '(not recorded)\n' >&2
    fi
  done
}

absent_log_stream_dir="$(setup_scenario absent-log-stream known null 'context deadline exceeded' null known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/init known known absent)"
absent_log_stream_output="$(run_scenario "${absent_log_stream_dir}" 2>&1)"
printf '%s\n' "${absent_log_stream_output}" | jq -s -e '
  length > 0 and
  all(.[]; .level == "info") and
  any(.[]; .msg == "autosuppressor-lifecycle skipped: no log stream for 95rsc5yp:observability:CronJob:coroot-alert-autosuppressor")
' >/dev/null || fail 'an absent Coroot log stream produced a recurring reconciler error'
jq -s -e '
  any(.[]; (.url | contains("%3Adex%3ADeployment%3Adex/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  all(.[]; .url | contains("%3Aobservability%3ACronJob%3Acoroot-alert-autosuppressor/inspection/LogErrors/config") | not)
' "${absent_log_stream_dir}/posts.ndjson" >/dev/null ||
  fail 'an absent log stream either stopped later policies or mutated a nonexistent policy target'
pass 'an absent Coroot log stream is a clean no-policy target'

known_dir="$(setup_scenario known known null)"
known_output="$(run_scenario "${known_dir}")"
[ "$(wc -l <"${known_dir}/dns-requests" | tr -d ' ')" -eq 1 ] ||
  fail 'one reconciliation must resolve the Coroot service only once'
[ "$(wc -l <"${known_dir}/cached-requests" | tr -d ' ')" -gt 20 ] ||
  fail 'ordinary API reads and policy writes must reuse the resolved service address'
[ "$(wc -l <"${absent_log_stream_dir}/dns-requests" | tr -d ' ')" -eq 1 ] ||
  fail 'HTTP status probes must also reuse the resolved service address'
pass 'one job-scoped DNS lookup serves every API request and status probe'

ipv6_dir="$(setup_scenario service-ipv6 known null)"
printf '%s' '2001:db8::10' >"${ipv6_dir}/service-address"
run_scenario "${ipv6_dir}" >/dev/null
[ "$(wc -l <"${ipv6_dir}/dns-requests" | tr -d ' ')" -eq 1 ] ||
  fail 'an IPv6 service address must also be cached within one run'
pass 'IPv6 service addresses use curl bracket syntax'

for invalid_address in '' 'not-an-address' 'dns-failure'; do
  invalid_dir="$(setup_scenario invalid-service-address known null)"
  printf '%s' "${invalid_address}" >"${invalid_dir}/service-address"
  if run_scenario "${invalid_dir}" >"${invalid_dir}/output" 2>&1; then
    fail 'failed DNS or an unusable address must stop reconciliation'
  fi
  [ ! -s "${invalid_dir}/posts.ndjson" ] ||
    fail 'failed service initialization must never mutate policy'
  [ ! -s "${invalid_dir}/cached-requests" ] ||
    fail 'an unusable address must never reach a policy request'
done
pass 'service initialization failures stop before policy reads or writes'
printf '%s\n' "${known_output}" | jq -s -e \
  'length > 0 and all(.[]; .level == "info" and (.msg | type == "string" and length > 0))' \
  >/dev/null || fail 'successful reconciliation must emit structured info JSON'

bounded_dir="$(COROOT_STUB_CONCURRENCY_LIMIT=4 setup_scenario bounded-concurrency known null)"
run_observed_scenario "${bounded_dir}"
bounded_output="$(cat "${bounded_dir}/output")"
[[ "$observed_scenario_status" == 0 ]] || {
  dump_query_evidence "$bounded_dir"
  fail "bounded reconciliation did not complete (status $observed_scenario_status)"
}
printf '%s\n' "${bounded_output}" | jq -s -e '
  length > 0 and all(.[]; .level == "info")
' >/dev/null || {
  dump_query_evidence "$bounded_dir"
  fail 'bounded Coroot capacity produced a synthetic query failure'
}
[ "$(cat "${bounded_dir}/peak-queries")" -le 4 ] || {
  dump_query_evidence "$bounded_dir"
  fail 'the reconciler exceeded the reviewed four-query Coroot capacity'
}
[[ "${script_body}" == *'MAX_CONCURRENT_RECONCILIATIONS=4'* ]] ||
  fail 'Coroot reconciliation must use the reviewed four-worker concurrency ceiling'
# These literal references keep the rendered shell contract reviewable.
# shellcheck disable=SC2016
[[ "${script_body}" == *'[ "$RECONCILIATION_COUNT" -ge "$MAX_CONCURRENT_RECONCILIATIONS" ]'* ]] ||
  fail 'the reconciliation queue must drain each bounded worker batch'
pass 'Coroot log queries respect the bounded worker capacity'

# Force the realistic regression to overlap five queries. The observer must
# reject excess work and the real reconciler must keep that failed query visible.
overflow_dir="$(COROOT_STUB_CONCURRENCY_LIMIT=4 COROOT_STUB_MIN_OVERLAP=5 setup_scenario query-overflow known null)"
overflow_script="${script_body/MAX_CONCURRENT_RECONCILIATIONS=4/MAX_CONCURRENT_RECONCILIATIONS=5}"
run_observed_scenario "$overflow_dir" "$overflow_script"
[[ "$(cat "$overflow_dir/peak-queries")" == 5 && "$(cat "$overflow_dir/active-queries")" == 0 ]] || {
  dump_query_evidence "$overflow_dir"
  fail 'the over-capacity control did not observe five overlapping queries and complete'
}
jq -s -e 'any(.[]; .level=="error" and (.msg | contains("query failed")))' \
  "$overflow_dir/output" >/dev/null || {
  dump_query_evidence "$overflow_dir"
  fail 'five overlapping queries did not fail visible'
}
pass 'a forced five-query overlap is rejected and remains visible'
jq -s -e '
  any(.[]; (.url | contains("%3A_%3AUnknown%3Akubelet/inspection/NetworkTCPConnections/config")) and .body.configs[2] == null) and
  any(.[]; (.url | contains("%3Akyverno%3ADeployment%3Akyverno-background-controller/inspection/MemoryLeakPercent/config")) and .body.configs[2].threshold == 35) and
  any(.[]; (.url | contains("%3Akyverno%3ADeployment%3Akyverno-cleanup-controller/inspection/MemoryLeakPercent/config")) and .body.configs[2].threshold == 40) and
  any(.[]; (.url | contains("%3Acrossplane-system%3ADeployment%3Acrossplane/inspection/MemoryLeakPercent/config")) and .body.configs[2].threshold == 35) and
  any(.[]; (.url | contains("%3A_%3AUnknown%3Aapid/inspection/MemoryLeakPercent/config")) and .body.configs[2].threshold == 250) and
  any(.[]; (.url | contains("%3A_%3AUnknown%3Aruntime/inspection/MemoryOOM/config")) and .body.configs[0].threshold == 0 and .body.configs[2].threshold == 1) and
  any(.[]; (.url | contains("%3Alonghorn-system%3ADaemonSet%3Aengine-image-ei-a4d05f02/inspection/MemoryOOM/config")) and .body.configs[0].threshold == 0 and .body.configs[2].threshold == 1) and
  any(.[]; (.url | contains("%3Akubescape%3ADeployment%3Akubescape/inspection/MemoryLeakPercent/config")) and .body.configs[2].threshold == 150) and
  any(.[]; (.url | contains("%3Akube-system%3ADaemonSet%3Acilium/inspection/DnsNxdomainErrors/config")) and .body.configs[2].threshold == 50000) and
  any(.[]; (.url | contains("%3Akubescape%3AStatefulSet%3Aalertmanager/inspection/DnsLatency/config")) and .body.configs[2].threshold == 0.75) and
  all(.[]; ((.url | contains("%3Akubescape%3AStatefulSet%3Aalertmanager/inspection/DnsServerErrors/config")) or (.url | contains("%3Akubescape%3AStatefulSet%3Aalertmanager/inspection/DnsNxdomainErrors/config"))) | not) and
  any(.[]; (.url | contains("%3Aobservability%3ACronJob%3Acoroot-alert-autosuppressor/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Adex%3ADeployment%3Adex/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Aoauth2-proxy%3ADeployment%3Aoauth2-proxy/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3A_%3AUnknown%3Ainit/inspection/LogErrors/config")) and .body.configs[2].threshold == 1000) and
  any(.[]; (.url | contains("%3Akube-system%3AStaticPods%3Akube-apiserver/inspection/LogErrors/config")) and .body.configs[2].threshold == 100) and
  any(.[]; (.url | contains("%3Akube-system%3AStaticPods%3Akube-controller-manager/inspection/LogErrors/config")) and .body.configs[2].threshold == 5000) and
  any(.[]; (.url | contains("%3Aobservability%3AStatefulSet%3Acoroot-coroot/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Aflux-system%3ADeployment%3Akustomize-controller/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Akube-system%3ADeployment%3Acluster-autoscaler-hetzner-cluster-autoscaler/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Avertical-pod-autoscaler%3ADeployment%3Avertical-pod-autoscaler-vpa-updater/inspection/LogErrors/config")) and .body.configs[2] == null) and
  any(.[]; (.url | contains("%3Avelero%3ADeployment%3Avelero/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Aobservability%3ADatabaseCluster%3Acoroot-db/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Acnpg-system%3ADeployment%3Acloudnative-pg/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Acrossplane-system%3ADeployment%3Acrossplane/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Acrossplane-system%3ADeployment%3Acrossplane-rbac-manager/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Akeda%3ADeployment%3Akeda-operator/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Areloader%3ADeployment%3Areloader-reloader/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Akube-system%3ADeployment%3Ahcloud-csi-controller/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Akube-system%3ADaemonSet%3Ahcloud-csi-node/inspection/LogErrors/config")) and .body.configs[2].threshold == 10) and
  any(.[]; (.url | contains("%3Akubescape%3ADeployment%3Aoperator/inspection/LogErrors/config")) and .body.configs[2].threshold == 100) and
  any(.[]; (.url | contains("%3Akubescape%3ADeployment%3Astorage/inspection/LogErrors/config")) and .body.configs[2].threshold == 10)
' "${known_dir}/posts.ndjson" >/dev/null ||
  fail 'reviewed evidence did not produce the exact app-level policies'
pass 'reviewed application-health signals receive narrow app-level policies'

for oauth2_mode in fresh malformed mixed; do
  oauth2_near_miss_dir="$(setup_scenario "oauth2-${oauth2_mode}" known null)"
  printf '%s' "${oauth2_mode}" >"${oauth2_near_miss_dir}/oauth2-mode"
  run_scenario "${oauth2_near_miss_dir}" >/dev/null
  jq -s -e '
    any(.[]; (.url | contains("%3Aoauth2-proxy%3ADeployment%3Aoauth2-proxy/inspection/LogErrors/config")) and .body.configs[2] == null)
  ' "${oauth2_near_miss_dir}/posts.ndjson" >/dev/null ||
    fail "oauth2-proxy ${oauth2_mode} cancellation evidence did not remain visible"
done
pass 'the oauth2-proxy stale-entry policy rejects fresh, malformed, and mixed errors'

oauth2_excess_dir="$(setup_scenario oauth2-excess known null)"
printf '%s' 'excess' >"${oauth2_excess_dir}/oauth2-mode"
run_scenario "${oauth2_excess_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Aoauth2-proxy%3ADeployment%3Aoauth2-proxy/inspection/LogErrors/config")) and .body.configs[2].threshold == 10)
' "${oauth2_excess_dir}/posts.ndjson" >/dev/null ||
  fail 'stale oauth2-proxy cancellations did not retain the finite ten-event cap'
pass 'excess stale oauth2-proxy cancellations still exceed the finite policy'

unknown_dir="$(setup_scenario unknown unknown 1)"
run_scenario "${unknown_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Adex%3ADeployment%3Adex/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${unknown_dir}/posts.ndjson" >/dev/null ||
  fail 'an unknown Dex error did not remove the reviewed app-level threshold'
pass 'an unreviewed log pattern fails closed and becomes visible'

runtime_dir="$(setup_scenario runtime known null 'permission denied' 1000)"
run_scenario "${runtime_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3A_%3AUnknown%3Ainit/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${runtime_dir}/posts.ndjson" >/dev/null ||
  fail 'a get-state error without exact deadline evidence did not remain visible'
pass 'a runtime state error requires exact timeout evidence'

runtime_sandbox_near_miss_dir="$(setup_scenario runtime-sandbox-near-miss known null 'context deadline exceeded' 1000 known complete known known known known known valid 'rpc error: code = PermissionDenied desc = forbidden')"
run_scenario "${runtime_sandbox_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3A_%3AUnknown%3Ainit/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${runtime_sandbox_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'a PodSandboxStatus failure other than the terminal NotFound race did not remain visible'
pass 'the Talos sandbox-status policy rejects non-NotFound failures'

runtime_sandbox_malformed_dir="$(setup_scenario runtime-sandbox-malformed known null 'context deadline exceeded' 1000 known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' scalar)"
run_scenario "${runtime_sandbox_malformed_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3A_%3AUnknown%3Ainit/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${runtime_sandbox_malformed_dir}/posts.ndjson" >/dev/null ||
  fail 'malformed PodSandboxStatus attributes left the previous Talos threshold active'
pass 'malformed Talos sandbox-status attributes remove the reviewed threshold'

runtime_sandbox_service_dir="$(setup_scenario runtime-sandbox-service known null 'context deadline exceeded' 1000 known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/other)"
run_scenario "${runtime_sandbox_service_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3A_%3AUnknown%3Ainit/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${runtime_sandbox_service_dir}/posts.ndjson" >/dev/null ||
  fail 'a PodSandboxStatus NotFound from another service did not remain visible'
pass 'the Talos sandbox-status policy rejects other services'

runtime_malformed_dir="$(setup_scenario runtime-malformed known null 'context deadline exceeded' 1000 known complete known known known known known malformed)"
run_scenario "${runtime_malformed_dir}" >/dev/null 2>&1 || true
jq -s -e '
  any(.[]; (.url | contains("%3A_%3AUnknown%3Ainit/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${runtime_malformed_dir}/posts.ndjson" >/dev/null ||
  fail 'malformed Talos attributes left the previous application threshold active'
pass 'malformed Talos runtime attributes remove the reviewed threshold'

controller_near_miss_dir="$(setup_scenario controller-near-miss known null 'context deadline exceeded' null near-miss)"
run_scenario "${controller_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akube-system%3AStaticPods%3Akube-controller-manager/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${controller_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'a CronJob conflict whose object name differs from the controller key did not remain visible'
pass 'the controller retry policy rejects same-shaped name mismatches'

controller_daemonset_near_miss_dir="$(setup_scenario controller-daemonset-near-miss known null)"
printf '%s' 'daemonset-near-miss' >"${controller_daemonset_near_miss_dir}/controller-mode"
run_scenario "${controller_daemonset_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akube-system%3AStaticPods%3Akube-controller-manager/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${controller_daemonset_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'a DaemonSet read-version retry for another workload did not remain visible'
pass 'the controller retry policy limits DaemonSet collisions to Longhorn CSI'

coroot_near_miss_dir="$(setup_scenario coroot-near-miss known null)"
printf '%s' 'near-miss' >"${coroot_near_miss_dir}/coroot-mode"
run_scenario "${coroot_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Aobservability%3AStatefulSet%3Acoroot-coroot/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${coroot_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'a Coroot response-write failure other than the exact broken pipe did not remain visible'
pass 'the Coroot response-write policy rejects changed socket failures'

kustomize_near_miss_dir="$(setup_scenario kustomize-near-miss known null 'context deadline exceeded' null known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/init near-miss)"
run_scenario "${kustomize_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Aflux-system%3ADeployment%3Akustomize-controller/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${kustomize_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'an uncorrelated Flux cancellation pair did not remain visible'
pass 'the Flux cancellation policy rejects uncorrelated or malformed entries'

autoscaler_near_miss_dir="$(setup_scenario autoscaler-near-miss known null 'context deadline exceeded' null known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/init known near-miss)"
run_scenario "${autoscaler_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akube-system%3ADeployment%3Acluster-autoscaler-hetzner-cluster-autoscaler/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${autoscaler_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'an uncorrelated CapacityBuffer retry pair did not remain visible'
pass 'the CapacityBuffer retry policy rejects uncorrelated entries'

autoscaler_lease_dir="$(setup_scenario autoscaler-lease known null 'context deadline exceeded' null known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/init known lease-retry)"
run_scenario "${autoscaler_lease_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akube-system%3ADeployment%3Acluster-autoscaler-hetzner-cluster-autoscaler/inspection/LogErrors/config")) and .body.configs[2].threshold == 10)
' "${autoscaler_lease_dir}/posts.ndjson" >/dev/null ||
  fail 'the exact recovered autoscaler lease retry did not receive the finite threshold'
pass 'the exact recovered autoscaler lease retry receives the finite policy'

for lease_mode in lease-wrong-lock lease-permission lease-mixed; do
  autoscaler_lease_near_miss_dir="$(setup_scenario "autoscaler-${lease_mode}" known null 'context deadline exceeded' null known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/init known "${lease_mode}")"
  run_scenario "${autoscaler_lease_near_miss_dir}" >/dev/null
  jq -s -e '
    any(.[]; (.url | contains("%3Akube-system%3ADeployment%3Acluster-autoscaler-hetzner-cluster-autoscaler/inspection/LogErrors/config")) and .body.configs[2] == null)
  ' "${autoscaler_lease_near_miss_dir}/posts.ndjson" >/dev/null ||
    fail "autoscaler ${lease_mode} evidence did not remain visible"
done
pass 'the autoscaler lease policy rejects wrong locks, permission failures, and mixed errors'

autoscaler_lease_excess_dir="$(setup_scenario autoscaler-lease-excess known null 'context deadline exceeded' null known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/init known lease-excess)"
run_scenario "${autoscaler_lease_excess_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akube-system%3ADeployment%3Acluster-autoscaler-hetzner-cluster-autoscaler/inspection/LogErrors/config")) and .body.configs[2].threshold == 10)
' "${autoscaler_lease_excess_dir}/posts.ndjson" >/dev/null ||
  fail 'the exact autoscaler lease retry did not retain the finite ten-event cap'
pass 'excess recovered autoscaler lease retries still exceed the finite policy'

leader_near_miss_dir="$(setup_scenario leader-near-miss known null 'context deadline exceeded' null known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/init known known present near-miss)"
run_scenario "${leader_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Acrossplane-system%3ADeployment%3Acrossplane/inspection/LogErrors/config")) and .body.configs[2] == null) and
  any(.[]; (.url | contains("%3Acrossplane-system%3ADeployment%3Acrossplane-rbac-manager/inspection/LogErrors/config")) and .body.configs[2] == null) and
  any(.[]; (.url | contains("%3Akeda%3ADeployment%3Akeda-operator/inspection/LogErrors/config")) and .body.configs[2] == null) and
  any(.[]; (.url | contains("%3Areloader%3ADeployment%3Areloader-reloader/inspection/LogErrors/config")) and .body.configs[2] == null) and
  any(.[]; (.url | contains("%3Akube-system%3ADeployment%3Ahcloud-csi-controller/inspection/LogErrors/config")) and .body.configs[2] == null) and
  any(.[]; (.url | contains("%3Akube-system%3AStaticPods%3Akube-apiserver/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${leader_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'a non-timeout or wrong-lock leader-election error did not remain visible'
pass 'recovered leader-election policies reject unrelated failures'

client_get_near_miss_dir="$(setup_scenario client-get-near-miss known null 'context deadline exceeded' null known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/init known known present client-get-near-miss)"
run_scenario "${client_get_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akube-system%3AStaticPods%3Akube-apiserver/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${client_get_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'a post-timeout write using the reviewed duration unit did not remain visible'
pass 'the kube-apiserver client-noise policy rejects non-GET post-timeout activity'

operator_near_miss_dir="$(setup_scenario operator-near-miss known null 'context deadline exceeded' null known complete near-miss)"
run_scenario "${operator_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akubescape%3ADeployment%3Aoperator/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${operator_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'a missing non-Velero pod did not remain visible'
pass 'the Kubescape lifecycle policy rejects unrelated missing workloads'

operator_daily_report_dir="$(setup_scenario operator-daily-report known null 'context deadline exceeded' null known complete daily-report)"
run_scenario "${operator_daily_report_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akubescape%3ADeployment%3Aoperator/inspection/LogErrors/config")) and .body.configs[2].threshold == 100)
' "${operator_daily_report_dir}/posts.ndjson" >/dev/null ||
  fail 'the intentionally blocked Kubescape daily telemetry check did not receive the finite policy'
pass 'the exact blocked Kubescape daily telemetry failure receives the finite policy'

for operator_daily_report_near_miss in daily-report-wrong-error daily-report-wrong-service; do
  operator_daily_report_near_miss_dir="$(setup_scenario "operator-${operator_daily_report_near_miss}" known null 'context deadline exceeded' null known complete "${operator_daily_report_near_miss}")"
  run_scenario "${operator_daily_report_near_miss_dir}" >/dev/null
  jq -s -e '
    any(.[]; (.url | contains("%3Akubescape%3ADeployment%3Aoperator/inspection/LogErrors/config")) and .body.configs[2] == null)
  ' "${operator_daily_report_near_miss_dir}/posts.ndjson" >/dev/null ||
    fail "the Kubescape ${operator_daily_report_near_miss} near miss did not remain visible"
done
pass 'the Kubescape daily telemetry policy rejects changed causes and services'

storage_near_miss_dir="$(setup_scenario storage-near-miss known null 'context deadline exceeded' null known complete known near-miss)"
run_scenario "${storage_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akubescape%3ADeployment%3Astorage/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${storage_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'a metadata read failure other than a repaired missing sidecar did not remain visible'
pass 'the Kubescape storage cleanup policy rejects unrelated metadata failures'

operator_malformed_dir="$(setup_scenario operator-malformed known null 'context deadline exceeded' null known complete malformed)"
run_scenario "${operator_malformed_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akubescape%3ADeployment%3Aoperator/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${operator_malformed_dir}/posts.ndjson" >/dev/null ||
  fail 'a Kubescape operator entry with malformed attributes did not fail closed'
pass 'malformed Kubescape operator attributes remove the reviewed threshold'

storage_malformed_dir="$(setup_scenario storage-malformed known null 'context deadline exceeded' null known complete known malformed)"
run_scenario "${storage_malformed_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Akubescape%3ADeployment%3Astorage/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${storage_malformed_dir}/posts.ndjson" >/dev/null ||
  fail 'a Kubescape storage entry with malformed attributes did not fail closed'
pass 'malformed Kubescape storage attributes remove the reviewed threshold'

lifecycle_near_miss_dir="$(setup_scenario lifecycle-near-miss known null 'context deadline exceeded' null known complete known known near-miss near-miss near-miss)"
run_scenario "${lifecycle_near_miss_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Acnpg-system%3ADeployment%3Acloudnative-pg/inspection/LogErrors/config")) and .body.configs[2] == null) and
  any(.[]; (.url | contains("%3Akube-system%3ADeployment%3Ahcloud-csi-controller/inspection/LogErrors/config")) and .body.configs[2] == null) and
  any(.[]; (.url | contains("%3Akube-system%3ADaemonSet%3Ahcloud-csi-node/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${lifecycle_near_miss_dir}/posts.ndjson" >/dev/null ||
  fail 'a near-miss backup deletion or volume-publish error did not remain visible'
pass 'backup deletion and volume-publish policies reject unrelated failures'

for cnpg_instance_mode in near-miss wrong-object malformed mixed; do
  cnpg_instance_near_miss_dir="$(setup_scenario "cnpg-instance-${cnpg_instance_mode}" known null 'context deadline exceeded' null known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/init known known present known "${cnpg_instance_mode}")"
  run_scenario "${cnpg_instance_near_miss_dir}" >/dev/null
  jq -s -e '
    any(.[]; (.url | contains("%3Aobservability%3ADatabaseCluster%3Acoroot-db/inspection/LogErrors/config")) and .body.configs[2] == null)
  ' "${cnpg_instance_near_miss_dir}/posts.ndjson" >/dev/null ||
    fail "CNPG database retention ${cnpg_instance_mode} evidence did not remain visible"
done
pass 'the CNPG database retention policy rejects unrelated, cross-object, malformed, and mixed failures'

cnpg_instance_excess_dir="$(setup_scenario cnpg-instance-excess known null 'context deadline exceeded' null known complete known known known known known valid 'rpc error: code = NotFound desc = an error occurred when try to find sandbox: not found' valid /talos/init known known present known excess)"
run_scenario "${cnpg_instance_excess_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Aobservability%3ADatabaseCluster%3Acoroot-db/inspection/LogErrors/config")) and .body.configs[2].threshold == 10)
' "${cnpg_instance_excess_dir}/posts.ndjson" >/dev/null ||
  fail 'excess CNPG retention conflicts did not retain the finite ten-event cap'
pass 'excess CNPG retention conflicts still exceed the finite policy'

truncated_dir="$(setup_scenario truncated known null 'context deadline exceeded' null known truncated)"
truncated_output="$(run_scenario "${truncated_dir}" 2>&1)"
printf '%s\n' "${truncated_output}" | jq -s -e '
  any(.[]; .level == "info" and (.msg | contains("raw-message response may be truncated"))) and
  all(.[]; (.level == "error" and (.msg | contains("raw-message response may be truncated"))) | not)
' >/dev/null ||
  fail 'a fail-closed truncation outcome self-alerted as a reconciler error'
jq -s -e '
  any(.[]; (.url | contains("%3Akube-system%3AStaticPods%3Akube-controller-manager/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${truncated_dir}/posts.ndjson" >/dev/null ||
  fail 'a log response at the raw-message limit did not remain visible'
pass 'a potentially truncated raw-message response fails closed'

invalid_dir="$(setup_scenario invalid known null 'context deadline exceeded' null known invalid)"
invalid_output="$(run_scenario "${invalid_dir}" 2>&1)"
printf '%s\n' "${invalid_output}" | jq -s -e '
  any(.[]; .level == "error" and (.msg | contains("invalid raw-message response")))
' >/dev/null ||
  fail 'a response missing the entries field was accepted as an empty result'
jq -s -e '
  any(.[]; (.url | contains("%3Akube-system%3AStaticPods%3Akube-controller-manager/inspection/LogErrors/config")) and .body.configs[2] == null)
' "${invalid_dir}/posts.ndjson" >/dev/null ||
  fail 'an invalid raw-message response did not remain visible'
pass 'an invalid raw-message response fails closed'

aged_dir="$(setup_scenario aged none 10)"
run_scenario "${aged_dir}" >/dev/null
jq -s -e '
  all(.[]; (.url | contains("%3Adex%3ADeployment%3Adex/inspection/LogErrors/config") | not))
' "${aged_dir}/posts.ndjson" >/dev/null ||
  fail 'an empty reviewed window removed the warm finite threshold'
pass 'an empty reviewed window keeps the finite threshold warm'

empty_unset_dir="$(setup_scenario empty-unset none null)"
run_scenario "${empty_unset_dir}" >/dev/null
jq -s -e '
  any(.[]; (.url | contains("%3Adex%3ADeployment%3Adex/inspection/LogErrors/config")) and .body.configs[2].threshold == 10)
' "${empty_unset_dir}/posts.ndjson" >/dev/null ||
  fail 'an empty reviewed window did not install the finite threshold'
pass 'an empty reviewed window installs the finite threshold when absent'
