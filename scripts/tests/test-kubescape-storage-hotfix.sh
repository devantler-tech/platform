#!/usr/bin/env bash

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly workflow="${root_dir}/.github/workflows/publish-kubescape-storage-hotfix.yaml"
readonly patch_file="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-sqlite-contention.patch"
readonly cleanup_patch_file="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-scan-record-cleanup.patch"
readonly summary_repair_patch_file="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-summary-metadata-repair.patch"
readonly native_codec_patch_file="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-summary-native-codec.patch"
readonly sbom_codec_patch_file="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-sbom-forward-codec.patch"
readonly dependency_security_patch_file="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-security-dependencies.patch"
readonly stage_payload_patch_path='k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-stage-payload.patch'
readonly replay_patch_path='.github/kubescape/storage-replay.patch'
readonly replay_patch_file="${root_dir}/${replay_patch_path}"
readonly helm_release="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/helm-release.yaml"
readonly source_commit='b35788b68337134fc2514574cde1ba7f1225fd43'
readonly image_repository='ghcr.io/devantler-tech/platform-kubescape-storage'
readonly image_tag='v0.0.297-sqlite-contention.11-9e12e2cb464463da549b3af7eabe44c2248fe08f@sha256:9ba493e6a80cfb8eb1cad7cbee210e8b843eb46d761fa1ee3d87141a966dd81d'

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

command -v yq >/dev/null 2>&1 || fail 'yq v4 is required'
[[ -f "${workflow}" ]] || fail 'the Kubescape storage compatibility-image workflow is missing'
[[ -f "${patch_file}" ]] || fail 'the Kubescape storage compatibility patch is missing'
[[ -f "${cleanup_patch_file}" ]] || fail 'the Kubescape storage scan-record cleanup patch is missing'
[[ -f "${summary_repair_patch_file}" ]] || fail 'the Kubescape summary-metadata repair patch is missing'
[[ -f "${native_codec_patch_file}" ]] || fail 'the Kubescape native-metadata codec patch is missing'

[[ -f "${sbom_codec_patch_file}" ]] || fail 'the SBOM forward-metadata compatibility patch is missing'
[[ -f "${dependency_security_patch_file}" ]] || fail 'the dependency security patch is missing'
[[ -f "${replay_patch_file}" ]] || fail 'the archive replay patch is missing'

[[ "$(yq -er '.permissions | length' "${workflow}")" == '0' ]] ||
  fail 'the hotfix workflow must deny permissions by default'
[[ "$(yq -er '.jobs.publish.permissions.contents' "${workflow}")" == 'read' ]] ||
  fail 'the publish job needs only read access to repository contents'
[[ "$(yq -er '.jobs.publish.permissions.packages' "${workflow}")" == 'write' ]] ||
  fail 'the publish job must scope package write permission to itself'
[[ "$(yq -er '.jobs.publish.permissions."id-token"' "${workflow}")" == 'write' ]] ||
  fail 'the publish job must scope OIDC signing permission to itself'

[[ "$(yq -er '.env.KUBESCAPE_STORAGE_SOURCE_COMMIT' "${workflow}")" == "${source_commit}" ]] ||
  fail 'the workflow must pin the reviewed v0.0.297 source commit'
[[ "$(yq -er '.env.IMAGE' "${workflow}")" == "${image_repository}" ]] ||
  fail 'the workflow image destination drifted'
builder_go_version="$(sed -nE 's#^\+FROM --platform=[$]BUILDPLATFORM golang:([0-9]+\.[0-9]+\.[0-9]+)(-[^@[:space:]]+)?@sha256:[a-f0-9]{64} AS builder$#\1#p' "${dependency_security_patch_file}")"
[[ -n "${builder_go_version}" && "${builder_go_version}" == "$(yq -er '.env.STORAGE_GO_VERSION' "${workflow}")" ]] ||
  fail 'the audited Go version must match the pinned container builder'
# The literal GitHub expression is the contract.
# shellcheck disable=SC2016
[[ "$(yq -er '.env.IMAGE_TAG' "${workflow}")" == 'v0.0.297-sqlite-contention.12-${{ github.sha }}' ]] ||
  fail 'the workflow image tag must identify the staged payload revision'

grep -qF 'repository: kubescape/storage' "${workflow}" ||
  fail 'the workflow must check out the upstream storage source explicitly'
# The literal GitHub expression is the contract.
# shellcheck disable=SC2016
grep -qF 'ref: ${{ env.KUBESCAPE_STORAGE_SOURCE_COMMIT }}' "${workflow}" ||
  fail 'the upstream checkout must use the exact pinned commit'
grep -qF 'persist-credentials: false' "${workflow}" ||
  fail 'workflow checkouts must not persist credentials'
grep -qF 'git apply --check' "${workflow}" ||
  fail 'the compatibility patch must be checked before application'
grep -qF 'go test -race ./pkg/apis/softwarecomposition/... ./pkg/registry/file' "${workflow}" ||
  fail 'the patched upstream storage package must run its tests with race detection before publish'
grep -qF 'go test -race ./pkg/apis/softwarecomposition/... ./pkg/registry/file ./cmd/verify-longhorn-replay' "${workflow}" ||
  fail 'the archive reader and the patched storage API must be tested together'
grep -qF 'for binary in storage migration verify-longhorn-replay; do' "${workflow}" ||
  fail 'the archive reader must pass the same executable audit as the storage API'
[[ "$(grep -c '^diff --git ' "${replay_patch_file}")" == '3' ]] ||
  fail 'the archive replay patch must touch only the image build and its dedicated command'
for path in build/Dockerfile cmd/verify-longhorn-replay/main.go cmd/verify-longhorn-replay/main_test.go; do
  grep -qFx "diff --git a/${path} b/${path}" "${replay_patch_file}" ||
    fail "the archive replay patch is missing ${path}"
done
grep -qFx '+COPY --from=builder /out/verify-longhorn-replay /usr/bin/verify-longhorn-replay' "${replay_patch_file}" ||
  fail 'the signed image must contain the archive reader'
# Identity is the action path; the commit pin is asserted separately below. Binding identity to one
# specific SHA made every reviewed version bump read as a missing step, so dependency automation
# could never update these actions and a present, correctly pinned step was reported as absent.
readonly buildx_action='docker/setup-buildx-action'
readonly build_action='docker/build-push-action'

step_count() {
  ACTION="$1" yq -er '
    [.jobs.publish.steps[] | select((.uses // "") | split("@") | .[0] == strenv(ACTION))] | length
  ' "${workflow}"
}

step_ref() {
  ACTION="$1" yq -er '
    .jobs.publish.steps[] |
    select((.uses // "") | split("@") | .[0] == strenv(ACTION)) |
    (.uses // "") | split("@") | .[1] // "unpinned"
  ' "${workflow}"
}

step_index() {
  ACTION="$1" yq -er '
    .jobs.publish.steps |
    to_entries |
    .[] |
    select((.value.uses // "") | split("@") | .[0] == strenv(ACTION)) |
    .key
  ' "${workflow}"
}

buildx_count="$(step_count "${buildx_action}")" ||
  fail 'could not inspect the publish job Buildx setup'
readonly buildx_count
[[ "${buildx_count}" == '1' ]] ||
  fail 'the publish job must contain exactly one Buildx setup step'

buildx_ref="$(step_ref "${buildx_action}")" ||
  fail 'could not read the publish Buildx setup pin'
readonly buildx_ref
[[ "${buildx_ref}" =~ ^[0-9a-f]{40}$ ]] ||
  fail 'the publish Buildx setup step must be pinned to a commit SHA, not a mutable tag'

build_count="$(step_count "${build_action}")" ||
  fail 'could not inspect the publish job image build'
readonly build_count
[[ "${build_count}" == '1' ]] ||
  fail 'the publish job must contain exactly one image-build step'

build_ref="$(step_ref "${build_action}")" ||
  fail 'could not read the publish image-build pin'
readonly build_ref
[[ "${build_ref}" =~ ^[0-9a-f]{40}$ ]] ||
  fail 'the publish image-build step must be pinned to a commit SHA, not a mutable tag'

buildx_driver="$(ACTION="${buildx_action}" yq -er '
  .jobs.publish.steps[] |
  select((.uses // "") | split("@") | .[0] == strenv(ACTION)) |
  .with.driver
' "${workflow}")" || fail 'the publish Buildx step has no explicit driver'
readonly buildx_driver
[[ "${buildx_driver}" == 'docker-container' ]] ||
  fail 'the publish Buildx step must select the attestation-capable container driver'

buildx_index="$(step_index "${buildx_action}")" ||
  fail 'could not locate the publish Buildx setup step'
readonly buildx_index
image_build_index="$(step_index "${build_action}")" ||
  fail 'could not locate the publish image-build step'
readonly image_build_index
((buildx_index < image_build_index)) ||
  fail 'the Buildx container driver must be active before the attested image build'
# IMAGE/DIGEST must expand in the workflow, not here.
# shellcheck disable=SC2016
grep -qF 'cosign sign --yes "${IMAGE}@${DIGEST}"' "${workflow}" ||
  fail 'the published compatibility image must be keylessly signed by digest'

[[ "$(grep -c '^diff --git ' "${patch_file}")" == '8' ]] ||
  fail 'the compatibility patch must touch only implementation and regression-test files'
grep -qF 'diff --git a/pkg/registry/file/storage.go b/pkg/registry/file/storage.go' "${patch_file}" ||
  fail 'the compatibility patch does not classify GuaranteedUpdate retry errors'
grep -qF 'diff --git a/pkg/registry/file/storage_test.go b/pkg/registry/file/storage_test.go' "${patch_file}" ||
  fail 'the compatibility patch lacks a GuaranteedUpdate error-classification regression test'
grep -qF 'func shouldLogGuaranteedUpdateError(err error) bool' "${patch_file}" ||
  fail 'GuaranteedUpdate must centralize its error-level classification'
grep -qF '!apierrors.IsConflict(err)' "${patch_file}" ||
  fail 'expected optimistic-concurrency conflicts must stay below error level'
grep -qF 'TestShouldLogGuaranteedUpdateError' "${patch_file}" ||
  fail 'the compatibility patch must prove conflict retries are not error-level logs'
grep -qF 'func (s *StorageImpl) takeConnection(ctx context.Context)' "${patch_file}" ||
  fail 'pool acquisition and checked-out connection lifetimes must be separated'
grep -qF 'const connectionLifetime = 65 * time.Second' "${patch_file}" ||
  fail 'checked-out connections need a finite lifetime above SQLite busy_timeout'
grep -qF 'poolTimeout+connectionLifetime' "${patch_file}" ||
  fail 'the retained connection context must include acquisition and checkout budgets'
grep -qF 'TestCreatePoolAcquireTimeoutDoesNotInterruptCheckedOutConnection' "${patch_file}" ||
  fail 'the compatibility patch must reproduce the post-checkout interruption'
if grep -qF 'conn.SetInterrupt' "${patch_file}"; then
  fail 'the compatibility patch must not manually rebind pooled SQLite interrupts'
fi
grep -qF 'diff --git a/pkg/registry/file/sqlite.go b/pkg/registry/file/sqlite.go' "${patch_file}" ||
  fail 'the compatibility patch does not modify SQLite pool setup'
grep -qF 'diff --git a/pkg/registry/file/sqlite_test.go b/pkg/registry/file/sqlite_test.go' "${patch_file}" ||
  fail 'the compatibility patch lacks an executable busy-timeout regression test'
grep -qF 'conn.SetBusyTimeout(60 * time.Second)' "${patch_file}" ||
  fail 'the compatibility patch must apply the upstream-reviewed 60-second timeout'
grep -qF 'assert.Equal(t, int64(60000), busyTimeoutMilliseconds)' "${patch_file}" ||
  fail 'the compatibility patch must prove the effective SQLite timeout'
grep -qF 'diff --git a/pkg/registry/file/containerprofile_processor.go b/pkg/registry/file/containerprofile_processor.go' "${patch_file}" ||
  fail 'the compatibility patch does not bound background SQLite writers'
grep -qF 'diff --git a/pkg/registry/file/containerprofile_processor_test.go b/pkg/registry/file/containerprofile_processor_test.go' "${patch_file}" ||
  fail 'the compatibility patch lacks a background-writer regression test'
grep -qF 'diff --git a/pkg/registry/file/containerprofile_aggregator_test.go b/pkg/registry/file/containerprofile_aggregator_test.go' "${patch_file}" ||
  fail 'the compatibility patch lacks a cross-artifact transaction regression seam'
grep -qF 'diff --git a/pkg/registry/file/containerprofile_storage_test.go b/pkg/registry/file/containerprofile_storage_test.go' "${patch_file}" ||
  fail 'the compatibility patch lacks a foreground-writer regression test'
grep -qF 'Workers:                 1' "${patch_file}" ||
  fail 'container-profile maintenance must use one background writer'
grep -qF 'TestNewContainerProfileProcessorUsesOneMaintenanceWriter' "${patch_file}" ||
  fail 'the compatibility patch must prove background writer concurrency is bounded'
grep -qF 'TestBeginTransactionLeavesWriterAvailableDuringReadPhase' "${patch_file}" ||
  fail 'the compatibility patch must prove profile reads do not reserve SQLite write access'
grep -qF 'TestConsolidateKeyDoesNotHoldWriterAcrossProfileProcessing' "${patch_file}" ||
  fail 'the compatibility patch must prove maintenance does not hold one transaction across artifact processing'
grep -qF 'TestUpdateProfileKeepsTimeSeriesPendingUntilAllProfileWritesSucceed' "${patch_file}" ||
  fail 'the compatibility patch must prove every partial profile-write boundary remains retryable'
grep -qF 'source rows must be retired only after every profile write succeeds' "${patch_file}" ||
  fail 'time-series observations must stay pending until all derived writes succeed'
grep -qF 'the next maintenance tick must replay and converge after the failed write clears' "${patch_file}" ||
  fail 'the partial-write failpoints must prove replay convergence, not only row retention'
grep -qF 'finalize only the source rows in one short transaction' "${patch_file}" ||
  fail 'source-row retirement must remain atomic without spanning derived profile writes'
grep -qF 'persistence can run between maintenance writes' "${patch_file}" ||
  fail 'container-profile maintenance must release SQLite between idempotent artifact writes'
if grep -qF 'ImmediateTransaction' "${patch_file}"; then
  fail 'read-heavy profile transactions must not reserve SQLite write access before their write phase'
fi

# All patches must reach the tested source and the published image, in the same order.
[[ "$(yq -er '.env.CLEANUP_PATCH_PATH' "${workflow}")" == 'k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-scan-record-cleanup.patch' ]] ||
  fail 'the workflow must apply the reviewed scan-record cleanup patch'
[[ "$(yq -er '.env.SUMMARY_REPAIR_PATCH_PATH' "${workflow}")" == 'k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-summary-metadata-repair.patch' ]] ||
  fail 'the workflow must apply the reviewed summary-metadata repair patch'
[[ "$(yq -er '.env.NATIVE_CODEC_PATCH_PATH' "${workflow}")" == 'k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-summary-native-codec.patch' ]] ||
  fail 'the workflow must apply the reviewed native-metadata codec repair patch'
[[ "$(yq -er '.env.SBOM_CODEC_PATCH_PATH' "${workflow}")" == 'k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-sbom-forward-codec.patch' ]] ||
  fail 'the workflow must apply the reviewed SBOM forward-metadata patch'
[[ "$(yq -er '.env.DEPENDENCY_SECURITY_PATCH_PATH' "${workflow}")" == 'k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-security-dependencies.patch' ]] ||
  fail 'the workflow must apply the reviewed dependency security patch'
[[ "$(yq -er '.env.REPLAY_PATCH_PATH' "${workflow}")" == "${replay_patch_path}" ]] ||
  fail 'the workflow must apply the reviewed archive replay patch'
[[ "$(yq -er '.env.STAGE_PAYLOAD_PATCH_PATH' "${workflow}")" == "${stage_payload_patch_path}" ]] ||
  fail 'the workflow must apply the reviewed staged payload patch'
for job in verify publish; do

  job_script="$(JOB="${job}" yq -er '
    [.jobs[strenv(JOB)].steps[] | select((.run // "") | contains("git apply")) | .run] | join("\n")
  ' "${workflow}")" || fail "could not read how the ${job} job applies its patches"
  # The literal shell variables are the contract.
  # shellcheck disable=SC2016
  apply_order="$(grep -E '^\s*git apply( --unidiff-zero)? "\$\{(HOTFIX|CLEANUP|SUMMARY_REPAIR|NATIVE_CODEC|SBOM_CODEC|DEPENDENCY_SECURITY|REPLAY|STAGE_PAYLOAD)_PATCH\}"$' <<<"${job_script}" | tr -d ' ' | tr '\n' ' ')"
  # shellcheck disable=SC2016
  [[ "${apply_order}" == 'gitapply"${HOTFIX_PATCH}" gitapply"${CLEANUP_PATCH}" gitapply"${SUMMARY_REPAIR_PATCH}" gitapply--unidiff-zero"${NATIVE_CODEC_PATCH}" gitapply--unidiff-zero"${SBOM_CODEC_PATCH}" gitapply--unidiff-zero"${DEPENDENCY_SECURITY_PATCH}" gitapply--unidiff-zero"${REPLAY_PATCH}" gitapply"${STAGE_PAYLOAD_PATCH}" ' ]] ||
    fail "the ${job} job must apply all eight patches in order, once each"
  [[ "$(grep -cE '^\s*git apply( |$)' <<<"${job_script}")" == '16' ]] ||
    fail "the ${job} job must run exactly one check and one apply for each of the eight patches"
  # shellcheck disable=SC2016
  grep -qF 'git apply --check "${CLEANUP_PATCH}"' <<<"${job_script}" ||
    fail "the ${job} job must check the cleanup patch before applying it"
  # shellcheck disable=SC2016
  grep -qF 'git apply --check "${SUMMARY_REPAIR_PATCH}"' <<<"${job_script}" ||
    fail "the ${job} job must check the summary repair patch before applying it"
  # shellcheck disable=SC2016
  grep -qF 'git apply --check --unidiff-zero "${NATIVE_CODEC_PATCH}"' <<<"${job_script}" ||
    fail "the ${job} job must check the native codec patch before applying it"
  # shellcheck disable=SC2016
  grep -qF 'git apply --check --unidiff-zero "${SBOM_CODEC_PATCH}"' <<<"${job_script}" ||
    fail "the ${job} job must check the SBOM metadata patch before applying it"
  # shellcheck disable=SC2016
  grep -qF 'git apply --check --unidiff-zero "${DEPENDENCY_SECURITY_PATCH}"' <<<"${job_script}" ||
    fail "the ${job} job must check the dependency security patch before applying it"
  # shellcheck disable=SC2016
  grep -qF 'git apply --check --unidiff-zero "${REPLAY_PATCH}"' <<<"${job_script}" ||
    fail "the ${job} job must check the archive replay patch before applying it"
  # shellcheck disable=SC2016
  grep -qF 'git apply --check "${STAGE_PAYLOAD_PATCH}"' <<<"${job_script}" ||
    fail "the ${job} job must check the staged payload patch before applying it"
  # The hash check runs in the workflow.
  # shellcheck disable=SC2016
  grep -qF 'test "$(git hash-object build/Dockerfile)" = 1cd7d9ba5cce5aa504ac4568f1709ebfeaeb906c' <<<"${job_script}" ||
    fail "the ${job} job must bind the image build after adding the archive reader"
done
for trigger in pull_request push; do

  TRIGGER="${trigger}" yq -e '
    .on[strenv(TRIGGER)].paths |
    contains([
      "k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-scan-record-cleanup.patch",
      "k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-summary-metadata-repair.patch",
      "k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-summary-native-codec.patch",
      "k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-sbom-forward-codec.patch",
      "k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-security-dependencies.patch",
      "k8s/bases/infrastructure/controllers/kubescape/storage-v0.0.297-stage-payload.patch",
      ".github/kubescape/storage-replay.patch"
    ])
  ' "${workflow}" >/dev/null ||
    fail "every storage patch change must start the workflow on ${trigger}"
done

[[ "$(grep -c '^diff --git ' "${cleanup_patch_file}")" == '5' ]] ||
  fail 'the cleanup patch must touch only its wiring, implementation and regression-test files'
for touched in main.go pkg/registry/file/cleanup.go pkg/registry/file/discovery.go \
  pkg/registry/file/object_presence.go pkg/registry/file/object_presence_test.go; do
  grep -qF "diff --git a/${touched} b/${touched}" "${cleanup_patch_file}" ||
    fail "the cleanup patch no longer changes ${touched}"
done
grep -qF 'return resourceMaps.ObjectPresence(ref) == ObjectPresenceAbsent' "${cleanup_patch_file}" ||
  fail 'a scan record may be removed only on a positive absent answer'
grep -qF 'ObjectPresenceUnknown ObjectPresence = iota' "${cleanup_patch_file}" ||
  fail 'an unset lookup answer must be unknown, never absent'
grep -qF 'details.Name != ref.Name' "${cleanup_patch_file}" ||
  fail 'only a not-found answer that names the object may prove absence'
grep -qF 'tail == strings.ToLower(labelKind)+"-"+labelName' "${cleanup_patch_file}" ||
  fail 'a record must be resolved from its labels only when the workload id spells the same object'
grep -qF 'TestObjectPresenceForEverySkippedKind' "${cleanup_patch_file}" ||
  fail 'the cleanup patch must prove removal and retention for every previously skipped kind'
grep -qF 'TestObjectPresenceIsUnknownWhenTheLookupProvesNothing' "${cleanup_patch_file}" ||
  fail 'the cleanup patch must prove a failed lookup keeps the record'
grep -qF '"workloadconfigurationscans":          {deleteScanRecordByWlid},' "${cleanup_patch_file}" ||
  fail 'the object lookup must be registered for configuration scan records'
grep -qF '"workloadconfigurationscansummaries":  {deleteScanRecordByWlid},' "${cleanup_patch_file}" ||
  fail 'the object lookup must be registered for configuration scan summaries'
if grep -E '^\+' "${cleanup_patch_file}" | grep -E '\{[^}]*deleteScanRecordByWlid[^}]*\},' |
  grep -vE '"workloadconfigurationscan(s|summaries)": +\{deleteScanRecordByWlid\},' >/dev/null; then
  fail 'the object lookup must not be registered for any other record type'
fi
grep -qF 'TestObjectPresenceAsksADeniedResourceOnlyOnce' "${cleanup_patch_file}" ||
  fail 'the cleanup patch must prove a refused resource is not asked for again and again'
grep -qF 'TestObjectPresenceAgainstRealServerAnswers' "${cleanup_patch_file}" ||
  fail 'the cleanup patch must prove how real server answers are classified'
grep -qF '"truncated name label"' "${cleanup_patch_file}" ||
  fail 'the cleanup patch must prove a truncated name label never selects an object'
if grep -qE '^\+.*\.(Delete|DeleteCollection|Update|Patch|Apply|Create)\(' "${cleanup_patch_file}"; then
  fail 'the cleanup patch must only read from the cluster'
fi

# The lookup the cleanup patch makes needs read access, and nothing beyond it.
readonly kubescape_base="${root_dir}/k8s/bases/infrastructure/controllers/kubescape"
readonly cleanup_role="${kubescape_base}/cluster-role-storage-scan-record-cleanup.yaml"
readonly cleanup_binding="${kubescape_base}/cluster-role-binding-storage-scan-record-cleanup.yaml"
[[ -f "${cleanup_role}" ]] || fail 'the storage scan-record cleanup role is missing'
[[ -f "${cleanup_binding}" ]] || fail 'the storage scan-record cleanup role binding is missing'
for wired in cluster-role-storage-scan-record-cleanup.yaml cluster-role-binding-storage-scan-record-cleanup.yaml; do
  WIRED="${wired}" yq -e '.resources | contains([strenv(WIRED)])' "${kubescape_base}/kustomization.yaml" >/dev/null ||
    fail "the Kubescape base does not deploy ${wired}"
done
[[ "$(yq -er '.rules | length' "${cleanup_role}")" -gt 0 ]] ||
  fail 'the storage scan-record cleanup role grants nothing'
[[ "$(yq -er '[.rules[].verbs[]] | unique | join(",")' "${cleanup_role}")" == 'get' ]] ||
  fail 'the storage scan-record cleanup role may only read single objects'
[[ "$(yq -er '[.rules[] | select(has("resourceNames") or has("nonResourceURLs"))] | length' "${cleanup_role}")" == '0' ]] ||
  fail 'the storage scan-record cleanup role must stay a plain resource grant'
[[ "$(yq -er 'keys | join(",")' "${cleanup_role}")" == 'apiVersion,kind,metadata,rules' ]] ||
  fail 'the storage scan-record cleanup role must be a plain list of rules, with no aggregation'
# Every grant is listed, so widening what the storage pod can read is a reviewed change here.
# Secrets and ConfigMaps must never appear: reading one by name returns its contents.
expected_grants="$(
  cat <<'GRANTS'
/endpoints
/nodes
/persistentvolumeclaims
/persistentvolumes
/podtemplates
/serviceaccounts
apiregistration.k8s.io/apiservices
autoscaling/horizontalpodautoscalers
cilium.io/ciliumclusterwidenetworkpolicies
cilium.io/ciliumnetworkpolicies
coordination.k8s.io/leases
discovery.k8s.io/endpointslices
gateway.networking.k8s.io/httproutes
networking.k8s.io/ingresses
networking.k8s.io/networkpolicies
policy/poddisruptionbudgets
rbac.authorization.k8s.io/clusterrolebindings
rbac.authorization.k8s.io/clusterroles
rbac.authorization.k8s.io/rolebindings
rbac.authorization.k8s.io/roles
storage.k8s.io/csistoragecapacities
storage.k8s.io/storageclasses
GRANTS
)"
readonly expected_grants
# $group is a yq variable, not a shell one.
# shellcheck disable=SC2016
actual_grants="$(yq -er '.rules[] | .apiGroups[] as $group | .resources[] | $group + "/" + .' "${cleanup_role}" | LC_ALL=C sort)" ||
  fail 'could not read the storage scan-record cleanup grants'
readonly actual_grants
[[ "${actual_grants}" == "${expected_grants}" ]] ||
  fail 'the storage scan-record cleanup role must grant exactly the reviewed resources'
[[ "$(yq -er '.roleRef.kind + "/" + .roleRef.name' "${cleanup_binding}")" == "ClusterRole/$(yq -er '.metadata.name' "${cleanup_role}")" ]] ||
  fail 'the storage scan-record cleanup binding must reference its role'
[[ "$(yq -er '[.subjects[] | .kind + "/" + .namespace + "/" + .name] | join(",")' "${cleanup_binding}")" == 'ServiceAccount/kubescape/storage' ]] ||
  fail 'the storage scan-record cleanup role must be bound to the storage service account alone'

storage_repository="$(yq -er '
  .spec.values.storage.image.repository |
  select(tag == "!!str" and length > 0)
' "${helm_release}")" || fail 'the deployed Kubescape storage image repository is missing'
readonly storage_repository
[[ "${storage_repository}" == "${image_repository}" ]] ||
  fail 'the deployed Kubescape storage image must use the reviewed compatibility repository'

storage_tag="$(yq -er '
  .spec.values.storage.image.tag |
  select(tag == "!!str" and length > 0)
' "${helm_release}")" || fail 'the deployed Kubescape storage image tag is missing'
readonly storage_tag
[[ "${storage_tag}" == "${image_tag}" ]] ||
  fail 'the deployed compatibility image must match the signed immutable tag and digest'

printf 'Kubescape storage compatibility-image contract is valid.\n'
