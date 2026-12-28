#!/usr/bin/env bash
set -euo pipefail

# `kyverno test` hides two things. It reports a pod that a namespaceSelector leaves
# out as "Excluded", and that satisfies an expected `skip`: measured 2026-08-29,
# stripping the labels from values.yaml left it green while nothing was ever
# changed. And it cannot tell an empty seLinuxOptions from none.
#
# So this gate reads the mutated resources themselves. It checks the defaults of
# add-security-context field by field, and compares every whole pod and template
# for it and the two baseline policies.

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

# compare_all <policy> <fixture dir> <number of fixtures>: apply one policy
# and compare every whole object. A fixture that is not in patched-resources.yaml has
# to come back as it was, so a policy that reaches too far fails here as well.
baseline_policies="${repo_root}/k8s/bases/infrastructure/cluster-policies/best-practices"
compare_all() {
  local policy_name="$1" tests="${repo_root}/tests/$2" want="$3"
  local out="${out_dir}/$1" compared=0 name expected actual
  local values_args=()
  [ ! -f "${tests}/values.yaml" ] || values_args=(--values-file "${tests}/values.yaml")
  mkdir "${out}"
  if ! kyverno apply "${baseline_policies}/${policy_name}.yaml" --resource "${tests}/resources.yaml" \
    ${values_args[@]+"${values_args[@]}"} --output "${out}" --remove-color \
    >"${out_dir}/${policy_name}.log" 2>&1; then
    echo "::error::kyverno apply failed for ${policy_name}"
    sed -n '1,60p' "${out_dir}/${policy_name}.log"
    exit 1
  fi
  while IFS= read -r name; do
    expected="$(name="${name}" yq -o json 'select(.metadata.name == strenv(name)) | sort_keys(..)' "${tests}/patched-resources.yaml")"
    if [ -z "${expected}" ]; then
      expected="$(name="${name}" yq -o json 'select(.metadata.name == strenv(name)) | sort_keys(..)' "${tests}/resources.yaml")"
    fi
    actual="$(yq -o json 'select(document_index == 0) | sort_keys(..)' "${out}/${name}-mutated.yaml")"
    if [ "${actual}" != "${expected}" ]; then
      echo "::error::${policy_name} did not give the expected ${name}"
      diff <(printf '%s\n' "${expected}") <(printf '%s\n' "${actual}") || true
      fail=1
    fi
    compared=$((compared + 1))
  done < <(yq -N '.metadata.name' "${tests}/resources.yaml")
  if [ "${compared}" -ne "${want}" ]; then
    echo "::error::compared ${compared} ${policy_name} fixtures instead of ${want}"
    fail=1
  fi
}

# DEFAULTS (#4997). Whole pods for the defaults themselves: every namespace that is
# left out, the two that keep the user of their image, and values that are already set.
compare_all add-security-context add-security-context 17

# PODS (#3239, #4997). add-baseline-context fills in both fields on new pods in the
# namespaces add-security-context leaves out, behind an opt-in label.
compare_all add-baseline-context add-baseline-context 21

# COROOT TEMPLATES (#3990, #4997). Kubescape scores the STORED controller spec,
# which the pod policy never reaches. add-coroot-baseline-context fills it in for the
# workloads the Coroot operator writes.
compare_all add-coroot-baseline-context add-coroot-baseline-context 12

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

# ROLLOUT INVENTORY. The two policies above are default-off, so what they actually do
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
