#!/usr/bin/env bash

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly workflow="${root_dir}/.github/workflows/publish-kubescape-node-agent-hotfix.yaml"
readonly patch_file="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/node-agent-v0.3.219-alert-classification.patch"
readonly gadget_patch="${root_dir}/k8s/bases/infrastructure/controllers/kubescape/inspektor-gadget-06b0d12-namespace-descriptors.patch"
readonly gadget_script="${root_dir}/scripts/apply-kubescape-gadget-patch.sh"
readonly source_commit='4956ea26aabadb9daff42c4717842dd7bda26aa3'
readonly upstream_image='quay.io/kubescape/node-agent:v0.3.219@sha256:2044ed750f5e20a7c5150479963e2b33108c304a40d526c0de7ed412495467c6'
readonly image_repository='ghcr.io/devantler-tech/platform-kubescape-node-agent'

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

command -v yq >/dev/null 2>&1 || fail 'yq v4 is required'
[[ -f "${workflow}" ]] || fail 'the Kubescape node-agent compatibility-image workflow is missing'
[[ -f "${patch_file}" ]] || fail 'the Kubescape node-agent compatibility patch is missing'

[[ "$(yq -er '.permissions | length' "${workflow}")" == '0' ]] ||
  fail 'the hotfix workflow must deny permissions by default'
[[ "$(yq -er '.jobs.publish.permissions.contents' "${workflow}")" == 'read' ]] ||
  fail 'the publish job needs only read access to repository contents'
[[ "$(yq -er '.jobs.publish.permissions.packages' "${workflow}")" == 'write' ]] ||
  fail 'the publish job must scope package write permission to itself'
[[ "$(yq -er '.jobs.publish.permissions."id-token"' "${workflow}")" == 'write' ]] ||
  fail 'the publish job must scope OIDC signing permission to itself'

[[ "$(yq -er '.env.KUBESCAPE_NODE_AGENT_SOURCE_COMMIT' "${workflow}")" == "${source_commit}" ]] ||
  fail 'the workflow must pin the reviewed v0.3.219 source commit'
[[ "$(yq -er '.env.UPSTREAM_IMAGE' "${workflow}")" == "${upstream_image}" ]] ||
  fail 'the workflow must extract tracers only from the immutable upstream image'
[[ "$(yq -er '.env.IMAGE' "${workflow}")" == "${image_repository}" ]] ||
  fail 'the workflow image destination drifted'
# The literal GitHub expression is the contract.
# shellcheck disable=SC2016
[[ "$(yq -er '.env.IMAGE_TAG' "${workflow}")" == 'v0.3.219-alerts.2-nsfd.2-${{ github.sha }}' ]] ||
  fail 'the workflow image tag must identify the reviewed alert-classification and namespace-descriptor revision'

grep -qF 'repository: kubescape/node-agent' "${workflow}" ||
  fail 'the workflow must check out the upstream node-agent source explicitly'
# shellcheck disable=SC2016
grep -qF 'ref: ${{ env.KUBESCAPE_NODE_AGENT_SOURCE_COMMIT }}' "${workflow}" ||
  fail 'the upstream checkout must use the exact pinned commit'
# These variables must expand in the workflow, not in this contract test.
# shellcheck disable=SC2016
grep -qF 'docker create --platform linux/amd64 "${UPSTREAM_IMAGE}"' "${workflow}" ||
  fail 'the workflow must source tracers from the pinned upstream image'
# shellcheck disable=SC2016
grep -qF 'docker cp "${container_id}:/root/tracers.tar" tracers.tar' "${workflow}" ||
  fail 'the workflow must copy the upstream tracer bundle into the build context'
grep -qF 'go test -exec sudo ./pkg/containerprofilemanager/v1 ./pkg/objectcache/containerprofilecache ./pkg/rulemanager ./pkg/sbommanager/v1' "${workflow}" ||
  fail 'all patched node-agent packages must run tests before publish'
# shellcheck disable=SC2016
grep -qF 'cosign sign --yes "${IMAGE}@${DIGEST}"' "${workflow}" ||
  fail 'the published compatibility image must be keylessly signed by digest'

[[ "$(grep -c '^diff --git ' "${patch_file}")" == '6' ]] ||
  fail 'the compatibility patch must touch only the four implementations and two regression tests'
grep -qF 'func shouldLogSBOMSaveError(err error) bool' "${patch_file}" ||
  fail 'SBOM storage errors need an explicit severity classifier'
grep -qF 'func shouldLogSBOMGenerationError(err error) bool' "${patch_file}" ||
  fail 'SBOM scanner errors need an explicit lifecycle-race classifier'
grep -qF 'TestShouldLogSBOMSaveError' "${patch_file}" ||
  fail 'the compatibility patch lacks the conflict-classification regression test'
grep -qF 'TestShouldLogSBOMGenerationError' "${patch_file}" ||
  fail 'the compatibility patch lacks the vanished-filesystem regression test'
# An image reserved by a node whose container ended first was skipped by every other
# node, and containers that ended early used up its retries. The node must release
# the image; a timeout would pass on an image that kills the agent (#5553).
grep -qF '+				s.releaseReservation(sbomName, wipSbom)' "${patch_file}" ||
  fail 'a node must release the image when its container ended first'
grep -qF 'TestOnlyReleasedReservationIsTakenOver' "${patch_file}" ||
  fail 'the compatibility patch lacks the released-reservation regression test'
grep -qF 'TestInheritedReservationIsKept' "${patch_file}" ||
  fail 'the compatibility patch lacks the killed-agent reservation regression test'
grep -qF 'TestMissingFilesOfRunningContainerCountAsFailure' "${patch_file}" ||
  fail 'the compatibility patch lacks the running-container regression test'
grep -qF 'TestOwnReservationIsReleasedLater' "${patch_file}" ||
  fail 'the compatibility patch lacks the late-release regression test'
grep -qF 'TestVanishedFilesystemReleasesTheImage' "${patch_file}" ||
  fail 'the compatibility patch lacks the vanished-container retry regression test'
grep -qF 'Warning("timeout while adding container to the container profile manager"' "${patch_file}" ||
  fail 'bounded container-profile setup timeouts must remain visible without paging'
grep -qF 'Warning("timeout while adding container to the container-profile cache"' "${patch_file}" ||
  fail 'bounded cache setup timeouts must remain visible without paging'
grep -qF 'Warning("RuleManager - container exited before shared data became ready"' "${patch_file}" ||
  fail 'completed-container rule setup races must remain visible without paging'
grep -qF 'Error("RuleManager - failed to get shared container data"' "${patch_file}" ||
  fail 'unexpected live-container rule setup failures must remain errors'
grep -qF 'TestContainerExited' "${patch_file}" ||
  fail 'the compatibility patch lacks a lifecycle-channel regression test'

# The namespace-descriptor fix (#6327) patches the exact inspektor-gadget fork
# node-agent already replaces its dependency with, in both jobs, and the verify
# job proves it with real descriptors under the race detector.
[[ -f "${gadget_patch}" ]] || fail 'the inspektor-gadget namespace-descriptor patch is missing'
[[ -x "${gadget_script}" ]] || fail 'the gadget patch script is missing or not executable'
[[ "$(yq -er '.env.GADGET_FORK_MODULE' "${workflow}")" == 'github.com/kubescape/inspektor-gadget' ]] ||
  fail 'the workflow must pin the Kubescape inspektor-gadget fork module'
[[ "$(yq -er '.env.GADGET_FORK_VERSION' "${workflow}")" == 'v0.0.0-20260826074832-06b0d12baca0' ]] ||
  fail 'the workflow must pin the exact fork version node-agent replaces with'
[[ "$(yq -er '.env.GADGET_FORK_SUM' "${workflow}")" == 'h1:kJzq1CnGP4kqAdyVWrb9TGlRpniwsIsVVMfo61OuzCQ=' ]] ||
  fail 'the workflow must pin the fork module checksum'
for job in verify publish; do
  # The variable must expand in the workflow, not in this contract test.
  # shellcheck disable=SC2016
  [[ "$(yq -er ".jobs.${job}.steps[] | select(.name == \"Patch the pinned inspektor-gadget fork\") | .run" "${workflow}")" == *'scripts/apply-kubescape-gadget-patch.sh" . "${GADGET_PATCH}"' ]] ||
    fail "the ${job} job must build against the patched fork"
  setup="$(yq -er ".jobs.${job}.steps | to_entries | map(select(.value.name == \"Set up Go\")) | .[0].key" "${workflow}")"
  patch_step="$(yq -er ".jobs.${job}.steps | to_entries | map(select(.value.name == \"Patch the pinned inspektor-gadget fork\")) | .[0].key" "${workflow}")"
  ((setup < patch_step)) || fail "the ${job} job must set up Go before patching the fork"
done
build_step="$(yq -er '.jobs.publish.steps | to_entries | map(select(.value.name == "Build and push compatibility image")) | .[0].key' "${workflow}")"
publish_patch="$(yq -er '.jobs.publish.steps | to_entries | map(select(.value.name == "Patch the pinned inspektor-gadget fork")) | .[0].key' "${workflow}")"
((publish_patch < build_step)) || fail 'the published image must be built after the fork is patched'
yq -er '.jobs.verify.steps[] | select(.name == "Test the patched namespace-descriptor ownership") | .run' "${workflow}" | grep -qF 'go test -race -count=1 ./pkg/container-collection/' ||
  fail 'the verify job must run the namespace-descriptor tests under the race detector'
# An ended container's mount namespace keeps its volumes mounted, so a volume
# detached before it is released loses unflushed writes (#6912). The release has
# to come after the subscribers have handled the removal: a filter entry deleted
# once the number is free would be a new container's and leave it unmonitored.
# Every test the patch adds has to be run by its exact name.
descriptor_tests="$(yq -er '.jobs.verify.steps[] | select(.name == "Test the patched namespace-descriptor ownership") | .run' "${workflow}")"
selected_tests="$(grep -oE "'Test[^']*'" <<<"${descriptor_tests}" | tr -d "'" | sed -E 's/^Test\(?//; s/\)?\$$//' | tr '|' '\n' | LC_ALL=C sort)"
patched_tests="$(sed -nE 's/^\+func Test([A-Za-z0-9_]+)\(t \*testing\.T\).*/\1/p' "${gadget_patch}" | LC_ALL=C sort)"
[[ -n "${patched_tests}" && "${selected_tests}" == "${patched_tests}" ]] ||
  fail 'the verify job must run exactly the tests the gadget patch adds'
[[ "${descriptor_tests}" != *'||'* && "${descriptor_tests}" != *'set +e'* ]] ||
  fail 'the verify job must not swallow a failing gadget test'
[[ "$(yq -r '[.jobs.verify, .jobs.verify.steps[]] | map(select(has("continue-on-error"))) | length' "${workflow}")" == '0' ]] ||
  fail 'the verify job must fail when one of its steps does'
[[ "$(grep -cF 'go test -race -count=1 ./pkg/' <<<"${descriptor_tests}")" == '4' ]] ||
  fail 'the verify job must run the gadget tests under the race detector'
grep -qF 'go test -race -count=1 ./pkg/container-hook/' <<<"${descriptor_tests}" ||
  fail 'the verify job must run the container-termination test under the race detector'
[[ "$(sed -n 's/^+++ b\///p' "${gadget_patch}" | LC_ALL=C sort | paste -sd ' ' -)" == 'pkg/container-collection/container-collection.go pkg/container-collection/containers.go pkg/container-collection/namespace_descriptor_test.go pkg/container-collection/options.go pkg/container-hook/termination_test.go pkg/container-hook/tracer.go' ]] ||
  fail 'the gadget patch must touch only the collection, its enricher, the termination check and their regression tests'
for needle in \
  'addMu sync.Mutex' \
  'if existing.(*Container) != container {' \
  'if container.mntNsFd == 0 {' \
  'if container.netNsFd == 0 {' \
  'mntNsFd := container.takeMntNsFd()' \
  'const terminationCheckInterval = 100 * time.Millisecond' \
  'func TestRemovalReleasesTheMountNamespaceAtOnce' \
  'func TestRemovalKeepsTheMountNamespaceUntilFiltersAndLookupLetGo' \
  'func TestRemovalReleasesTheMountNamespaceWhenItsNumberMovedOn' \
  'func TestOverlappingRemovalsAreOneRemoval' \
  'func TestRemovalDuringTheAddFollowsIt' \
  'func TestRemovalFromInsideTheAddFollowsIt' \
  'func TestContainerWhoseEndWasNoticedBeforeItsAddIsRemoved' \
  'func TestContainerAddedAgainIsItsOwn' \
  'func TestDelayedRemovalLeavesTheNextRegistrationAlone' \
  'func TestAddDuringTheRemovalOwnsItsMountNamespace' \
  'func TestReleaseHoldsNoLock' \
  'func TestDroppedContainerKeepsNothingOpen' \
  'func TestLateEventsResolveToTheLastHolderOfTheNumber' \
  '!atomic.CompareAndSwapUint32(&container.state, stateAdded, stateRemoved) {' \
  'if cc.isWatched != nil && !cc.isWatched(container.Runtime.ContainerID) {' \
  'ticker := time.NewTicker(terminationCheckInterval)' \
  'func TestEndedContainerIsNoticedWellWithinASecond' \
  'func TestSameObjectReAddKeepsItsDescriptors' \
  'func TestConcurrentSameObjectAddsLeaveOneValidPair' \
  'func TestConcurrentDistinctCandidatesLeaveOnlyTheWinnerOpen' \
  'func TestDistinctDuplicateReleasesItsDescriptors'; do
  grep -qF -- "${needle}" "${gadget_patch}" || fail "the gadget patch lacks: ${needle}"
done
for needle in 'GADGET_FORK_SUM' 'git apply --check --directory=' 'go mod edit -replace='; do
  grep -qF -- "${needle}" "${gadget_script}" || fail "the gadget patch script lacks: ${needle}"
done

printf 'Kubescape node-agent compatibility-image contract is valid.\n'
