#!/usr/bin/env bash

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
umami_dir="${root_dir}/k8s/bases/infrastructure/umami"
exception_dir="${root_dir}/k8s/bases/infrastructure/cluster-security-exceptions"
token_exception="${exception_dir}/umami-provisioning-service-account-token.yaml"
infrastructure_flux_kustomization="${root_dir}/k8s/clusters/base/flux-kustomization-infrastructure.yaml"
dr_rebuild_workflow="${root_dir}/.github/workflows/dr-rebuild.yaml"

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

for dependency in kubectl yq jq; do
  command -v "${dependency}" >/dev/null 2>&1 || fail "${dependency} is required"
done

raw_job_json="$(yq -o=json -I=0 '.' "${umami_dir}/job.yaml")"
jq -e '
  .spec.template.spec |
  (.containers | type == "array" and length > 0) and
  (.restartPolicy == "Never")
' <<<"${raw_job_json}" >/dev/null ||
  fail 'raw bootstrap Job must remain schema-valid before Kustomize replacement'
jq -e '.metadata.annotations["kustomize.toolkit.fluxcd.io/force"] == "enabled"' \
  <<<"${raw_job_json}" >/dev/null ||
  fail 'bootstrap Job must use Flux lowercase force annotation for immutable updates'
jq -e '
  .metadata.annotations["checkov.io/skip1"] == "CKV_K8S_8=inert source template is replaced before apply" and
  .metadata.annotations["checkov.io/skip2"] == "CKV_K8S_9=inert source template is replaced before apply" and
  ((.spec.template.metadata.annotations // {}) | has("checkov.io/skip1") | not) and
  ((.spec.template.metadata.annotations // {}) | has("checkov.io/skip2") | not)
' <<<"${raw_job_json}" >/dev/null ||
  fail 'raw Job Checkov suppressions must be resource-scoped at top-level metadata'

rendered_file="$(mktemp)"
cron_template_file="$(mktemp)"
job_template_file="$(mktemp)"
runtime_image_dir=''
cleanup() {
  local script_exit=$?
  if [[ -n "${runtime_image_dir}" ]]; then
    if [[ -s "${runtime_image_dir}/container.cid" ]]; then
      local container_id remaining_containers
      container_id="$(cat "${runtime_image_dir}/container.cid")"
      if [[ "${container_id}" =~ ^[0-9a-f]{64}$ ]]; then
        docker --config "${runtime_image_dir}" rm --force "${container_id}" >/dev/null 2>&1 || true
        if ! remaining_containers="$(docker --config "${runtime_image_dir}" ps --all --quiet --no-trunc --filter "id=${container_id}")" ||
          [[ -n "${remaining_containers}" ]]; then
          printf 'FAIL: selected-image proof container removal is unverified\n' >&2
          script_exit=1
        fi
      else
        printf 'FAIL: selected-image proof container identity is invalid\n' >&2
        script_exit=1
      fi
    fi
    rm -rf "${runtime_image_dir}"
  fi
  rm -f "${rendered_file}" "${cron_template_file}" "${job_template_file}"
  exit "${script_exit}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

kubectl kustomize "${umami_dir}" >"${rendered_file}" || fail 'Umami base must render'

resource_json() {
  local kind="$1"
  local name="$2"
  yq -o=json -I=0 \
    "select(.kind == \"${kind}\" and .metadata.name == \"${name}\")" \
    "${rendered_file}"
}

cron_json="$(resource_json CronJob umami-provision-tenants)"
job_json="$(resource_json Job umami-provision-tenants-bootstrap)"
lease_json="$(resource_json Lease umami-provision-tenants)"
role_json="$(resource_json Role umami-provision-tenants)"

[[ -n "${cron_json}" ]] || fail 'scheduled Umami provisioner CronJob is missing'
[[ -n "${job_json}" ]] || fail 'immediate Umami bootstrap Job is missing'
[[ -n "${lease_json}" ]] || fail 'shared Umami provisioning Lease is missing'
[[ -n "${role_json}" ]] || fail 'Lease-scoped Umami provisioner Role is missing'

jq -S '.spec.jobTemplate.spec.template' <<<"${cron_json}" >"${cron_template_file}"
jq -S '.spec.template' <<<"${job_json}" >"${job_template_file}"
cmp -s "${cron_template_file}" "${job_template_file}" ||
  fail 'bootstrap Job must use the CronJob pod template verbatim'
jq -e '.spec.jobTemplate.spec.activeDeadlineSeconds >= 1500' <<<"${cron_json}" >/dev/null ||
  fail 'scheduled Job deadline must cover legacy drain, a contending worker, its own login retries, and recovery margin'
jq -e '
  .spec.backoffLimit == 2147483647 and
  (.spec | has("activeDeadlineSeconds") | not)
' <<<"${job_json}" >/dev/null ||
  fail 'bootstrap Job must keep controller-level startup failures retryable instead of retaining Failed'
kubectl kustomize "${root_dir}/k8s/clusters/prod" |
  yq eval-all -o=json -I=0 'select(.apiVersion == "kustomize.toolkit.fluxcd.io/v1" and .kind == "Kustomization")' - |
  jq -se '
    def source: [.spec.sourceRef.kind, (.spec.sourceRef.namespace // .metadata.namespace), .spec.sourceRef.name];
    def waits_for($stages; $target; $seen):
      . as $current |
      any(.spec.dependsOn[]?;
        . as $dependency | $stages[$dependency.name] as $next |
        ($dependency.readyExpr // "") == "" and
        ($dependency.namespace // $current.metadata.namespace) == $next.metadata.namespace and
        ($next | source) == ($current | source) and
        ($seen | index($dependency.name)) == null and
        ($dependency.name == $target or ($next | waits_for($stages; $target; $seen + [$dependency.name]))));
    INDEX(.[]; .metadata.name) as $stages |
    $stages.infrastructure.spec.timeout == "30m" and
    $stages.infrastructure.spec.wait == true and
    $stages.apps.spec.prune == true and
    ($stages.apps | waits_for($stages; "infrastructure"; ["apps"]))
  ' >/dev/null ||
  fail 'apps must wait for infrastructure on the same revision before pruning its Umami inventory'

kubectl kustomize "${root_dir}/k8s/providers/hetzner/infrastructure" |
  yq eval-all -o=json -I=0 'select(.kind == "Lease" and .metadata.namespace == "umami" and .metadata.name == "umami-provision-tenants")' - |
  jq -se 'length == 1 and (.[0].metadata |
    .annotations["kustomize.toolkit.fluxcd.io/ssa"] == "Merge" and
    .labels["kustomize.toolkit.fluxcd.io/prune"] == "disabled" and
    (.annotations["kustomize.toolkit.fluxcd.io/prune"] | not))' >/dev/null ||
  fail 'infrastructure must protect the adopted Lease with the label that provisioners preserve'

bootstrap_jobs='[. | select(.kind == "Job" and .metadata.namespace == "umami" and .metadata.name == "umami-provision-tenants-bootstrap")] | length'
for stage in infrastructure apps; do
  expected=0
  [[ "${stage}" != infrastructure ]] || expected=1
  actual="$(kubectl kustomize "${root_dir}/k8s/providers/hetzner/${stage}" | yq eval-all -N "${bootstrap_jobs}" -)"
  [[ "${actual}" == "${expected}" ]] ||
    fail "production ${stage} must render ${expected} Umami bootstrap Jobs, got ${actual}"
done
grep -Fq -- '--for=condition=Ready --timeout=35m' "${dr_rebuild_workflow}" ||
  fail 'DR must wait longer than the infrastructure Flux recovery window'

jq -e '.spec | has("ttlSecondsAfterFinished") | not' <<<"${job_json}" >/dev/null ||
  fail 'bootstrap Job must remain completed so Flux cannot recreate it after TTL cleanup'
jq -e '.spec.template.spec.serviceAccountName == "umami-provision-tenants"' <<<"${job_json}" >/dev/null ||
  fail 'both provisioners must use the Lease-scoped service account'
jq -e '.spec.template.spec.automountServiceAccountToken == true' <<<"${job_json}" >/dev/null ||
  fail 'the provisioner needs its scoped service-account token to coordinate'
[[ -f "${token_exception}" ]] ||
  fail 'the required provisioner token must carry a workload-scoped Kubescape exception'
yq eval -e '
  (.spec.posture | length) == 1 and
  .spec.posture[0].controlID == "C-0034" and
  .spec.posture[0].action == "ignore" and
  (.spec.match.resources | length) == 2 and
  .spec.match.resources[0].apiGroup == "batch" and
  .spec.match.resources[0].kind == "CronJob" and
  .spec.match.resources[0].name == "^umami-provision-tenants$" and
  .spec.match.resources[1].apiGroup == "batch" and
  .spec.match.resources[1].kind == "Job" and
  .spec.match.resources[1].name == "^umami-provision-tenants-bootstrap$"
' "${token_exception}" >/dev/null ||
  fail 'the token exception must cover only the two Umami provisioning workloads'
grep -Fxq '  - umami-provisioning-service-account-token.yaml' "${exception_dir}/kustomization.yaml" ||
  fail 'the workload-scoped token exception must be rendered by the Platform'
jq -e '.spec.template.spec.containers[0].securityContext.readOnlyRootFilesystem == true' <<<"${job_json}" >/dev/null ||
  fail 'bootstrap provisioning must keep the container root filesystem immutable'
jq -e '
  .spec.template.spec.containers[0].securityContext |
  .allowPrivilegeEscalation == false and
  .runAsNonRoot == true and
  .capabilities.drop == ["ALL"]
' <<<"${job_json}" >/dev/null ||
  fail 'bootstrap provisioning must satisfy the enforced container security policy'

jq -e '.metadata.annotations["kustomize.toolkit.fluxcd.io/ssa"] == "IfNotPresent"' <<<"${lease_json}" >/dev/null ||
  fail 'Flux must create the Lease once without overwriting live lock state'
jq -e '(.metadata.annotations // {}) | has("kustomize.toolkit.fluxcd.io/prune") | not' <<<"${lease_json}" >/dev/null ||
  fail 'a Lease-less rollback must prune the lock so re-apply gets a fresh legacy-worker drain timestamp'
jq -e '(.metadata.labels // {}) | has("kustomize.toolkit.fluxcd.io/prune") | not' <<<"${lease_json}" >/dev/null ||
  fail 'the shared Lease must be prunable outside the production handoff'
jq -e '
  .rules == [{
    apiGroups: ["coordination.k8s.io"],
    resources: ["leases"],
    resourceNames: ["umami-provision-tenants"],
    verbs: ["get", "update"]
  }]
' <<<"${role_json}" >/dev/null || fail 'the service account may only read and update its named Lease'

provisioner_script="$(jq -r '.spec.template.spec.containers[0].command[-1]' <<<"${job_json}")"
grep -Fq 'acquireProvisioningLease' <<<"${provisioner_script}" ||
  fail 'the shared provisioner must acquire the Lease before calling Umami'
grep -Fq 'releaseProvisioningLease' <<<"${provisioner_script}" ||
  fail 'the shared provisioner must release the Lease after calling Umami'
grep -Fq 'const leaseDurationSeconds = 60;' <<<"${provisioner_script}" ||
  fail 'a crashed provisioner must leave only a short-lived Lease'
grep -Fq "const leaseMicroTime = () => new Date().toISOString().replace('Z', '000Z');" \
  <<<"${provisioner_script}" ||
  fail 'Lease timestamps must use the six fractional digits Kubernetes MicroTime requires'
[[ "$(grep -Fc 'leaseMicroTime' <<<"${provisioner_script}")" -ge 3 ]] ||
  fail 'Lease acquisition and renewal must share the Kubernetes-compatible clock'
grep -Fq 'async function renewProvisioningLease()' <<<"${provisioner_script}" ||
  fail 'an active provisioner must renew its short-lived Lease'
grep -Fq 'setInterval' <<<"${provisioner_script}" ||
  fail 'Lease renewal must continue throughout provisioning'
grep -Fq 'clearInterval' <<<"${provisioner_script}" ||
  fail 'Lease renewal must stop before release'
grep -Fq 'const leaseRenewalSafetyMarginMilliseconds = 15000;' <<<"${provisioner_script}" ||
  fail 'renewal retries must stop safely before the held Lease can expire'
grep -Fq 'lost.leaseOwnershipLost = true;' <<<"${provisioner_script}" ||
  fail 'Lease ownership loss must remain distinguishable from transient API failures'
grep -Fq 'let renewalWatchdog = setTimeout' <<<"${provisioner_script}" ||
  fail 'a transient renewal failure needs an independent Lease-expiry watchdog'
grep -Fq 'clearTimeout(renewalWatchdog);' <<<"${provisioner_script}" ||
  fail 'successful renewal and shutdown must clear the prior expiry watchdog'
grep -Fq 'if (e && e.leaseOwnershipLost) process.exit(provisioningFailureExitCode);' \
  <<<"${provisioner_script}" ||
  fail 'lost Lease ownership must stop provisioning immediately'
grep -Fq 'provisioning Lease renewal will retry:' <<<"${provisioner_script}" ||
  fail 'transient renewal failures must stay observable while later heartbeats retry'
grep -Fq 'req.setTimeout(10000' <<<"${provisioner_script}" ||
  fail 'a hung Lease API request must fail before the Lease can expire'
grep -Fq 'const umamiRequestTimeoutMilliseconds = 10000;' <<<"${provisioner_script}" ||
  fail 'a hung Umami HTTP operation must remain bounded inside the Job deadline'
grep -Fq 'const umamiProvisioningDeadline = Date.now() + 1200000;' <<<"${provisioner_script}" ||
  fail 'all Umami retries must share a deadline with recovery margin before the Job deadline'
grep -Fq 'const remainingRequestMilliseconds = umamiProvisioningDeadline - Date.now();' <<<"${provisioner_script}" ||
  fail 'each Umami fetch attempt must respect the shared provisioning deadline'
grep -Fq 'deadline.umamiProvisioningDeadlineExceeded = true;' <<<"${provisioner_script}" ||
  fail 'shared deadline expiry must remain distinguishable through every retry layer'
[[ "$(grep -Fc 'if (e && e.umamiProvisioningDeadlineExceeded) throw e;' <<<"${provisioner_script}")" -ge 2 ]] ||
  fail 'fetch and authentication retries must propagate shared deadline expiry immediately'
grep -Fq 'await sleep(Math.min(5000, Math.max(1, umamiProvisioningDeadline - Date.now())))' <<<"${provisioner_script}" ||
  fail 'the outer authentication loop must not sleep beyond the shared provisioning deadline'
grep -Fq 'signal: AbortSignal.timeout(Math.min(umamiRequestTimeoutMilliseconds, remainingRequestMilliseconds))' <<<"${provisioner_script}" ||
  fail 'every Umami fetch attempt must bound both headers and response-body reads'
grep -Fq 'const fetchOnce = async (u, o) =>' <<<"${provisioner_script}" ||
  fail 'non-idempotent Umami writes need a bounded single-attempt primitive'
grep -Fq "const c = await fetchOnce(base + '/api/teams'," <<<"${provisioner_script}" ||
  fail 'team creation must not blindly retry an ambiguous POST'
grep -Fq "console.warn('team creation response ambiguous; deferring another POST to the next scheduled reconciliation:'," <<<"${provisioner_script}" ||
  fail 'an ambiguous team create must remain observable'
if grep -Fq 'return await ensureTeam(token, name);' <<<"${provisioner_script}"; then
  fail 'an ambiguous team create must not race its own uncommitted POST with an immediate retry'
fi
grep -Fq 'team creation outcome ambiguous; deferring another POST to the next scheduled reconciliation' <<<"${provisioner_script}" ||
  fail 'an ambiguous team create must defer another POST until a later reconciliation re-lists first'
grep -Fq "const teamCreateNotBeforeAnnotation = 'platform.devantler.tech/team-create-not-before';" <<<"${provisioner_script}" ||
  fail 'ambiguous team creation needs a durable cooldown on the shared Lease'
grep -Fq 'waiting for ambiguous Umami team creation to settle' <<<"${provisioner_script}" ||
  fail 'every Lease contender must honor the durable ambiguous-create cooldown'
grep -Fq "throw new Error('provisioning Lease team-create cooldown is invalid');" <<<"${provisioner_script}" ||
  fail 'a malformed durable cooldown must fail closed instead of allowing another POST'
grep -Fq 'const leaseBody = (lease, spec, annotations = lease.metadata.annotations) =>' <<<"${provisioner_script}" ||
  fail 'ordinary Lease renewal and release must preserve the durable cooldown annotation'
grep -Fq 'labels: lease.metadata.labels,' <<<"${provisioner_script}" ||
  fail 'Lease writes must preserve the rollback protection label'
team_create_cooldown_line="$(grep -nF 'await setTeamCreateCooldown();' <<<"${provisioner_script}" | cut -d: -f1)"
team_create_post_line="$(grep -nF "const c = await fetchOnce(base + '/api/teams'," <<<"${provisioner_script}" | cut -d: -f1)"
[[ -n "${team_create_cooldown_line}" && -n "${team_create_post_line}" && "${team_create_cooldown_line}" -lt "${team_create_post_line}" ]] ||
  fail 'the durable cooldown must be armed before the non-idempotent team POST'
grep -Fq 'await clearTeamCreateCooldown();' <<<"${provisioner_script}" ||
  fail 'a definitively observed team-create result should clear its conservative cooldown'
grep -Fq "if (Date.now() >= umamiProvisioningDeadline) throw provisioningDeadlineExceeded(' while waiting for Lease');" <<<"${provisioner_script}" ||
  fail 'Lease contention must reach workload-specific failure handling before the Job deadline'
grep -Fq 'waiting for Umami provisioning Lease holder:' <<<"${provisioner_script}" ||
  fail 'a contending bootstrap must wait for the current Lease holder'
grep -Fq 'await sleep(Math.min(5000, Math.max(250, expiresAt - Date.now())))' \
  <<<"${provisioner_script}" ||
  fail 'Lease contention must retry on a bounded interval'
grep -Fq 'read.status === 403 || read.status === 404' <<<"${provisioner_script}" ||
  fail 'bootstrap must wait when Flux has not applied the Lease prerequisites yet'
grep -Fq 'waiting for Umami provisioning Lease prerequisites:' <<<"${provisioner_script}" ||
  fail 'Lease prerequisite retries must remain observable'
grep -Fq 'const leasePrerequisiteWaitMilliseconds = 60000;' <<<"${provisioner_script}" ||
  fail 'missing Lease prerequisites must stop retrying before the Job deadline'
grep -Fq 'Date.now() >= leasePrerequisiteWaitDeadline' <<<"${provisioner_script}" ||
  fail 'Lease prerequisite retries must hand control back to workload-specific failure handling'
grep -Fq 'const legacyProvisionerDrainSeconds = 480;' <<<"${provisioner_script}" ||
  fail 'the initial rollout must drain pre-Lease CronJob workers before provisioning'
grep -Fq "const fluxPruneAnnotation = 'kustomize.toolkit.fluxcd.io/prune';" <<<"${provisioner_script}" ||
  fail 'the provisioner must recognize a live Lease left non-prunable by an older rollout'
grep -Fq 'delete annotations[fluxPruneAnnotation];' <<<"${provisioner_script}" ||
  fail 'the migration must make an older live Lease prunable before a rollback'
grep -Fq "const legacyDrainUntilAnnotation = 'platform.devantler.tech/legacy-worker-drain-until';" <<<"${provisioner_script}" ||
  fail 'removing the legacy prune guard must arm a fresh durable worker-drain window'
grep -Fq 'waiting for pre-Lease Umami provisioners to drain' <<<"${provisioner_script}" ||
  fail 'legacy-worker drain must remain observable'
grep -Fq "const leaseCreatedMillis = Date.parse((lease.metadata || {}).creationTimestamp || '');" \
  <<<"${provisioner_script}" ||
  fail 'legacy-worker drain must be scoped to the first creation of the persistent Lease'
if grep -Fq 'return false;' <<<"${provisioner_script}"; then
  fail 'Lease contention must not complete a one-shot bootstrap without provisioning'
fi

jq -e '
  .spec.template.spec.containers[0].env[] |
  select(.name == "UMAMI_PROVISION_JOB_NAME") |
  .valueFrom.fieldRef.fieldPath == "metadata.labels['"'"'batch.kubernetes.io/job-name'"'"']"
' <<<"${job_json}" >/dev/null ||
  fail 'the shared template must identify the owning Job from its controller label'
grep -Fq "const bestEffortBootstrap = process.env.UMAMI_PROVISION_JOB_NAME === 'umami-provision-tenants-bootstrap';" \
  <<<"${provisioner_script}" ||
  fail 'only the immediate bootstrap may downgrade a provisioning failure'
grep -Fq 'const provisioningFailureExitCode = bestEffortBootstrap ? 0 : 1;' \
  <<<"${provisioner_script}" ||
  fail 'the bootstrap must complete while scheduled failures remain visible'
error_boundary_line="$(grep -nF '(async () => {' <<<"${provisioner_script}" | head -n 1 | cut -d: -f1)"
secret_initialization_line="$(grep -nF "const newPw = readSecretFile('umami-admin/password');" <<<"${provisioner_script}" | cut -d: -f1)"
tenant_initialization_line="$(grep -nF 'const tenants = JSON.parse(process.env.TENANTS);' <<<"${provisioner_script}" | cut -d: -f1)"
[[ -n "${error_boundary_line}" && -n "${secret_initialization_line}" && -n "${tenant_initialization_line}" ]] ||
  fail 'bootstrap initialization and its workload-specific error boundary must remain present'
[[ "${error_boundary_line}" -lt "${secret_initialization_line}" && "${error_boundary_line}" -lt "${tenant_initialization_line}" ]] ||
  fail 'secret and tenant initialization errors must use workload-specific failure handling'
[[ "$(grep -Fc 'process.exit(provisioningFailureExitCode);' <<<"${provisioner_script}")" -ge 2 ]] ||
  fail 'both heartbeat and provisioning failures must use the workload-specific result'
if grep -Fq 'process.exit(1)' <<<"${provisioner_script}"; then
  fail 'an unconditional failure path can retain a failed bootstrap and wedge Flux'
fi
grep -Fq 'best-effort bootstrap failed; the scheduled reconciler will retry' \
  <<<"${provisioner_script}" ||
  fail 'a failed immediate bootstrap must explain the scheduled recovery path'
grep -Fq 'provisioning Lease release failed:' <<<"${provisioner_script}" ||
  fail 'Lease release failure must be logged without replacing the provisioning result'
grep -Fq 'try { await releaseProvisioningLease(); }' <<<"${provisioner_script}" ||
  fail 'best-effort Lease release must preserve the original provisioning error'

job_health_count="$(yq eval '[.spec.healthCheckExprs[] | select(.apiVersion == "batch/v1" and .kind == "Job")] | length' "${infrastructure_flux_kustomization}")"
[[ "${job_health_count}" == 0 ]] ||
  fail 'Flux native Job health takes precedence over CEL overrides; do not install a dead bypass rule'

# Run the provisioner's own request helpers, not a copy of them, against a
# stubbed Umami on a virtual clock. The weekly database-credential rotation
# leaves an old server pod answering 500 for about 80 seconds (platform#2915),
# so a 5xx must be retried through that window and still fail the run after it.
command -v node >/dev/null 2>&1 || fail 'node is required to exercise the provisioner request helpers'
provisioner_node=(node)
case "${UMAMI_PROVISIONER_IMAGE_PROOF:-false}" in
  false) ;;
  true)
    command -v docker >/dev/null 2>&1 || fail 'docker is required for the selected-image runtime proof'
    command -v timeout >/dev/null 2>&1 || fail 'timeout is required to bound the selected-image runtime proof'
    runtime_image="$(jq -er '.spec.jobTemplate.spec.template.spec.containers[0].image' <<<"${cron_json}")"
    [[ "${runtime_image}" =~ ^ghcr\.io/umami-software/umami:[0-9]+\.[0-9]+\.[0-9]+@sha256:[0-9a-f]{64}$ ]] ||
      fail 'the runtime proof requires the exact digest-pinned Umami image'
    runtime_image_dir="$(mktemp -d)"
    provisioner_node=(
      timeout --signal=TERM --kill-after=10s 180s
      docker --config "${runtime_image_dir}" run --rm --pull=always -i
      --cidfile "${runtime_image_dir}/container.cid"
      --network none --read-only --user 65534:65534
      --cap-drop ALL --security-opt no-new-privileges
      --pids-limit 64 --memory 128m
      --tmpfs '/tmp:rw,noexec,nosuid,size=16m'
      --env PROVISIONER_SCRIPT --entrypoint node "${runtime_image}"
    )
    ;;
  *) fail 'UMAMI_PROVISIONER_IMAGE_PROOF must be true or false' ;;
esac
PROVISIONER_SCRIPT="${provisioner_script}" "${provisioner_node[@]}" - <<'EOF' || fail 'the provisioner must retry a transient 5xx and still surface one that outlasts its window'
const script = process.env.PROVISIONER_SCRIPT;
const start = script.indexOf('const umamiRequestTimeoutMilliseconds');
const end = script.indexOf('// The bootstrap Job and CronJob are different Kubernetes');
if (start < 0 || end < start) throw new Error('could not locate the request helpers in the provisioner script');
const helpers = script.slice(start, end);

const run = async (name, responses, expectStatus, expectCalls, deadlineMs = 1200000, retryServerErrors = true) => {
  let now = 0;
  const calls = [];
  let cancelled = 0;
  const clock = { now: () => now };
  const sleep = async (ms) => { now += ms; };
  // Every stubbed response carries a body, so a discarded 5xx can be seen to be
  // cancelled and the returned response can be seen to still be readable.
  const fetch = async () => {
    const next = responses[Math.min(calls.length, responses.length - 1)];
    calls.push(now);
    if (next === 'throw') throw new TypeError('fetch failed');
    const text = 'body-' + calls.length;
    const body = new ReadableStream({
      start(controller) { controller.enqueue(new TextEncoder().encode(text)); controller.close(); },
      cancel() { cancelled++; },
    });
    return new Response(body, { status: next });
  };
  const factory = new Function('Date', 'globalThis', 'sleep', 'umamiProvisioningDeadline', 'provisioningDeadlineExceeded', 'console',
    helpers + '\nreturn fetchRetry;');
  const fetchRetry = factory(clock, { fetch }, sleep, deadlineMs,
    () => Object.assign(new Error('deadline'), { umamiProvisioningDeadlineExceeded: true }), { log() {} });
  let status;
  let returnedBody;
  try {
    const response = await fetchRetry('http://umami.test/api/teams', {}, retryServerErrors);
    status = response.status;
    returnedBody = await response.text();
  } catch (e) { status = 'threw'; }
  if (status !== expectStatus) throw new Error(name + ': expected ' + expectStatus + ', got ' + status);
  if (expectCalls !== undefined && calls.length !== expectCalls) throw new Error(name + ': expected ' + expectCalls + ' calls, got ' + calls.length);
  if (now > deadlineMs) throw new Error(name + ': retried past the provisioning deadline');
  if (status !== 'threw' && returnedBody !== 'body-' + calls.length) throw new Error(name + ': the returned response body was not readable');
  const discardedServerErrors = calls.length - 1 - responses.slice(0, calls.length - 1).filter((r) => r === 'throw').length;
  if (status !== 'threw' && cancelled !== discardedServerErrors) throw new Error(name + ': ' + cancelled + ' discarded response bodies cancelled, expected ' + discardedServerErrors);
  return calls;
};

(async () => {
  const nativeResponse = await globalThis.fetch('data:text/plain,umami-runtime-proof');
  if (await nativeResponse.text() !== 'umami-runtime-proof') throw new Error('native fetch response was not readable');
  await run('success is returned at once', [200], 200, 1);
  await run('a client error is not retried', [404], 404, 1);
  await run('a transient 5xx is retried until it clears', [500, 500, 503, 200], 200, 4);
  // Longer than the measured ~80s rotation gap, still inside the window.
  await run('a 5xx lasting over 80 seconds still recovers', Array(21).fill(500).concat([200]), 200, 22);
  const persistent = await run('a 5xx that outlasts the window is returned', [500], 500);
  const span = persistent[persistent.length - 1] - persistent[0];
  if (span < 170000 || span > 180000) throw new Error('5xx retry window spans ' + span + 'ms, expected close to 180s');
  await run('5xx retries do not use up the network-failure budget', [500, 500, 500, 'throw', 'throw', 'throw', 'throw', 200], 200, 8);
  await run('network failures still give up after five attempts', ['throw'], 'threw', 5);
  await run('5xx retries stop at the provisioning deadline', [500], 500, undefined, 12000);
  await run('a caller that opts out gets the 5xx at once', [500, 200], 500, 1, 1200000, false);
  console.log('Umami provisioner request contracts passed on Node ' + process.version);
})().catch((e) => { console.error(e.message); process.exit(1); });
EOF

# Login opts out: ensureAuth already retries a failed login for about five minutes, and a
# three-minute window per attempt would hold a real outage until the provisioning deadline.
grep -Fq "fetchRetry(base + '/api/auth/login', { method: 'POST', headers: H(), body: JSON.stringify({ username: 'admin', password: pw }) }, false)" <<<"${provisioner_script}" ||
  fail 'login must not stack the 5xx retry window on the authentication retry loop'

printf 'Umami bootstrap is one-shot, immutable, and serialized with the scheduled reconciler.\n'
