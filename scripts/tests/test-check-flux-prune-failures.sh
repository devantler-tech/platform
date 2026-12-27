#!/usr/bin/env bash
# Offline regressions for scripts/check-flux-prune-failures.sh (#4734): a fake
# kubectl serves Kustomization events and statuses, so no cluster or credential
# is used.
# shellcheck disable=SC2016 # $older belongs to the jq filters.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
script="${repo_root}/scripts/check-flux-prune-failures.sh"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT

readonly digest='sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
readonly older='sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'
readonly layers='flux-system bootstrap infrastructure-controllers infrastructure infrastructure-tenants infrastructure-services apps'
fake_kubectl="${tmp_dir}/kubectl"

# Serves the events file, and one status file per call: FAKE_STATUS_FILES is a
# colon-separated list whose last entry repeats.
cat >"${fake_kubectl}" <<'EOS'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  '--context admin@prod -n flux-system get events --field-selector involvedObject.kind=Kustomization -o json --request-timeout=20s')
    [[ "${FAKE_KUBECTL_FAIL:-}" != "events" ]] || {
      printf 'the server has asked for the client to provide credentials\n' >&2
      exit 1
    }
    cat "${FAKE_EVENTS_FILE}"
    ;;
  '--context admin@prod -n flux-system get kustomizations.kustomize.toolkit.fluxcd.io -o json --request-timeout='*s)
    arguments="$*"
    seconds="${arguments##*--request-timeout=}"
    seconds="${seconds%s}"
    [[ "${seconds}" -ge 1 && "${seconds}" -le "${FAKE_REQUEST_LIMIT}" ]] || {
      printf 'unexpected request timeout: %s\n' "${seconds}" >&2
      exit 91
    }
    [[ "${FAKE_KUBECTL_FAIL:-}" != "status" ]] || {
      printf 'the server has asked for the client to provide credentials\n' >&2
      exit 1
    }
    calls=$(($(cat "${FAKE_CALLS_FILE}" 2>/dev/null || printf 0) + 1))
    printf '%s\n' "${calls}" >"${FAKE_CALLS_FILE}"
    IFS=: read -r -a files <<<"${FAKE_STATUS_FILES}"
    index=$((calls - 1))
    [[ "${index}" -lt "${#files[@]}" ]] || index=$((${#files[@]} - 1))
    cat "${files[index]}"
    ;;
  *)
    printf 'unexpected kubectl arguments: %s\n' "$*" >&2
    exit 91
    ;;
esac
EOS
chmod +x "${fake_kubectl}"

# event <layer> <reason> <revision-digest> <message>
event() {
  jq -n --arg layer "$1" --arg reason "$2" --arg revision "latest@$3" --arg message "$4" '{
    involvedObject: {kind: "Kustomization", name: $layer, namespace: "flux-system"},
    reason: $reason,
    message: $message,
    metadata: {annotations: {"kustomize.toolkit.fluxcd.io/revision": $revision}}
  }'
}

# events_file <name> <event-json>... writes a v1 List of the given events.
events_file() {
  local name="$1"
  shift
  printf '%s\n' "$@" | jq -s '{apiVersion: "v1", kind: "List", items: .}' >"${tmp_dir}/${name}.json"
  printf '%s\n' "${tmp_dir}/${name}.json"
}

# status_file <name> [jq-filter] writes every platform layer as Ready at this
# revision, then applies the filter to the list.
status_file() {
  jq -n --arg layers "${layers}" --arg revision "latest@${digest}" --arg older "latest@${older}" '
    {apiVersion: "v1", kind: "List", items: [$layers | split(" ")[] | {
      metadata: {name: ., generation: 3},
      status: {observedGeneration: 3, lastAppliedRevision: $revision,
        conditions: [{type: "Healthy", status: "True", reason: "Succeeded"},
          {type: "Ready", status: "True", reason: "ReconciliationSucceeded", message: "secret-detail-xyz"}]}}]}
    | '"${2:-.}" >"${tmp_dir}/status-$1.json"
  printf '%s\n' "${tmp_dir}/status-$1.json"
}

all_ready="$(status_file ready)"

# run_check <seconds> <events-file> <status-files> [env assignment]...
run_check() {
  local seconds="$1" events="$2" statuses="$3" limit=20
  shift 3
  [[ "${seconds}" -ge "${limit}" ]] || limit="${seconds}"
  rm -f "${tmp_dir}/calls"
  env KUBECTL="${fake_kubectl}" FAKE_EVENTS_FILE="${events}" FAKE_STATUS_FILES="${statuses}" \
    FAKE_CALLS_FILE="${tmp_dir}/calls" FAKE_REQUEST_LIMIT="${limit}" \
    FLUX_PRUNE_TIMEOUT_SECONDS="${seconds}" FLUX_PRUNE_INTERVAL_SECONDS="${INTERVAL:-1}" \
    "$@" bash "${script}" "${digest}" 2>&1
}

expect_pass() {
  local name="$1" events="$2" statuses="$3" output
  if ! output="$(run_check 60 "${events}" "${statuses}")"; then
    printf 'FAIL %s: expected a pass, got:\n%s\n' "${name}" "${output}" >&2
    exit 1
  fi
  grep -Fq -- 'Every Flux layer is Ready at' <<<"${output}" || {
    printf 'FAIL %s: unexpected output:\n%s\n' "${name}" "${output}" >&2
    exit 1
  }
}

expect_fail() {
  local name="$1" events="$2" statuses="$3" want="$4" output
  shift 4
  if output="$(run_check "${SECONDS_LIMIT:-1}" "${events}" "${statuses}" "$@")"; then
    printf 'FAIL %s: expected a failure, got a pass:\n%s\n' "${name}" "${output}" >&2
    exit 1
  fi
  grep -Fq -- "${want}" <<<"${output}" || {
    printf 'FAIL %s: missing %q in:\n%s\n' "${name}" "${want}" "${output}" >&2
    exit 1
  }
  if grep -Fq 'secret-detail-xyz' <<<"${output}"; then
    printf 'FAIL %s: the rest of the Flux message was printed:\n%s\n' "${name}" "${output}" >&2
    exit 1
  fi
}

success_apps="$(event apps ReconciliationSucceeded "${digest}" 'Reconciliation finished in 2m5s, next run in 1h0m0s')"
success_infra="$(event infrastructure ReconciliationSucceeded "${digest}" 'HelmRelease/kube-system/cilium configured')"
clean="$(events_file clean "${success_infra}" "${success_apps}")"

# 1. A clean reconcile passes.
expect_pass 'clean reconcile' "${clean}" "${all_ready}"

# 2. A failed prune at this revision fails and names only the object, even when
#    a retry has made every layer Ready since.
pruned="$(events_file pruned "${success_infra}" \
  "$(event apps PruneFailed "${digest}" $'HTTPRoute/apps/whoami delete failed: admission webhook "validate.kyverno.svc" denied the request: secret-detail-xyz')" \
  "${success_apps}")"
expect_fail 'failed prune' "${pruned}" "${all_ready}" 'Flux layer apps could not delete HTTPRoute/apps/whoami'

# 3. Several objects in one message, including a cluster-scoped one, are all named.
multi="$(events_file multi \
  "$(event infrastructure PruneFailed "${digest}" $'Namespace/retired delete failed: forbidden\nConfigMap/observability/old-dashboard delete failed: forbidden')")"
expect_fail 'several objects' "${multi}" "${all_ready}" 'could not delete Namespace/retired, ConfigMap/observability/old-dashboard'

stalwart_failure="$(events_file stalwart \
  "$(event infrastructure-services PruneFailed "${digest}" 'Service/mail/old-smtp delete failed: denied')" \
  "${success_apps}")"
expect_fail 'Stalwart failed prune' "${stalwart_failure}" "${all_ready}" 'Flux layer infrastructure-services could not delete Service/mail/old-smtp'

# 4. A failed prune from an earlier deploy's revision does not fail this one.
older_failure="$(events_file older \
  "$(event apps PruneFailed "${older}" 'HTTPRoute/apps/whoami delete failed: denied')" "${success_apps}")"
expect_pass 'earlier revision' "${older_failure}" "${all_ready}"

# 5. A Kustomization outside the platform layers is not judged here.
tenant="$(events_file tenant \
  "$(event wedding-app PruneFailed "${digest}" 'Deployment/wedding-app/web delete failed: denied')" "${success_apps}")"
tenant_failed="$(status_file tenant '.items += [{metadata: {name: "wedding-app", generation: 1}, status: {
  observedGeneration: 1, lastAppliedRevision: $older, conditions: [{type: "Ready", status: "False", reason: "PruneFailed"}]}}]')"
expect_pass 'tenant layer ignored' "${tenant}" "${tenant_failed}"

# 6. A failed prune whose message names no object still fails, without the message.
unnamed="$(events_file unnamed "$(event bootstrap PruneFailed "${digest}" 'prune failed: secret-detail-xyz')")"
expect_fail 'unnamed object' "${unnamed}" "${all_ready}" 'its event does not name the object'

# 7. Kubernetes merged or dropped this revision's events: the layers' status decides.
empty="$(events_file empty)"
merged="$(events_file merged "$(event flux-system ReconciliationSucceeded "${digest}" '(combined from similar events): Reconciliation finished' |
  jq 'del(.metadata.annotations)')" "$(event apps ReconciliationSucceeded "${older}" 'Reconciliation finished')")"
expect_pass 'no events' "${empty}" "${all_ready}"
expect_pass 'merged events' "${merged}" "${all_ready}"

# 8. A failed prune whose event was lost still fails, in every platform layer.
for layer in ${layers}; do
  lost="$(status_file lost '(.items[] | select(.metadata.name == "'"${layer}"'") | .status.conditions[1]) |= (.status = "False" | .reason = "PruneFailed")')"
  expect_fail "lost event of ${layer}" "${clean}" "${lost}" "${layer} is not Ready (Ready=False, reason PruneFailed)"
done

# 9. A layer that has not proven this revision fails.
expect_fail 'older revision applied' "${clean}" \
  "$(status_file behind '(.items[] | select(.metadata.name == "apps") | .status.lastAppliedRevision) = $older')" \
  'apps has not applied this revision'
expect_fail 'missing layer' "${clean}" \
  "$(status_file missing '.items |= map(select(.metadata.name != "bootstrap"))')" 'bootstrap does not exist'
expect_fail 'no Ready condition' "${clean}" \
  "$(status_file unready '(.items[] | select(.metadata.name == "infrastructure") | .status.conditions) = []')" \
  'infrastructure is not Ready (Ready=none, reason none)'
expect_fail 'status of an older generation' "${clean}" \
  "$(status_file generation '(.items[] | select(.metadata.name == "infrastructure") | .metadata.generation) = 4')" \
  'infrastructure is not Ready'
expect_fail 'no layers at all' "${clean}" "$(status_file none '.items = []')" 'apps does not exist'

# 10. A layer that is reconciling again gets time to settle.
busy="$(status_file busy '(.items[] | select(.metadata.name == "apps") | .status.conditions[1]) |= (.status = "Unknown" | .reason = "Progressing")')"
expect_pass 'settles later' "${clean}" "${busy}:${busy}:${all_ready}"
[[ "$(cat "${tmp_dir}/calls")" == 3 ]] || {
  printf 'FAIL settles later: expected 3 status reads\n' >&2
  exit 1
}

# 11. The wait ends in time: it tries again only when another try still fits.
started="${SECONDS}"
SECONDS_LIMIT=3 expect_fail 'never settles' "${clean}" "${busy}" 'apps is not Ready (Ready=Unknown, reason Progressing)'
calls="$(cat "${tmp_dir}/calls")"
[[ "${calls}" -ge 2 && "${calls}" -le 3 && "$((SECONDS - started))" -le 10 ]] || {
  printf 'FAIL never settles: %s status reads in %s seconds\n' "${calls}" "$((SECONDS - started))" >&2
  exit 1
}

# 12. An unreadable or unparsable answer fails.
printf 'not json\n' >"${tmp_dir}/garbage.json"
: >"${tmp_dir}/nothing.json"
expect_fail 'unreadable events' "${clean}" "${all_ready}" 'Could not read the Flux Kustomization events' FAKE_KUBECTL_FAIL=events
expect_fail 'unparsable events' "${tmp_dir}/garbage.json" "${all_ready}" 'could not be parsed'
expect_fail 'unreadable status' "${clean}" "${all_ready}" 'the Kustomizations could not be read' FAKE_KUBECTL_FAIL=status
expect_fail 'unparsable status' "${clean}" "${tmp_dir}/garbage.json" 'the Kustomizations could not be parsed'
expect_fail 'empty status' "${clean}" "${tmp_dir}/nothing.json" 'the Kustomizations could not be parsed'

# 13. A malformed digest is a usage error.
if KUBECTL="${fake_kubectl}" bash "${script}" 'latest' >/dev/null 2>&1; then
  printf 'FAIL usage: a malformed digest was accepted\n' >&2
  exit 1
fi

printf 'ok — a deploy fails when Flux could not prune an object at its revision\n'
