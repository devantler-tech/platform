#!/usr/bin/env bash
set -euo pipefail

# `kyverno test` reports a rule whose namespaceSelector matches nothing as
# "Excluded", and an Excluded result satisfies an expected `skip`. That makes the
# fixture pass VACUOUSLY if the namespace labels in values.yaml ever go missing:
# measured 2026-08-29, stripping the labels left the suite reporting 6 passed /
# 0 failed while the opt-in rules never fired once. The default-off control is
# exactly the assertion that trap disguises, so it cannot be the only gate.
#
# This gate reads the mutated resources themselves and asserts all three states
# positively, so a rule that never fires fails here even when `kyverno test` is
# green.

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "${script_dir}/../.." && pwd)"
policy="${repo_root}/k8s/bases/infrastructure/cluster-policies/best-practices/add-security-context.yaml"
fixtures="${repo_root}/tests/add-baseline-context/resources.yaml"
values="${repo_root}/tests/add-baseline-context/values.yaml"
out_dir="$(mktemp -d)"
trap 'rm -rf "${out_dir}"' EXIT

if ! kyverno apply "${policy}" \
  --resource "${fixtures}" \
  --values-file "${values}" \
  --output "${out_dir}" \
  --remove-color >"${out_dir}/apply.log" 2>&1; then
  echo "::error::kyverno apply failed for add-security-context"
  sed -n '1,60p' "${out_dir}/apply.log"
  exit 1
fi

fail=0
check() {
  local file="$1" expr="$2" want="$3" what="$4" got
  if [ ! -f "${out_dir}/${file}" ]; then
    echo "::error::${file} was not emitted; the fixture did not render"
    fail=1
    return
  fi
  got="$(yq "select(document_index == 0) | ${expr}" "${out_dir}/${file}")"
  if [ "${got}" != "${want}" ]; then
    echo "::error::${what}: expected '${want}', got '${got}'"
    fail=1
  fi
}

# ON state — an opted-in namespace receives both fields, pod level and on every
# container and initContainer. These are the assertions the vacuity trap hides.
check plain-mutated.yaml '.spec.securityContext.fsGroupChangePolicy' \
  OnRootMismatch "opted-in pod did not receive fsGroupChangePolicy"
check plain-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  '{}' "opted-in container did not retain an empty seLinuxOptions object"
check plain-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions' \
  '{}' "opted-in initContainer did not retain an empty seLinuxOptions object"

# A pod with no initContainers at all is the common shape; the foreach over
# `spec.initContainers[]` must tolerate the field being absent rather than
# erroring, which would drop the container mutation with it.
check no-init-mutated.yaml '.spec.securityContext.fsGroupChangePolicy' \
  OnRootMismatch "pod without initContainers did not receive fsGroupChangePolicy"
check no-init-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  '{}' "pod without initContainers did not retain an empty seLinuxOptions object"

# Conditional anchors — a workload that sets its own values keeps them.
check preset-mutated.yaml '.spec.securityContext.fsGroupChangePolicy' \
  Always "preset fsGroupChangePolicy was overwritten"
check preset-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions.level' \
  s9 "preset container seLinuxOptions was overwritten"
check preset-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions.level' \
  s9 "preset initContainer seLinuxOptions was overwritten"

# Existing container options are complete operator choices, including an unset
# level. Preserve the object so the runtime assigns the MCS categories.
check partial-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions.level' \
  null "partial container seLinuxOptions overrode runtime level selection"
check partial-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions.user' \
  system_u "partial container seLinuxOptions lost its pre-existing user"
check partial-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions.level' \
  null "partial initContainer seLinuxOptions overrode runtime level selection"
check partial-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions.user' \
  system_u "partial initContainer seLinuxOptions lost its pre-existing user"

# OFF state — a namespace without the opt-in label is untouched. The rule ships
# default-off; if this regresses, merging it silently mutates twelve namespaces.
check unlabelled-mutated.yaml '.spec.securityContext.fsGroupChangePolicy' \
  null "unlabelled namespace was mutated at the pod level"
check unlabelled-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  null "unlabelled namespace had seLinuxOptions injected"

# The offline copy mounts the retained OpenBao claims read-only. Applying an
# fsGroup can change filesystem ownership during mounting. The staging pod
# and a copy-shaped pod with the wrong run still receive the normal defaults.
check lh-openbao-copy-991-mutated.yaml '.spec.securityContext.fsGroup' \
  null "offline OpenBao copy received an fsGroup"
check lh-openbao-copy-991-mutated.yaml '.spec.securityContext.fsGroupChangePolicy' \
  null "offline OpenBao copy received an fsGroupChangePolicy"
check lh-openbao-copy-991-mutated.yaml '.spec.securityContext.seccompProfile.type' \
  RuntimeDefault "offline OpenBao copy lost the ordinary seccomp default"
check lh-openbao-copy-992-mutated.yaml '.spec.securityContext.fsGroup' \
  1000 "copy-shaped pod outside the recorded run lost its fsGroup default"
check lh-openbao-stage-991-mutated.yaml '.spec.securityContext.fsGroup' \
  1000 "ordinary OpenBao staging pod lost its fsGroup default"

check compare-audit-mutated.yaml '.spec.securityContext.fsGroup' \
  null "the read-only OpenBao audit comparator received an fsGroup"
check compare-audit-mutated.yaml '.spec.securityContext.fsGroupChangePolicy' \
  null "the read-only OpenBao audit comparator received an fsGroupChangePolicy"
check compare-audit-mutated.yaml '.spec.securityContext.seccompProfile.type' \
  RuntimeDefault "the OpenBao audit comparator lost the ordinary seccomp default"

# A writable claim must still get the normal ownership defaults, even with the
# comparator name, run label, namespace and read-only mount flags.
yq 'select(.metadata.name == "compare-audit") | .spec.volumes[0].persistentVolumeClaim.readOnly = false' \
  "${fixtures}" >"${out_dir}/compare-writable.yaml"
mkdir "${out_dir}/compare-writable"
kyverno apply "${policy}" --resource "${out_dir}/compare-writable.yaml" \
  --values-file "${values}" --output "${out_dir}/compare-writable" --remove-color \
  >"${out_dir}/compare-writable.log" 2>&1
check compare-writable/compare-audit-mutated.yaml '.spec.securityContext.fsGroup' \
  1000 "a writable OpenBao claim bypassed the ordinary fsGroup default"

check copy-archive-mutated.yaml '.spec.securityContext.fsGroup' \
  null "offline archive reader received an fsGroup"
check copy-archive-mutated.yaml '.spec.securityContext.fsGroupChangePolicy' \
  null "offline archive reader received an fsGroupChangePolicy"
check copy-archive-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  '{}' "offline archive reader lost its container security defaults"
check initialize-archive-destination-mutated.yaml '.spec.securityContext.fsGroup' \
  1000 "ordinary archive initialization lost its fsGroup default"

# A pod whose POD-level securityContext already declares SELinux options, with a
# container carrying none. A container-level seLinuxOptions REPLACES the pod-level
# struct wholesale, so injecting `level` would override the operator's level AND
# drop the sibling `user` for that container. Measured 2026-08-29 without the
# foreach precondition: the pod declared `{user: system_u, level: s9}` and the
# container came back `{level: s0}`. The first assertion below is the regression;
# the fsGroupChangePolicy one proves the fixture is processed at all, so a rule
# that silently stopped matching cannot make the other three pass vacuously.
check podlevel-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  null "pod-level SELinux options were overridden by a container-level injection"
check podlevel-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions' \
  null "pod-level SELinux options were overridden by an initContainer-level injection"
check podlevel-mutated.yaml '.spec.securityContext.seLinuxOptions.level' \
  s9 "pod-level seLinuxOptions.level was not preserved"
check podlevel-mutated.yaml '.spec.securityContext.seLinuxOptions.user' \
  system_u "pod-level seLinuxOptions.user was not preserved"
check podlevel-mutated.yaml '.spec.securityContext.fsGroupChangePolicy' \
  OnRootMismatch "pod-level rule did not fire on the podlevel fixture"

# Partial pod options remain inherited as a whole; leave level selection to the
# runtime and preserve the operator's user. The fsGroup check prevents vacuity.
check podlevel-partial-mutated.yaml '.spec.securityContext.seLinuxOptions.level' \
  null "partial pod-level seLinuxOptions overrode runtime level selection"
check podlevel-partial-mutated.yaml '.spec.securityContext.seLinuxOptions.user' \
  system_u "partial pod-level seLinuxOptions lost its pre-existing user"
check podlevel-partial-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  null "container-level injection replaced the partial pod-level SELinux object"
check podlevel-partial-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions' \
  null "initContainer-level injection replaced the partial pod-level SELinux object"
check podlevel-partial-mutated.yaml '.spec.securityContext.fsGroupChangePolicy' \
  OnRootMismatch "pod-level rule did not fire on the podlevel-partial fixture"

# The shape the observability namespace actually presents, measured against live
# prod 2026-09-02 before it was opted in: no pod-level securityContext SELinux
# object anywhere, and no container carrying seLinuxOptions of its own. That is
# the plain shape, so both straightforward rules must fire and the pod-scope fill
# must NOT — it requires a pre-existing pod-level object, and creating one here
# would move ownership between rules and change what the `plain` case proves.
#
# Asserted on its own fixture rather than inherited from velero/plain because the
# rollout guardrail is explicit that each namespace is proven, not assumed.
check coroot-node-agent-mutated.yaml '.spec.securityContext.fsGroupChangePolicy' \
  OnRootMismatch "observability pod did not receive fsGroupChangePolicy"
check coroot-node-agent-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  '{}' "observability container did not retain an empty seLinuxOptions object"
check coroot-node-agent-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions' \
  '{}' "observability initContainer did not retain an empty seLinuxOptions object"
check coroot-node-agent-mutated.yaml '.spec.securityContext.seLinuxOptions' \
  null "pod-scope SELinux fill created an object where the author set none"

# COROOT TEMPLATES (#3990, #4997). Kubescape scores the STORED controller spec,
# which the pod rules never reach. add-coroot-baseline-context fills it in for the
# workloads the Coroot operator writes. Compare every whole object: `kyverno test`
# reports a fixture the policy never touched as passed, and it cannot tell an
# empty seLinuxOptions from none.
coroot_policy="${repo_root}/k8s/bases/infrastructure/cluster-policies/best-practices/add-coroot-baseline-context.yaml"
coroot_tests="${repo_root}/tests/add-coroot-baseline-context"
mkdir "${out_dir}/coroot"
if ! kyverno apply "${coroot_policy}" --resource "${coroot_tests}/resources.yaml" \
  --values-file "${coroot_tests}/values.yaml" --output "${out_dir}/coroot" --remove-color \
  >"${out_dir}/coroot.log" 2>&1; then
  echo "::error::kyverno apply failed for add-coroot-baseline-context"
  sed -n '1,60p' "${out_dir}/coroot.log"
  exit 1
fi

compared=0
while IFS= read -r name; do
  expected="$(name="${name}" yq -o json 'select(.metadata.name == strenv(name)) | sort_keys(..)' "${coroot_tests}/patched-resources.yaml")"
  if [ -z "${expected}" ]; then
    expected="$(name="${name}" yq -o json 'select(.metadata.name == strenv(name)) | sort_keys(..)' "${coroot_tests}/resources.yaml")"
  fi
  actual="$(yq -o json 'select(document_index == 0) | sort_keys(..)' "${out_dir}/coroot/${name}-mutated.yaml")"
  if [ "${actual}" != "${expected}" ]; then
    echo "::error::add-coroot-baseline-context did not give the expected ${name}"
    diff <(printf '%s\n' "${expected}") <(printf '%s\n' "${actual}") || true
    fail=1
  fi
  compared=$((compared + 1))
done < <(yq -N '.metadata.name' "${coroot_tests}/resources.yaml")
if [ "${compared}" -ne 12 ]; then
  echo "::error::compared ${compared} Coroot fixtures instead of 12"
  fail=1
fi

# An explicitly empty container object is a complete override. Preserve it while
# leaving siblings that inherit the pod options untouched.
check empty-override-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  '{}' "empty container-level SELinux override was not preserved (pod)"
check empty-override-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions' \
  '{}' "empty initContainer-level SELinux override was not preserved (pod)"
check empty-override-mutated.yaml '.spec.containers[1].securityContext.seLinuxOptions' \
  null "a container with no override was injected beside an empty-override sibling (pod)"
check empty-override-mutated.yaml '.spec.securityContext.seLinuxOptions.level' \
  s9 "pod-level level was not preserved beside an empty container override (pod)"

# General namespaces must retain every other security default while preserving
# whole pod options, including empty maps, on both container paths.
check general-plain-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  '{}' "general-plain containers changed SELinux defaults or inheritance"
check general-plain-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions' \
  '{}' "general-plain initContainers changed SELinux defaults or inheritance"
check general-plain-mutated.yaml '.spec.containers[0].securityContext.allowPrivilegeEscalation' \
  false "general-plain lost independent container hardening"
check general-podlevel-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  null "general-podlevel containers changed SELinux defaults or inheritance"
check general-podlevel-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions' \
  null "general-podlevel initContainers changed SELinux defaults or inheritance"
check general-podlevel-mutated.yaml '.spec.containers[0].securityContext.allowPrivilegeEscalation' \
  false "general-podlevel lost independent container hardening"
check general-partial-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  'user: system_u' "general-partial containers changed SELinux defaults or inheritance"
check general-partial-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions' \
  'user: system_u' "general-partial initContainers changed SELinux defaults or inheritance"
check general-partial-mutated.yaml '.spec.containers[0].securityContext.allowPrivilegeEscalation' \
  false "general-partial lost independent container hardening"
check general-empty-pod-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  null "general-empty-pod containers changed SELinux defaults or inheritance"
check general-empty-pod-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions' \
  null "general-empty-pod initContainers changed SELinux defaults or inheritance"
check general-empty-pod-mutated.yaml '.spec.containers[0].securityContext.allowPrivilegeEscalation' \
  false "general-empty-pod lost independent container hardening"
check general-empty-pod-mutated.yaml '.spec.securityContext.seLinuxOptions' \
  '{}' "general-empty-pod changed explicit empty pod options"
check empty-pod-mutated.yaml '.spec.containers[0].securityContext.seLinuxOptions' \
  null "empty-pod containers changed SELinux defaults or inheritance"
check empty-pod-mutated.yaml '.spec.initContainers[0].securityContext.seLinuxOptions' \
  null "empty-pod initContainers changed SELinux defaults or inheritance"
check empty-pod-mutated.yaml '.spec.securityContext.seLinuxOptions' \
  '{}' "empty-pod changed explicit empty pod options"

# ROLLOUT INVENTORY. The rules above ship default-off, so what they actually do
# in the cluster is decided entirely by which namespaces carry the opt-in label —
# a fact no mutation fixture can see. Without this gate, widening the rollout from
# one namespace to all twelve is a one-line diff with no test signal at all, and a
# dropped label silently reverts the feature while every assertion above still
# passes. Pin the inventory so each namespace is added deliberately and reviewed.
#
# Each namespace is opted in only after its live workloads are measured to still
# start; see the rationale recorded on the namespace manifest itself.
expected_optin="kubescape,longhorn-system,observability,velero"

# grep only prefilters candidate files; yq decides, so a mention in a comment or
# in the policy that DEFINES the label cannot be counted as an opted-in namespace.
actual_optin="$(
  { grep -rl 'pod-security.devantler.tech/baseline-context' --include='*.yaml' "${repo_root}/k8s" 2>/dev/null || true; } |
    while IFS= read -r f; do
      yq -N '
        select(.kind == "Namespace" and
               .metadata.labels."pod-security.devantler.tech/baseline-context" == "enabled") |
        .metadata.name
      ' "${f}" 2>/dev/null
    done | awk 'NF' | LC_ALL=C sort -u | paste -sd, -
)"

if [ "${actual_optin}" != "${expected_optin}" ]; then
  echo "::error::baseline-context opt-in inventory changed: expected '${expected_optin}', got '${actual_optin}'"
  echo "::error::add or remove a namespace here only together with its measured rollout evidence"
  fail=1
fi

# The Coroot scope label is pinned the same way (#3990). Writing the fields into a
# stored template restarts the workload, so a namespace joins only together with
# the admission write and the before-publish and after-reconcile convergence guard
# for their owner; observability has all three (#4028).
expected_coroot_optin="observability"

actual_coroot_optin="$(
  { grep -rl 'pod-security.devantler.tech/baseline-context-coroot' --include='*.yaml' "${repo_root}/k8s" 2>/dev/null || true; } |
    while IFS= read -r f; do
      yq -N '
        select(.kind == "Namespace" and
               .metadata.labels."pod-security.devantler.tech/baseline-context-coroot" == "enabled") |
        .metadata.name
      ' "${f}" 2>/dev/null
    done | awk 'NF' | LC_ALL=C sort -u | paste -sd, -
)"

if [ "${actual_coroot_optin}" != "${expected_coroot_optin}" ]; then
  echo "::error::baseline-context-coroot opt-in inventory changed: expected '${expected_coroot_optin}', got '${actual_coroot_optin}'"
  echo "::error::a namespace joins the Coroot-scoped rollout only together with its convergence guard"
  fail=1
fi

if [ "${fail}" -ne 0 ]; then
  exit 1
fi

echo "Baseline-context opt-in mutation: injected when labelled, preserved when preset, inert when not — at the pod and, behind its own label, at the controller."
