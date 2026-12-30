#!/usr/bin/env bash

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly node_agent_config="${root_dir}/k8s/bases/infrastructure/controllers/velero/config-map.yaml"
readonly helm_release="${root_dir}/k8s/bases/infrastructure/controllers/velero/helm-release.yaml"
readonly volume_policy="${root_dir}/k8s/providers/hetzner/infrastructure/controllers/velero/config-maps/config-map-daily-volumes.yaml"
readonly ci_workflow="${root_dir}/.github/workflows/ci.yaml"
# shellcheck source-path=SCRIPTDIR
# shellcheck source=../flux-render.shlib
. "${root_dir}/scripts/flux-render.shlib"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

command -v yq >/dev/null 2>&1 || fail 'yq v4 is required to inspect the Velero node-agent configuration'
command -v jq >/dev/null 2>&1 || fail 'jq is required to verify the OpenBao backup schedule'
command -v kubectl >/dev/null 2>&1 || fail 'kubectl is required to render the production storage contract'

if ! grep -Fq "'scripts/tests/test-velero-data-mover-resources.sh'" "${ci_workflow}" ||
  ! grep -Fq 'bash scripts/tests/test-velero-data-mover-resources.sh' "${ci_workflow}"; then
  fail 'CI must detect and execute the Velero data-mover resource contract'
fi

memory_limit="$(yq -er '.data["node-agent-config.json"] | from_json | .podResources.memoryLimit' "${node_agent_config}")" ||
  fail 'the Velero data-mover memory limit is missing'
readonly memory_limit

[[ "${memory_limit}" == '1Gi' ]] ||
  fail "Velero data-mover pods need a 1Gi memory limit; found ${memory_limit}"

yq -e '
  .spec.values.nodeAgent.annotations."configmap.reloader.stakater.com/reload" == null and
  .spec.values.nodeAgent.annotations."reloader.stakater.com/auto" != "true" and
  .spec.values.nodeAgent.annotations."configmap.reloader.stakater.com/auto" != "true"
' "${helm_release}" >/dev/null ||
  fail 'the Velero node-agent must roll only from the ConfigMap generation in its Helm template'

config_payload="$(yq -er '.data["node-agent-config.json"]' "${node_agent_config}")" ||
  fail 'the Velero node-agent configuration payload is missing'
readonly config_payload

if command -v sha256sum >/dev/null 2>&1; then
  config_hash="$(printf '%s' "${config_payload}" | sha256sum | cut -c1-16)"
elif command -v shasum >/dev/null 2>&1; then
  config_hash="$(printf '%s' "${config_payload}" | shasum -a 256 | cut -c1-16)"
else
  fail 'sha256sum or shasum is required to validate the Velero node-agent rollout generation'
fi
readonly config_hash
expected_generation="config-${config_hash}"
readonly expected_generation

actual_generation="$(yq -er '.spec.values.nodeAgent.podLabels."platform.devantler.tech/node-agent-config-generation"' "${helm_release}")" ||
  fail 'the Velero node-agent pod template must carry the current ConfigMap generation'
readonly actual_generation

[[ "${actual_generation}" == "${expected_generation}" ]] ||
  fail "the Velero node-agent rollout generation is stale: expected ${expected_generation}, found ${actual_generation}"

hcloud_skip_rules="$(yq -er '
  .data["policy.yaml"] | from_yaml |
  [.volumePolicies[] |
    select(
      .conditions.storageClass[0] == "hcloud" and
      (.conditions.storageClass | length) == 1 and
      .conditions.pvcLabels."backup.platform.devantler.tech/volume-data" == "independently-mirrored" and
      (.conditions.pvcLabels | length) == 1 and
      .action.type == "skip"
    )
  ] | length
' "${volume_policy}")" || fail 'the production Velero volume policy is invalid'
readonly hcloud_skip_rules

[[ "${hcloud_skip_rules}" == '1' ]] ||
  fail "the production Velero policy must contain exactly one labelled hcloud skip rule; found ${hcloud_skip_rules}"

hcloud_skip_rule_count="$(yq -er '
  .data["policy.yaml"] | from_yaml |
  [.volumePolicies[] |
    select(
      .action.type == "skip" and
      ((.conditions.storageClass // []) | contains(["hcloud"]))
    )
  ] | length
' "${volume_policy}")" || fail 'the production Velero volume policy is invalid'
readonly hcloud_skip_rule_count

[[ "${hcloud_skip_rule_count}" == '1' ]] ||
  fail "the production Velero policy must contain exactly one hcloud skip rule; found ${hcloud_skip_rule_count}"

unsafe_hcloud_skip_rules="$(yq -er '
  .data["policy.yaml"] | from_yaml |
  [.volumePolicies[] |
    select(
      .action.type == "skip" and
      ((.conditions.storageClass // []) | contains(["hcloud"])) and
      .conditions.pvcLabels."backup.platform.devantler.tech/volume-data" != "independently-mirrored"
    )
  ] | length
' "${volume_policy}")" || fail 'the production Velero volume policy is invalid'
readonly unsafe_hcloud_skip_rules

[[ "${unsafe_hcloud_skip_rules}" == '0' ]] ||
  fail "every hcloud skip rule must require the independently mirrored PVC label; found ${unsafe_hcloud_skip_rules} unsafe rule(s)"

if ! yq -o=json '.data["policy.yaml"] | from_yaml' "${volume_policy}" | jq -e '
  [.volumePolicies[] | select((.conditions.storageClass // []) | index("longhorn"))] ==
    [{conditions: {storageClass: ["longhorn"]}, action: {type: "fs-backup"}}]
' >/dev/null; then
  fail 'daily backups of the legacy Longhorn class must use Kopia without provisioning snapshot scratch volumes'
fi

# The kept V1 volumes of the WFFC class must stay out of the nightly backup:
# copying one needs the V1 engine. The rule may name no other class, and the V2
# classes, which hold the live data, must match no storage-class rule at all.
if ! yq -o=json '.data["policy.yaml"] | from_yaml' "${volume_policy}" | jq -e '
  [.volumePolicies[] | select((.conditions.storageClass // []) | index("longhorn-wffc"))] ==
    [{conditions: {storageClass: ["longhorn-wffc"]}, action: {type: "skip"}}] and
  ([.volumePolicies[].conditions.storageClass // [] | .[] | select(startswith("longhorn-v2"))] | length) == 0
' >/dev/null; then
  fail 'the nightly volume policy must skip exactly the kept V1 WFFC volumes and no V2 volume'
fi

# Velero applies the first matching rule. An unbound claim has no volume, and
# without a skip rule the CSI action fails on it and the whole nightly backup
# ends PartiallyFailed. The rule must come first, match only the phase, and
# never cover Bound or Lost claims: a Lost claim has lost its volume, and this
# rule must not hide that.
if ! yq -o=json '.data["policy.yaml"] | from_yaml' "${volume_policy}" | jq -e '
  .volumePolicies[0] == {conditions: {pvcPhase: ["Pending"]}, action: {type: "skip"}} and
  ([.volumePolicies[] | select(.conditions | has("pvcPhase"))] | length) == 1
' >/dev/null; then
  fail 'the nightly volume policy must skip only Pending claims, in its first rule'
fi

# The maintainer chose on 2026-12-07 to leave Coroot's ClickHouse telemetry out
# of the nightly backup (#4869). Data and Keeper volumes go together, by the
# labels the Coroot operator sets, and no other Coroot volume may be skipped:
# Prometheus holds the metrics.
if ! yq -o=json '.data["policy.yaml"] | from_yaml' "${volume_policy}" | jq -e '
  def coroot($component): {
    conditions: {pvcLabels: {
      "app.kubernetes.io/component": $component,
      "app.kubernetes.io/managed-by": "coroot-operator",
      "app.kubernetes.io/part-of": "coroot"
    }},
    action: {type: "skip"}
  };
  .volumePolicies[1:3] == [coroot("clickhouse"), coroot("clickhouse-keeper")] and
  ([.volumePolicies[] | select(.conditions.pvcLabels."app.kubernetes.io/part-of" == "coroot")] | length) == 2
' >/dev/null; then
  fail 'the nightly volume policy must skip exactly the Coroot ClickHouse data and Keeper volumes, right after the Pending rule'
fi

rendered_infrastructure="$(mktemp)"
readonly rendered_infrastructure
rendered_controllers="$(mktemp)"
readonly rendered_controllers
rendered_apps="$(mktemp)"
readonly rendered_apps
rendered_effective="$(mktemp)"
readonly rendered_effective
substitution_variables="$(mktemp)"
readonly substitution_variables
trap 'rm -f "${rendered_infrastructure}" "${rendered_controllers}" "${rendered_apps}" "${rendered_effective}" "${substitution_variables}"' EXIT
kubectl kustomize "${root_dir}/k8s/providers/hetzner/infrastructure" >"${rendered_infrastructure}" ||
  fail 'the production infrastructure overlay did not render'
kubectl kustomize "${root_dir}/k8s/providers/hetzner/infrastructure/controllers" >"${rendered_controllers}" ||
  fail 'the production infrastructure controllers overlay did not render'
kubectl kustomize "${root_dir}/k8s/providers/hetzner/apps" >"${rendered_apps}" ||
  fail 'the production apps overlay did not render'

if ! yq -N -o=json -I0 '
  select(.kind == "HelmRelease" and .metadata.namespace == "velero" and .metadata.name == "velero") |
  .spec.values.schedules."daily-full".template | .resourcePolicy
' "${rendered_controllers}" | jq -e -s '. == [{kind: "configmap", name: "velero-daily-volume-policies"}]' >/dev/null; then
  fail 'the rendered nightly backup must select the dedicated daily volume policy'
fi
# Every backup goes to `default`, the recovery bucket, reached only with the
# `cloud` key of Velero's repository Secret. No other location exists.
if ! yq -N -o=json -I0 '
  select(.kind == "HelmRelease" and .metadata.namespace == "velero" and .metadata.name == "velero") |
  .spec.values.configuration.backupStorageLocation
' "${rendered_controllers}" | jq -e -s '
  length == 1 and (.[0] | length) == 1 and
  (.[0][0] | .name == "default" and .default == true and (has("accessMode") | not) and
    .bucket == "${r2_recovery_bucket}" and .prefix == "${r2_recovery_prefix_velero}" and
    .credential == {name: "velero-repo-credentials", key: "cloud"})
' >/dev/null; then
  fail 'Velero must back up only to the recovery bucket through its repository Secret'
fi
# That Secret is written by exactly one ExternalSecret, which replaces its data
# with the generated repository password and the recovery bucket credential in
# one template, so `default` cannot be reached before the generated password is
# in place.
if ! yq -N -o=json -I0 '
  select(.kind == "ExternalSecret" and .metadata.namespace == "velero" and
    .spec.target.name == "velero-repo-credentials") | .spec
' "${rendered_infrastructure}" "${rendered_controllers}" | jq -e -s '
  length == 1 and (.[0] |
    .secretStoreRef == {name: "recovery", kind: "SecretStore"} and
    .target.creationPolicy == "Owner" and (has("dataFrom") | not) and
    ((.target.template.mergePolicy // "Replace") == "Replace") and
    (.target.template.data | keys) == ["cloud", "repository-password"] and
    .target.template.data["repository-password"] == "{{ .password }}" and
    (.target.template.data.cloud | contains("aws_access_key_id={{ .access_key_id }}") and
      contains("aws_secret_access_key={{ .secret_access_key }}")) and
    ([.data[] | [.secretKey, .remoteRef.key, .remoteRef.property]] | sort) == [
      ["access_key_id", "recovery/r2-credential", "access_key_id"],
      ["password", "infrastructure/velero/repository", "password"],
      ["secret_access_key", "recovery/r2-credential", "secret_access_key"]])
' >/dev/null; then
  fail 'one ExternalSecret must write the generated password and the recovery bucket credential into Velero'\''s repository Secret together'
fi
if ! yq -N -o=json -I0 '
  select(.kind == "ConfigMap" and .metadata.namespace == "velero" and .metadata.name == "velero-daily-volume-policies") |
  .data["policy.yaml"] | from_yaml
' "${rendered_controllers}" | jq -e -s 'length == 1 and .[0].version == "v1"' >/dev/null; then
  fail 'the rendered nightly volume policy must exist in Velero'
fi

# OpenBao's unseal key and root token are locked in the recovery bucket
# instead of Velero, so no separate Secrets-only schedule may come back.
if ! yq -N -o=json -I0 '
  select(.kind == "HelmRelease" and .metadata.namespace == "velero" and .metadata.name == "velero") |
  .spec.values.schedules | keys
' "${rendered_controllers}" | jq -e -s '. == [["daily-full"]]' >/dev/null; then
  fail 'the production Velero release must schedule only the nightly full backup'
fi

# The nightly backup must leave the unseal Secret out: the vault-config Job
# labels it on every run, unguarded so a failed label fails the Job, and the
# rebuild labels the Secret right after it recreates it.
store_keys="$(yq -N -e '
  select(.kind == "Job" and .metadata.namespace == "openbao" and .metadata.name == "vault-config") |
  .spec.template.spec.initContainers[] | select(.name == "store-keys") | .command[2]
' "${rendered_infrastructure}")" || fail 'the vault-config store-keys script could not be read'
readonly store_keys
if ! yq -N -o=json -I0 '
  select(.kind == "Job" and .metadata.namespace == "openbao" and .metadata.name == "vault-config") |
  .spec.template.spec.initContainers[] | select(.name == "store-keys") | .command[0:2]
' "${rendered_infrastructure}" | jq -e -s '. == [["/bin/sh", "-ec"]]' >/dev/null; then
  fail 'the vault-config store-keys script must stop on its first failed command'
fi
store_keys_label="kubectl -n openbao label secret openbao-unseal \\"
readonly store_keys_label
if [[ "$(grep -F -x -A1 "${store_keys_label}" <<<"${store_keys}")" != "$(printf '%s\n%s' "${store_keys_label}" '  velero.io/exclude-from-backup=true --overwrite >/dev/null')" ]]; then
  fail 'the vault-config Job must label the openbao-unseal Secret out of Velero on every run'
fi
rebuild_openbao="$(yq -er '
  .jobs.rebuild.steps[] | select(.name == "🔐 Restore OpenBao from the R2 snapshot mirror") | .run
' "${root_dir}/.github/workflows/dr-rebuild.yaml")" || fail 'the rebuild OpenBao restore step could not be read'
readonly rebuild_openbao
create_line="$(grep -n -F -x "kubectl -n openbao create secret generic openbao-unseal \\" <<<"${rebuild_openbao}" | cut -d: -f1)"
label_line="$(grep -n -F -x 'kubectl -n openbao label secret openbao-unseal velero.io/exclude-from-backup=true >/dev/null' \
  <<<"${rebuild_openbao}" | cut -d: -f1)"
if [[ ! "${create_line}" =~ ^[0-9]+$ || ! "${label_line}" =~ ^[0-9]+$ ]] ||
  ((label_line <= create_line || label_line - create_line > 3)); then
  fail 'the rebuild must label the recreated openbao-unseal Secret out of Velero'
fi

# A rebuild creates Flux and its configuration from Git and the bootstrap, so
# the nightly backup leaves that namespace out and no restore brings it back.
if ! yq -N -o=json -I0 '
  select(.kind == "HelmRelease" and .metadata.namespace == "velero" and .metadata.name == "velero") |
  .spec.values.schedules."daily-full".template
' "${rendered_controllers}" | jq -e -s '
  map([.includedNamespaces, .excludedNamespaces]) ==
    [[["*"], ["kube-system", "velero", "flux-system", "longhorn-benchmark"]]]
' >/dev/null; then
  fail 'the nightly backup must cover every namespace except the reviewed ones'
fi
rebuild_restore="$(yq -er '
  .jobs.rebuild.steps[] | select(.name == "💾 Restore the newest completed full Velero backup") | .run
' "${root_dir}/.github/workflows/dr-rebuild.yaml")" || fail 'the rebuild restore step could not be read'
readonly rebuild_restore
if ! sed -n '/^apiVersion: velero.io\/v1$/,/^EOF$/p' <<<"${rebuild_restore}" | sed '$d' |
  yq -o=json '[.kind, .spec.includedNamespaces, .spec.excludedNamespaces]' |
  jq -e '. == ["Restore", ["*"], ["kube-system", "velero", "flux-system"]]' >/dev/null; then
  fail 'the rebuild must not restore an archived copy of the namespaces it creates itself'
fi
# Velero's backup location reads its credentials from OpenBao, so the rebuild
# restores OpenBao first, then writes the current recovery bucket credential
# into it again (the restored copy is the one from the snapshot's time), and
# only then restores Stalwart and the remaining resources from Velero.
if ! yq -o=json '.jobs.rebuild.steps' "${root_dir}/.github/workflows/dr-rebuild.yaml" |
  jq -e '
    (map(.name) | indices("🔐 Restore OpenBao from the R2 snapshot mirror")) as $openbao |
    (map(.name) | indices("🔑 Give the restored OpenBao the current snapshot bucket credential")) as $seed |
    (map(.id) | indices("restore_stalwart")) as $stalwart |
    (map(.name) | indices("💾 Restore the newest completed full Velero backup")) as $velero |
    all($openbao, $seed, $stalwart, $velero; length == 1) and
      ($openbao[0] < $seed[0]) and ($seed[0] < $stalwart[0]) and ($stalwart[0] < $velero[0]) and
      .[$stalwart[0]].run == "bash scripts/dr-restore-stalwart.sh restore"
  ' >/dev/null; then
  fail 'the rebuild must restore OpenBao and its current recovery bucket credential before either Velero restore step'
fi
# None of these steps may run when the one before it failed, or fail without
# stopping the job.
if ! yq -o=json '.jobs.rebuild.steps' "${root_dir}/.github/workflows/dr-rebuild.yaml" | jq -e '
    [.[] | select(.name == "🔐 Restore OpenBao from the R2 snapshot mirror" or
                  .name == "🔑 Give the restored OpenBao the current snapshot bucket credential" or
                  .id == "restore_stalwart" or
                  .name == "💾 Restore the newest completed full Velero backup") |
      [.if, has("continue-on-error")]] == [range(4) | ["${{ inputs.restore }}", false]]
  ' >/dev/null; then
  fail 'the rebuild restores OpenBao and Velero only while every earlier step succeeded'
fi
# The post-restore write reads the credential from the prod environment into a
# private memory directory it removes, and stops the job when the script fails.
rebuild_reseed_step="$(yq -o=json '
  .jobs.rebuild.steps[] | select(.name == "🔑 Give the restored OpenBao the current snapshot bucket credential")
' "${root_dir}/.github/workflows/dr-rebuild.yaml")" || fail 'the rebuild post-restore credential step could not be read'
readonly rebuild_reseed_step
if ! jq -e '.env == {
    RECOVERY_R2_ACCESS_KEY_ID: "${{ secrets.RECOVERY_R2_ACCESS_KEY_ID }}",
    RECOVERY_R2_SECRET_ACCESS_KEY: "${{ secrets.RECOVERY_R2_SECRET_ACCESS_KEY }}"
  }' <<<"${rebuild_reseed_step}" >/dev/null; then
  fail 'the rebuild post-restore credential step must read exactly the recovery bucket credential'
fi
# in_order <script> <line>...: each exact line appears exactly once in the
# script's top level, in the order given.
in_order() {
  local text="$1" previous=0 line count number
  shift
  for line in "$@"; do
    count="$(grep -c -F -x -- "${line}" <<<"${text}" || true)"
    [[ "${count}" == 1 ]] || return 1
    number="$(grep -n -F -x -- "${line}" <<<"${text}" | cut -d: -f1)"
    ((number > previous)) || return 1
    previous="${number}"
  done
}
# Flux leaves a scaled-down StatefulSet at zero servers (drift detection ignores
# replicas), so the OpenBao restore reads the declared count and refuses one
# that is not a positive number before it scales down (an empty read would
# otherwise fail only after the data volumes are gone), stops any running
# vault-config Job before the servers return, and scales them back up after it
# deletes their data volumes. The refusal is one line, so its exit is pinned too.
# shellcheck disable=SC2016 # the lines are matched literally
if ! in_order "${rebuild_openbao}" \
  "openbao_replicas=\$(kubectl -n openbao get helmrelease openbao -o jsonpath='{.spec.values.server.ha.replicas}')" \
  "[[ \"\$openbao_replicas\" =~ ^[1-9][0-9]*\$ ]] || { echo \"::error::OpenBao's HelmRelease declares no server count to restore after the reset.\"; exit 1; }" \
  'kubectl -n openbao scale statefulset openbao --replicas=0' \
  'kubectl -n openbao delete job vault-config --ignore-not-found --cascade=foreground --timeout=5m' \
  "kubectl -n openbao get pvc -o name | grep '/data-openbao-' \\" \
  'kubectl -n openbao scale statefulset openbao --replicas="$openbao_replicas"' \
  "kubectl -n flux-system annotate kustomization infrastructure \\"; then
  fail 'the rebuild must stop vault-config, reset the volumes and bring the declared OpenBao servers back, in that order'
fi
# The restored vault can hold an older copy of the backup bucket credential than
# the bootstrap Secret, so the bootstrap PushSecret pushes it again, and the step
# waits for a successful push since then (or fails, whatever the loop's bound)
# before any ExternalSecret resyncs. A push since the annotation is a pushed hash
# other than the one read before it, under this run's annotation, with Ready.
# Both annotations use their own field manager, which Flux leaves alone, and the
# ExternalSecrets wait for their store to be Ready first.
# shellcheck disable=SC2016 # the lines are matched literally
if ! in_order "${rebuild_openbao}" \
  "seed_before=\$(kubectl -n flux-system get pushsecrets.external-secrets.io seed-r2-credentials -o jsonpath='{.status.syncedResourceVersion}')" \
  'kubectl annotate pushsecrets --all -A "force-sync=${seed_token}" --overwrite --field-manager=dr-resync || true' \
  'seed_pushed=false' \
  '  if kubectl -n flux-system get pushsecrets.external-secrets.io seed-r2-credentials -o json |' \
  "    jq -e --arg token \"\$seed_token\" --arg before \"\$seed_before\" '.metadata.annotations[\"force-sync\"] == \$token and (.status.syncedResourceVersion // \"\") != \"\" and .status.syncedResourceVersion != \$before and any(.status.conditions[]?; .type == \"Ready\" and .status == \"True\")' >/dev/null; then" \
  '    seed_pushed=true' \
  '[[ "$seed_pushed" == true ]] || { echo "::error::The bootstrap backup credential was not pushed to the restored vault."; exit 1; }' \
  'kubectl wait clustersecretstores.external-secrets.io/openbao --for=condition=Ready --timeout=10m ||' \
  '  { echo "::error::The openbao ClusterSecretStore is not Ready against the restored vault."; exit 1; }' \
  '# Only the backup bucket credential is waited for. The other seed-*' \
  '# data-mover resource test checks that).' \
  'kubectl annotate externalsecrets --all -A "force-sync=${NOW}" --overwrite --field-manager=dr-resync || true'; then
  fail 'the rebuild must wait for the bootstrap credential to reach the restored vault before ExternalSecrets resync'
fi
# Every other seed-* PushSecret that replaces its key was asked to push again,
# but is not waited for, so a reader of such a key can sync the restored copy
# first. The comment above bounds how long it keeps that copy at an hour: every
# such reader must refresh periodically, at most hourly. A reader here is an
# ExternalSecret in the production infrastructure, controllers or apps layer
# that names the key in `data` or `dataFrom.extract`; `dataFrom.find` readers
# and readers outside this repository are not seen. The keys must include the
# bootstrap backup credential's and Wedding's, and Wedding's reader must be
# among the readers, so an empty selection fails.
if ! yq -N -o=json -I0 '.' "${rendered_infrastructure}" "${rendered_controllers}" "${rendered_apps}" | jq -e -s '
  def seconds:
    if . == null then 3600
    elif type == "string" and . != "" and test("^([0-9]+h)?([0-9]+m)?([0-9]+s)?$") then
      [scan("([0-9]+)([hms])")] | map((.[0] | tonumber) * ({"h": 3600, "m": 60, "s": 1}[.[1]])) | add
    else null end;
  ([.[] | select(.kind == "PushSecret" and (.metadata.name | startswith("seed-")) and
      ((.spec.updatePolicy // "Replace") == "Replace")) | .spec.data[].match.remoteRef.remoteKey] | unique) as $keys |
  [.[] | select(.kind == "ExternalSecret") |
    select(any((.spec.data // [])[]; .remoteRef.key as $k | $keys | index($k)) or
      any((.spec.dataFrom // [])[]; .extract.key as $k | $k != null and ($keys | index($k))))] as $readers |
  ($keys | index("infrastructure/backup/r2")) != null and
  ($keys | index("apps/wedding-app/backup/r2")) != null and
  any($readers[]; .metadata.namespace == "wedding-app" and .metadata.name == "wedding-db-backup-r2-dedicated") and
  all($readers[]; ((.spec.refreshPolicy // "Periodic") == "Periodic") and
    ((.spec.refreshInterval | seconds) as $s | ($s != null and $s > 0 and $s <= 3600)))
' >/dev/null; then
  fail 'every reader of a key a seed-* PushSecret replaces must refresh at least hourly, as the rebuild assumes'
fi
# The post-restore write uses a private memory directory it removes, and stops
# the job when the script fails.
rebuild_reseed="$(jq -r '.run' <<<"${rebuild_reseed_step}")"
readonly rebuild_reseed
# shellcheck disable=SC2016 # the line is matched literally
reseed_call='if ! bash scripts/seed-openbao-recovery-credential.sh "$work"; then'
readonly reseed_call
# shellcheck disable=SC2016 # the lines are matched literally
if ! in_order "${rebuild_reseed}" \
  'set +x' \
  'set -euo pipefail' \
  'umask 077' \
  'work=$(mktemp -d /dev/shm/openbao-recovery-credential.XXXXXXXX)' \
  "trap 'rm -rf \"\$work\"' EXIT" \
  "${reseed_call}" ||
  [[ "$(grep -F -x -A3 -- "${reseed_call}" <<<"${rebuild_reseed}")" != "$(printf '%s\n%s\n%s\n%s' "${reseed_call}" \
    '  echo "::error::The restored OpenBao did not receive the current snapshot bucket credential."' \
    '  exit 1' 'fi')" ]]; then
  fail 'the rebuild must write the current recovery bucket credential into the restored OpenBao from a private directory, or stop'
fi
# The early restores wait for Velero's ExternalSecrets to resync from the restored
# vault before they wait for the backup location. Both do that in one shared step,
# and take it before they ask Velero for a copy.
rebuild_select="$(sed -n '/^dr_select_backup() {$/,/^}$/s/^  //p' "${root_dir}/scripts/dr-rebuild-context.shlib")" ||
  fail 'the shared step that selects the backup could not be read'
# shellcheck disable=SC2016 # the lines are matched literally
if ! in_order "${rebuild_select}" \
  'local location=backupstoragelocations.velero.io/default baseline deadline name' \
  'bash "$root/scripts/resync-velero-external-secrets.sh" "velero-restore-$dr_run-$$"' \
  "dr_kube -n velero wait \"\$location\" --for=jsonpath='{.status.phase}'=Available --timeout=15m"; then
  fail 'the early restores must resync Velero credentials from OpenBao before they wait for the backup location'
fi
# selects_first <script> <the line that selects the backup> <the text that starts a copy>
selects_first() {
  awk -v select_line="$2" -v copy="$3" '$0 == select_line {found = 1} index($0, copy) && !/^ *#/ {if (!found) exit 1; copied = 1}
    END {exit !(found && copied)}' "${root_dir}/scripts/$1"
}
# shellcheck disable=SC2016 # the lines are matched literally
if ! selects_first dr-restore-stalwart.sh 'dr_select_backup "$backup_file"' DataDownload ||
  ! selects_first dr-restore-volumes.sh 'dr_select_backup "$work/backup.json"' 'copy_volume "'; then
  fail 'every early restore must select its backup in the shared step before it copies files'
fi

rebuild_selector="${root_dir}/scripts/select-velero-rebuild-backups.jq"
rebuild_cutoff='2026-11-22T07:30:00Z'
rebuild_backups="$(
  jq -n '
  def backup($name; $schedule; $created; $start; $stop; $spec):
    {metadata: {name: $name, namespace: "velero", creationTimestamp: $created,
      labels: {"velero.io/schedule-name": $schedule}},
      status: {phase: "Completed", startTimestamp: $start, completionTimestamp: $stop},
      spec: ({storageLocation: "default"} + $spec)};
  def full_spec:
    {includedNamespaces: ["*"], excludedNamespaces: ["kube-system", "velero"],
       excludedNamespaceScopedResources: ["volumesnapshots.snapshot.storage.k8s.io"],
       excludedClusterScopedResources: ["volumesnapshotcontents.snapshot.storage.k8s.io"],
       resourcePolicy: {kind: "configmap", name: "velero-volume-policies"}};
  {items: [
    backup("full-old"; "velero-daily-full"; "2026-11-22T10:09:00Z";
      "2026-11-21T02:17:00Z"; "2026-11-21T03:00:00Z"; full_spec),
    backup("full-1"; "velero-daily-full"; "2026-11-22T10:05:00Z";
      "2026-11-22T02:17:00Z"; "2026-11-22T03:00:00Z"; full_spec),
    backup("keys-1"; "velero-openbao-recovery-keys"; "2026-11-22T10:10:00Z";
      "2026-11-22T06:10:00Z"; "2026-11-22T06:11:00Z"; {includedNamespaces: ["openbao"], includedResources: ["secrets"],
       excludedNamespaces: ["longhorn-benchmark"],
       excludedResources: ["volumesnapshots.snapshot.storage.k8s.io", "volumesnapshotcontents.snapshot.storage.k8s.io"],
       includeClusterResources: false, snapshotVolumes: false,
       snapshotMoveData: false, defaultVolumesToFsBackup: false}),
    backup("full-fresh-cluster"; "velero-daily-full"; "2026-11-22T10:20:00Z";
      "2026-11-22T10:20:00Z"; "2026-11-22T10:30:00Z"; full_spec),
    backup("full-missing-time"; "velero-daily-full"; "2026-11-22T10:30:00Z"; null; null; full_spec)
  ]}'
)"
if ! jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" <<<"${rebuild_backups}" |
  jq -e '. == {full: "full-1"}' >/dev/null; then
  fail 'rebuild must select the newest executed full pre-rebuild archive across re-imports'
fi
if ! jq 'del(.items[0]) | .items[0].spec.excludedNamespaces += ["longhorn-benchmark"]' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: "full-1"}' >/dev/null; then
  fail 'rebuild must admit a qualifying full archive with its reviewed exclusions'
fi
# Velero cannot unpack an object whose name plus `.json` exceeds 255 bytes, and
# one such object stops every restore from that backup. The nightly backup must
# leave out exactly the scans that reach that length, and a rebuild must accept
# those exclusions and no others.
if ! yq -N -o=json -I0 '
  select(.kind == "HelmRelease" and .metadata.namespace == "velero" and .metadata.name == "velero") |
  .spec.values.schedules."daily-full".template.excludedNamespaceScopedResources
' "${rendered_controllers}" | jq -e -s '. == [[
  "workloadconfigurationscans.spdx.softwarecomposition.kubescape.io",
  "workloadconfigurationscansummaries.spdx.softwarecomposition.kubescape.io"]]' >/dev/null; then
  fail 'the nightly backup must leave out exactly the Kubescape scans whose names Velero cannot unpack'
fi
if ! jq 'del(.items[0]) | .items[0].spec.excludedNamespaceScopedResources += [
    "workloadconfigurationscans.spdx.softwarecomposition.kubescape.io",
    "workloadconfigurationscansummaries.spdx.softwarecomposition.kubescape.io"]' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: "full-1"}' >/dev/null; then
  fail 'rebuild must admit a full archive that leaves out the Kubescape scans'
fi
if ! jq 'del(.items[0]) | .items[0].spec.excludedNamespaceScopedResources += [
    "vulnerabilitymanifests.spdx.softwarecomposition.kubescape.io"]' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: null}' >/dev/null; then
  fail 'rebuild must reject a full archive that leaves out any other resource'
fi
# Velero writes a namespace labelled velero.io/exclude-from-backup into the
# backup's own exclusions, so a proof that ran overnight leaves its name there.
if ! jq 'del(.items[0]) | .items[0].spec.excludedNamespaces += ["longhorn-benchmark",
    "actual-budget-recovery-1234567890123456789", "email-data-recovery-1234567",
    "actual-budget-offsite-recovery-1234567890123456789",
    "email-data-recovery-12345678901234567890", "longhorn-benchmark-v1-1234567890123456789",
    "longhorn-benchmark-v2-1"]' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: "full-1"}' >/dev/null; then
  fail 'rebuild must admit a full archive that only left out disposable proof namespaces'
fi
if ! jq 'del(.items[0]) | .items[0].spec.excludedNamespaces += ["flux-system", "longhorn-benchmark"]' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: "full-1"}' >/dev/null; then
  fail 'rebuild must admit a full archive that left out the namespace a rebuild creates itself'
fi
for lookalike in actual-budget flux flux-system-1 email-data openbao longhorn-benchmark-v3-1 longhorn-benchmark-v1 \
  actual-budget-recovery actual-budget-recovery- actual-budget-recovery-0 actual-budget-recovery-1x \
  actual-budget-recovery-1-data x-actual-budget-recovery-1 actual-budget-recovery-12345678901234567890 \
  actual-budget-offsite-recovery actual-budget-offsite-recovery-0 actual-budget-offsite-recovery-1-data \
  actual-budget-offsite-recovery-12345678901234567890 \
  email-data-recovery-01 email-data-recovery-1 email-data-recovery-123456 \
  email-data-recovery-123456789012345678901 longhorn-benchmark-v2-12345678901234567890 \
  $'actual-budget-recovery-1\n' $'actual-budget-recovery-1\nopenbao' $'openbao\nactual-budget-recovery-1'; do
  if ! jq --arg name "${lookalike}" 'del(.items[0]) | .items[0].spec.excludedNamespaces += [$name]' <<<"${rebuild_backups}" |
    jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
    jq -e '. == {full: null}' >/dev/null; then
    fail "rebuild must reject an archive that left out ${lookalike}"
  fi
done
if ! jq 'del(.items[0]) | .items[0].spec.excludedNamespaces += [7]' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: null}' >/dev/null; then
  fail 'rebuild must reject an exclusion that is not a namespace name'
fi
if ! jq 'del(.items[0]) | .items[0].spec.excludedNamespaces = ["kube-system", "actual-budget-recovery-1"]' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: null}' >/dev/null; then
  fail 'a proof namespace must not stand in for a required exclusion'
fi
if ! jq 'del(.items[0]) | .items[0].spec.includedNamespaces = ["openbao"]' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: null}' >/dev/null; then
  fail 'rebuild must hold without an eligible full archive even when a key archive exists'
fi
if ! jq 'del(.items[0]) | .items[0].status.phase = "PartiallyFailed"' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: null}' >/dev/null; then
  fail 'rebuild must reject incomplete full backups'
fi
if ! jq 'del(.items[0]) | .items[0].spec.excludedClusterScopedResources += ["persistentvolumes"]' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: null}' >/dev/null; then
  fail 'rebuild must reject additional resource exclusions that remove recovery coverage'
fi
if ! jq 'del(.items[0]) | .items[0].spec.resourcePolicy.name = "different-policy"' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: null}' >/dev/null; then
  fail 'rebuild must reject a different full volume policy'
fi
daily_rebuild_backup="$(jq 'del(.items[0]) | .items[0].spec.resourcePolicy.name = "velero-daily-volume-policies" |
  .items[0].spec.defaultVolumesToFsBackup = true' <<<"${rebuild_backups}")"
if ! jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" <<<"${daily_rebuild_backup}" |
  jq -e '. == {full: "full-1"}' >/dev/null; then
  fail 'rebuild must admit a complete archive using the dedicated daily volume policy'
fi
if ! jq '.items[0].spec.defaultVolumesToFsBackup = false' <<<"${daily_rebuild_backup}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: null}' >/dev/null; then
  fail 'rebuild must reject a daily volume policy without filesystem backup coverage for other classes'
fi
if ! jq 'del(.items[0]) | .items[0].status.completionTimestamp = "2026-11-22T07:31:00Z"' <<<"${rebuild_backups}" |
  jq -e --arg cutoff "${rebuild_cutoff}" -f "${rebuild_selector}" |
  jq -e '. == {full: null}' >/dev/null; then
  fail 'rebuild must reject backups that completed after the cutoff'
fi

vault_config="${root_dir}/k8s/bases/infrastructure/openbao/config/job.yaml"
yq -o=json -I=0 '.spec.template.spec.initContainers' "${vault_config}" |
  jq -e 'map(select(.name == "fetch-snapshot" or .name == "vault-init")) |
    length == 2 and all(.[];
    ([.env[]? | select(.name == "DR_SNAPSHOT_NAME" or .name == "DR_SNAPSHOT_SHA256") |
      [.name, .valueFrom.configMapKeyRef.name, .valueFrom.configMapKeyRef.key, .valueFrom.configMapKeyRef.optional]] | sort) ==
    [["DR_SNAPSHOT_NAME", "dr-openbao-snapshot-selection", "name", true],
     ["DR_SNAPSHOT_SHA256", "dr-openbao-snapshot-selection", "sha256", true]])' >/dev/null ||
  fail 'both restore containers must consume the same exact snapshot selection'

# The production validation selects the disposable copy for the immediate
# Longhorn class. Unset and the WFFC production path keep their source class.
production_backup_class="$(yq -er '.data.velero_backup_pvc_storage_class // "longhorn"' "${root_dir}/k8s/clusters/prod/bootstrap/config-map.yaml")" ||
  fail 'the production backup storage setting could not be read'
readonly production_backup_class
production_wffc_backup_class="$(yq -er '.data.velero_backup_wffc_pvc_storage_class // "longhorn-wffc"' "${root_dir}/k8s/clusters/prod/bootstrap/config-map.yaml")" ||
  fail 'the production WFFC backup storage setting could not be read'
readonly production_wffc_backup_class
production_v2_backup_class="$(yq -er '.data.velero_backup_v2_pvc_storage_class // "longhorn-v2"' "${root_dir}/k8s/clusters/prod/bootstrap/config-map.yaml")" ||
  fail 'the production V2 backup storage setting could not be read'
readonly production_v2_backup_class

# Both source classes occur in production CSI uploads. Exercise each switch on
# its own as well as together; opting in one must not change the other class.
for mode in unset production longhorn wffc both v2; do
  : >"${substitution_variables}"
  expected_longhorn='longhorn'
  expected_wffc='longhorn-wffc'
  expected_v2='longhorn-v2|longhorn-v2-wffc'
  case "${mode}" in
    production)
      printf 'velero_backup_pvc_storage_class\t%s\nvelero_backup_wffc_pvc_storage_class\t%s\nvelero_backup_v2_pvc_storage_class\t%s\n' \
        "${production_backup_class}" "${production_wffc_backup_class}" "${production_v2_backup_class}" >"${substitution_variables}"
      expected_longhorn='longhorn-backup'
      expected_v2='longhorn-backup-v2|longhorn-backup-v2'
      ;;
    longhorn | both)
      printf 'velero_backup_pvc_storage_class\tlonghorn-backup\n' >>"${substitution_variables}"
      expected_longhorn='longhorn-backup'
      ;;
    v2)
      printf 'velero_backup_v2_pvc_storage_class\tlonghorn-backup-v2\n' >>"${substitution_variables}"
      expected_v2='longhorn-backup-v2|longhorn-backup-v2'
      ;;
  esac
  if [[ "${mode}" == 'wffc' || "${mode}" == 'both' ]]; then
    printf 'velero_backup_wffc_pvc_storage_class\tlonghorn-backup\n' >>"${substitution_variables}"
    expected_wffc='longhorn-backup'
  fi
  flux_render_substitute "${substitution_variables}" "${rendered_controllers}" >"${rendered_effective}" ||
    fail "the ${mode} backup storage configuration did not substitute"
  actual_longhorn="$(yq -N -er '
    select(.kind == "ConfigMap" and .metadata.namespace == "velero" and .metadata.name == "node-agent-config") |
    .data["node-agent-config.json"] | from_json | .backupPVC.longhorn.storageClass
  ' "${rendered_effective}")" || fail 'the Longhorn snapshot copy mapping is invalid'
  actual_wffc="$(yq -N -er '
    select(.kind == "ConfigMap" and .metadata.namespace == "velero" and .metadata.name == "node-agent-config") |
    .data["node-agent-config.json"] | from_json | .backupPVC["longhorn-wffc"].storageClass
  ' "${rendered_effective}")" || fail 'the WFFC snapshot copy mapping is invalid'
  actual_v2="$(yq -N -er '
    select(.kind == "ConfigMap" and .metadata.namespace == "velero" and .metadata.name == "node-agent-config") |
    .data["node-agent-config.json"] | from_json | .backupPVC |
    .["longhorn-v2"].storageClass + "|" + .["longhorn-v2-wffc"].storageClass
  ' "${rendered_effective}")" || fail 'the V2 snapshot copy mappings are invalid'
  [[ "${actual_longhorn}" == "${expected_longhorn}" ]] ||
    fail "${mode}: Longhorn copies need ${expected_longhorn}; found ${actual_longhorn}"
  [[ "${actual_wffc}" == "${expected_wffc}" ]] ||
    fail "${mode}: WFFC copies need ${expected_wffc}; found ${actual_wffc}"
  [[ "${actual_v2}" == "${expected_v2}" ]] ||
    fail "${mode}: V2 copies need ${expected_v2}; found ${actual_v2}"
done

v2_backup_storage_contract="$(yq -N -er '
  select(.kind == "StorageClass" and .metadata.name == "longhorn-backup-v2") |
  .provisioner + "|" + .parameters.dataEngine + "|" + .parameters.numberOfReplicas + "|" + .volumeBindingMode + "|" + .reclaimPolicy + "|" +
  (.metadata.annotations."storageclass.kubernetes.io/is-default-class" // "false")
' "${rendered_controllers}")" || fail 'the mapped V2 backup storage class must be deployed with the controllers'
[[ "${v2_backup_storage_contract}" == 'driver.longhorn.io|v2|1|Immediate|Delete|false' ]] ||
  fail "the V2 backup staging class must use one disposable V2 replica; found ${v2_backup_storage_contract}"
v2_source_storage_contract="$(yq -N -er '
  select(.kind == "StorageClass" and .metadata.name == "longhorn-v2") |
  .parameters.dataEngine + "|" + .parameters.numberOfReplicas + "|" + .reclaimPolicy
' "${rendered_controllers}")" || fail 'the V2 workload storage class is missing'
[[ "${v2_source_storage_contract}" == 'v2|3|Retain' ]] ||
  fail "V2 workload claims must retain three replicas; found ${v2_source_storage_contract}"

# Opt in through the same postBuild variable, then follow the effective mapping
# into the deployed StorageClass rather than testing an uncomposed fixture.
printf 'velero_backup_pvc_storage_class\tlonghorn-backup\n' >"${substitution_variables}"
flux_render_substitute "${substitution_variables}" "${rendered_controllers}" >"${rendered_effective}" ||
  fail 'the opted-in backup storage configuration did not substitute'
backup_storage_class="$(yq -N -er '
  select(.kind == "ConfigMap" and .metadata.namespace == "velero" and .metadata.name == "node-agent-config") |
  .data["node-agent-config.json"] | from_json | .backupPVC.longhorn.storageClass
' "${rendered_effective}")" || fail 'Longhorn snapshot uploads need an explicit staging storage class'
export backup_storage_class
readonly backup_storage_class

[[ "${backup_storage_class}" == 'longhorn-backup' ]] ||
  fail 'opted-in snapshot uploads must select the disposable staging class'

backup_storage_contract="$(yq -N -er '
  select(.kind == "StorageClass" and .metadata.name == strenv(backup_storage_class)) |
  .provisioner + "|" + .parameters.numberOfReplicas + "|" + .volumeBindingMode + "|" + .reclaimPolicy + "|" +
  (.metadata.annotations."storageclass.kubernetes.io/is-default-class" // "false")
' "${rendered_controllers}")" || fail 'the mapped snapshot staging class must be deployed with the controllers'
readonly backup_storage_contract

[[ "${backup_storage_contract}" == 'driver.longhorn.io|1|Immediate|Delete|false' ]] ||
  fail "snapshot staging needs one disposable Longhorn replica and immediate binding, never the default class; found ${backup_storage_contract}"

source_replica_count="$(yq -N -er '
  select(.kind == "StorageClass" and .metadata.name == "longhorn-wffc") | .parameters.numberOfReplicas
' "${rendered_controllers}")" || fail 'the durable source storage class must still render'
readonly source_replica_count
[[ "${source_replica_count}" == '3' ]] || fail 'source-volume redundancy must remain at three replicas'

hcloud_pvcs="$(
  yq -N -r '
    select(.kind == "PersistentVolumeClaim" and .spec.storageClassName == "hcloud") |
    .metadata.namespace + "/" + .metadata.name
  ' "${rendered_infrastructure}" | sort
)" || fail 'the production hcloud PVC inventory could not be read'
readonly hcloud_pvcs

# The remaining provider claims are controller-managed. Explicit production
# PVCs must use the reviewed Longhorn backup profile.
[[ -z "${hcloud_pvcs}" ]] ||
  fail "unexpected explicit production hcloud PVCs: ${hcloud_pvcs}"

independently_mirrored_pvcs="$(
  yq -r '
    select(
      .kind == "PersistentVolumeClaim" and
      .metadata.labels."backup.platform.devantler.tech/volume-data" == "independently-mirrored"
    ) |
    .metadata.namespace + "/" + .metadata.name
  ' "${rendered_infrastructure}" | sed '/^---$/d' | sort
)" || fail 'the independently mirrored PVC inventory could not be read'
readonly independently_mirrored_pvcs

[[ -z "${independently_mirrored_pvcs}" ]] ||
  fail "unexpected production PVC backup opt-outs: ${independently_mirrored_pvcs}"

controller_hcloud_claims="$({
  yq -r '
    select(.kind == "HelmRelease" and .metadata.name == "openbao") |
    [
      {"consumer": "openbao/data", "storageClass": .spec.values.server.dataStorage.storageClass},
      {"consumer": "openbao/audit", "storageClass": .spec.values.server.auditStorage.storageClass}
    ] | .[] | select(.storageClass == "hcloud") | .consumer
  ' "${rendered_controllers}"
  yq -r '
    select(.kind == "Coroot" and .metadata.name == "coroot") |
    [
      {"consumer": "coroot/server", "storageClass": .spec.storage.className},
      {"consumer": "coroot/prometheus", "storageClass": .spec.prometheus.storage.className},
      {"consumer": "coroot/clickhouse", "storageClass": .spec.clickhouse.storage.className},
      {"consumer": "coroot/keeper", "storageClass": .spec.clickhouse.keeper.storage.className}
    ] | .[] | select(.storageClass == "hcloud") | .consumer
  ' "${rendered_infrastructure}"
} | sed '/^---$/d' | sort)" || fail 'the controller-created hcloud PVC inventory could not be read'
readonly controller_hcloud_claims

expected_controller_hcloud_claims=$'coroot/clickhouse\ncoroot/prometheus\ncoroot/server'
readonly expected_controller_hcloud_claims

[[ "${controller_hcloud_claims}" == "${expected_controller_hcloud_claims}" ]] ||
  fail "the controller-created hcloud PVC inventory changed; found: ${controller_hcloud_claims:-none}"

if ! yq -N -o=json -I0 '
  select(.kind == "Coroot" and .metadata.namespace == "observability" and .metadata.name == "coroot") |
  .spec.clickhouse.keeper.storage | {"class": .className, "size": .size}
' "${rendered_infrastructure}" | jq -e -s '. == [{class:"longhorn-v2", size:"2Gi"}]' >/dev/null; then
  fail 'future Coroot Keeper claims must use Longhorn V2 at the verified 2Gi size'
fi

if ! yq -N -o=json -I0 '
  select(.kind == "HelmRelease" and .metadata.namespace == "openbao" and .metadata.name == "openbao") |
  {"data": .spec.values.server.dataStorage.storageClass, "audit": .spec.values.server.auditStorage.storageClass}
' "${rendered_controllers}" | jq -e -s '. == [{data:"longhorn-v2", audit:"longhorn-v2"}]' >/dev/null; then
  fail 'future OpenBao data and audit claims must both use Longhorn V2'
fi

# These controller-created claims go through the ordinary filesystem backup
# path. The independently mirrored opt-out applies to the explicit caches.
controller_opt_outs="$({
  yq -r '
    select(.kind == "HelmRelease" and .metadata.name == "openbao") |
    .. | select(
      tag == "!!map" and
      ."backup.platform.devantler.tech/volume-data" == "independently-mirrored"
    ) | ."backup.platform.devantler.tech/volume-data"
  ' "${rendered_controllers}"
  yq -r '
    select(.kind == "Coroot" and .metadata.name == "coroot") |
    .. | select(
      tag == "!!map" and
      ."backup.platform.devantler.tech/volume-data" == "independently-mirrored"
    ) | ."backup.platform.devantler.tech/volume-data"
  ' "${rendered_infrastructure}"
} | sed '/^---$/d')" || fail 'the controller-created PVC opt-out inventory could not be read'
readonly controller_opt_outs

[[ -z "${controller_opt_outs}" ]] ||
  fail 'a controller-created PVC declaration must not opt out of Velero volume-data backup'

empty_dir_skip_rules="$(yq -er '
  .data["policy.yaml"] | from_yaml |
  [.volumePolicies[] |
    select(
      .conditions.volumeTypes[0] == "emptyDir" and
      (.conditions.volumeTypes | length) == 1 and
      .action.type == "skip"
    )
  ] | length
' "${volume_policy}")" || fail 'the production Velero volume policy is invalid'
readonly empty_dir_skip_rules

[[ "${empty_dir_skip_rules}" == '1' ]] ||
  fail "the production Velero policy must retain exactly one emptyDir skip rule; found ${empty_dir_skip_rules}"

printf 'Velero data-mover resource contract is valid.\n'
