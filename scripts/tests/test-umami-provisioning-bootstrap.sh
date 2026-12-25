#!/usr/bin/env bash

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
umami_dir="${root_dir}/k8s/bases/infrastructure/umami"
infrastructure_flux_kustomization="${root_dir}/k8s/clusters/base/flux-kustomization-infrastructure-deploy.yaml"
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

# A restore recreates the local password generators. Their first push must
# leave the recovered values in OpenBao available to the restored database.
kubectl kustomize "${root_dir}/k8s/bases/infrastructure/openbao/seed" |
  yq eval-all -o=json -I=0 'select(.kind == "PushSecret" and .metadata.namespace == "openbao")' - |
  jq -se '
    [.[] | select(.metadata.name | startswith("push-umami-"))] as $seeds |
    ([$seeds[].metadata.name] | sort) == [
      "push-umami-admin-password", "push-umami-app-secret", "push-umami-ascoachingogvaner-password"
    ] and all($seeds[]; .spec.updatePolicy == "IfNotExists" and .spec.deletionPolicy == "None")
  ' >/dev/null || fail 'Umami seeds must preserve credentials already present in OpenBao'

resource_json() {
  local kind="$1"
  local name="$2"
  yq -o=json -I=0 \
    "select(.kind == \"${kind}\" and .metadata.name == \"${name}\")" \
    "${rendered_file}"
}

cron_json="$(resource_json CronJob umami-provision-tenants)"
job_json="$(resource_json Job umami-provision-tenants-bootstrap)"
service_account_json="$(resource_json ServiceAccount umami-provision-tenants)"

[[ -n "${cron_json}" ]] || fail 'scheduled Umami admin password CronJob is missing'
[[ -n "${job_json}" ]] || fail 'immediate Umami bootstrap Job is missing'
[[ -n "${service_account_json}" ]] || fail 'the rotation pods must keep a declared ServiceAccount of their own'

jq -S '.spec.jobTemplate.spec.template' <<<"${cron_json}" >"${cron_template_file}"
jq -S '.spec.template' <<<"${job_json}" >"${job_template_file}"
cmp -s "${cron_template_file}" "${job_template_file}" ||
  fail 'bootstrap Job must use the CronJob pod template verbatim'
jq -e '
  .spec.schedule == "*/15 * * * *" and
  .spec.concurrencyPolicy == "Forbid" and
  .spec.jobTemplate.spec.backoffLimit == 0 and
  .spec.jobTemplate.spec.template.spec.restartPolicy == "Never"
' <<<"${cron_json}" >/dev/null ||
  fail 'the scheduled rotation must retry every 15 minutes with one attempt per run and never overlap itself'
job_deadline_seconds="$(jq -er '.spec.jobTemplate.spec.activeDeadlineSeconds | select(type == "number" and . > 0)' <<<"${cron_json}")" ||
  fail 'a hung scheduled run needs a controller deadline'
jq -e '
  .spec.backoffLimit == 2147483647 and
  (.spec | has("activeDeadlineSeconds") | not)
' <<<"${job_json}" >/dev/null ||
  fail 'bootstrap Job must keep controller-level startup failures retryable instead of retaining Failed'
kubectl kustomize "${root_dir}/k8s/clusters/prod" |
  yq eval-all -o=json -I=0 'select(.apiVersion == "kustomize.toolkit.fluxcd.io/v1" and .kind == "Kustomization")' - |
  jq -se --arg ready "has(status.conditions) && status.conditions.exists(c, c.type == 'Ready' && c.status == 'True')" '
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
    [$stages.apps.spec.healthCheckExprs[] | select(.apiVersion == "umami.m.crossplane.io/v1alpha1")] as $checks |
    $stages.infrastructure.spec.timeout == "30m" and
    $stages.infrastructure.spec.wait == true and
    $stages.apps.spec.prune == true and
    ($stages.apps | waits_for($stages; "infrastructure"; ["apps"])) and
    $stages.apps.spec.wait == true and
    ($checks | map(.kind) | sort) == ["Team", "TeamUser", "User", "Website"] and
    all($checks[]; .current == $ready)
  ' >/dev/null ||
  fail 'apps must follow infrastructure on the same revision and require explicit Ready=True for Umami configuration'

production_infrastructure="$(kubectl kustomize "${root_dir}/k8s/providers/hetzner/infrastructure")" ||
  fail 'production infrastructure must render'
bootstrap_jobs='[. | select(.kind == "Job" and .metadata.namespace == "umami" and .metadata.name == "umami-provision-tenants-bootstrap")] | length'
for stage in infrastructure apps; do
  expected=0
  [[ "${stage}" != infrastructure ]] || expected=1
  if [[ "${stage}" == infrastructure ]]; then
    actual="$(yq eval-all -N "${bootstrap_jobs}" - <<<"${production_infrastructure}")"
  else
    actual="$(kubectl kustomize "${root_dir}/k8s/providers/hetzner/${stage}" | yq eval-all -N "${bootstrap_jobs}" -)"
  fi
  [[ "${actual}" == "${expected}" ]] ||
    fail "production ${stage} must render ${expected} Umami bootstrap Jobs, got ${actual}"
done
grep -Fq -- '--for=condition=Ready --timeout=35m' "${root_dir}/scripts/wait-for-dr-flux-ready.sh" ||
  fail 'DR must wait longer than the infrastructure Flux recovery window'
yq -o=json '.jobs.rebuild.steps' "${dr_rebuild_workflow}" |
  jq -e '
    def position($step): [.[].id] | index($step);
    def step($id): .[] | select(.id == $id);
    def full_wait: "./scripts/run-ksail-prod.sh workload reconcile";
    ([.[] | select((.run // "") | contains(full_wait)) | .id] == ["reconcile"]) and
    (step("trigger_flux").run | contains("ocirepository.source.toolkit.fluxcd.io/flux-system")) and
    position("trigger_flux") < position("wait_flux_revision") and
    position("wait_flux_revision") < position("reseed_recovery_credential") and
    position("reseed_recovery_credential") < position("restore_umami") and
    position("restore_umami") < position("reconcile") and
    position("reconcile") < position("wait_flux") and
    (step("restore_umami").if | contains("inputs.restore")) and
    (step("reconcile").if == null) and (step("wait_flux").if == null)
  ' >/dev/null || fail 'a restoring rebuild must verify Umami after OpenBao and before full Flux readiness'

jq -e '.spec | has("ttlSecondsAfterFinished") | not' <<<"${job_json}" >/dev/null ||
  fail 'bootstrap Job must remain completed so Flux cannot recreate it after TTL cleanup'

# The script talks only to Umami, so the pods hold no Kubernetes identity worth a
# token: no token is mounted and nothing grants the account anything.
jq -e '
  .spec.template.spec.serviceAccountName == "umami-provision-tenants" and
  .spec.template.spec.automountServiceAccountToken == false
' <<<"${job_json}" >/dev/null ||
  fail 'the rotation pods must name their own account and mount no service-account token'
jq -e '.automountServiceAccountToken == false' <<<"${service_account_json}" >/dev/null ||
  fail 'the rotation ServiceAccount must not hand a token to a pod that omits the field'
account_bindings="$(yq eval-all -o=json -I=0 'select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding")' - <<<"${production_infrastructure}" |
  jq -se 'if length == 0 then error("no bindings rendered") else
    [.[] | . as $binding | select(any(.subjects[]?;
      .kind == "ServiceAccount" and .name == "umami-provision-tenants" and
      (.namespace // $binding.metadata.namespace) == "umami"))] | length end')" ||
  fail 'could not inspect the rendered bindings'
[[ "${account_bindings}" == 0 ]] ||
  fail "the rotation ServiceAccount must carry no grant, found ${account_bindings} binding(s)"

# The only credential in the pod is the managed admin password, read from a file.
jq -e '
  .spec.template.spec |
  (has("initContainers") | not) and
  (.containers | length) == 1 and
  (.volumes | sort_by(.name)) == [
    {name: "tmp", emptyDir: {sizeLimit: "128Mi"}},
    {name: "umami-admin", secret: {secretName: "umami-admin", defaultMode: 288}}
  ] and
  (.containers[0].volumeMounts | sort_by(.name)) == [
    {name: "tmp", mountPath: "/tmp"},
    {name: "umami-admin", mountPath: "/secrets/umami-admin", readOnly: true}
  ] and
  (.containers[0] | has("envFrom") | not) and
  ([.containers[0].env[].name] | sort) == ["UMAMI_BASE", "UMAMI_PROVISION_JOB_NAME"] and
  (.containers[0].env[] | select(.name == "UMAMI_BASE") | .value) == "http://umami-umami.umami.svc.cluster.local" and
  (.containers[0].env[] | select(.name == "UMAMI_PROVISION_JOB_NAME") | .valueFrom.fieldRef.fieldPath) ==
    "metadata.labels['"'"'batch.kubernetes.io/job-name'"'"']"
' <<<"${job_json}" >/dev/null ||
  fail 'the rotation pod may mount only the umami-admin Secret and receive only the Umami URL and its Job name'
runtime_image="$(jq -er '.spec.jobTemplate.spec.template.spec.containers[0].image' <<<"${cron_json}")"
[[ "${runtime_image}" =~ ^ghcr\.io/umami-software/umami:[0-9]+\.[0-9]+\.[0-9]+@sha256:[0-9a-f]{64}$ ]] ||
  fail 'the rotation must run the digest-pinned Umami image'
jq -e '.spec.template.spec.containers[0].command | length == 3 and .[0] == "node" and .[1] == "-e"' <<<"${job_json}" >/dev/null ||
  fail 'the rotation must run its inline script with node -e'
jq -e '.spec.template.spec.containers[0].securityContext.readOnlyRootFilesystem == true' <<<"${job_json}" >/dev/null ||
  fail 'bootstrap rotation must keep the container root filesystem immutable'
jq -e '
  .spec.template.spec.containers[0].securityContext |
  .allowPrivilegeEscalation == false and
  .runAsNonRoot == true and
  .capabilities.drop == ["ALL"]
' <<<"${job_json}" >/dev/null ||
  fail 'bootstrap rotation must satisfy the enforced container security policy'

job_health_count="$(yq eval '[.spec.healthCheckExprs[] | select(.apiVersion == "batch/v1" and .kind == "Job")] | length' "${infrastructure_flux_kustomization}")"
[[ "${job_health_count}" == 0 ]] ||
  fail 'Flux native Job health takes precedence over CEL overrides; do not install a dead bypass rule'

provisioner_script="$(jq -r '.spec.template.spec.containers[0].command[-1]' <<<"${job_json}")"

# Login opts out of the 5xx retry window: the outer loop already retries a failed login for about
# five minutes, and a three-minute window per attempt would hold a real outage until the deadline.
grep -Fq "fetchRetry(base + '/api/auth/login', { method: 'POST', headers: H(), body: JSON.stringify({ username: 'admin', password: pw }) }, false)" <<<"${provisioner_script}" ||
  fail 'login must not stack the 5xx retry window on the authentication retry loop'

# Run the script itself, not a copy of it, on a virtual clock against a fake Umami
# with one admin login. Its only module, file, environment variables and network
# are stubs, so anything else it reaches for fails the run. Then exercise its
# request helpers alone: the weekly database-credential rotation leaves an old
# server pod answering 500 for about 80 seconds (platform#2915), so a 5xx must be
# retried through that window and still fail the run after it.
command -v node >/dev/null 2>&1 || fail 'node is required to run the rotation script'
provisioner_node=(node)
case "${UMAMI_PROVISIONER_IMAGE_PROOF:-false}" in
  false) ;;
  true)
    command -v docker >/dev/null 2>&1 || fail 'docker is required for the selected-image runtime proof'
    command -v timeout >/dev/null 2>&1 || fail 'timeout is required to bound the selected-image runtime proof'
    runtime_image_dir="$(mktemp -d)"
    provisioner_node=(
      timeout --signal=TERM --kill-after=10s 180s
      docker --config "${runtime_image_dir}" run --rm --pull=always -i
      --cidfile "${runtime_image_dir}/container.cid"
      --network none --read-only --user 65534:65534
      --cap-drop ALL --security-opt no-new-privileges
      --pids-limit 64 --memory 128m
      --tmpfs '/tmp:rw,noexec,nosuid,size=16m'
      --env PROVISIONER_SCRIPT --env JOB_DEADLINE_SECONDS --entrypoint node "${runtime_image}"
    )
    ;;
  *) fail 'UMAMI_PROVISIONER_IMAGE_PROOF must be true or false' ;;
esac
PROVISIONER_SCRIPT="${provisioner_script}" JOB_DEADLINE_SECONDS="${job_deadline_seconds}" "${provisioner_node[@]}" - <<'EOF' || fail 'the admin password rotation contracts must hold'
const vm = require('vm');
const script = process.env.PROVISIONER_SCRIPT;
const jobDeadlineMs = Number(process.env.JOB_DEADLINE_SECONDS) * 1000;
const fluxHealthWaitMs = 30 * 60 * 1000;
const requiredSpareMs = 4 * 60 * 1000;
const base = 'http://umami-umami.umami.svc.cluster.local';
const passwordFile = '/secrets/umami-admin/password';
const managed = 'managed-admin-password-from-openbao';
const scheduledJob = 'umami-provision-tenants-29400000';
const bootstrapJob = 'umami-provision-tenants-bootstrap';
if (!(jobDeadlineMs > 0)) throw new Error('JOB_DEADLINE_SECONDS is missing');

const json = (status, body) => new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } });
const networkFailure = () => new TypeError('fetch failed');

// One admin login whose password a run may change, as Umami's API behaves:
// a login needs the current password, and a change needs a session and the
// current password. `intercept` may answer or alter state before Umami does.
const fakeUmami = ({ password = 'umami', intercept } = {}) => {
  const umami = { password, sessions: new Set(), changes: [], changeRequests: 0, logins: [] };
  let issued = 0;
  umami.handle = async (request, clock) => {
    if (intercept) {
      const answer = await intercept(request, umami, clock);
      if (answer instanceof Error) throw answer;
      if (answer) return answer;
    }
    if (request.method === 'POST' && request.path === '/api/auth/login') {
      umami.logins.push({ password: request.body.password, accepted: request.body.username === 'admin' && request.body.password === umami.password });
      if (!umami.logins[umami.logins.length - 1].accepted) return json(401, { message: 'Incorrect username and/or password.' });
      const token = 'session-' + (++issued);
      umami.sessions.add(token);
      return json(200, { token, user: { username: 'admin' } });
    }
    if (request.method === 'POST' && request.path === '/api/me/password') {
      umami.changeRequests++;
      if (!umami.sessions.has((request.authorization || '').replace(/^Bearer /, ''))) return json(401, { message: 'Unauthorized' });
      if (request.body.currentPassword !== umami.password) return json(400, { message: 'Current password is incorrect' });
      umami.changes.push({ from: request.body.currentPassword, to: request.body.newPassword });
      umami.password = request.body.newPassword;
      return json(200, { username: 'admin' });
    }
    return json(404, { message: 'not found' });
  };
  return umami;
};

const runScript = async ({ umami, jobName = scheduledJob, secret = managed }) => {
  let now = 0;
  const run = { requests: [], fileReads: [], envReads: [], modules: [], logs: [], exits: [], unbounded: [] };
  const timeouts = new WeakMap();
  const fs = {
    readFileSync(path, encoding) {
      run.fileReads.push(path);
      if (path !== passwordFile || encoding !== 'utf8' || secret === null) {
        throw Object.assign(new Error('ENOENT: no such file or directory, open ' + path), { code: 'ENOENT' });
      }
      return secret;
    },
  };
  const sandbox = {
    require: (name) => {
      run.modules.push(name);
      if (name !== 'fs') throw new Error('unexpected module ' + name);
      return fs;
    },
    process: {
      env: new Proxy({ UMAMI_BASE: base, UMAMI_PROVISION_JOB_NAME: jobName }, {
        get(target, key) { if (typeof key === 'string') run.envReads.push(key); return target[key]; },
      }),
      exit: (code) => { run.exits.push(code); },
    },
    console: Object.fromEntries(['log', 'warn', 'error'].map((level) => [level, (...args) => run.logs.push(args.join(' '))])),
    Date: class extends Date { static now() { return now; } },
    setTimeout: (callback, ms) => { now += Math.max(0, Number(ms) || 0); setImmediate(callback); return 0; },
    AbortSignal: { timeout: (ms) => { const signal = new AbortController().signal; timeouts.set(signal, ms); return signal; } },
    URL,
    fetch: async (url, options = {}) => {
      const timeoutMs = timeouts.get(options.signal);
      if (!(timeoutMs > 0 && timeoutMs <= 10000)) run.unbounded.push(url);
      const target = new URL(url);
      const request = {
        at: now,
        origin: target.origin,
        method: options.method || 'GET',
        path: target.pathname,
        body: options.body === undefined ? undefined : JSON.parse(options.body),
        authorization: (options.headers || {}).authorization,
      };
      run.requests.push(request);
      return umami.handle(request, { now: () => now, hang: () => { now += timeoutMs; return new DOMException('The operation was aborted due to timeout', 'TimeoutError'); } });
    },
  };
  await vm.runInNewContext(script, sandbox, { filename: 'umami-admin-password-rotation.js' });
  run.exitCode = run.exits.length ? run.exits[0] : 0;
  run.output = run.logs.join('\n');
  run.endedAt = now;
  return run;
};

const assert = (name, condition, message) => {
  if (!condition) throw new Error(name + ': ' + message);
};
// Every run, whatever Umami does: the script loads nothing but fs, reads nothing
// but the managed password, talks only to Umami with bounded requests, and ends
// in time to report its own error.
const assertContained = (name, run) => {
  assert(name, JSON.stringify(run.modules) === JSON.stringify(['fs']), 'loaded modules ' + JSON.stringify(run.modules));
  assert(name, JSON.stringify(run.fileReads) === JSON.stringify([passwordFile]), 'read files ' + JSON.stringify(run.fileReads));
  assert(name, run.envReads.every((key) => key === 'UMAMI_BASE' || key === 'UMAMI_PROVISION_JOB_NAME'), 'read environment ' + JSON.stringify(run.envReads));
  assert(name, run.requests.every((request) => request.origin === base), 'sent a request outside Umami');
  assert(name, run.unbounded.length === 0, 'sent requests without a bounded timeout: ' + run.unbounded.join(', '));
  assert(name, run.exits.length <= 1, 'exited more than once');
  assert(name, run.endedAt + requiredSpareMs <= jobDeadlineMs, 'ended at ' + run.endedAt + 'ms, too close to the Job deadline of ' + jobDeadlineMs + 'ms');
  assert(name, run.endedAt + requiredSpareMs <= fluxHealthWaitMs, 'ended at ' + run.endedAt + 'ms, too close to the Flux health wait');
};
const loginsWith = (run, password) => run.requests.filter((r) => r.path === '/api/auth/login' && r.body.password === password).length;
const changeRequests = (run) => run.requests.filter((r) => r.path === '/api/me/password');

// A failing scenario must fail the scheduled run and be downgraded only for
// the bootstrap Job, which Flux must never see Failed.
const expectFailure = async (name, makeUmami, expectedError, options = {}) => {
  const scheduled = await runScript({ umami: makeUmami(), ...options });
  assertContained(name, scheduled);
  assert(name, scheduled.exitCode === 1, 'the scheduled run exited ' + scheduled.exitCode + ', not 1');
  assert(name, scheduled.output.includes(expectedError), 'the scheduled run did not report "' + expectedError + '":\n' + scheduled.output);
  assert(name, !scheduled.output.includes('best-effort'), 'the scheduled run called its failure best-effort');
  const bootstrap = await runScript({ umami: makeUmami(), ...options, jobName: bootstrapJob });
  assertContained(name + ' (bootstrap)', bootstrap);
  assert(name, bootstrap.exits.length === 1 && bootstrap.exitCode === 0, 'the bootstrap did not complete best-effort');
  assert(name, bootstrap.output.includes(expectedError) && bootstrap.output.includes('best-effort bootstrap failed'), 'the bootstrap hid its failure');
  return scheduled;
};

(async () => {
  {
    const name = 'a fresh Umami gets the managed password';
    const umami = fakeUmami();
    const run = await runScript({ umami });
    assertContained(name, run);
    assert(name, run.exitCode === 0 && run.exits.length === 0, 'the run failed:\n' + run.output);
    assert(name, umami.password === managed, 'the admin password is still ' + JSON.stringify(umami.password));
    assert(name, JSON.stringify(umami.changes) === JSON.stringify([{ from: 'umami', to: managed }]), 'changes ' + JSON.stringify(umami.changes));
    assert(name, JSON.stringify(run.requests.map((r) => r.path + ':' + (r.body.password || r.body.newPassword))) === JSON.stringify([
      '/api/auth/login:' + managed, '/api/auth/login:umami', '/api/me/password:' + managed, '/api/auth/login:' + managed,
    ]), 'expected managed login, default login, one change and a confirming managed login; got ' + run.requests.map((r) => r.path).join(', '));
    assert(name, umami.logins[umami.logins.length - 1].accepted, 'the change was not confirmed with the managed password');
    assert(name, run.output.includes('rotated default admin password to the managed value'), 'the rotation was not logged');
  }
  {
    const name = 'an Umami already on the managed password is left alone';
    const umami = fakeUmami({ password: managed });
    const run = await runScript({ umami });
    assertContained(name, run);
    assert(name, run.exitCode === 0 && run.exits.length === 0, 'the run failed:\n' + run.output);
    assert(name, run.requests.length === 1 && loginsWith(run, managed) === 1, 'expected one managed login, got ' + run.requests.length + ' requests');
    assert(name, loginsWith(run, 'umami') === 0 && umami.changeRequests === 0, 'the run sent the default password or a change');
  }
  {
    const name = 'a run that loses the race to another run succeeds with the managed password';
    // The other run changes the password between this run's default login and its change.
    const umami = fakeUmami({
      intercept: (request, state) => {
        if (request.path === '/api/me/password' && state.password === 'umami') state.password = managed;
      },
    });
    const run = await runScript({ umami });
    assertContained(name, run);
    assert(name, run.exitCode === 0 && run.exits.length === 0, 'the scheduled run failed:\n' + run.output);
    assert(name, umami.password === managed && umami.changes.length === 0, 'Umami accepted a second change');
    assert(name, changeRequests(run).length === 1, 'the run repeated its refused change');
    assert(name, run.output.includes('already rotated'), 'the lost race was not logged');
  }
  {
    const name = 'a run that finds the default already gone succeeds with the managed password';
    // The other run changes the password between this run's two logins.
    const umami = fakeUmami({
      intercept: (request, state) => {
        if (request.path === '/api/auth/login' && request.body.password === 'umami') state.password = managed;
      },
    });
    const run = await runScript({ umami });
    assertContained(name, run);
    assert(name, run.exitCode === 0 && run.exits.length === 0, 'the scheduled run failed:\n' + run.output);
    assert(name, changeRequests(run).length === 0, 'the run tried a change it could not make');
  }
  {
    const name = 'two scheduled runs at once both succeed';
    const umami = fakeUmami();
    const runs = await Promise.all([runScript({ umami }), runScript({ umami })]);
    runs.forEach((run, i) => {
      assertContained(name + ' #' + i, run);
      assert(name, run.exitCode === 0 && run.exits.length === 0, 'run #' + i + ' failed:\n' + run.output);
    });
    // Both log in with the default before either changes it, so both send a change.
    assert(name, umami.changeRequests === 2, 'the runs did not overlap: ' + umami.changeRequests + ' change request(s)');
    assert(name, umami.password === managed && umami.changes.length === 1, 'the password ended as ' + JSON.stringify(umami.password));
    assert(name, umami.changes.every((change) => change.to === managed), 'a run set another password');
  }
  {
    const name = 'a run waits for Umami to come up, then rotates';
    // Unreachable for half a minute, then 503 while rolling for another minute.
    const umami = fakeUmami({
      intercept: (request, state, clock) => {
        if (clock.now() < 30000) return networkFailure();
        if (clock.now() < 90000) return json(503, { message: 'starting' });
      },
    });
    const run = await runScript({ umami });
    assertContained(name, run);
    assert(name, run.exitCode === 0 && run.exits.length === 0, 'the run failed:\n' + run.output);
    assert(name, umami.password === managed, 'the run gave up before Umami came up');
    assert(name, run.output.includes('waiting for umami to be ready'), 'the wait was not logged');
  }
  {
    const name = 'a 5xx on the change is retried through a database-credential rotation';
    const umami = fakeUmami({
      intercept: (request, state, clock) => {
        if (request.path === '/api/me/password' && clock.now() < 80000) return json(500, { message: 'P1000' });
      },
    });
    const run = await runScript({ umami });
    assertContained(name, run);
    assert(name, run.exitCode === 0 && run.exits.length === 0, 'the run failed:\n' + run.output);
    assert(name, umami.password === managed && umami.changes.length === 1, 'the change did not land once');
  }
  {
    const scheduled = await expectFailure('a refused change fails once and is not repeated',
      () => fakeUmami({ intercept: (request) => { if (request.path === '/api/me/password') return json(400, { message: 'rejected' }); } }),
      'admin password rotation failed: 400');
    assert('a refused change', changeRequests(scheduled).length === 1, 'the refused change was sent ' + changeRequests(scheduled).length + ' times');
  }
  {
    const scheduled = await expectFailure('neither password works',
      () => fakeUmami({ password: 'set-by-hand' }),
      'could not authenticate to umami after retries; last login failure: HTTP 401');
    assert('neither password works', changeRequests(scheduled).length === 0, 'the run tried a change');
  }
  {
    const scheduled = await expectFailure('Umami keeps answering 503',
      () => fakeUmami({ intercept: () => json(503, { message: 'down' }) }),
      'could not authenticate to umami after retries; last login failure: HTTP 503');
    // About five minutes of 5-second waits; a 5xx window per login would run into the deadline.
    assert('Umami keeps answering 503', scheduled.endedAt <= 6 * 60 * 1000, 'waited ' + scheduled.endedAt + 'ms');
  }
  await expectFailure('Umami is unreachable',
    () => fakeUmami({ intercept: () => networkFailure() }),
    'last login failure: network: TypeError: fetch failed');
  await expectFailure('every request hangs until its timeout',
    () => fakeUmami({ intercept: (request, state, clock) => clock.hang() }),
    'Umami provisioning deadline exceeded');
  for (const [name, secret, error] of [
    ['the managed password file is empty', '', 'is empty'],
    ['the managed password file is missing', null, 'ENOENT'],
  ]) {
    const scheduled = await expectFailure(name, () => fakeUmami(), error, { secret });
    assert(name, scheduled.requests.length === 0, 'the run called Umami without a managed password');
  }
  console.log('Umami admin password rotation contracts passed on Node ' + process.version);

  // The request helpers on their own.
  const start = script.indexOf('const umamiRequestTimeoutMilliseconds');
  const end = script.indexOf('// Why each login attempt failed');
  if (start < 0 || end < start) throw new Error('could not locate the request helpers in the rotation script');
  const helpers = script.slice(start, end);
  const runHelper = async (name, responses, expectStatus, expectCalls, deadlineMs = 1200000, retryServerErrors = true) => {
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
      const response = await fetchRetry('http://umami.test/api/me/password', {}, retryServerErrors);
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
  const nativeResponse = await globalThis.fetch('data:text/plain,umami-runtime-proof');
  if (await nativeResponse.text() !== 'umami-runtime-proof') throw new Error('native fetch response was not readable');
  await runHelper('success is returned at once', [200], 200, 1);
  await runHelper('a client error is not retried', [404], 404, 1);
  await runHelper('a transient 5xx is retried until it clears', [500, 500, 503, 200], 200, 4);
  // Longer than the measured ~80s rotation gap, still inside the window.
  await runHelper('a 5xx lasting over 80 seconds still recovers', Array(21).fill(500).concat([200]), 200, 22);
  const persistent = await runHelper('a 5xx that outlasts the window is returned', [500], 500);
  const span = persistent[persistent.length - 1] - persistent[0];
  if (span < 170000 || span > 180000) throw new Error('5xx retry window spans ' + span + 'ms, expected close to 180s');
  await runHelper('5xx retries do not use up the network-failure budget', [500, 500, 500, 'throw', 'throw', 'throw', 'throw', 200], 200, 8);
  await runHelper('network failures still give up after five attempts', ['throw'], 'threw', 5);
  await runHelper('5xx retries stop at the provisioning deadline', [500], 500, undefined, 12000);
  await runHelper('a caller that opts out gets the 5xx at once', [500, 200], 500, 1, 1200000, false);
  console.log('Umami request helper contracts passed on Node ' + process.version);
})().catch((e) => { console.error(e.message); process.exit(1); });
EOF

printf 'Umami admin password rotation runs at once and on schedule, rotates only the default, and is safe to overlap.\n'
