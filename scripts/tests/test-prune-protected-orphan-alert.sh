#!/usr/bin/env bash
# Contract for the prune-protected-orphan-alert CronJob (#3503).
#
# The detector exists for one failure shape: a retirement whose manual delete
# step was missed, so a prune-protected HelmRelease kept running — unmanaged and
# unpatchable — for 74 days while nothing noticed (#3480). The scenarios below
# replay that shape against a stubbed kube API and state record, so what is
# asserted is what the container would really do. The script runs under dash
# when it is installed (the container's /bin/sh is busybox, not bash).
#
#   WARNS on a freshly left-behind resource and records when it was first seen
#   (the RED proof: before this CronJob nothing reported it at all).
#
#   ESCALATES once a left-behind resource is older than the bound, and when the
#   Kustomization that applied it no longer exists, by failing the Job with the
#   fixed `ALERT_STATE=firing` line — naming kind, object, owner and age in the
#   Job log — without resetting the recorded first sighting. It reports only
#   through its Job result: no webhook Secret, no Slack egress, no delivery
#   (#4683).
#
#   STAYS QUIET on every shape that is not a missed retirement: everything still
#   in its inventory, an unprotected object Flux will prune itself, an object
#   already being deleted, an object handed to another controller on purpose,
#   and an object whose Kustomization is not Ready. A resolved finding is
#   forgotten.
#
#   FAILS LOUDLY instead of reporting a silent zero on a non-200 or malformed
#   list, an empty Kustomization list, a Kustomization with no inventory to
#   compare against, a missing or malformed state record, and a failed state
#   write; and warns when it finds nothing protected at all.
#
#   WRITES NOTHING BUT ITS OWN STATE: the ClusterRole is get/list on the five
#   read resources, the Role is get/patch on the one state ConfigMap by name, and
#   the script's only non-GET call is that patch.
#
# The script is extracted from the manifest rather than copied here, so this
# cannot drift into testing a stale transcription of it.
set -euo pipefail
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly controllers="${root_dir}/k8s/bases/infrastructure/controllers"
readonly component="${controllers}/prune-protected-orphan-alert"
readonly manifest="${component}/cron-job.yaml"
readonly cluster_role="${component}/cluster-role.yaml"
readonly role="${component}/role.yaml"
readonly config_map="${component}/config-map.yaml"
readonly network_policy="${component}/cilium-network-policy.yaml"
readonly kustomization="${component}/kustomization.yaml"
readonly retired_secret="${component}/secret.yaml"
readonly STATE_NAME='prune-protected-orphan-alert-state'
readonly META_ACCEPT='application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1'
readonly HR_ID='tofu-system_tofu-controller_helm.toolkit.fluxcd.io_HelmRelease'
readonly NS_ID='_tofu-system__Namespace'
readonly PVC_ID='actual-budget_data__PersistentVolumeClaim'
readonly CLUSTER_ID='umami_umami-db_postgresql.cnpg.io_Cluster'
# shellcheck source=scripts/tests/lib/alert-contract.shlib
. "${root_dir}/scripts/tests/lib/alert-contract.shlib"
require_alert_contract_tools
for file in "${manifest}" "${cluster_role}" "${role}" "${config_map}" "${network_policy}" "${kustomization}"; do
  [ -f "${file}" ] || fail "not found: ${file}"
done
# The container's /bin/sh is busybox; dash is the closest POSIX shell a runner
# usually has, and it rejects the bashisms bash would silently accept.
if command -v dash >/dev/null 2>&1; then
  script_shell="dash"
else
  script_shell="bash"
fi
printf 'running the extracted script under %s\n' "${script_shell}"

# ---------------------------------------------------------------------------
# Structural assertions.
# ---------------------------------------------------------------------------
container_path='.spec.jobTemplate.spec.template.spec.containers[0]'
pod_path='.spec.jobTemplate.spec.template.spec'
script_body="$(yq eval "${container_path}.command[2]" "${manifest}")"
if [ -z "${script_body}" ] || [ "${script_body}" = "null" ]; then
  fail "could not extract the container script from ${manifest}"
fi

cluster_rules="$(yq eval -o=json '.rules' "${cluster_role}" |
  jq -cS 'map({g: .apiGroups, r: (.resources | sort), v: (.verbs | sort), n: .resourceNames}) | sort_by(.g)')"
expected_cluster_rules='[{"g":[""],"n":null,"r":["namespaces","persistentvolumeclaims"],"v":["get","list"]},{"g":["helm.toolkit.fluxcd.io"],"n":null,"r":["helmreleases"],"v":["get","list"]},{"g":["kustomize.toolkit.fluxcd.io"],"n":null,"r":["kustomizations"],"v":["get","list"]},{"g":["postgresql.cnpg.io"],"n":null,"r":["clusters"],"v":["get","list"]}]'
[ "${cluster_rules}" = "${expected_cluster_rules}" ] ||
  fail "ClusterRole must be exactly get/list on namespaces, persistentvolumeclaims, helmreleases, kustomizations and CNPG clusters; found: ${cluster_rules}"
pass "ClusterRole is get/list on the five read resources only"

role_rules="$(yq eval -o=json '.rules' "${role}" | jq -cS .)"
expected_role_rules="[{\"apiGroups\":[\"\"],\"resourceNames\":[\"${STATE_NAME}\"],\"resources\":[\"configmaps\"],\"verbs\":[\"get\",\"patch\"]}]"
[ "${role_rules}" = "${expected_role_rules}" ] ||
  fail "Role must be exactly get/patch on the ${STATE_NAME} ConfigMap by name; found: ${role_rules}"
[ "$(yq eval '.metadata.name' "${config_map}")" = "${STATE_NAME}" ] ||
  fail "the state ConfigMap is not named ${STATE_NAME}, so the Role would grant nothing"
[ "$(yq eval '.metadata.annotations["kustomize.toolkit.fluxcd.io/ssa"]' "${config_map}")" = "IfNotPresent" ] ||
  fail "the state ConfigMap must be created once by Flux (ssa: IfNotPresent), or every reconcile would reset the grace window"
pass "the only write grant is get/patch on the Flux-created-once state ConfigMap"

# The script's only method override is the state patch.
overrides="$(grep -Ec -- '(^|[[:space:]])(-X|--request)([[:space:]]|=|$)' <<<"${script_body}" || true)"
if [ "${overrides}" != "1" ] || ! grep -Eq -- '-X PATCH' <<<"${script_body}"; then
  fail "the script must carry exactly one method override, the state PATCH; found ${overrides}"
fi
grep -Fq "STATE_PATH=/api/v1/namespaces/observability/configmaps/${STATE_NAME}" <<<"${script_body}" ||
  fail "the patched path is not the state ConfigMap"
pass "the script's only write is a PATCH of its own state"

for file in service-account role-binding cluster-role-binding cluster-role role config-map cilium-network-policy cron-job; do
  grep -qxF -- "  - ${file}.yaml" "${kustomization}" ||
    fail "kustomization.yaml does not list ${file}.yaml"
done
if grep -Fq 'secret' <<<"$(yq eval '.resources[]' "${kustomization}")" || [ -e "${retired_secret}" ]; then
  fail "the detector must not ship a chat webhook Secret (#4683)"
fi
pass "kustomization.yaml lists all eight resources and no webhook Secret"

# The check must survive the retirement of the stack that hosts it: it is its
# own entry in the controller aggregate, never a file inside coroot/, and it
# carries its own egress rather than relying on allow-coroot.
grep -qxF -- '  - prune-protected-orphan-alert/' "${controllers}/kustomization.yaml" ||
  fail "the controller aggregate does not reference prune-protected-orphan-alert/ directly"
if grep -q 'prune-protected-orphan-alert' <<<"$(yq eval '.resources[]' "${controllers}/coroot/kustomization.yaml")"; then
  fail "coroot/kustomization.yaml lists an orphan-check resource, so retiring Coroot would prune the check"
fi
pod_label="$(yq eval '.spec.jobTemplate.spec.template.metadata.labels.app' "${manifest}")"
[ "$(yq eval '.spec.endpointSelector.matchLabels.app' "${network_policy}")" = "${pod_label}" ] ||
  fail "the CiliumNetworkPolicy does not select the CronJob's pods (app: ${pod_label})"
egress_entities="$(yq eval '.spec.egress[].toEntities[]' "${network_policy}")"
grep -qx 'kube-apiserver' <<<"${egress_entities}" ||
  fail "the CiliumNetworkPolicy does not allow egress to the kube API"
# The script reaches the API as kubernetes.default.svc, so it still needs DNS.
[ "$(yq eval '[.spec.egress[].toEndpoints[]?.matchLabels | select(.["k8s-app"] == "kube-dns")] | length' "${network_policy}")" = 1 ] ||
  fail "the CiliumNetworkPolicy does not allow DNS egress to kube-dns"
# It reports through its Job result (#4683): no external egress at all.
if [ "$(yq eval '[.spec.egress[] | select(has("toFQDNs") or has("toCIDR") or has("toCIDRSet"))] | length' "${network_policy}")" != 0 ] ||
  grep -qx 'world' <<<"${egress_entities}" || grep -Fqi 'slack' "${network_policy}"; then
  fail "the CiliumNetworkPolicy still allows Slack or other external egress; the check reports through its Job result (#4683)"
fi
pass "the check is its own aggregate entry with its own kube-API-only egress, so retiring Coroot cannot prune or isolate it"

if [ "$(yq eval "[${pod_path}.volumes[] | select(.secret != null)] | length" "${manifest}")" != 0 ]; then
  fail "the detector must mount no Secret: it reports through its Job result (#4683)"
fi
if grep -q 'secretKeyRef' <<<"$(yq eval "${container_path}.env" "${manifest}")"; then
  fail "the detector must read no Secret through its environment (#4683)"
fi
if grep -Eiq 'webhook|slack|--config -|--data @|payload' <<<"${script_body}"; then
  fail "the detector must not post to a chat webhook (#4683)"
fi
grep -Fq 'echo "ALERT_STATE=firing"' <<<"${script_body}" ||
  fail "a finding must print the fixed ALERT_STATE=firing line"
[ "$(yq eval '.spec.jobTemplate.spec.backoffLimit' "${manifest}")" = 0 ] ||
  fail "a finding must fail the Job on its first run, not be retried away"
[ "$(yq eval "${pod_path}.securityContext.fsGroup" "${manifest}")" = "$(yq eval "${pod_path}.securityContext.runAsUser" "${manifest}")" ] ||
  fail "fsGroup must match runAsUser"
[ "$(yq eval '.metadata.annotations["kustomize.toolkit.fluxcd.io/substitute"]' "${manifest}")" = "disabled" ] ||
  fail "the CronJob must opt out of Flux substitution, or \${BOUND_SECONDS} expands to empty"
pass "the detector reports through its Job result with no webhook Secret or delivery, and Flux substitution is disabled"

# ---------------------------------------------------------------------------
# Behavioural scenarios.
# ---------------------------------------------------------------------------
work_root="$(mktemp -d /tmp/tmp.XXXXXXXXXX)"
trap 'rm -rf "${work_root}"' EXIT
now_epoch="$(date -u +%s)"
readonly now_epoch
readonly eight_days_one_hour=$((8 * 86400 + 3600))

ks_body() { # $1 Ready status (True|False), $2… inventory ids of flux-system/infrastructure-controllers
  local ready="$1"
  shift
  jq -cn --arg ready "${ready}" --args '
    {items: [{metadata: {name: "infrastructure-controllers", namespace: "flux-system"},
              status: {conditions: [{type: "Ready", status: $ready}],
                       inventory: {entries: ($ARGS.positional | map({id: ., v: "v1"}))}}}]}' "$@"
}
obj() { # $1 namespace ("" = cluster-scoped), $2 name, $3 owner Kustomization, $4 prune annotation ("" = none), $5 extra metadata JSON
  local extra="${5:-}"
  [ -n "${extra}" ] || extra='{}'
  jq -cn --arg ns "$1" --arg name "$2" --arg owner "$3" --arg prune "$4" --argjson extra "${extra}" '
    # `*` binds tighter than `+`: merge $extra into the WHOLE metadata object, or
    # an extra `annotations` key replaces the prune annotation instead of joining it.
    {metadata: (({name: $name,
                  labels: {"kustomize.toolkit.fluxcd.io/name": $owner, "kustomize.toolkit.fluxcd.io/namespace": "flux-system"},
                  annotations: (if $prune == "" then {} else {"kustomize.toolkit.fluxcd.io/prune": $prune} end)}
                 + (if $ns == "" then {} else {namespace: $ns} end))
                * $extra)}'
}
list_of() { jq -sc '{items: .}'; }
state_body() { # $1 first-seen JSON ("" = the fresh, data-less object Flux creates)
  if [ -z "$1" ]; then
    jq -cn --arg n "${STATE_NAME}" '{metadata: {name: $n, namespace: "observability"}}'
  else
    jq -cn --arg n "${STATE_NAME}" --arg s "$1" '{metadata: {name: $n, namespace: "observability"}, data: {"first-seen.json": $s}}'
  fi
}

setup_scenario() {
  local name="$1"
  local dir="${work_root}/${name}"
  mkdir -p "${dir}/bin" "${dir}/sa" "${dir}/tmp" "${dir}/api"
  printf 'fake-ca' >"${dir}/sa/ca.crt"
  printf 'fake-token' >"${dir}/sa/token"
  # Default: four protected objects, all still in a Ready Kustomization's inventory.
  ks_body True "${HR_ID}" "${NS_ID}" "${PVC_ID}" "${CLUSTER_ID}" >"${dir}/api/kustomizations.body"
  obj actual-budget data infrastructure-controllers disabled | list_of >"${dir}/api/pvcs.body"
  obj '' tofu-system infrastructure-controllers disabled | list_of >"${dir}/api/namespaces.body"
  obj tofu-system tofu-controller infrastructure-controllers disabled | list_of >"${dir}/api/helmreleases.body"
  obj umami umami-db infrastructure-controllers disabled | list_of >"${dir}/api/clusters.body"
  state_body '' >"${dir}/api/state.body"
  printf '{}' >"${dir}/api/patch.body"
  for key in kustomizations pvcs namespaces helmreleases clusters state patch; do
    printf '200' >"${dir}/api/${key}.code"
  done
  cat >"${dir}/bin/curl" <<'STUB'
#!/usr/bin/env bash
# Stub curl. Kube API calls (an -o to the in-cluster API server) are served from
# canned bodies by method and exact path, and their headers are recorded; any
# other call is a delivery attempt, which the detector must never make.
set -uo pipefail
dir="${SCENARIO_DIR}"
out_file=""
url=""
method="GET"
data=""
headers=""
prev=""
for arg in "$@"; do
  [ "${prev}" = "-o" ] && out_file="${arg}"
  [ "${prev}" = "-X" ] && method="${arg}"
  case "${prev}" in --data | --data-binary) data="${arg}" ;; esac
  [ "${prev}" = "-H" ] && headers="${headers} | ${arg}"
  case "${arg}" in https://*) url="${arg}" ;; esac
  prev="${arg}"
done
case "${url}" in
  https://kubernetes.default.svc/*) ;;
  *) out_file="" ;;
esac
if [ -n "${out_file}" ]; then
  key=""
  case "${method} ${url}" in
    "GET "*"/apis/kustomize.toolkit.fluxcd.io/v1/kustomizations") key="kustomizations" ;;
    "GET "*"/api/v1/persistentvolumeclaims?labelSelector=kustomize.toolkit.fluxcd.io%2Fname") key="pvcs" ;;
    "GET "*"/api/v1/namespaces?labelSelector=kustomize.toolkit.fluxcd.io%2Fname") key="namespaces" ;;
    "GET "*"/apis/helm.toolkit.fluxcd.io/v2/helmreleases?labelSelector=kustomize.toolkit.fluxcd.io%2Fname") key="helmreleases" ;;
    "GET "*"/apis/postgresql.cnpg.io/v1/clusters?labelSelector=kustomize.toolkit.fluxcd.io%2Fname") key="clusters" ;;
    "GET "*"/api/v1/namespaces/observability/configmaps/prune-protected-orphan-alert-state") key="state" ;;
    "PATCH "*"/api/v1/namespaces/observability/configmaps/prune-protected-orphan-alert-state?fieldManager=prune-protected-orphan-alert")
      key="patch"
      cp "${data#@}" "${dir}/patched.json"
      ;;
  esac
  [ -n "${key}" ] || { printf '%s\n' "unstubbed: ${method} ${url}" >>"${dir}/stub-errors.log"; printf '599'; exit 0; }
  printf '%s %s%s\n' "${key}" "${method}" "${headers}" >>"${dir}/api-calls.log"
  cat "${dir}/api/${key}.body" >"${out_file}"
  cat "${dir}/api/${key}.code"
  exit 0
fi
printf 'delivered\n' >>"${dir}/deliveries.log"
exit 0
STUB
  chmod +x "${dir}/bin/curl"
  printf '%s' "${dir}"
}

# Run the extracted script in a sandbox, byte-identical to the container's except
# for the in-cluster absolute paths, which are redirected.
run_scenario() {
  local dir="$1"
  local patched="${dir}/script.sh"
  {
    printf '%s\n' 'set -eu'
    printf 'BOUND_SECONDS=%s\n' 604800
    printf "SA_OVERRIDE='%s'\n" "${dir}/sa"
    # ORDER IS LOAD-BEARING: the `/tmp/` rewrite runs FIRST, so the later
    # rewrites' sandbox paths are not rewritten a second time.
    # shellcheck disable=SC2016  # `$SA_OVERRIDE` is emitted INTO the patched script.
    printf '%s\n' "${script_body}" |
      sed -e 's#/tmp/#'"${dir}"'/tmp/#g' \
        -e 's#^\( *\)SA=/var/run/secrets/kubernetes.io/serviceaccount$#\1SA="$SA_OVERRIDE"#'
  } >"${patched}"
  # shellcheck disable=SC2016  # matching the LITERAL `$SA_OVERRIDE` the sed wrote.
  grep -q 'SA="\$SA_OVERRIDE"' "${patched}" ||
    fail "serviceaccount path redirection did not apply; the script's SA line changed shape"
  ! grep -q -- "${dir}/tmp/${dir#/}" "${patched}" ||
    fail "a redirection rewrote another rule's output; the sandbox path is doubled"
  (
    cd "${dir}"
    PATH="${dir}/bin:${PATH}" SCENARIO_DIR="${dir}" "${script_shell}" "${patched}" >"${dir}/stdout.log" 2>"${dir}/stderr.log"
  )
}
delivered() { [ -f "$1/deliveries.log" ]; }
patched_state() { jq -r '.data["first-seen.json"]' "$1/patched.json"; }

# A finding fails the Job with the fixed firing line, which the platform alert
# publisher reads from the CronJob's last run. Nothing is posted anywhere.
expect_firing() {
  local dir="$1" what="$2"
  if run_scenario "${dir}"; then fail "${what} exited zero, so the publisher would read it as healthy"; fi
  grep -Fxq 'ALERT_STATE=firing' "${dir}/stdout.log" || fail "${what} did not print ALERT_STATE=firing: $(cat "${dir}/stderr.log")"
  ! delivered "${dir}" || fail "${what} attempted a webhook delivery"
}

expect_quiet() {
  local dir="$1" what="$2"
  run_scenario "${dir}" || fail "${what}: the script exited non-zero: $(cat "${dir}/stderr.log")"
  ! grep -Fq 'ALERT_STATE=' "${dir}/stdout.log" || fail "${what} reported a finding"
  ! delivered "${dir}" || fail "${what} attempted a webhook delivery"
}

# A broken read or write fails the Job WITHOUT the firing line, so it reads as a
# failed scan rather than as a finding.
expect_error() {
  local dir="$1" what="$2"
  if run_scenario "${dir}"; then fail "${what} exited 0"; fi
  ! grep -Fq 'ALERT_STATE=' "${dir}/stdout.log" || fail "${what} reported a finding instead of failing the scan"
  ! delivered "${dir}" || fail "${what} attempted a webhook delivery"
}

# 1. Clean: every protected object is still in its inventory. Quiet, no write,
#    and every request carries the headers the real API needs.
dir="$(setup_scenario clean)"
expect_quiet "${dir}" "clean: a fully managed cluster"
[ ! -f "${dir}/patched.json" ] || fail "clean: an unchanged state was rewritten"
grep -q 'Checked 4 prune-protected' "${dir}/stdout.log" || fail "clean: the quiet verdict did not count four resources: $(cat "${dir}/stdout.log")"
! grep -q 'WARNING' "${dir}/stdout.log" || fail "clean: a fully managed cluster logged a warning"
for key in pvcs namespaces helmreleases clusters; do
  grep -qF "${key} GET | Authorization: Bearer fake-token | Accept: ${META_ACCEPT}" "${dir}/api-calls.log" ||
    fail "clean: the ${key} list is not an authenticated metadata-only request: $(grep "^${key} " "${dir}/api-calls.log")"
done
grep -qF 'kustomizations GET | Authorization: Bearer fake-token | Accept: application/json' "${dir}/api-calls.log" ||
  fail "clean: the Kustomization list is not an authenticated full-object request"
grep -q '^state GET' "${dir}/api-calls.log" || fail "clean: the state record was never read"
pass "a fully managed cluster stays quiet, writes nothing, and sends the right headers"

# 2. The #3480 shape, fresh: the HelmRelease was removed from Git, so it left
#    its inventory, but it is still running. Warn, record the sighting, no page.
dir="$(setup_scenario fresh)"
ks_body True "${NS_ID}" "${PVC_ID}" "${CLUSTER_ID}" >"${dir}/api/kustomizations.body"
expect_quiet "${dir}" "fresh: a resource inside the grace window"
if ! grep -q 'WARNING' "${dir}/stdout.log" || ! grep -qF 'HelmRelease tofu-system/tofu-controller' "${dir}/stdout.log"; then
  fail "fresh: the left-behind HelmRelease was not reported — this is the RED nothing caught for 74 days"
fi
grep -qF 'flux-system/infrastructure-controllers' "${dir}/stdout.log" || fail "fresh: the owning Kustomization is not named"
[ -f "${dir}/patched.json" ] || fail "fresh: the first sighting was not recorded"
[ "$(patched_state "${dir}" | jq -r 'keys | join(",")')" = "${HR_ID}" ] ||
  fail "fresh: the state must record exactly the left-behind HelmRelease; got $(patched_state "${dir}")"
seen="$(patched_state "${dir}" | jq -r --arg id "${HR_ID}" '.[$id]')"
if [ "${seen}" -lt "${now_epoch}" ] || [ "${seen}" -gt $((now_epoch + 120)) ]; then
  fail "fresh: the first sighting ${seen} is not the time of this run (${now_epoch})"
fi
grep -qF 'patch PATCH | Authorization: Bearer fake-token | Content-Type: application/merge-patch+json' "${dir}/api-calls.log" ||
  fail "fresh: the state write is not an authenticated merge patch: $(grep '^patch ' "${dir}/api-calls.log")"
pass "a freshly left-behind HelmRelease is logged and its first sighting recorded by merge patch"

# 2b. The same shape for a CloudNativePG Cluster, the one kind whose retirement
#     leaves a database running.
dir="$(setup_scenario fresh-cluster)"
ks_body True "${HR_ID}" "${NS_ID}" "${PVC_ID}" >"${dir}/api/kustomizations.body"
expect_quiet "${dir}" "fresh-cluster: a Cluster inside the grace window"
grep -qF 'Cluster umami/umami-db' "${dir}/stdout.log" || fail "fresh-cluster: a left-behind CNPG Cluster was not reported"
[ "$(patched_state "${dir}" | jq -r 'keys | join(",")')" = "${CLUSTER_ID}" ] ||
  fail "fresh-cluster: the Cluster's inventory id was not recorded; got $(patched_state "${dir}")"
pass "a left-behind CloudNativePG Cluster is reported under its inventory id"

# 3. The #3480 shape, stale: first seen 8 days ago. Fail the Job, naming it in
#    the Job log, and keep the original sighting rather than restarting the window.
dir="$(setup_scenario stale)"
ks_body True "${NS_ID}" "${PVC_ID}" "${CLUSTER_ID}" >"${dir}/api/kustomizations.body"
state_body "{\"${HR_ID}\":$((now_epoch - eight_days_one_hour))}" >"${dir}/api/state.body"
expect_firing "${dir}" "stale: a resource left behind for 8 days"
for needle in 'HelmRelease tofu-system/tofu-controller' 'flux-system/infrastructure-controllers' 'first seen 8d 1h ago'; do
  grep -qF -- "${needle}" "${dir}/stdout.log" || fail "stale: the Job log does not say '${needle}'; stdout: $(cat "${dir}/stdout.log")"
done
[ ! -f "${dir}/patched.json" ] || fail "stale: the recorded first sighting was rewritten"
pass "a resource left behind past the bound fails the Job with kind, object, owner and age"

# 4. Resolved: the state remembers an old finding that has since been deleted or
#    restored. Forget it; no page.
dir="$(setup_scenario resolved)"
state_body "{\"${HR_ID}\":$((now_epoch - eight_days_one_hour))}" >"${dir}/api/state.body"
expect_quiet "${dir}" "resolved: a finding that no longer exists"
[ "$(patched_state "${dir}" 2>/dev/null)" = "{}" ] || fail "resolved: the resolved finding was not forgotten"
pass "a resolved finding is forgotten"

# 5. The whole Kustomization was retired: its objects keep its labels but it no
#    longer exists, so there is no inventory that could ever list them again.
dir="$(setup_scenario owner-gone)"
obj '' tofu-system retired disabled | list_of >"${dir}/api/namespaces.body"
state_body "{\"${NS_ID}\":$((now_epoch - eight_days_one_hour))}" >"${dir}/api/state.body"
expect_firing "${dir}" "owner-gone: an object whose Kustomization no longer exists"
if ! grep -qF 'Namespace tofu-system' "${dir}/stdout.log" || ! grep -qF 'flux-system/retired` no longer exists' "${dir}/stdout.log"; then
  fail "owner-gone: the Job log does not name the object and its vanished Kustomization; stdout: $(cat "${dir}/stdout.log")"
fi
pass "an object whose Kustomization no longer exists is reported"

# 6. Quiet shapes: an unprotected object Flux will prune itself, and a protected
#    one already being deleted, are neither reported nor recorded.
dir="$(setup_scenario quiet)"
ks_body True "${NS_ID}" "${CLUSTER_ID}" >"${dir}/api/kustomizations.body"
obj tofu-system tofu-controller infrastructure-controllers '' | list_of >"${dir}/api/helmreleases.body"
obj actual-budget data infrastructure-controllers disabled '{"deletionTimestamp":"2026-09-13T00:00:00Z"}' | list_of >"${dir}/api/pvcs.body"
expect_quiet "${dir}" "quiet: an unprotected or already-deleting object"
if [ -f "${dir}/patched.json" ] || grep -q 'WARNING' "${dir}/stdout.log"; then
  fail "quiet: an unprotected or already-deleting object was reported"
fi
pass "unprotected and already-deleting objects stay quiet"

# 7. Handed over on purpose: a tenant skeleton another controller adopts keeps
#    Flux's labels after leaving the inventory. Marked adopted, or carrying
#    ownerReferences, it must never page — the advice would be to delete it.
#    One conjunct per fixture, so removing either escape hatch fails its own case.
dir="$(setup_scenario adopted)"
ks_body True "${HR_ID}" "${PVC_ID}" "${CLUSTER_ID}" >"${dir}/api/kustomizations.body"
obj '' tofu-system infrastructure-controllers disabled '{"annotations":{"platform.devantler.tech/prune-orphan":"adopted"}}' | list_of >"${dir}/api/namespaces.body"
state_body "{\"${NS_ID}\":$((now_epoch - eight_days_one_hour))}" >"${dir}/api/state.body"
expect_quiet "${dir}" "adopted: a Namespace annotated prune-orphan: adopted"
if grep -q 'WARNING' "${dir}/stdout.log"; then
  fail "adopted: a Namespace annotated prune-orphan: adopted was reported"
fi
grep -q 'Checked 4 prune-protected' "${dir}/stdout.log" ||
  fail "adopted: the annotated Namespace was not even considered, so the quiet verdict was not earned: $(cat "${dir}/stdout.log")"
[ "$(patched_state "${dir}" 2>/dev/null)" = "{}" ] || fail "adopted: a now-adopted finding was not forgotten"

dir="$(setup_scenario owned)"
ks_body True "${NS_ID}" "${PVC_ID}" "${CLUSTER_ID}" >"${dir}/api/kustomizations.body"
obj tofu-system tofu-controller infrastructure-controllers disabled '{"ownerReferences":[{"apiVersion":"kro.run/v1alpha1","kind":"Tenant","name":"t","uid":"u"}]}' | list_of >"${dir}/api/helmreleases.body"
state_body "{\"${HR_ID}\":$((now_epoch - eight_days_one_hour))}" >"${dir}/api/state.body"
expect_quiet "${dir}" "owned: a HelmRelease with ownerReferences"
if grep -q 'WARNING' "${dir}/stdout.log"; then
  fail "owned: a HelmRelease with ownerReferences was reported"
fi
grep -q 'Checked 4 prune-protected' "${dir}/stdout.log" ||
  fail "owned: the owned HelmRelease was not even considered, so the quiet verdict was not earned: $(cat "${dir}/stdout.log")"
[ "$(patched_state "${dir}" 2>/dev/null)" = "{}" ] || fail "owned: a now-owned finding was not forgotten"
pass "objects handed to another controller on purpose (annotated, or owned) stay quiet"

# 8. A Kustomization that is not Ready: its inventory may predate objects its
#    failing apply created. Log them, never record or page them.
dir="$(setup_scenario owner-not-ready)"
ks_body False "${NS_ID}" "${PVC_ID}" "${CLUSTER_ID}" >"${dir}/api/kustomizations.body"
expect_quiet "${dir}" "owner-not-ready: an object of a failing Kustomization"
if [ -f "${dir}/patched.json" ]; then
  fail "owner-not-ready: an object of a failing Kustomization was recorded"
fi
if ! grep -q 'not judged until their Kustomization is Ready' "${dir}/stdout.log" ||
  ! grep -qF 'HelmRelease tofu-system/tofu-controller' "${dir}/stdout.log"; then
  fail "owner-not-ready: the unjudged object was not logged"
fi
# Objects still in the failing Kustomization's inventory are managed, not
# unjudged: listing them would log every object of a failing apply every day.
if grep -qF 'Namespace tofu-system' "${dir}/stdout.log" || grep -qF 'Cluster umami/umami-db' "${dir}/stdout.log"; then
  fail "owner-not-ready: objects still in the inventory were logged as unjudged: $(cat "${dir}/stdout.log")"
fi
pass "an object of a Kustomization that is not Ready is logged, never recorded"

# 8b. A finding already recorded keeps its first sighting while its owner is
#     temporarily not Ready. Dropping it would restart the grace window when the
#     owner recovers, so a Kustomization that fails now and then could hold off
#     the page forever.
dir="$(setup_scenario owner-not-ready-recorded)"
ks_body False "${NS_ID}" "${PVC_ID}" "${CLUSTER_ID}" >"${dir}/api/kustomizations.body"
state_body "{\"${HR_ID}\":$((now_epoch - eight_days_one_hour))}" >"${dir}/api/state.body"
expect_quiet "${dir}" "owner-not-ready-recorded: a finding whose owner is not Ready"
if [ -f "${dir}/patched.json" ]; then
  fail "owner-not-ready-recorded: the recorded first sighting was rewritten while its owner was not Ready: $(patched_state "${dir}")"
fi
pass "a recorded finding keeps its first sighting while its owner is not Ready"

# 9. A Kustomization with no inventory cannot be judged, and an empty
#    Kustomization list means there is nothing to compare against: fail both.
dir="$(setup_scenario no-inventory)"
printf '%s' '{"items":[{"metadata":{"name":"infrastructure-controllers","namespace":"flux-system"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}' >"${dir}/api/kustomizations.body"
expect_error "${dir}" "no-inventory: a Ready Kustomization without an inventory (silent zero)"
grep -q 'records no inventory' "${dir}/stderr.log" || fail "no-inventory: the failure does not say why"
if [ -f "${dir}/patched.json" ]; then
  fail "no-inventory: it wrote state before failing"
fi
# 9b. A Kustomization whose first apply is failing is not Ready AND has recorded
#     no inventory yet. That is the not-Ready case, not a broken read: log its
#     objects and finish, never fail the whole daily run.
dir="$(setup_scenario not-ready-no-inventory)"
printf '%s' '{"items":[{"metadata":{"name":"infrastructure-controllers","namespace":"flux-system"},"status":{"conditions":[{"type":"Ready","status":"False"}]}}]}' >"${dir}/api/kustomizations.body"
expect_quiet "${dir}" "not-ready-no-inventory: a failing first apply"
grep -q 'not judged until their Kustomization is Ready' "${dir}/stdout.log" ||
  fail "not-ready-no-inventory: the unjudged objects were not logged"
if [ -f "${dir}/patched.json" ]; then
  fail "not-ready-no-inventory: an object of a never-applied Kustomization was recorded"
fi
dir="$(setup_scenario no-kustomizations)"
printf '%s' '{"items":[]}' >"${dir}/api/kustomizations.body"
expect_error "${dir}" "no-kustomizations: an empty Kustomization list (silent zero)"
grep -q 'no Flux Kustomizations listed' "${dir}/stderr.log" || fail "no-kustomizations: the failure does not say why"
pass "a missing inventory or an empty Kustomization list fails the run instead of guessing"

# 10. Nothing protected at all: correct off production, blind on it. Say so.
dir="$(setup_scenario none-protected)"
for key in pvcs namespaces helmreleases clusters; do printf '%s' '{"items":[]}' >"${dir}/api/${key}.body"; done
expect_quiet "${dir}" "none-protected: no protected resources"
grep -q 'WARNING: no prune-protected Flux resources found' "${dir}/stdout.log" ||
  fail "none-protected: finding nothing protected was reported as a plain clean run"
pass "finding no protected resources at all is logged as a warning"

# 11. Silent-zero guards on every read and the state write.
for key in helmreleases clusters; do
  dir="$(setup_scenario "list-error-${key}")"
  printf '403' >"${dir}/api/${key}.code"
  expect_error "${dir}" "list-error: an HTTP 403 ${key} list (silent zero)"
  grep -q 'HTTP 403 listing Flux-applied' "${dir}/stderr.log" || fail "list-error: the ${key} failure does not name the code"
done
dir="$(setup_scenario list-shape)"
printf '%s' '{"items":{}}' >"${dir}/api/pvcs.body"
expect_error "${dir}" "list-shape: a malformed PVC list (silent zero)"
pass "a failed or malformed list fails the run loudly"

dir="$(setup_scenario state-missing)"
printf '404' >"${dir}/api/state.code"
expect_error "${dir}" "state-missing: a missing state ConfigMap"
grep -q 'HTTP 404 reading the state ConfigMap' "${dir}/stderr.log" || fail "state-missing: the failure does not say why"
index=0
for bad in 'not json' '{"x":"yesterday"}' '[1]'; do
  index=$((index + 1))
  dir="$(setup_scenario "state-bad-${index}")"
  state_body "${bad}" >"${dir}/api/state.body"
  expect_error "${dir}" "state-bad: first-seen.json '${bad}'"
  grep -q 'not an object of epoch seconds' "${dir}/stderr.log" || fail "state-bad: '${bad}' failed for the wrong reason: $(cat "${dir}/stderr.log")"
done
pass "a missing or malformed state record fails the run loudly"

dir="$(setup_scenario patch-error)"
ks_body True "${NS_ID}" "${PVC_ID}" "${CLUSTER_ID}" >"${dir}/api/kustomizations.body"
printf '409' >"${dir}/api/patch.code"
expect_error "${dir}" "patch-error: a failed state write"
grep -q 'HTTP 409 updating the state ConfigMap' "${dir}/stderr.log" || fail "patch-error: the failure does not say why"
pass "a failed state write fails the run before reporting"

# 12. A firing run saves the state BEFORE it fails the Job, so the next run does
#     not restart the new finding's grace window.
dir="$(setup_scenario firing-saves-state)"
ks_body True "${PVC_ID}" "${CLUSTER_ID}" >"${dir}/api/kustomizations.body"
state_body "{\"${HR_ID}\":$((now_epoch - eight_days_one_hour))}" >"${dir}/api/state.body"
expect_firing "${dir}" "firing-saves-state: a stale HelmRelease beside a fresh Namespace"
[ "$(patched_state "${dir}" | jq -r 'keys | sort | join(",")')" = "${NS_ID},${HR_ID}" ] ||
  fail "firing-saves-state: state was not saved before the Job failed; got $(patched_state "${dir}" 2>/dev/null || echo none)"
[ "$(patched_state "${dir}" | jq -r --arg id "${HR_ID}" '.[$id]')" = "$((now_epoch - eight_days_one_hour))" ] ||
  fail "firing-saves-state: the old finding's first sighting was not kept"
pass "a firing run fails the Job after the state is saved"

for d in "${work_root}"/*/; do
  [ -f "${d}/stub-errors.log" ] && fail "unstubbed API call in $(basename "${d}"): $(cat "${d}/stub-errors.log")"
done
printf 'PASS: prune-protected-orphan-alert warns, fails the Job past the bound, stays quiet on every non-retirement shape and never reports a silent zero\n'
