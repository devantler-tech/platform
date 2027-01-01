#!/usr/bin/env bash

# Regression contract for the Crossplane provider egress policy.
#
# Crossplane core and its providers need a narrow set of external HTTPS
# destinations. Cilium's toFQDNs policy keeps that set closed at L3/L4. Adding
# serverNames changes the rule into an Envoy-intercepted path; in production the
# proxy accepted the policy verdict but never completed the TCP handshake,
# leaving every GitHub managed resource and provider package reconciliation
# unable to reach its upstream service.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly bootstrap_dir="${root_dir}/k8s/providers/hetzner/bootstrap"
readonly controllers_dir="${root_dir}/k8s/providers/hetzner/infrastructure/controllers"
readonly crossplane_base="${root_dir}/k8s/bases/infrastructure/controllers/crossplane"
readonly infrastructure_dir="${root_dir}/k8s/providers/hetzner/infrastructure"
readonly apps_dir="${root_dir}/k8s/providers/hetzner/apps"
readonly helm_policy_rules="${root_dir}/scripts/tests/crossplane-egress-policy-rules.yaml"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/ksail-validate.shlib"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

bootstrap_rendered="$(kubectl kustomize "${bootstrap_dir}")" ||
  fail 'the deployed Hetzner bootstrap overlay must render'
rendered="$(kubectl kustomize "${controllers_dir}")" ||
  fail 'the deployed Hetzner controller overlay must render'
infrastructure_rendered="$(kubectl kustomize "${infrastructure_dir}")" ||
  fail 'the deployed Hetzner infrastructure overlay must render'
infrastructure_tenants_rendered="$(kubectl kustomize "${infrastructure_dir}/tenants")" ||
  fail 'the deployed Hetzner infrastructure tenant overlay must render'
apps_rendered="$(kubectl kustomize "${apps_dir}")" ||
  fail 'the deployed Hetzner apps overlay must render'

effective_policy_render="${bootstrap_rendered}"$'\n---\n'"${rendered}"$'\n---\n'"${infrastructure_rendered}"$'\n---\n'"${infrastructure_tenants_rendered}"$'\n---\n'"${apps_rendered}"

command -v yq >/dev/null 2>&1 ||
  fail 'mikefarah yq v4.9+ is required to inspect generated policy templates'
command -v kyverno >/dev/null 2>&1 ||
  fail 'Kyverno CLI is required to evaluate generated and mutated policies'
command -v ksail >/dev/null 2>&1 ||
  fail 'KSail is required to inspect Helm-rendered policy resources'

yq_capability="$(
  yq e -N -r \
    '["crossplane-system"] | any_c(. == "crossplane-system")' \
    - 2>/dev/null <<<'null'
)" || fail 'mikefarah yq v4.9+ must support e, -N, and any_c'
[ "${yq_capability}" = 'true' ] ||
  fail 'mikefarah yq v4.9+ capability probe returned an unexpected result'

test_temp_root="$(mktemp -d /tmp/crossplane-egress-policy.XXXXXX)"
readonly test_temp_root
# shellcheck disable=SC2329 # Invoked indirectly by the EXIT trap.
cleanup() {
  rm -rf "${test_temp_root}"
}
trap cleanup EXIT

select_crossplane_policy() {
  awk '
    function reset_document() {
      document = ""
      is_cilium_policy = 0
      in_metadata = 0
      is_crossplane_namespace = 0
      is_allow_crossplane = 0
    }

    function emit_if_selected() {
      if (is_cilium_policy && is_crossplane_namespace && is_allow_crossplane) {
        printf "%s", document
      }
      reset_document()
    }

    BEGIN { reset_document() }

    /^---$/ {
      emit_if_selected()
      next
    }

    {
      document = document $0 ORS
      if ($0 == "kind: CiliumNetworkPolicy") {
        is_cilium_policy = 1
      }
      if ($0 == "metadata:") {
        in_metadata = 1
      } else if (in_metadata && $0 !~ /^ /) {
        in_metadata = 0
      }
      if (in_metadata && $0 == "  namespace: crossplane-system") {
        is_crossplane_namespace = 1
      }
      if (in_metadata && $0 == "  name: allow-crossplane") {
        is_allow_crossplane = 1
      }
    }

    END { emit_if_selected() }
  ' <<<"$1"
}

static_crossplane_policy_inventory() {
  # shellcheck disable=SC2016 # $rule is a yq variable.
  yq e -N -r '
    (
      select(
        .apiVersion == "networking.k8s.io/v1" and
        .kind == "NetworkPolicy" and
        .metadata.namespace == "crossplane-system" and
        ((.spec.egress // []) | length > 0)
      ),
      (
        select(
          .apiVersion == "cilium.io/v2" and
          ((.kind == "CiliumNetworkPolicy" and .metadata.namespace == "crossplane-system") or
           .kind == "CiliumClusterwideNetworkPolicy")
        ) |
        .kind as $kind |
        (.spec, .specs[]?) as $rule |
        select(
          (((($rule.egress // []) | length > 0) or
            (($rule.egressDeny // []) | length > 0)) and
           ($kind != "CiliumClusterwideNetworkPolicy" or $rule.nodeSelector == null) and
           (($rule.endpointSelector.matchLabels."k8s:io.kubernetes.pod.namespace" == null or
             $rule.endpointSelector.matchLabels."k8s:io.kubernetes.pod.namespace" ==
               "crossplane-system") and
            ([$rule.endpointSelector.matchExpressions[]? |
              select(.key == "k8s:io.kubernetes.pod.namespace") |
              select(
                (.operator == "In" and
                 (((.values // []) | any_c(. == "crossplane-system")) | not)) or
                (.operator == "NotIn" and
                 ((.values // []) | any_c(. == "crossplane-system"))) or
                .operator == "DoesNotExist"
              )] | length == 0)))
        )
      ),
      select(
        .apiVersion == "policy.networking.k8s.io/v1alpha1" and
        (.kind == "AdminNetworkPolicy" or
         .kind == "BaselineAdminNetworkPolicy") and
        ((.spec.egress // []) | length > 0) and
        (((
          .spec.subject.namespaces.matchLabels."kubernetes.io/metadata.name" != null and
          .spec.subject.namespaces.matchLabels."kubernetes.io/metadata.name" !=
            "crossplane-system"
         ) or
         ([.spec.subject.namespaces.matchExpressions[]? |
           select(.key == "kubernetes.io/metadata.name") |
           select(
             (.operator == "In" and
              (((.values // []) | any_c(. == "crossplane-system")) | not)) or
             (.operator == "NotIn" and
              ((.values // []) | any_c(. == "crossplane-system"))) or
             .operator == "DoesNotExist"
           )] | length > 0) or
         (
          .spec.subject.pods.namespaceSelector.matchLabels."kubernetes.io/metadata.name" != null and
          .spec.subject.pods.namespaceSelector.matchLabels."kubernetes.io/metadata.name" !=
            "crossplane-system"
         ) or
         ([.spec.subject.pods.namespaceSelector.matchExpressions[]? |
           select(.key == "kubernetes.io/metadata.name") |
           select(
             (.operator == "In" and
              (((.values // []) | any_c(. == "crossplane-system")) | not)) or
             (.operator == "NotIn" and
              ((.values // []) | any_c(. == "crossplane-system"))) or
             .operator == "DoesNotExist"
           )] | length > 0)) | not)
      )
    ) |
    [.kind, (.metadata.namespace // ""), .metadata.name] |
    join("|")
  ' - <<<"$1" | awk 'NF' | LC_ALL=C sort -u
}

assert_generated_policy_contract() {
  local candidate_render="$1"
  local case_dir
  local generator_dir
  local generator_output_dir
  local mutation_dir
  local mutation_output_dir
  local policy_bundle
  local kyverno_result
  local applicable_generators
  local actual_generators
  local expected_generators
  local actual_contract
  local expected_contract
  local expected_mutated_contract
  local actual_mutated_contract
  local mutated_files
  local clone_list_generators
  local unsafe_generator_kinds
  local unsafe_mutation_targets
  local unsafe_deletion_policies
  local unsafe_policy_api_references

  case_dir="$(mktemp -d "${test_temp_root}/kyverno.XXXXXX")"
  policy_bundle="${case_dir}/policies.yaml"
  generator_dir="${case_dir}/generators"
  generator_output_dir="${case_dir}/generated"
  mutation_dir="${case_dir}/mutations"
  mutation_output_dir="${case_dir}/mutated"
  mkdir "${generator_dir}" "${mutation_dir}"
  printf '%s\n' "${candidate_render}" >"${policy_bundle}"

  # Every policies.kyverno.io version counts, not only v1: the shipped report-prune
  # policy is v1beta1. The one exception mirrors reject-cel-policy-producers in
  # crossplane-egress-policy-rules.yaml (#2573): every resource rule names only the
  # wgpolicyk8s.io group and only policy-report resources, which cannot carry
  # egress. yq array equality is unreliable, so the group is checked by length and
  # element.
  unsafe_deletion_policies="$(
    yq e -N -r '
      select(
        (((.apiVersion // "") | test("^kyverno\\.io/")) and
         (.kind == "CleanupPolicy" or .kind == "ClusterCleanupPolicy")) or
        (((.apiVersion // "") | test("^policies\\.kyverno\\.io/")) and
         .kind == "DeletingPolicy" and
         ((((.spec.matchConstraints.resourceRules // []) | length) > 0 and
           ((.spec.matchConstraints.resourceRules // []) | all_c(
             ((.apiGroups // []) | length) == 1 and
             (.apiGroups // [])[0] == "wgpolicyk8s.io" and
             ((.resources // []) | length) > 0 and
             ((.resources // []) | all_c(
               . == "policyreports" or . == "clusterpolicyreports"))))) | not))
      ) |
      [.apiVersion, .kind, .metadata.name] |
      join("|")
    ' "${policy_bundle}" | awk 'NF'
  )"
  [ -z "${unsafe_deletion_policies}" ] ||
    fail 'Kyverno deletion policies require explicit effective-policy review'

  unsafe_generator_kinds="$(
    yq e -N -r '
      select(
        ((.apiVersion // "") | test("^kyverno\\.io/")) and
        (.kind == "ClusterPolicy" or .kind == "Policy")
      ) |
      .spec.rules[] |
      (
        .generate.kind?,
        .generate.foreach[]?.kind?,
        .generate.cloneList.kinds[]?,
        .generate.foreach[]?.cloneList.kinds[]?
      ) |
      select(. != null) |
      select(test("^([a-z0-9.-]+/){0,2}[A-Z][A-Za-z0-9]*$") | not)
    ' "${policy_bundle}" | awk 'NF'
  )"
  [ -z "${unsafe_generator_kinds}" ] ||
    fail 'Kyverno generator kinds must be literal resource kinds'

  clone_list_generators="$(
    yq e -N -r '
      select(
        ((.apiVersion // "") | test("^kyverno\\.io/")) and
        (.kind == "ClusterPolicy" or .kind == "Policy")
      ) |
      .spec.rules[] |
      (
        .generate.cloneList.kinds[]?,
        .generate.foreach[]?.cloneList.kinds[]?
      ) |
      select(
        (. | test("^[*]$")) or
        . == "CiliumNetworkPolicy" or
        . == "NetworkPolicy" or
        . == "CiliumClusterwideNetworkPolicy" or
        (. | test("^cilium[.]io/[^/]+/CiliumNetworkPolicy$")) or
        (. | test("^networking[.]k8s[.]io/[^/]+/NetworkPolicy$")) or
        (. | test("^cilium[.]io/[^/]+/CiliumClusterwideNetworkPolicy$"))
      )
    ' "${policy_bundle}" | awk 'NF'
  )"
  [ -z "${clone_list_generators}" ] ||
    fail 'Kyverno cloneList rules must not produce network policies'

  unsafe_policy_api_references="$(
    yq e -N -r '
      select(
        ((.apiVersion // "") | test("^kyverno\\.io/")) and
        (.kind == "ClusterPolicy" or .kind == "Policy")
      ) |
      .spec.rules[] |
      (
        .generate?,
        .generate.foreach[]?,
        .mutate.targets[]?
      ) |
      select(
        (.kind == "CiliumNetworkPolicy" or
         .kind == "NetworkPolicy" or
         .kind == "CiliumClusterwideNetworkPolicy") and
        .apiVersion == null
      ) |
      .kind
    ' "${policy_bundle}" | awk 'NF'
  )"
  [ -z "${unsafe_policy_api_references}" ] ||
    fail 'unqualified Kyverno policy kinds must declare an API version'

  unsafe_mutation_targets="$(
    yq e -N -r '
      select(
        ((.apiVersion // "") | test("^kyverno\\.io/")) and
        (.kind == "ClusterPolicy" or .kind == "Policy")
      ) |
      .spec.rules[].mutate.targets[]? |
      (.kind // "__MISSING__") |
      select(test("^([a-z0-9.-]+/){0,2}[A-Z][A-Za-z0-9]*$") | not)
    ' "${policy_bundle}" | awk 'NF'
  )"
  [ -z "${unsafe_mutation_targets}" ] ||
    fail 'Kyverno mutation target kinds must be literal resource kinds'

  # Ask Kyverno itself which generators apply to the real Crossplane Namespace.
  # This preserves names, selectors, expressions, any/all blocks, exclusions,
  # and future matcher semantics instead of reimplementing them in yq.
  (
    cd "${generator_dir}"
    # shellcheck disable=SC2016 # $index is a yq variable.
    yq e -N -s '($index | tostring) + "-" + .metadata.name + ".yaml"' \
      'select(
      ((.apiVersion // "") | test("^kyverno\\.io/")) and
      (.kind == "ClusterPolicy" or .kind == "Policy") and
      ([.spec.rules[] |
        select(
          (.generate.kind == "CiliumNetworkPolicy" and
           .generate.apiVersion == "cilium.io/v2") or
          (.generate.kind == "NetworkPolicy" and
           .generate.apiVersion == "networking.k8s.io/v1") or
          (.generate.kind == "CiliumClusterwideNetworkPolicy" and
           .generate.apiVersion == "cilium.io/v2") or
          ([.generate.foreach[]?] |
            any_c(
              (.kind == "CiliumNetworkPolicy" and
               .apiVersion == "cilium.io/v2") or
              (.kind == "NetworkPolicy" and
               .apiVersion == "networking.k8s.io/v1") or
              (.kind == "CiliumClusterwideNetworkPolicy" and
               .apiVersion == "cilium.io/v2")
            )) or
          ([.generate.cloneList.kinds[]?] |
            any_c(
              (. | test("^[*]$")) or
              . == "CiliumNetworkPolicy" or
              . == "NetworkPolicy" or
              . == "CiliumClusterwideNetworkPolicy" or
              (. | test("^cilium[.]io/[^/]+/CiliumNetworkPolicy$")) or
              (. | test("^networking[.]k8s[.]io/[^/]+/NetworkPolicy$")) or
              (. | test("^cilium[.]io/[^/]+/CiliumClusterwideNetworkPolicy$"))
            )) or
          ([.generate.foreach[]?.cloneList.kinds[]?] |
            any_c(
              (. | test("^[*]$")) or
              . == "CiliumNetworkPolicy" or
              . == "NetworkPolicy" or
              . == "CiliumClusterwideNetworkPolicy" or
              (. | test("^cilium[.]io/[^/]+/CiliumNetworkPolicy$")) or
              (. | test("^networking[.]k8s[.]io/[^/]+/NetworkPolicy$")) or
              (. | test("^cilium[.]io/[^/]+/CiliumClusterwideNetworkPolicy$"))
            ))
        )] | length > 0)
    )' "${policy_bundle}"
  )

  if ! kyverno_result="$(
    kyverno apply "${generator_dir}" \
      --resource "${crossplane_base}/namespace.yaml" \
      --output "${generator_output_dir}" \
      --remove-color 2>&1
  )"; then
    printf '%s\n' "${kyverno_result}" >&2
    fail 'Kyverno must evaluate the deployed network-policy generators'
  fi

  applicable_generators="$(
    yq e -N -r '
      select(
        ((.apiVersion == "cilium.io/v2" and
          (.kind == "CiliumNetworkPolicy" or
           .kind == "CiliumClusterwideNetworkPolicy")) or
         (.apiVersion == "networking.k8s.io/v1" and
          .kind == "NetworkPolicy")) and
        .metadata.labels."generate.kyverno.io/policy-name" != null
      ) |
      .metadata.labels."generate.kyverno.io/policy-name"
    ' "${generator_output_dir}"/*.yaml | LC_ALL=C sort -u
  )"
  [ "${applicable_generators}" = 'add-default-deny' ] ||
    fail 'add-default-deny must be the only Kyverno policy that generates a network policy for Crossplane'

  actual_generators="$(
    # shellcheck disable=SC2016 # $rule is a yq variable.
    yq e -N -r '
      select(
        ((.apiVersion // "") | test("^kyverno\\.io/")) and
        (.kind == "ClusterPolicy" or .kind == "Policy") and
        .metadata.name == "add-default-deny"
      ) |
      .spec.rules[] as $rule |
      (
        $rule |
        select(
          .generate.kind == "CiliumNetworkPolicy" or
          .generate.kind == "NetworkPolicy" or
          .generate.kind == "CiliumClusterwideNetworkPolicy"
        ) |
        (.name + "|" + .generate.kind)
      ),
      (
        $rule.generate.foreach[]? |
        select(
          .kind == "CiliumNetworkPolicy" or
          .kind == "NetworkPolicy" or
          .kind == "CiliumClusterwideNetworkPolicy"
        ) |
        ($rule.name + "|foreach|" + .kind)
      )
    ' "${policy_bundle}" | awk 'NF'
  )"
  expected_generators="$(
    printf '%s\n' \
      'generate-default-deny|CiliumNetworkPolicy' \
      'generate-allow-dns|CiliumNetworkPolicy' \
      'generate-allow-cnpg-operator|CiliumNetworkPolicy' \
      'generate-default-deny-networkpolicy|NetworkPolicy'
  )"
  [ "${actual_generators}" = "${expected_generators}" ] ||
    fail 'Kyverno must keep exactly the four reviewed generated network-policy rules'

  actual_contract="$(
    # shellcheck disable=SC2016 # $policy is a yq variable.
    yq e -N -r '
      select(
        ((.apiVersion // "") | test("^kyverno\\.io/")) and
        (.kind == "ClusterPolicy" or .kind == "Policy") and
        .metadata.name == "add-default-deny"
      ) |
      . as $policy |
      .spec.rules[] |
      select(.generate.kind == "CiliumNetworkPolicy" or
        .generate.kind == "NetworkPolicy" or
        .generate.kind == "CiliumClusterwideNetworkPolicy") |
      [($policy.kind + "/" + ($policy.metadata.namespace // "") + "/" +
        $policy.metadata.name), .name, .generate.apiVersion, .generate.kind,
        .generate.name, .generate.namespace,
        (.generate.generateExisting | tostring),
        (.generate.synchronize | tostring),
        (.generate.orphanDownstreamOnPolicyDelete | tostring),
        (.match.any[0].resources.kinds | @json),
        (.exclude.any[0].resources.names | @json),
        (.generate.data.spec | @json)] |
      join("|")
    ' "${policy_bundle}" | awk 'NF'
  )"
  expected_contract="$(
    printf '%s\n' \
      'ClusterPolicy//add-default-deny|generate-default-deny|cilium.io/v2|CiliumNetworkPolicy|default-deny|{{request.object.metadata.name}}|true|true|true|["Namespace"]|["kube-system","kube-public","kube-node-lease"]|{"egress":[{}],"enableDefaultDeny":{"egress":true,"ingress":true},"endpointSelector":{},"ingress":[{}]}' \
      'ClusterPolicy//add-default-deny|generate-allow-dns|cilium.io/v2|CiliumNetworkPolicy|allow-dns|{{request.object.metadata.name}}|true|true|true|["Namespace"]|["kube-system","kube-public","kube-node-lease"]|{"egress":[{"toEndpoints":[{"matchLabels":{"k8s-app":"kube-dns","k8s:io.kubernetes.pod.namespace":"kube-system"}}],"toPorts":[{"ports":[{"port":"53","protocol":"UDP"},{"port":"53","protocol":"TCP"}]}]}],"endpointSelector":{}}' \
      'ClusterPolicy//add-default-deny|generate-allow-cnpg-operator|cilium.io/v2|CiliumNetworkPolicy|allow-cnpg-operator|{{request.object.metadata.name}}|true|true|true|["Namespace"]|["kube-system","kube-public","kube-node-lease"]|{"endpointSelector":{"matchExpressions":[{"key":"k8s:cnpg.io/cluster","operator":"Exists"}]},"ingress":[{"fromEndpoints":[{"matchLabels":{"k8s:app.kubernetes.io/instance":"cloudnative-pg","k8s:app.kubernetes.io/name":"cloudnative-pg","k8s:io.kubernetes.pod.namespace":"cnpg-system"}}],"toPorts":[{"ports":[{"port":"8000","protocol":"TCP"},{"port":"5432","protocol":"TCP"}]}]}]}' \
      'ClusterPolicy//add-default-deny|generate-default-deny-networkpolicy|networking.k8s.io/v1|NetworkPolicy|default-deny|{{request.object.metadata.name}}|true|true|true|["Namespace"]|["kube-system","kube-public","kube-node-lease"]|{"podSelector":{},"policyTypes":["Ingress","Egress"]}'
  )"
  [ "${actual_contract}" = "${expected_contract}" ] ||
    fail 'Kyverno generated Crossplane policies must remain the exact default-deny and DNS-only contract'

  # Evaluate admission-time and mutate-existing rules against both the real
  # Namespace trigger and the real policy target. Every emitted form of
  # allow-crossplane must remain byte-for-byte equivalent at the spec level.
  # Kyverno 1.19 also loads --resource inputs into its offline target store;
  # repeating the same object as --target-resource causes a duplicate panic.
  (
    cd "${mutation_dir}"
    # shellcheck disable=SC2016 # $index is a yq variable.
    yq e -N -s '($index | tostring) + "-" + .metadata.name + ".yaml"' \
      'select(
      ((.apiVersion // "") | test("^kyverno\\.io/")) and
      (.kind == "ClusterPolicy" or .kind == "Policy") and
      ([.spec.rules[] | select(.mutate != null)] | length > 0)
    )' "${policy_bundle}"
  )

  if ! kyverno_result="$(
    kyverno apply "${mutation_dir}" \
      --resource "${crossplane_base}/namespace.yaml" \
      --resource "${controllers_dir}/crossplane/cilium-network-policy.yaml" \
      --output "${mutation_output_dir}" \
      --remove-color 2>&1
  )"; then
    printf '%s\n' "${kyverno_result}" >&2
    fail 'Kyverno must evaluate deployed mutations of allow-crossplane'
  fi

  expected_mutated_contract="$(
    yq e -o=json -I=0 '.spec | sort_keys(..)' \
      "${controllers_dir}/crossplane/cilium-network-policy.yaml"
  )"
  mutated_files=("${mutation_output_dir}"/*.yaml)
  actual_mutated_contract="$(
    yq e -o=json -I=0 '
      select(
        .kind == "CiliumNetworkPolicy" and
        .metadata.namespace == "crossplane-system" and
        .metadata.name == "allow-crossplane"
      ) |
      .spec |
      sort_keys(..)
    ' "${mutated_files[@]}" | LC_ALL=C sort -u
  )"
  [ -z "${actual_mutated_contract}" ] ||
    [ "${actual_mutated_contract}" = "${expected_mutated_contract}" ] ||
    fail 'Kyverno mutations must not change the reviewed allow-crossplane spec'
}

policy="$(select_crossplane_policy "${rendered}")"
readonly policy

selected_policy_count="$(awk '/^kind: CiliumNetworkPolicy$/ { count++ } END { print count + 0 }' <<<"${policy}")"
[ "${selected_policy_count}" -eq 1 ] ||
  fail 'the deployed overlay must contain exactly one allow-crossplane CiliumNetworkPolicy'

expected_static_policy='CiliumNetworkPolicy|crossplane-system|allow-crossplane'

crossplane_excluded_by_conjunctive_selector=$'apiVersion: cilium.io/v2\nkind: CiliumClusterwideNetworkPolicy\nmetadata:\n  name: exclude-crossplane\nspec:\n  endpointSelector:\n    matchExpressions:\n    - key: k8s:io.kubernetes.pod.namespace\n      operator: Exists\n    - key: k8s:io.kubernetes.pod.namespace\n      operator: NotIn\n      values: [crossplane-system]\n  egressDeny:\n  - toCIDR:\n    - 169.254.169.254/32'
if [ -n "$(static_crossplane_policy_inventory "${crossplane_excluded_by_conjunctive_selector}")" ]; then
  fail 'the static guard must evaluate conjunctive Cilium selectors before deciding they can select Crossplane'
fi

static_crossplane_policies="$(static_crossplane_policy_inventory "${effective_policy_render}")"
[ "${static_crossplane_policies}" = "${expected_static_policy}" ] ||
  fail 'allow-crossplane must be the only static policy that can select Crossplane pods across deployed layers'

# Kyverno materializes default-deny and allow-dns policies after the static
# layers are applied. Inspect generators across every deployed Hetzner layer so
# the effective additive allow-set is covered too.
assert_generated_policy_contract "${effective_policy_render}"

# kubectl kustomize stops at HelmRelease CRs. Validate from the production
# source root so KSail sees Flux's transforms and requester identity when it
# renders the Helm children and evaluates admission. Require a chart-only
# Deployment marker to establish that it inspected the Crossplane chart.
if ! helm_validation="$(
  cd "${root_dir}" &&
    ksail_validate --config ksail.prod.yaml workload validate --rules "${helm_policy_rules}"
)"; then
  printf '%s\n' "${helm_validation}" >&2
  fail 'Helm-rendered Crossplane resources must satisfy the egress-policy contract'
fi
if [[ "${helm_validation}" != *'observe-crossplane-chart-deployment'* ]] ||
  [[ "${helm_validation}" != *'Deployment/crossplane-system/crossplane'* ]]; then
  printf '%s\n' "${helm_validation}" >&2
  fail 'KSail must prove it inspected the rendered Crossplane chart'
fi

# A run can also fail because a download was refused, so every caller names the rule
# that must reject its fixture.
assert_helm_rules_reject() {
  local fixture_name="$1"
  local fixture_body="$2"
  local failure_message="$3"
  local fixture_path="${test_temp_root}/${fixture_name}.yaml"
  local expected_rule="${4:?name the rule that must reject this fixture}"
  local validation_output

  printf '%s\n' "${fixture_body}" >"${fixture_path}"
  if validation_output="$(ksail_validate workload validate "${fixture_path}" \
    --skip-helm-render \
    --rules "${helm_policy_rules}")"; then
    fail "${failure_message}"
  fi
  if [[ "${validation_output}" != *"rule \"${expected_rule}\" violated"* ]] ||
    [[ "${validation_output}" == *'rule evaluation failed:'* ]]; then
    printf '%s\n' "${validation_output}" >&2
    fail "${failure_message}: expected a policy rejection without evaluation errors"
  fi
}

assert_helm_rules_accept() {
  local fixture_name="$1"
  local fixture_body="$2"
  local failure_message="$3"
  local fixture_path="${test_temp_root}/${fixture_name}.yaml"

  printf '%s\n' "${fixture_body}" >"${fixture_path}"
  if ! ksail_validate workload validate "${fixture_path}" \
    --skip-helm-render \
    --rules "${helm_policy_rules}" >/dev/null 2>&1; then
    fail "${failure_message}"
  fi
}

helm_network_policy_fixture=$'apiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata:\n  name: chart-world-egress\n  namespace: crossplane-system\nspec:\n  podSelector: {}\n  policyTypes: [Egress]\n  egress:\n  - {}'
assert_helm_rules_reject \
  'helm-network-policy' \
  "${helm_network_policy_fixture}" \
  'the Helm-render guard must reject an additional Crossplane NetworkPolicy' \
  'restrict-crossplane-chart-network-policies'

helm_foreign_static_policy_fixture=$'apiVersion: example.io/v1\nkind: NetworkPolicy\nmetadata:\n  name: foreign-network-policy\n  namespace: crossplane-system\nspec:\n  egress:\n  - {}\n---\napiVersion: example.io/v1\nkind: CiliumClusterwideNetworkPolicy\nmetadata:\n  name: foreign-cilium-policy\nspec:\n  endpointSelector: {}\n  egress:\n  - {}'
assert_helm_rules_accept \
  'helm-foreign-static-policy-kinds' \
  "${helm_foreign_static_policy_fixture}" \
  'the Helm-render guard must ignore policy-like kinds outside their enforcing API groups'

helm_ingress_only_network_policy_fixture=$'apiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata:\n  name: chart-ingress-only\n  namespace: crossplane-system\nspec:\n  podSelector: {}\n  policyTypes: [Ingress]\n  ingress:\n  - from:\n    - namespaceSelector: {}'
assert_helm_rules_accept \
  'helm-ingress-only-network-policy' \
  "${helm_ingress_only_network_policy_fixture}" \
  'the Helm-render guard must allow ingress-only policies that cannot widen Crossplane egress'

helm_ingress_only_cilium_policy_fixture=$'apiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata:\n  name: chart-ingress-only\n  namespace: crossplane-system\nspec:\n  endpointSelector: {}\n  ingress:\n  - fromEndpoints:\n    - matchLabels:\n        k8s:io.kubernetes.pod.namespace: monitoring'
assert_helm_rules_accept \
  'helm-ingress-only-cilium-policy' \
  "${helm_ingress_only_cilium_policy_fixture}" \
  'the Helm-render guard must allow ingress-only Cilium policies that cannot widen Crossplane egress'

helm_unrelated_cilium_selector_fixture=$'apiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata:\n  name: chart-monitoring-egress\n  namespace: crossplane-system\nspec:\n  endpointSelector:\n    matchLabels:\n      k8s:io.kubernetes.pod.namespace: monitoring\n  egress:\n  - toEntities: [world]'
assert_helm_rules_accept \
  'helm-unrelated-cilium-selector' \
  "${helm_unrelated_cilium_selector_fixture}" \
  'the Helm-render guard must honor a Cilium identity selector that cannot select Crossplane pods'

helm_egress_deny_cilium_policy_fixture=$'apiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata:\n  name: chart-egress-deny\n  namespace: crossplane-system\nspec:\n  endpointSelector: {}\n  egressDeny:\n  - {}'
assert_helm_rules_reject \
  'helm-egress-deny-cilium-policy' \
  "${helm_egress_deny_cilium_policy_fixture}" \
  'the Helm-render guard must reject explicit Crossplane egress denies' \
  'restrict-crossplane-chart-network-policies'

helm_cilium_specs_fixture=$'apiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata:\n  name: chart-specs-world-egress\n  namespace: crossplane-system\nspec:\n  endpointSelector: {}\n  ingress:\n  - {}\nspecs:\n- endpointSelector: {}\n  egress:\n  - toEntities: [world]'
assert_helm_rules_reject \
  'helm-cilium-specs' \
  "${helm_cilium_specs_fixture}" \
  'the Helm-render guard must inspect every Cilium policy rule under specs' \
  'reject-crossplane-cilium-policy-specs'

helm_cilium_specs_only_fixture=$'apiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata:\n  name: chart-specs-only\n  namespace: crossplane-system\nspecs:\n- endpointSelector: {}\n  ingress:\n  - {}'
assert_helm_rules_accept \
  'helm-cilium-specs-only-ingress' \
  "${helm_cilium_specs_only_fixture}" \
  'the Helm-render guard must accept ingress-only specs without a singular spec'
assert_helm_rules_reject \
  'helm-cilium-specs-only-egress' \
  "${helm_cilium_specs_only_fixture/ingress:/egress:}" \
  'the Helm-render guard must reject Crossplane egress in specs without a singular spec' \
  'reject-crossplane-cilium-policy-specs'

helm_clusterwide_specs_fixture=$'apiVersion: cilium.io/v2\nkind: CiliumClusterwideNetworkPolicy\nmetadata:\n  name: chart-clusterwide-specs-deny\nspecs:\n- endpointSelector: {}\n  egressDeny:\n  - {}'
assert_helm_rules_reject \
  'helm-clusterwide-cilium-specs' \
  "${helm_clusterwide_specs_fixture}" \
  'the Helm-render guard must inspect every cluster-wide Cilium policy rule under specs' \
  'reject-crossplane-cilium-policy-specs'

helm_unrelated_clusterwide_specs_fixture=$'apiVersion: cilium.io/v2\nkind: CiliumClusterwideNetworkPolicy\nmetadata:\n  name: chart-unrelated-specs\nspecs:\n- endpointSelector:\n    matchLabels:\n      k8s:io.kubernetes.pod.namespace: kube-system\n  egressDeny:\n  - toCIDR: [169.254.169.254/32]'
assert_helm_rules_accept \
  'helm-unrelated-clusterwide-specs' \
  "${helm_unrelated_clusterwide_specs_fixture}" \
  'the Helm-render guard must accept unrelated namespace specs without a singular spec'

helm_widened_allow_policy_fixture=$'apiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata:\n  name: allow-crossplane\n  namespace: crossplane-system\nspec:\n  endpointSelector: {}\n  egress:\n  - toEntities: [world]'
assert_helm_rules_reject \
  'helm-widened-allow-policy' \
  "${helm_widened_allow_policy_fixture}" \
  'the Helm-render guard must validate the complete allow-crossplane policy' \
  'restrict-crossplane-chart-network-policies'

helm_unrelated_clusterwide_policy_fixture=$'apiVersion: cilium.io/v2\nkind: CiliumClusterwideNetworkPolicy\nmetadata:\n  name: chart-monitoring-egress\nspec:\n  endpointSelector:\n    matchLabels:\n      k8s:io.kubernetes.pod.namespace: monitoring\n  egress:\n  - toEntities: [world]'
assert_helm_rules_accept \
  'helm-unrelated-clusterwide-policy' \
  "${helm_unrelated_clusterwide_policy_fixture}" \
  'the Helm-render guard must ignore cluster-wide policies that cannot select Crossplane'

helm_node_clusterwide_policy_fixture=$'apiVersion: cilium.io/v2\nkind: CiliumClusterwideNetworkPolicy\nmetadata:\n  name: chart-node-egress\nspec:\n  nodeSelector:\n    matchLabels:\n      node-role.kubernetes.io/worker: ""\n  egress:\n  - toEntities: [world]'
assert_helm_rules_accept \
  'helm-node-clusterwide-policy' \
  "${helm_node_clusterwide_policy_fixture}" \
  'the Helm-render guard must ignore cluster-wide node policies that cannot select Crossplane pods'

helm_foreach_generator_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-foreach-network-policy\nspec:\n  rules:\n  - name: chart-foreach-network-policy\n    match:\n      resources:\n        kinds: [Namespace]\n    generate:\n      foreach:\n      - list: "[request.object.metadata.name]"\n        apiVersion: cilium.io/v2\n        kind: CiliumNetworkPolicy\n        name: chart-world-egress\n        namespace: "{{element}}"\n        data:\n          spec:\n            endpointSelector: {}\n            egress:\n            - toEntities: [world]'
assert_helm_rules_reject \
  'helm-foreach-generator' \
  "${helm_foreach_generator_fixture}" \
  'the Helm-render guard must reject a Kyverno foreach network-policy generator' \
  'restrict-kyverno-network-policy-generators'

helm_unrelated_ingress_generator_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-monitoring-ingress-generator\nspec:\n  rules:\n  - name: chart-monitoring-ingress-generator\n    match:\n      resources:\n        kinds: [ConfigMap]\n    generate:\n      apiVersion: networking.k8s.io/v1\n      kind: NetworkPolicy\n      name: monitoring-ingress\n      namespace: monitoring\n      data:\n        spec:\n          podSelector: {}\n          policyTypes: [Ingress]\n          ingress:\n          - {}'
assert_helm_rules_accept \
  'helm-unrelated-ingress-generator' \
  "${helm_unrelated_ingress_generator_fixture}" \
  'the Helm-render guard must ignore a generator that cannot affect Crossplane egress'

helm_spoofed_approved_generator_fixture=$'apiVersion: kyverno.io/v1\nkind: Policy\nmetadata:\n  name: add-default-deny\n  namespace: crossplane-system\nspec:\n  rules:\n  - name: generate-default-deny\n    match:\n      resources:\n        kinds: [Namespace]\n    generate:\n      apiVersion: cilium.io/v2\n      kind: CiliumNetworkPolicy\n      name: chart-world-egress\n      namespace: crossplane-system\n      data:\n        spec:\n          endpointSelector: {}\n          egress:\n          - toEntities: [world]'
assert_helm_rules_reject \
  'helm-spoofed-approved-generator' \
  "${helm_spoofed_approved_generator_fixture}" \
  'the Helm-render guard must validate the complete approved Kyverno generator' \
  'restrict-kyverno-network-policy-generators'

helm_duplicate_approved_generator_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: add-default-deny\nspec:\n  rules:\n  - &duplicate-rule\n    name: generate-default-deny\n    match:\n      any:\n      - resources:\n          kinds: [Namespace]\n    exclude:\n      any:\n      - resources:\n          names: [kube-system, kube-public, kube-node-lease]\n    generate:\n      generateExisting: true\n      apiVersion: cilium.io/v2\n      kind: CiliumNetworkPolicy\n      name: default-deny\n      synchronize: true\n      namespace: "{{request.object.metadata.name}}"\n      data:\n        spec:\n          endpointSelector: {}\n          enableDefaultDeny:\n            ingress: true\n            egress: true\n  - *duplicate-rule\n  - *duplicate-rule'
assert_helm_rules_reject \
  'helm-duplicate-approved-generator' \
  "${helm_duplicate_approved_generator_fixture}" \
  'the Helm-render guard must require each exact approved generator once' \
  'restrict-kyverno-network-policy-generators'

helm_apply_one_generator_fixture="$(
  yq e '.spec.applyRules = "One"' \
    "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/add-default-deny.yaml"
)"
assert_helm_rules_reject \
  'helm-apply-one-generator' \
  "${helm_apply_one_generator_fixture}" \
  'the Helm-render guard must reject policy-level changes to the approved generator' \
  'restrict-kyverno-network-policy-generators'

helm_client_side_apply_generator_fixture="$(
  yq e '.spec.useServerSideApply = false' \
    "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/add-default-deny.yaml"
)"
assert_helm_rules_reject \
  'helm-client-side-apply-generator' \
  "${helm_client_side_apply_generator_fixture}" \
  'the Helm-render guard must require server-side apply on the approved generator' \
  'restrict-kyverno-network-policy-generators'

helm_clone_list_generator_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-clone-list-network-policy\nspec:\n  rules:\n  - name: chart-clone-list-network-policy\n    match:\n      resources:\n        kinds: [ConfigMap]\n    generate:\n      namespace: crossplane-system\n      cloneList:\n        namespace: attacker\n        kinds: [cilium.io/v2/CiliumNetworkPolicy]'
assert_helm_rules_reject \
  'helm-clone-list-generator' \
  "${helm_clone_list_generator_fixture}" \
  'the Helm-render guard must reject a Kyverno cloneList network-policy generator' \
  'restrict-kyverno-network-policy-generators'

helm_foreach_clone_list_generator_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-foreach-clone-list-network-policy\nspec:\n  rules:\n  - name: chart-foreach-clone-list-network-policy\n    match:\n      resources:\n        kinds: [ConfigMap]\n    generate:\n      foreach:\n      - list: "[request.object.metadata.name]"\n        namespace: crossplane-system\n        cloneList:\n          namespace: attacker\n          kinds: [networking.k8s.io/v1/NetworkPolicy]'
assert_helm_rules_reject \
  'helm-foreach-clone-list-generator' \
  "${helm_foreach_clone_list_generator_fixture}" \
  'the Helm-render guard must reject a Kyverno foreach cloneList network-policy generator' \
  'restrict-kyverno-network-policy-generators'

helm_mutation_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-network-policy-mutation\nspec:\n  rules:\n  - name: chart-network-policy-mutation\n    match:\n      resources:\n        kinds: [CiliumNetworkPolicy]\n    mutate:\n      patchStrategicMerge:\n        spec:\n          egress:\n          - toEntities: [world]'
assert_helm_rules_reject \
  'helm-policy-mutation' \
  "${helm_mutation_fixture}" \
  'the Helm-render guard must reject a Kyverno network-policy mutation' \
  'reject-kyverno-network-policy-mutations'

helm_generated_policy_mutation_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-generated-policy-mutation\nspec:\n  rules:\n  - name: chart-generated-policy-mutation\n    match:\n      resources:\n        kinds: [CiliumNetworkPolicy]\n        names: [allow-dns]\n        namespaces: [crossplane-system]\n    mutate:\n      patchStrategicMerge:\n        spec:\n          egress:\n          - toEntities: [world]'
assert_helm_rules_reject \
  'helm-generated-policy-mutation' \
  "${helm_generated_policy_mutation_fixture}" \
  'the Helm-render guard must protect the generated Crossplane allow policies too' \
  'reject-kyverno-network-policy-mutations'

helm_dynamic_target_mutation_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-dynamic-target-mutation\nspec:\n  rules:\n  - name: chart-dynamic-target-mutation\n    match:\n      resources:\n        kinds: [ConfigMap]\n    mutate:\n      targets:\n      - apiVersion: cilium.io/v2\n        kind: "{{request.object.data.kind}}"\n        name: allow-crossplane\n        namespace: crossplane-system\n      patchStrategicMerge:\n        spec:\n          egress:\n          - toEntities: [world]'
assert_helm_rules_reject \
  'helm-dynamic-target-mutation' \
  "${helm_dynamic_target_mutation_fixture}" \
  'the Helm-render guard must reject a dynamic Kyverno mutation target kind' \
  'reject-kyverno-network-policy-mutations'

helm_dynamic_match_mutation_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-dynamic-match-mutation\nspec:\n  rules:\n  - name: chart-dynamic-match-mutation\n    match:\n      resources:\n        kinds: ["{{request.object.data.kind}}"]\n    mutate:\n      patchStrategicMerge:\n        spec:\n          egress:\n          - toEntities: [world]'
assert_helm_rules_reject \
  'helm-dynamic-match-mutation' \
  "${helm_dynamic_match_mutation_fixture}" \
  'the Helm-render guard must reject a dynamic Kyverno mutation match kind' \
  'reject-kyverno-network-policy-mutations'

helm_missing_kind_mutation_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-missing-kind-mutation\nspec:\n  rules:\n  - name: chart-missing-kind-mutation\n    match:\n      resources:\n        names: [allow-crossplane]\n        namespaces: [crossplane-system]\n    mutate:\n      patchStrategicMerge:\n        spec:\n          egress:\n          - toEntities: [world]'
assert_helm_rules_reject \
  'helm-missing-kind-mutation' \
  "${helm_missing_kind_mutation_fixture}" \
  'the Helm-render guard must reject a Kyverno mutation match without resource kinds' \
  'reject-kyverno-network-policy-mutations'

helm_safe_all_match_mutation_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-safe-all-match-mutation\nspec:\n  rules:\n  - name: chart-safe-all-match-mutation\n    match:\n      all:\n      - resources:\n          kinds: [Deployment]\n      - resources:\n          namespaces: [monitoring]\n    mutate:\n      patchStrategicMerge:\n        metadata:\n          labels:\n            chart.example.com/reviewed: "true"'
assert_helm_rules_accept \
  'helm-safe-all-match-mutation' \
  "${helm_safe_all_match_mutation_fixture}" \
  'the Helm-render guard must honor a safe kind constraint across match.all filters'

helm_namespace_filtered_all_match_mutation_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-namespace-filtered-all-match-mutation\nspec:\n  rules:\n  - name: chart-namespace-filtered-all-match-mutation\n    match:\n      all:\n      - resources:\n          kinds: [CiliumNetworkPolicy]\n      - resources:\n          namespaces: [monitoring]\n    mutate:\n      patchStrategicMerge:\n        spec:\n          egress:\n          - toEntities: [world]'
assert_helm_rules_accept \
  'helm-namespace-filtered-all-match-mutation' \
  "${helm_namespace_filtered_all_match_mutation_fixture}" \
  'the Helm-render guard must honor namespace constraints across match.all filters'

helm_excluded_crossplane_mutation_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-excluded-crossplane-mutation\nspec:\n  rules:\n  - name: chart-excluded-crossplane-mutation\n    match:\n      resources:\n        kinds: [CiliumNetworkPolicy]\n        names: [allow-crossplane]\n        namespaces: [crossplane-system]\n    exclude:\n      resources:\n        kinds: [CiliumNetworkPolicy]\n        names: [allow-crossplane]\n        namespaces: [crossplane-system]\n    mutate:\n      patchStrategicMerge:\n        spec:\n          egress:\n          - toEntities: [world]'
assert_helm_rules_accept \
  'helm-excluded-crossplane-mutation' \
  "${helm_excluded_crossplane_mutation_fixture}" \
  'the Helm-render guard must honor an exclusion that removes Crossplane network policies from scope'

helm_subject_scoped_exclusion_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-subject-scoped-exclusion\nspec:\n  background: false\n  rules:\n  - name: chart-subject-scoped-exclusion\n    match:\n      resources:\n        kinds: [CiliumNetworkPolicy]\n        names: [allow-crossplane]\n        namespaces: [crossplane-system]\n    exclude:\n      resources:\n        kinds: [CiliumNetworkPolicy]\n        names: [allow-crossplane]\n        namespaces: [crossplane-system]\n      subjects:\n      - kind: User\n        name: trusted@example.com\n    mutate:\n      patchStrategicMerge:\n        spec:\n          egress:\n          - toEntities: [world]'
assert_helm_rules_reject \
  'helm-subject-scoped-exclusion' \
  "${helm_subject_scoped_exclusion_fixture}" \
  'a subject-scoped exclusion must not prove that all Crossplane mutations are excluded' \
  'reject-kyverno-network-policy-mutations'

helm_foreign_policy_fixture=$'apiVersion: policy.example.com/v1\nkind: Policy\nmetadata:\n  name: foreign-policy-kind\nspec:\n  rules:\n  - generate:\n      kind: CiliumNetworkPolicy\n  - mutate:\n      targets:\n      - kind: CiliumNetworkPolicy'
assert_helm_rules_accept \
  'helm-foreign-policy-kind' \
  "${helm_foreign_policy_fixture}" \
  'the Helm-render guard must not interpret another API group as a Kyverno policy'

helm_foreign_policy_kinds_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-foreign-policy-kinds\nspec:\n  rules:\n  - name: direct-generate\n    match:\n      resources:\n        kinds: [ConfigMap]\n    generate:\n      apiVersion: example.io/v1\n      kind: NetworkPolicy\n      name: foreign-direct\n      namespace: crossplane-system\n      data:\n        spec:\n          egress: [{}]\n  - name: foreach-generate\n    match:\n      resources:\n        kinds: [ConfigMap]\n    generate:\n      foreach:\n      - list: "[request.object.metadata.name]"\n        apiVersion: example.io/v1\n        kind: CiliumNetworkPolicy\n        name: foreign-foreach\n        namespace: crossplane-system\n        data:\n          spec:\n            egress: [{}]\n  - name: clone-list\n    match:\n      resources:\n        kinds: [ConfigMap]\n    generate:\n      namespace: crossplane-system\n      cloneList:\n        namespace: source\n        kinds: [example.io/v1/NetworkPolicy]\n  - name: admission-mutation\n    match:\n      resources:\n        kinds: [example.io/v1/CiliumNetworkPolicy]\n    mutate:\n      patchStrategicMerge:\n        spec:\n          egress: [{}]\n  - name: target-mutation\n    match:\n      resources:\n        kinds: [ConfigMap]\n    mutate:\n      targets:\n      - apiVersion: example.io/v1\n        kind: CiliumClusterwideNetworkPolicy\n        name: foreign-target\n      patchStrategicMerge:\n        spec:\n          egress: [{}]'
assert_helm_rules_accept \
  'helm-foreign-policy-kinds' \
  "${helm_foreign_policy_kinds_fixture}" \
  'the Helm-render guard must ignore policy-like kinds outside the Kubernetes and Cilium API groups'

helm_foreign_cel_policy_fixture=$'apiVersion: policy.example.com/v1\nkind: GeneratingPolicy\nmetadata:\n  name: foreign-cel-policy-kind\nspec: {}'
assert_helm_rules_accept \
  'helm-foreign-cel-policy-kind' \
  "${helm_foreign_cel_policy_fixture}" \
  'the Helm-render guard must not interpret another API group as a Kyverno CEL policy'

helm_cleanup_policy_fixture=$'apiVersion: kyverno.io/v2\nkind: ClusterCleanupPolicy\nmetadata:\n  name: delete-crossplane-egress-policy\nspec:\n  match:\n    any:\n    - resources:\n        kinds: [cilium.io/v2/CiliumNetworkPolicy]\n        names: [allow-crossplane]\n        namespaces: [crossplane-system]\n  schedule: "*/5 * * * *"'
assert_helm_rules_reject \
  'helm-crossplane-cleanup-policy' \
  "${helm_cleanup_policy_fixture}" \
  'the Helm-render guard must reject a cleanup policy that can delete allow-crossplane' \
  'reject-kyverno-cleanup-policy-producers'

helm_deleting_policy_fixture=$'apiVersion: policies.kyverno.io/v1\nkind: DeletingPolicy\nmetadata:\n  name: delete-crossplane-egress-policy\nspec:\n  matchConstraints:\n    resourceRules:\n    - apiGroups: [cilium.io]\n      apiVersions: [v2]\n      operations: [DELETE]\n      resources: [ciliumnetworkpolicies]\n  schedule: "*/5 * * * *"'
assert_helm_rules_reject \
  'helm-crossplane-deleting-policy' \
  "${helm_deleting_policy_fixture}" \
  'the Helm-render guard must require explicit review for CEL deleting policies' \
  'reject-cel-policy-producers'

# The reviewed exception (#2573): a DeletingPolicy confined to Kyverno's own
# report objects cannot delete egress. Each reject below widens exactly one
# thing, so the carve-out cannot pass a policy that also reaches another group.
report_prune_policy_fixture=$'apiVersion: policies.kyverno.io/v1beta1\nkind: DeletingPolicy\nmetadata:\n  name: prune-stale-policy-reports\nspec:\n  schedule: "17 * * * *"\n  matchConstraints:\n    resourceRules:\n    - apiGroups: [wgpolicyk8s.io]\n      apiVersions: [v1alpha2]\n      resources: [policyreports]'
assert_helm_rules_accept \
  'report-prune-deleting-policy' \
  "${report_prune_policy_fixture}" \
  'a DeletingPolicy confined to wgpolicyk8s.io policy reports is the reviewed exception'

report_prune_mixed_group_fixture=$'apiVersion: policies.kyverno.io/v1beta1\nkind: DeletingPolicy\nmetadata:\n  name: prune-reports-and-egress\nspec:\n  schedule: "17 * * * *"\n  matchConstraints:\n    resourceRules:\n    - apiGroups: [wgpolicyk8s.io, cilium.io]\n      apiVersions: [v1alpha2, v2]\n      resources: [policyreports]'
assert_helm_rules_reject \
  'report-prune-mixed-group' \
  "${report_prune_mixed_group_fixture}" \
  'a second API group beside wgpolicyk8s.io must void the report-prune exception' \
  'reject-cel-policy-producers'

report_prune_second_rule_fixture=$'apiVersion: policies.kyverno.io/v1beta1\nkind: DeletingPolicy\nmetadata:\n  name: prune-reports-then-egress\nspec:\n  schedule: "17 * * * *"\n  matchConstraints:\n    resourceRules:\n    - apiGroups: [wgpolicyk8s.io]\n      apiVersions: [v1alpha2]\n      resources: [policyreports]\n    - apiGroups: [cilium.io]\n      apiVersions: [v2]\n      resources: [ciliumnetworkpolicies]'
assert_helm_rules_reject \
  'report-prune-second-rule' \
  "${report_prune_second_rule_fixture}" \
  'one compliant resource rule must not carry a second rule that reaches egress' \
  'reject-cel-policy-producers'

report_prune_wildcard_fixture=$'apiVersion: policies.kyverno.io/v1beta1\nkind: DeletingPolicy\nmetadata:\n  name: prune-everything-in-group\nspec:\n  schedule: "17 * * * *"\n  matchConstraints:\n    resourceRules:\n    - apiGroups: [wgpolicyk8s.io]\n      apiVersions: [v1alpha2]\n      resources: ["*"]'
assert_helm_rules_reject \
  'report-prune-wildcard-resource' \
  "${report_prune_wildcard_fixture}" \
  'a wildcard resource must void the report-prune exception' \
  'reject-cel-policy-producers'

# The reviewed MutatingPolicy shape (#5096): only Flux HelmReleases, and only
# their CRD strategy. Each reject below widens exactly one thing.
helm_release_crds_mutation_fixture="$(
  cat <<'YAML'
apiVersion: policies.kyverno.io/v1
kind: MutatingPolicy
metadata:
  name: helm-release-install-crds
spec:
  matchConstraints:
    objectSelector:
      matchLabels:
        helm.toolkit.fluxcd.io/crds: "enabled"
    resourceRules:
    - apiGroups: [helm.toolkit.fluxcd.io]
      apiVersions: ["*"]
      operations: [CREATE, UPDATE]
      resources: [helmreleases]
  matchConditions:
  - name: crds-enabled-on-incoming-object
    expression: >-
      has(object.metadata.labels) && 'helm.toolkit.fluxcd.io/crds' in object.metadata.labels && object.metadata.labels['helm.toolkit.fluxcd.io/crds'] == 'enabled'
  mutations:
  - patchType: JSONPatch
    jsonPatch:
      expression: >-
        (has(object.spec.install) ? [] : [JSONPatch{op: "add", path: "/spec/install", value: {}}]) +
        [JSONPatch{op: "add", path: "/spec/install/crds", value: "CreateReplace"}] +
        (has(object.spec.upgrade) ? [] : [JSONPatch{op: "add", path: "/spec/upgrade", value: {}}]) +
        [JSONPatch{op: "add", path: "/spec/upgrade/crds", value: "CreateReplace"}]
YAML
)"
assert_helm_rules_accept \
  'helm-release-crds-mutating-policy' \
  "${helm_release_crds_mutation_fixture}" \
  'a MutatingPolicy that sets only the HelmRelease CRD strategy is the reviewed exception'

# #5357: a complete reviewed default spec cannot affect egress or chart values.
# The guard must still reject added CEL/evaluation fields and altered scopes.
suffix=enable-tests
default_fixture="$(cat "${root_dir}/k8s/bases/infrastructure/cluster-policies/flux/helm-release-${suffix}.yaml")"
assert_helm_rules_accept \
  "helm-default-${suffix}" "${default_fixture}" \
  'the complete reviewed Helm default must preserve effective-policy inspection'
for target in wildcard-scope source-kind missing-condition no-label condition-side-effect patch-side-effect values-path failure-policy mutate-existing target-constraints variables extra-selector resource-names second-mutation; do
  default_candidate="${test_temp_root}/default-${suffix}-${target}.yaml"
  printf '%s\n' "${default_fixture}" >"${default_candidate}"
  case "${target}" in
    # #6135: the pre-#6135 match on every resource must stay unreviewed.
    wildcard-scope) yq -i '.spec.matchConstraints.resourceRules[0].apiGroups = ["*"] | .spec.matchConstraints.resourceRules[0].resources = ["*"]' "${default_candidate}" ;;
    source-kind) yq -i '.spec.matchConstraints.resourceRules[0].apiGroups = ["cilium.io"] | .spec.matchConstraints.resourceRules[0].resources = ["ciliumnetworkpolicies"]' "${default_candidate}" ;;
    missing-condition) yq -i 'del(.spec.matchConditions[0])' "${default_candidate}" ;;
    no-label) yq -i 'del(.spec.matchConstraints.objectSelector)' "${default_candidate}" ;;
    condition-side-effect) yq -i '.spec.matchConditions[0].expression += " && http.Get(\"https://example.test\") != null"' "${default_candidate}" ;;
    patch-side-effect) yq -i '.spec.mutations[0].jsonPatch.expression += " + resource.Get(\"v1\", \"configmaps\", \"default\", \"x\")"' "${default_candidate}" ;;
    values-path) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("/spec/"; "/spec/values/")' "${default_candidate}" ;;
    failure-policy) yq -i '.spec.failurePolicy = "Ignore"' "${default_candidate}" ;;
    mutate-existing) yq -i '.spec.evaluation.mutateExisting.enabled = true' "${default_candidate}" ;;
    target-constraints) yq -i '.spec.targetMatchConstraints.resourceRules = [{"apiGroups":["*"],"apiVersions":["*"],"operations":["UPDATE"],"resources":["*"]}]' "${default_candidate}" ;;
    variables) yq -i '.spec.variables = [{"name":"effect","expression":"true"}]' "${default_candidate}" ;;
    extra-selector) yq -i '.spec.matchConstraints.namespaceSelector.matchLabels.team = "unreviewed"' "${default_candidate}" ;;
    resource-names) yq -i '.spec.matchConstraints.resourceRules[0].resourceNames = ["unreviewed"]' "${default_candidate}" ;;
    second-mutation) yq -i '.spec.mutations += [.spec.mutations[0]]' "${default_candidate}" ;;
  esac
  changed_default_fixture="$(cat "${default_candidate}")"
  [ "${changed_default_fixture}" != "${default_fixture}" ] || fail "${suffix}/${target} control did not change its policy"
  assert_helm_rules_reject \
    "helm-default-${suffix}-${target}" "${changed_default_fixture}" \
    'an altered Helm default cannot inherit the reviewed approval' \
    'reject-cel-policy-producers'
done

# #4997 and #4998: mutation policies whose whole spec is the reviewed exception.
# Each must be accepted as committed and refused after any single change below.
for reviewed_path in \
  bases/infrastructure/cluster-policies/best-practices/{add-recommended-labels,add-resource-defaults,add-security-context,disable-default-sa-automount,propagate-reloader-to-flagger-primary} \
  providers/hetzner/infrastructure/cluster-policies/prefer-baseline-nodes; do
  reviewed_policy="${reviewed_path##*/}"
  reviewed_fixture="$(cat "${root_dir}/k8s/${reviewed_path}.yaml")"
  assert_helm_rules_accept \
    "${reviewed_policy}" "${reviewed_fixture}" \
    "the complete reviewed ${reviewed_policy} policy must be accepted"
  for target in network-policy-kind extra-kind missing-condition condition-side-effect other-path patch-side-effect second-mutation background mutate-existing target-constraints variables beta-version; do
    reviewed_candidate="${test_temp_root}/${reviewed_policy}-${target}.yaml"
    printf '%s\n' "${reviewed_fixture}" >"${reviewed_candidate}"
    case "${target}" in
      network-policy-kind) yq -i '.spec.matchConstraints.resourceRules[0].apiGroups = ["cilium.io"] | .spec.matchConstraints.resourceRules[0].resources = ["ciliumnetworkpolicies"]' "${reviewed_candidate}" ;;
      extra-kind) yq -i '.spec.matchConstraints.resourceRules[0].resources += ["configmaps"]' "${reviewed_candidate}" ;;
      missing-condition) yq -i 'del(.spec.matchConditions[0])' "${reviewed_candidate}" ;;
      condition-side-effect) yq -i '.spec.matchConditions[0].expression += " && http.Get(\"https://example.test\") != null"' "${reviewed_candidate}" ;;
      other-path) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("path: [^,]+,"; "path: \"/spec/template/metadata/labels\",")' "${reviewed_candidate}" ;;
      patch-side-effect) yq -i '.spec.mutations[0].jsonPatch.expression += " + resource.Get(\"v1\", \"configmaps\", \"default\", \"x\")"' "${reviewed_candidate}" ;;
      second-mutation) yq -i '.spec.mutations += [.spec.mutations[0]]' "${reviewed_candidate}" ;;
      background) yq -i '.spec.evaluation.background.enabled = true' "${reviewed_candidate}" ;;
      # Only the ServiceAccount policy may touch existing objects.
      mutate-existing) yq -i '.spec.evaluation.mutateExisting.enabled |= (. == true | not)' "${reviewed_candidate}" ;;
      target-constraints) yq -i '.spec.targetMatchConstraints.resourceRules = [{"apiGroups":["*"],"apiVersions":["*"],"operations":["UPDATE"],"resources":["*"]}]' "${reviewed_candidate}" ;;
      variables) yq -i '.spec.variables += [{"name":"effect","expression":"true"}]' "${reviewed_candidate}" ;;
      beta-version) yq -i '.apiVersion = "policies.kyverno.io/v1beta1"' "${reviewed_candidate}" ;;
    esac
    changed_reviewed_fixture="$(cat "${reviewed_candidate}")"
    [ "${changed_reviewed_fixture}" != "${reviewed_fixture}" ] || fail "${reviewed_policy}/${target} control did not change its policy"
    assert_helm_rules_reject \
      "${reviewed_policy}-${target}" "${changed_reviewed_fixture}" \
      "an altered ${reviewed_policy} policy cannot inherit the reviewed approval" \
      'reject-cel-policy-producers'
  done
done

# #4997: the Coroot resolver policy only adds resolver options to Pods created
# in the observability namespace. Its whole spec is the reviewed exception.
resolver_fixture="$(cat "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/set-observability-dns-ndots.yaml")"
assert_helm_rules_accept \
  'resolver-policy' "${resolver_fixture}" \
  'the complete reviewed resolver policy must be accepted'
for target in network-policy-kind update-operation missing-namespace other-namespace condition-side-effect label-patch patch-side-effect second-mutation controllers background mutate-existing target-constraints variables beta-version; do
  resolver_candidate="${test_temp_root}/resolver-${target}.yaml"
  printf '%s\n' "${resolver_fixture}" >"${resolver_candidate}"
  case "${target}" in
    network-policy-kind) yq -i '.spec.matchConstraints.resourceRules[0].apiGroups = ["cilium.io"] | .spec.matchConstraints.resourceRules[0].resources = ["ciliumnetworkpolicies"]' "${resolver_candidate}" ;;
    update-operation) yq -i '.spec.matchConstraints.resourceRules[0].operations += ["UPDATE"]' "${resolver_candidate}" ;;
    missing-namespace) yq -i 'del(.spec.matchConditions[0])' "${resolver_candidate}" ;;
    other-namespace) yq -i '.spec.matchConditions[0].expression |= sub("observability"; "crossplane-system")' "${resolver_candidate}" ;;
    condition-side-effect) yq -i '.spec.matchConditions[2].expression += " && http.Get(\"https://example.test\") != null"' "${resolver_candidate}" ;;
    label-patch) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("/spec/dnsConfig/options"; "/metadata/labels")' "${resolver_candidate}" ;;
    patch-side-effect) yq -i '.spec.mutations[0].jsonPatch.expression += " + resource.Get(\"v1\", \"configmaps\", \"default\", \"x\")"' "${resolver_candidate}" ;;
    second-mutation) yq -i '.spec.mutations += [.spec.mutations[0]]' "${resolver_candidate}" ;;
    controllers) yq -i 'del(.spec.autogen)' "${resolver_candidate}" ;;
    background) yq -i '.spec.evaluation.background.enabled = true' "${resolver_candidate}" ;;
    mutate-existing) yq -i '.spec.evaluation.mutateExisting.enabled = true' "${resolver_candidate}" ;;
    target-constraints) yq -i '.spec.targetMatchConstraints.resourceRules = [{"apiGroups":["*"],"apiVersions":["*"],"operations":["UPDATE"],"resources":["*"]}]' "${resolver_candidate}" ;;
    variables) yq -i '.spec.variables = [{"name":"effect","expression":"true"}]' "${resolver_candidate}" ;;
    beta-version) yq -i '.apiVersion = "policies.kyverno.io/v1beta1"' "${resolver_candidate}" ;;
  esac
  changed_resolver_fixture="$(cat "${resolver_candidate}")"
  [ "${changed_resolver_fixture}" != "${resolver_fixture}" ] || fail "resolver/${target} control did not change its policy"
  assert_helm_rules_reject \
    "resolver-policy-${target}" "${changed_resolver_fixture}" \
    'an altered resolver policy cannot inherit the reviewed approval' \
    'reject-cel-policy-producers'
done

# The KTurbine resolver policy only adds how long a check Pod waits for a name
# server. Its whole spec is the reviewed exception too.
check_dns_fixture="$(cat "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/set-kturbine-check-dns-timeout.yaml")"
assert_helm_rules_accept \
  'check-dns-policy' "${check_dns_fixture}" \
  'the complete reviewed KTurbine resolver policy must be accepted'
for target in network-policy-kind update-operation missing-scope other-namespace condition-side-effect label-patch name-server patch-side-effect second-mutation controllers background mutate-existing target-constraints variables beta-version; do
  check_dns_candidate="${test_temp_root}/check-dns-${target}.yaml"
  printf '%s\n' "${check_dns_fixture}" >"${check_dns_candidate}"
  case "${target}" in
    network-policy-kind) yq -i '.spec.matchConstraints.resourceRules[0].apiGroups = ["cilium.io"] | .spec.matchConstraints.resourceRules[0].resources = ["ciliumnetworkpolicies"]' "${check_dns_candidate}" ;;
    update-operation) yq -i '.spec.matchConstraints.resourceRules[0].operations += ["UPDATE"]' "${check_dns_candidate}" ;;
    missing-scope) yq -i 'del(.spec.matchConditions[0])' "${check_dns_candidate}" ;;
    other-namespace) yq -i '.spec.matchConditions[0].expression |= sub("kturbine-checks"; "crossplane-system")' "${check_dns_candidate}" ;;
    condition-side-effect) yq -i '.spec.matchConditions[1].expression += " && http.Get(\"https://example.test\") != null"' "${check_dns_candidate}" ;;
    label-patch) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("/spec/dnsConfig/options"; "/metadata/labels")' "${check_dns_candidate}" ;;
    name-server) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("/spec/dnsConfig/options"; "/spec/dnsConfig/nameservers")' "${check_dns_candidate}" ;;
    patch-side-effect) yq -i '.spec.mutations[0].jsonPatch.expression += " + resource.Get(\"v1\", \"configmaps\", \"default\", \"x\")"' "${check_dns_candidate}" ;;
    second-mutation) yq -i '.spec.mutations += [.spec.mutations[0]]' "${check_dns_candidate}" ;;
    controllers) yq -i 'del(.spec.autogen)' "${check_dns_candidate}" ;;
    background) yq -i '.spec.evaluation.background.enabled = true' "${check_dns_candidate}" ;;
    mutate-existing) yq -i '.spec.evaluation.mutateExisting.enabled = true' "${check_dns_candidate}" ;;
    target-constraints) yq -i '.spec.targetMatchConstraints.resourceRules = [{"apiGroups":["*"],"apiVersions":["*"],"operations":["UPDATE"],"resources":["*"]}]' "${check_dns_candidate}" ;;
    variables) yq -i '.spec.variables = [{"name":"effect","expression":"true"}]' "${check_dns_candidate}" ;;
    beta-version) yq -i '.apiVersion = "policies.kyverno.io/v1beta1"' "${check_dns_candidate}" ;;
  esac
  changed_check_dns_fixture="$(cat "${check_dns_candidate}")"
  [ "${changed_check_dns_fixture}" != "${check_dns_fixture}" ] || fail "check-dns/${target} control did not change its policy"
  assert_helm_rules_reject \
    "check-dns-policy-${target}" "${changed_check_dns_fixture}" \
    'an altered KTurbine resolver policy cannot inherit the reviewed approval' \
    'reject-cel-policy-producers'
done

# #4997: the baseline policy only adds two inert security-context fields to new
# Pods, in namespaces that opt in. Its whole spec is the reviewed exception too.
baseline_fixture="$(cat "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/add-baseline-context.yaml")"
assert_helm_rules_accept \
  'baseline-policy' "${baseline_fixture}" \
  'the complete reviewed baseline policy must be accepted'
for target in network-policy-kind extra-kind operations missing-namespace-selector missing-condition condition-side-effect label-patch patch-side-effect fourth-mutation missing-mutation background autogen mutate-existing target-constraints variables beta-version; do
  baseline_candidate="${test_temp_root}/baseline-${target}.yaml"
  printf '%s\n' "${baseline_fixture}" >"${baseline_candidate}"
  case "${target}" in
    network-policy-kind) yq -i '.spec.matchConstraints.resourceRules[0].apiGroups = ["cilium.io"] | .spec.matchConstraints.resourceRules[0].resources = ["ciliumnetworkpolicies"]' "${baseline_candidate}" ;;
    extra-kind) yq -i '.spec.matchConstraints.resourceRules[0].resources += ["services"]' "${baseline_candidate}" ;;
    operations) yq -i '.spec.matchConstraints.resourceRules[0].operations += ["UPDATE"]' "${baseline_candidate}" ;;
    missing-namespace-selector) yq -i 'del(.spec.matchConstraints.namespaceSelector)' "${baseline_candidate}" ;;
    missing-condition) yq -i 'del(.spec.matchConditions)' "${baseline_candidate}" ;;
    condition-side-effect) yq -i '.spec.matchConditions[0].expression += " && http.Get(\"https://example.test\") != null"' "${baseline_candidate}" ;;
    label-patch) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("/spec/securityContext/fsGroupChangePolicy"; "/metadata/labels/app")' "${baseline_candidate}" ;;
    patch-side-effect) yq -i '.spec.mutations[2].jsonPatch.expression += " + resource.Get(\"v1\", \"configmaps\", \"default\", \"x\")"' "${baseline_candidate}" ;;
    fourth-mutation) yq -i '.spec.mutations += [.spec.mutations[0]]' "${baseline_candidate}" ;;
    missing-mutation) yq -i 'del(.spec.mutations[1])' "${baseline_candidate}" ;;
    background) yq -i '.spec.evaluation.background.enabled = true' "${baseline_candidate}" ;;
    autogen) yq -i 'del(.spec.autogen)' "${baseline_candidate}" ;;
    mutate-existing) yq -i '.spec.evaluation.mutateExisting.enabled = true' "${baseline_candidate}" ;;
    target-constraints) yq -i '.spec.targetMatchConstraints.resourceRules = [{"apiGroups":["*"],"apiVersions":["*"],"operations":["UPDATE"],"resources":["*"]}]' "${baseline_candidate}" ;;
    variables) yq -i '.spec.variables = [{"name":"effect","expression":"true"}]' "${baseline_candidate}" ;;
    beta-version) yq -i '.apiVersion = "policies.kyverno.io/v1beta1"' "${baseline_candidate}" ;;
  esac
  changed_baseline_fixture="$(cat "${baseline_candidate}")"
  [ "${changed_baseline_fixture}" != "${baseline_fixture}" ] || fail "baseline/${target} control did not change its policy"
  assert_helm_rules_reject \
    "baseline-policy-${target}" "${changed_baseline_fixture}" \
    'an altered baseline policy cannot inherit the reviewed approval' \
    'reject-cel-policy-producers'
done

# #4997: the user-namespaces policy only sets hostUsers on new Pods, in namespaces
# that opt in. Its whole spec is the reviewed exception too.
userns_fixture="$(cat "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/add-user-namespaces.yaml")"
assert_helm_rules_accept \
  'userns-policy' "${userns_fixture}" \
  'the complete reviewed user-namespaces policy must be accepted'
for target in network-policy-kind extra-kind operations missing-namespace-selector missing-condition condition-side-effect label-patch host-users patch-side-effect second-mutation background autogen mutate-existing target-constraints variables beta-version; do
  userns_candidate="${test_temp_root}/userns-${target}.yaml"
  printf '%s\n' "${userns_fixture}" >"${userns_candidate}"
  case "${target}" in
    network-policy-kind) yq -i '.spec.matchConstraints.resourceRules[0].apiGroups = ["cilium.io"] | .spec.matchConstraints.resourceRules[0].resources = ["ciliumnetworkpolicies"]' "${userns_candidate}" ;;
    extra-kind) yq -i '.spec.matchConstraints.resourceRules[0].resources += ["services"]' "${userns_candidate}" ;;
    operations) yq -i '.spec.matchConstraints.resourceRules[0].operations += ["UPDATE"]' "${userns_candidate}" ;;
    missing-namespace-selector) yq -i 'del(.spec.matchConstraints.namespaceSelector)' "${userns_candidate}" ;;
    missing-condition) yq -i 'del(.spec.matchConditions[0])' "${userns_candidate}" ;;
    condition-side-effect) yq -i '.spec.matchConditions[1].expression += " && http.Get(\"https://example.test\") != null"' "${userns_candidate}" ;;
    label-patch) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("/spec/hostUsers"; "/metadata/labels/app")' "${userns_candidate}" ;;
    host-users) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("value: false"; "value: true")' "${userns_candidate}" ;;
    patch-side-effect) yq -i '.spec.mutations[0].jsonPatch.expression += " + resource.Get(\"v1\", \"configmaps\", \"default\", \"x\")"' "${userns_candidate}" ;;
    second-mutation) yq -i '.spec.mutations += [.spec.mutations[0]]' "${userns_candidate}" ;;
    background) yq -i '.spec.evaluation.background.enabled = true' "${userns_candidate}" ;;
    autogen) yq -i 'del(.spec.autogen)' "${userns_candidate}" ;;
    mutate-existing) yq -i '.spec.evaluation.mutateExisting.enabled = true' "${userns_candidate}" ;;
    target-constraints) yq -i '.spec.targetMatchConstraints.resourceRules = [{"apiGroups":["*"],"apiVersions":["*"],"operations":["UPDATE"],"resources":["*"]}]' "${userns_candidate}" ;;
    variables) yq -i '.spec.variables = [{"name":"effect","expression":"true"}]' "${userns_candidate}" ;;
    beta-version) yq -i '.apiVersion = "policies.kyverno.io/v1beta1"' "${userns_candidate}" ;;
  esac
  changed_userns_fixture="$(cat "${userns_candidate}")"
  [ "${changed_userns_fixture}" != "${userns_fixture}" ] || fail "userns/${target} control did not change its policy"
  assert_helm_rules_reject \
    "userns-policy-${target}" "${changed_userns_fixture}" \
    'an altered user-namespaces policy cannot inherit the reviewed approval' \
    'reject-cel-policy-producers'
done

# #4997: the node-spread policy only adds a topology spread to the pod template
# of Deployments and StatefulSets. Its whole spec is the reviewed exception.
spread_fixture="$(cat "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/spread-pods-across-topology.yaml")"
assert_helm_rules_accept \
  'spread-policy' "${spread_fixture}" \
  'the complete reviewed node-spread policy must be accepted'
for target in network-policy-kind extra-kind missing-condition condition-side-effect label-patch patch-side-effect second-mutation background mutate-existing target-constraints variables beta-version; do
  spread_candidate="${test_temp_root}/spread-${target}.yaml"
  printf '%s\n' "${spread_fixture}" >"${spread_candidate}"
  case "${target}" in
    network-policy-kind) yq -i '.spec.matchConstraints.resourceRules[0].apiGroups = ["cilium.io"] | .spec.matchConstraints.resourceRules[0].resources = ["ciliumnetworkpolicies"]' "${spread_candidate}" ;;
    extra-kind) yq -i '.spec.matchConstraints.resourceRules[0].resources += ["daemonsets"]' "${spread_candidate}" ;;
    missing-condition) yq -i 'del(.spec.matchConditions[1])' "${spread_candidate}" ;;
    condition-side-effect) yq -i '.spec.matchConditions[3].expression += " && http.Get(\"https://example.test\") != null"' "${spread_candidate}" ;;
    label-patch) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("/spec/template/spec/topologySpreadConstraints"; "/spec/template/metadata/labels")' "${spread_candidate}" ;;
    patch-side-effect) yq -i '.spec.mutations[0].jsonPatch.expression += " + resource.Get(\"v1\", \"configmaps\", \"default\", \"x\")"' "${spread_candidate}" ;;
    second-mutation) yq -i '.spec.mutations += [.spec.mutations[0]]' "${spread_candidate}" ;;
    background) yq -i '.spec.evaluation.background.enabled = true' "${spread_candidate}" ;;
    mutate-existing) yq -i '.spec.evaluation.mutateExisting.enabled = true' "${spread_candidate}" ;;
    target-constraints) yq -i '.spec.targetMatchConstraints.resourceRules = [{"apiGroups":["*"],"apiVersions":["*"],"operations":["UPDATE"],"resources":["*"]}]' "${spread_candidate}" ;;
    variables) yq -i '.spec.variables = [{"name":"effect","expression":"true"}]' "${spread_candidate}" ;;
    beta-version) yq -i '.apiVersion = "policies.kyverno.io/v1beta1"' "${spread_candidate}" ;;
  esac
  changed_spread_fixture="$(cat "${spread_candidate}")"
  [ "${changed_spread_fixture}" != "${spread_fixture}" ] || fail "spread/${target} control did not change its policy"
  assert_helm_rules_reject \
    "spread-policy-${target}" "${changed_spread_fixture}" \
    'an altered node-spread policy cannot inherit the reviewed approval' \
    'reject-cel-policy-producers'
done

# #4997: the anti-affinity policy only adds a preferred pod anti-affinity to the
# pod template of Deployments and StatefulSets. Its whole spec is the reviewed
# exception too.
antiaffinity_fixture="$(cat "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/create-pod-antiaffinity.yaml")"
assert_helm_rules_accept \
  'antiaffinity-policy' "${antiaffinity_fixture}" \
  'the complete reviewed anti-affinity policy must be accepted'
for target in network-policy-kind extra-kind missing-condition condition-side-effect label-patch patch-side-effect second-mutation background mutate-existing target-constraints variables beta-version; do
  antiaffinity_candidate="${test_temp_root}/antiaffinity-${target}.yaml"
  printf '%s\n' "${antiaffinity_fixture}" >"${antiaffinity_candidate}"
  case "${target}" in
    network-policy-kind) yq -i '.spec.matchConstraints.resourceRules[0].apiGroups = ["cilium.io"] | .spec.matchConstraints.resourceRules[0].resources = ["ciliumnetworkpolicies"]' "${antiaffinity_candidate}" ;;
    extra-kind) yq -i '.spec.matchConstraints.resourceRules[0].resources += ["daemonsets"]' "${antiaffinity_candidate}" ;;
    missing-condition) yq -i 'del(.spec.matchConditions[1])' "${antiaffinity_candidate}" ;;
    condition-side-effect) yq -i '.spec.matchConditions[3].expression += " && http.Get(\"https://example.test\") != null"' "${antiaffinity_candidate}" ;;
    label-patch) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("/spec/template/spec/affinity"; "/spec/template/metadata/labels")' "${antiaffinity_candidate}" ;;
    patch-side-effect) yq -i '.spec.mutations[0].jsonPatch.expression += " + resource.Get(\"v1\", \"configmaps\", \"default\", \"x\")"' "${antiaffinity_candidate}" ;;
    second-mutation) yq -i '.spec.mutations += [.spec.mutations[0]]' "${antiaffinity_candidate}" ;;
    background) yq -i '.spec.evaluation.background.enabled = true' "${antiaffinity_candidate}" ;;
    mutate-existing) yq -i '.spec.evaluation.mutateExisting.enabled = true' "${antiaffinity_candidate}" ;;
    target-constraints) yq -i '.spec.targetMatchConstraints.resourceRules = [{"apiGroups":["*"],"apiVersions":["*"],"operations":["UPDATE"],"resources":["*"]}]' "${antiaffinity_candidate}" ;;
    variables) yq -i '.spec.variables = [{"name":"effect","expression":"true"}]' "${antiaffinity_candidate}" ;;
    beta-version) yq -i '.apiVersion = "policies.kyverno.io/v1beta1"' "${antiaffinity_candidate}" ;;
  esac
  changed_antiaffinity_fixture="$(cat "${antiaffinity_candidate}")"
  [ "${changed_antiaffinity_fixture}" != "${antiaffinity_fixture}" ] || fail "antiaffinity/${target} control did not change its policy"
  assert_helm_rules_reject \
    "antiaffinity-policy-${target}" "${changed_antiaffinity_fixture}" \
    'an altered anti-affinity policy cannot inherit the reviewed approval' \
    'reject-cel-policy-producers'
done

# #4997: the Coroot baseline policy only adds two security-context fields to the
# workloads the Coroot operator manages, in namespaces that opt in. Its whole
# spec is the reviewed exception too.
coroot_baseline_fixture="$(cat "${root_dir}/k8s/bases/infrastructure/cluster-policies/best-practices/add-coroot-baseline-context.yaml")"
assert_helm_rules_accept \
  'coroot-baseline-policy' "${coroot_baseline_fixture}" \
  'the complete reviewed Coroot baseline policy must be accepted'
for target in network-policy-kind extra-kind missing-namespace-selector missing-object-selector operations condition label-patch patch-side-effect fourth-mutation missing-mutation background mutate-existing target-constraints variables beta-version; do
  coroot_baseline_candidate="${test_temp_root}/coroot-baseline-${target}.yaml"
  printf '%s\n' "${coroot_baseline_fixture}" >"${coroot_baseline_candidate}"
  case "${target}" in
    network-policy-kind) yq -i '.spec.matchConstraints.resourceRules[0].apiGroups = ["cilium.io"] | .spec.matchConstraints.resourceRules[0].resources = ["ciliumnetworkpolicies"]' "${coroot_baseline_candidate}" ;;
    extra-kind) yq -i '.spec.matchConstraints.resourceRules[0].resources += ["replicasets"]' "${coroot_baseline_candidate}" ;;
    missing-namespace-selector) yq -i 'del(.spec.matchConstraints.namespaceSelector)' "${coroot_baseline_candidate}" ;;
    missing-object-selector) yq -i 'del(.spec.matchConstraints.objectSelector)' "${coroot_baseline_candidate}" ;;
    operations) yq -i '.spec.matchConstraints.resourceRules[0].operations = ["CREATE", "DELETE"]' "${coroot_baseline_candidate}" ;;
    condition) yq -i '.spec.matchConditions = [{"name":"effect","expression":"http.Get(\"https://example.test\") != null"}]' "${coroot_baseline_candidate}" ;;
    label-patch) yq -i '.spec.mutations[0].jsonPatch.expression |= sub("/spec/template/spec/securityContext/fsGroupChangePolicy"; "/spec/template/metadata/labels/app")' "${coroot_baseline_candidate}" ;;
    patch-side-effect) yq -i '.spec.mutations[2].jsonPatch.expression += " + resource.Get(\"v1\", \"configmaps\", \"default\", \"x\")"' "${coroot_baseline_candidate}" ;;
    fourth-mutation) yq -i '.spec.mutations += [.spec.mutations[0]]' "${coroot_baseline_candidate}" ;;
    missing-mutation) yq -i 'del(.spec.mutations[1])' "${coroot_baseline_candidate}" ;;
    background) yq -i '.spec.evaluation.background.enabled = true' "${coroot_baseline_candidate}" ;;
    mutate-existing) yq -i '.spec.evaluation.mutateExisting.enabled = true' "${coroot_baseline_candidate}" ;;
    target-constraints) yq -i '.spec.targetMatchConstraints.resourceRules = [{"apiGroups":["*"],"apiVersions":["*"],"operations":["UPDATE"],"resources":["*"]}]' "${coroot_baseline_candidate}" ;;
    variables) yq -i '.spec.variables = [{"name":"effect","expression":"true"}]' "${coroot_baseline_candidate}" ;;
    beta-version) yq -i '.apiVersion = "policies.kyverno.io/v1beta1"' "${coroot_baseline_candidate}" ;;
  esac
  changed_coroot_baseline_fixture="$(cat "${coroot_baseline_candidate}")"
  [ "${changed_coroot_baseline_fixture}" != "${coroot_baseline_fixture}" ] || fail "coroot-baseline/${target} control did not change its policy"
  assert_helm_rules_reject \
    "coroot-baseline-policy-${target}" "${changed_coroot_baseline_fixture}" \
    'an altered Coroot baseline policy cannot inherit the reviewed approval' \
    'reject-cel-policy-producers'
done

# The variants below edit a reviewed fixture with ${fixture/pattern/replacement}.
# Bash 3.2 (macOS /bin/bash) keeps a backslash in the replacement half and bash 5
# removes it, so the replacement halves carry none: a slash needs no escape
# there (#5109).

assert_reviewed_mutation_variant_rejected() {
  local fixture_name="$1"
  local fixture_body="$2"
  local failure_message="$3"

  [ "${fixture_body}" != "${helm_release_crds_mutation_fixture}" ] ||
    fail "${fixture_name}: the variant must differ from the reviewed MutatingPolicy"
  assert_helm_rules_reject \
    "${fixture_name}" \
    "${fixture_body}" \
    "${failure_message}" \
    'reject-cel-policy-producers'
}

assert_reviewed_mutation_variant_rejected \
  'mutating-policy-network-policy-kind' \
  "${helm_release_crds_mutation_fixture/resources: \[helmreleases\]/resources: [ciliumnetworkpolicies]}" \
  'a MutatingPolicy on network policies must stay rejected'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-second-group' \
  "${helm_release_crds_mutation_fixture/apiGroups: \[helm.toolkit.fluxcd.io\]/apiGroups: [helm.toolkit.fluxcd.io, cilium.io]}" \
  'a second API group must void the reviewed MutatingPolicy shape'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-wildcard-resource' \
  "${helm_release_crds_mutation_fixture/resources: \[helmreleases\]/resources: [\"*\"]}" \
  'a wildcard resource must void the reviewed MutatingPolicy shape'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-values-path' \
  "${helm_release_crds_mutation_fixture/\/spec\/upgrade\/crds//spec/values/networkPolicy}" \
  'a patch that reaches HelmRelease values must stay rejected'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-computed-path' \
  "${helm_release_crds_mutation_fixture/path: \"\/spec\/install\/crds\"/path: \"/spec/install\" + \"/crds\"}" \
  'a computed patch path must stay rejected'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-move-op' \
  "${helm_release_crds_mutation_fixture/op: \"add\", path: \"\/spec\/install\", value: \{\}/op: \"move\", from: \"/spec/values\", path: \"/spec/install\"}" \
  'a move patch must stay rejected'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-apply-configuration' \
  "${helm_release_crds_mutation_fixture/patchType: JSONPatch/patchType: ApplyConfiguration}" \
  'an apply-configuration mutation must stay rejected'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-target-constraints' \
  "${helm_release_crds_mutation_fixture}"$'\n  targetMatchConstraints:\n    resourceRules:\n    - apiGroups: [cilium.io]\n      apiVersions: [v2]\n      operations: [UPDATE]\n      resources: [ciliumnetworkpolicies]' \
  'a MutatingPolicy that mutates existing objects must stay rejected'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-mutate-existing' \
  "${helm_release_crds_mutation_fixture}"$'\n  evaluation:\n    mutateExisting:\n      enabled: true' \
  'a mutate-existing MutatingPolicy must stay rejected'
# #5106: every field outside the reviewed set voids the shape, and so does any
# match condition or patch expression other than the reviewed one. An unknown key
# inside a match condition or a mutation fails schema validation before this rule
# is reached, so those two cases are covered by the consumer guard's suite.
readonly newline=$'\n'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-variables' \
  "${helm_release_crds_mutation_fixture}"$'\n  variables:\n  - name: source\n    expression: resource.Get("cilium.io/v2", "ciliumnetworkpolicies", "crossplane-system", "allow-crossplane")' \
  'a MutatingPolicy that declares variables must stay rejected'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-match-condition' \
  "${helm_release_crds_mutation_fixture/has(object.metadata.labels)/true}" \
  'a match condition other than the reviewed label read must stay rejected'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-extra-spec-field' \
  "${helm_release_crds_mutation_fixture}"$'\n  failurePolicy: Ignore' \
  'a spec field outside the reviewed set must void the MutatingPolicy shape'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-namespace-selector' \
  "${helm_release_crds_mutation_fixture/    resourceRules:/    namespaceSelector:${newline}      matchLabels:${newline}        team: x${newline}    resourceRules:}" \
  'a match constraint outside the reviewed set must void the MutatingPolicy shape'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-resource-rule-field' \
  "${helm_release_crds_mutation_fixture/resources: \[helmreleases\]/resources: [helmreleases]${newline}      resourceNames: [cilium]}" \
  'a resource rule field outside the reviewed set must void the MutatingPolicy shape'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-no-match-condition' \
  "${helm_release_crds_mutation_fixture/  matchConditions:*  mutations:/  mutations:}" \
  'a MutatingPolicy without the reviewed match condition must stay rejected'
readonly second_condition=$'  - name: second\n    expression: "true"\n  mutations:'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-second-match-condition' \
  "${helm_release_crds_mutation_fixture/  mutations:/${second_condition}}" \
  'a second match condition must void the MutatingPolicy shape'
# Bash 5.2 replaces each & in a substitution's replacement with the matched text,
# so the appended CEL uses || rather than &&.
readonly reviewed_condition_end="== 'enabled'"
readonly appended_condition="== 'enabled' || http.Get(\"https://example.test\") != null"
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-appended-condition' \
  "${helm_release_crds_mutation_fixture/${reviewed_condition_end}/${appended_condition}}" \
  'CEL appended to the reviewed match condition must stay rejected'
readonly reviewed_patch_value='value: "CreateReplace"'
readonly computed_patch_value='value: string(resource.Get("v1", "configmaps", "flux-system", "x"))'
assert_reviewed_mutation_variant_rejected \
  'mutating-policy-patch-value' \
  "${helm_release_crds_mutation_fixture/${reviewed_patch_value}/${computed_patch_value}}" \
  'a patch value computed by CEL must stay rejected'

# The reviewed GeneratingPolicy shape (#5102): the catalog's auto-vpa, which
# builds only a VerticalPodAutoscaler for an apps workload. Each reject below
# widens exactly one thing.
auto_vpa_generating_policy_fixture="$(
  cat <<'YAML'
apiVersion: policies.kyverno.io/v1
kind: GeneratingPolicy
metadata:
  name: auto-vpa-deployment
spec:
  evaluation:
    generateExisting:
      enabled: true
    synchronize:
      enabled: true
  matchConstraints:
    resourceRules:
      - apiGroups: ["apps"]
        apiVersions: ["v1"]
        operations: ["CREATE", "UPDATE"]
        resources: ["deployments"]
  generate:
    - expression: >-
        generator.Apply(
          string(object.metadata.namespace),
          [
            {
              "apiVersion": dyn("autoscaling.k8s.io/v1"),
              "kind": dyn("VerticalPodAutoscaler"),
              "metadata": dyn({
                "name": dyn(string(object.metadata.name) + "-deployment"),
                "namespace": dyn(string(object.metadata.namespace)),
                "ownerReferences": dyn([{
                  "apiVersion": "apps/v1",
                  "kind": "Deployment",
                  "name": string(object.metadata.name),
                  "uid": string([object.metadata.uid].filter(uid, type(uid) == string && size(uid) > 0)[0])
                }])
              }),
              "spec": dyn({
                "targetRef": dyn({
                  "apiVersion": "apps/v1",
                  "kind": "Deployment",
                  "name": string(object.metadata.name)
                }),
                "updatePolicy": dyn({"updateMode": "InPlaceOrRecreate"}),
                "resourcePolicy": dyn({
                  "containerPolicies": [
                    {
                      "containerName": dyn("*"),
                      "controlledResources": dyn(["cpu", "memory"]),
                      "controlledValues": dyn(string(object.metadata.namespace) == "fleetdm" && string(object.metadata.name) == "fleet" ? "RequestsOnly" : "RequestsAndLimits"),
                      "minAllowed": dyn({"cpu": "25m", "memory": "64Mi"}),
                      "maxAllowed": dyn({
                        "cpu": "3",
                        "memory": string(object.metadata.namespace) == "crossplane-system" &&
                          string(object.metadata.name) == "crossplane" ? "1280Mi" :
                          string(object.metadata.namespace) == "crossplane-system" &&
                          (string(object.metadata.name).startsWith("provider-aws-iam-") ||
                           string(object.metadata.name).startsWith("upbound-provider-aws-sesv2-") ||
                           string(object.metadata.name).startsWith("upbound-provider-family-aws-")) ? "640Mi" :
                          string(object.metadata.namespace) == "crossplane-system" &&
                          (string(object.metadata.name).startsWith("devantler-tech-provider-anthropic-") ||
                           string(object.metadata.name).startsWith("devantler-tech-provider-cloudflare-") ||
                           string(object.metadata.name).startsWith("devantler-tech-provider-healthchecks-") ||
                           string(object.metadata.name).startsWith("devantler-tech-provider-stalwart-") ||
                           string(object.metadata.name).startsWith("devantler-tech-provider-umami-") ||
                           string(object.metadata.name).startsWith("loafoe-provider-zitadel-")) ? "64Mi" : "2Gi"
                      })
                    }
                  ]
                })
              })
            }
          ]
        )
YAML
)"
assert_helm_rules_accept \
  'auto-vpa-generating-policy' \
  "${auto_vpa_generating_policy_fixture}" \
  'a GeneratingPolicy that builds only a VerticalPodAutoscaler for an apps workload is the reviewed exception'

assert_reviewed_generation_variant_rejected() {
  local fixture_name="$1"
  local fixture_body="$2"
  local failure_message="$3"

  [ "${fixture_body}" != "${auto_vpa_generating_policy_fixture}" ] ||
    fail "${fixture_name}: the variant must differ from the reviewed GeneratingPolicy"
  assert_helm_rules_reject \
    "${fixture_name}" \
    "${fixture_body}" \
    "${failure_message}" \
    'reject-cel-policy-producers'
}

assert_reviewed_generation_variant_rejected \
  'generating-policy-network-policy-kind' \
  "${auto_vpa_generating_policy_fixture/dyn(\"VerticalPodAutoscaler\")/dyn(\"CiliumNetworkPolicy\")}" \
  'a GeneratingPolicy that builds a network policy must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-network-policy-api-version' \
  "${auto_vpa_generating_policy_fixture/autoscaling.k8s.io\/v1/cilium.io/v2}" \
  'a GeneratingPolicy that builds a cilium.io object must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-namespace-trigger' \
  "${auto_vpa_generating_policy_fixture/resources: \[\"deployments\"\]/resources: [\"namespaces\"]}" \
  'a GeneratingPolicy triggered by another resource must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-second-group' \
  "${auto_vpa_generating_policy_fixture/apiGroups: \[\"apps\"\]/apiGroups: [\"apps\", \"cilium.io\"]}" \
  'a second API group must void the reviewed GeneratingPolicy shape'
assert_reviewed_generation_variant_rejected \
  'generating-policy-wildcard-resource' \
  "${auto_vpa_generating_policy_fixture/resources: \[\"deployments\"\]/resources: [\"*\"]}" \
  'a wildcard resource must void the reviewed GeneratingPolicy shape'
assert_reviewed_generation_variant_rejected \
  'generating-policy-variables' \
  "${auto_vpa_generating_policy_fixture/  generate:/  variables:
    - name: source
      expression: resource.Get(\"v1\", \"configmaps\", \"default\", \"x\")
  generate:}" \
  'a GeneratingPolicy with variables must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-resource-clone' \
  "${auto_vpa_generating_policy_fixture/          \[
            \{/          [resource.Get(\"cilium.io/v2\", \"ciliumnetworkpolicies\", \"default\", \"x\"),
            {}" \
  'a GeneratingPolicy that clones an existing object must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-workload-clone' \
  "${auto_vpa_generating_policy_fixture/          \[
            \{/          [object,
            {}" \
  'a GeneratingPolicy that copies the workload must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-computed-key' \
  "${auto_vpa_generating_policy_fixture/\"kind\": dyn(\"VerticalPodAutoscaler\")/\"ki\" + \"nd\": dyn(\"NetworkPolicy\")}" \
  'a computed map key must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-escaped-key' \
  "${auto_vpa_generating_policy_fixture/\"kind\": dyn(\"VerticalPodAutoscaler\")/\"\\x6bind\": dyn(\"NetworkPolicy\")}" \
  'an escaped map key must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-label-read' \
  "${auto_vpa_generating_policy_fixture/\"namespace\": dyn(string(object.metadata.namespace))/\"namespace\": dyn(string(object.metadata.labels.target))}" \
  'a GeneratingPolicy that reads workload data beyond its reviewed identity must stay rejected'
generated_deployment_variant="${auto_vpa_generating_policy_fixture/\"kind\": dyn(\"VerticalPodAutoscaler\")/\"kind\": \"Deployment\"}"
generated_deployment_variant="${generated_deployment_variant/\"apiVersion\": dyn(\"autoscaling.k8s.io\/v1\")/\"apiVersion\": \"apps/v1\"}"
assert_reviewed_generation_variant_rejected \
  'generating-policy-generated-deployment' \
  "${generated_deployment_variant}" \
  'a GeneratingPolicy that builds an apps workload instead of a VerticalPodAutoscaler must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-owner-uid' \
  "${auto_vpa_generating_policy_fixture/object.metadata.uid/object.metadata.labels.owner}" \
  'an owner reference not bound to the workload UID must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-owner-kind' \
  "${auto_vpa_generating_policy_fixture/\"ownerReferences\": dyn([{
                  \"apiVersion\": \"apps\/v1\",
                  \"kind\": \"Deployment\",/\"ownerReferences\": dyn([{
                  \"apiVersion\": \"apps/v1\",
                  \"kind\": \"StatefulSet\",}" \
  'an owner reference to another workload kind must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-owner-name' \
  "${auto_vpa_generating_policy_fixture/\"ownerReferences\": dyn([{
                  \"apiVersion\": \"apps\/v1\",
                  \"kind\": \"Deployment\",
                  \"name\": string(object.metadata.name),/\"ownerReferences\": dyn([{
                  \"apiVersion\": \"apps/v1\",
                  \"kind\": \"Deployment\",
                  \"name\": \"another-workload\",}" \
  'an owner reference to another workload name must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-owner-block-deletion' \
  "${auto_vpa_generating_policy_fixture/\"ownerReferences\": dyn([{/\"ownerReferences\": dyn([{\"blockOwnerDeletion\": true,}" \
  'an unreviewed owner deletion permission must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-unbound-apps-kind' \
  "${auto_vpa_generating_policy_fixture/\"updateMode\": \"InPlaceOrRecreate\"/\"updateMode\": \"InPlaceOrRecreate\", \"kind\": \"Deployment\"}" \
  'an apps kind literal outside the targetRef head must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-unbound-target-ref' \
  "${auto_vpa_generating_policy_fixture/\"targetRef\": dyn({
                  \"apiVersion\": \"apps\/v1\",
                  \"kind\": \"Deployment\",/\"targetRef\": dyn({
                  \"kind\": \"Deployment\",
                  \"apiVersion\": \"apps/v1\",}" \
  'a targetRef that does not open with its apps apiVersion and kind literals must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-other-target-name' \
  "${auto_vpa_generating_policy_fixture/\"targetRef\": dyn({
                  \"apiVersion\": \"apps\/v1\",
                  \"kind\": \"Deployment\",
                  \"name\": string(object.metadata.name)/\"targetRef\": dyn({
                  \"apiVersion\": \"apps/v1\",
                  \"kind\": \"Deployment\",
                  \"name\": \"cilium-operator\"}" \
  'a VerticalPodAutoscaler aimed at another workload must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-literal-apply-namespace' \
  "${auto_vpa_generating_policy_fixture/generator.Apply(
          string(object.metadata.namespace),/generator.Apply(
          \"kube-system\",}" \
  'a GeneratingPolicy that applies into a fixed namespace must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-literal-object-namespace' \
  "${auto_vpa_generating_policy_fixture/\"namespace\": dyn(string(object.metadata.namespace))/\"namespace\": dyn(\"kube-system\")}" \
  'a VerticalPodAutoscaler placed in a fixed namespace must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-mismatched-trigger' \
  "${auto_vpa_generating_policy_fixture/resources: \[\"deployments\"\]/resources: [\"statefulsets\"]}" \
  'a Deployment expression triggered by StatefulSets must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-second-generation' \
  "${auto_vpa_generating_policy_fixture}"$'\n    - expression: >-\n        generator.Apply(string(object.metadata.namespace), [])' \
  'a second generate expression must void the reviewed GeneratingPolicy shape'
assert_reviewed_generation_variant_rejected \
  'generating-policy-match-conditions' \
  "${auto_vpa_generating_policy_fixture/  generate:/  matchConditions:
    - name: create-policy
      expression: resource.Post(\"cilium.io/v2\", \"ciliumnetworkpolicies\", \"kube-system\", dyn(1)) != null
  generate:}" \
  'a GeneratingPolicy whose match conditions can create objects must stay rejected'
assert_reviewed_generation_variant_rejected \
  'generating-policy-rule-extra-key' \
  "${auto_vpa_generating_policy_fixture/resources: \[\"deployments\"\]/resources: [\"deployments\"]
        resourceNames: [\"x\"]
        scope: \"*\"}" \
  'a resource rule field outside the reviewed set must void the reviewed GeneratingPolicy shape'
assert_reviewed_generation_variant_rejected \
  'generating-policy-split-literal' \
  "${auto_vpa_generating_policy_fixture/\"updatePolicy\"/\"update Policy\"}" \
  'whitespace inside a string literal must not be stripped into a reviewed key'
assert_reviewed_generation_variant_rejected \
  'generating-policy-delete-operation' \
  "${auto_vpa_generating_policy_fixture/operations: \[\"CREATE\", \"UPDATE\"\]/operations: [\"CREATE\", \"UPDATE\", \"DELETE\"]}" \
  'an operation outside the reviewed set must void the reviewed GeneratingPolicy shape'
assert_reviewed_generation_variant_rejected \
  'generating-policy-any-version' \
  "${auto_vpa_generating_policy_fixture/apiVersions: \[\"v1\"\]/apiVersions: [\"*\"]}" \
  'an API version outside the reviewed set must void the reviewed GeneratingPolicy shape'

# The other two catalog policies, and the reviewed one written on one line,
# pass: only whitespace may differ from the catalog.
# They keep one memory ceiling, except that the Deployment policy lowers it for
# Crossplane, its three AWS providers and six small ones (#7922) and leaves the limit alone for FleetDM
# (#8675), and the StatefulSet policy caps the request and leaves the limit alone for the
# Coroot server and its database.
auto_vpa_catalog_ceiling_fixture="$(sed \
  -e '/"memory": string/,/"2Gi"$/d' \
  -e 's/"cpu": "3",$/"cpu": "3", "memory": "2Gi"/' \
  -e 's/"controlledValues": dyn(.*),$/"controlledValues": dyn("RequestsAndLimits"),/' \
  <<<"${auto_vpa_generating_policy_fixture}")"
assert_reviewed_generation_variant_rejected \
  'auto-vpa-generating-policy-without-provider-ceiling' \
  "${auto_vpa_catalog_ceiling_fixture}" \
  'the Deployment policy without the Crossplane ceilings is not the reviewed one'
auto_vpa_statefulset_fixture="${auto_vpa_catalog_ceiling_fixture/auto-vpa-deployment/auto-vpa-statefulset}"
auto_vpa_statefulset_fixture="${auto_vpa_statefulset_fixture/resources: \[\"deployments\"\]/resources: [\"statefulsets\"]}"
auto_vpa_statefulset_fixture="${auto_vpa_statefulset_fixture/\"-deployment\"/\"-statefulset\"}"
auto_vpa_statefulset_fixture="${auto_vpa_statefulset_fixture//\"kind\": \"Deployment\"/\"kind\": \"StatefulSet\"}"
auto_vpa_statefulset_fixture="${auto_vpa_statefulset_fixture/InPlaceOrRecreate/Initial}"
assert_reviewed_generation_variant_rejected \
  'auto-vpa-generating-policy-statefulset-without-fixed-limits' \
  "${auto_vpa_statefulset_fixture}" \
  'the StatefulSet policy without the fixed limits for Coroot is not the reviewed one'
# In a sed replacement an ampersand stands for the match, so it is escaped.
auto_vpa_fixed_limit_condition='string(object.metadata.namespace) == "observability" \&\& (string(object.metadata.name) == "coroot-coroot" || string(object.metadata.name) == "coroot-clickhouse-shard-0")'
auto_vpa_statefulset_fixture="$(sed \
  -e "s#dyn(\"RequestsAndLimits\")#dyn(${auto_vpa_fixed_limit_condition} ? \"RequestsOnly\" : \"RequestsAndLimits\")#" \
  -e "s#\"memory\": \"2Gi\"#\"memory\": ${auto_vpa_fixed_limit_condition} ? \"1920Mi\" : \"2Gi\"#" \
  <<<"${auto_vpa_statefulset_fixture}")"
assert_helm_rules_accept \
  'auto-vpa-generating-policy-statefulset' \
  "${auto_vpa_statefulset_fixture}" \
  'the catalog StatefulSet auto-vpa GeneratingPolicy is the reviewed exception'
auto_vpa_daemonset_fixture="${auto_vpa_catalog_ceiling_fixture/auto-vpa-deployment/auto-vpa-daemonset}"
auto_vpa_daemonset_fixture="${auto_vpa_daemonset_fixture/resources: \[\"deployments\"\]/resources: [\"daemonsets\"]}"
auto_vpa_daemonset_fixture="${auto_vpa_daemonset_fixture/\"-deployment\"/\"-daemonset\"}"
auto_vpa_daemonset_fixture="${auto_vpa_daemonset_fixture//\"kind\": \"Deployment\"/\"kind\": \"DaemonSet\"}"
auto_vpa_daemonset_fixture="${auto_vpa_daemonset_fixture/\[\"cpu\", \"memory\"\]/[\"cpu\"]}"
auto_vpa_daemonset_fixture="${auto_vpa_daemonset_fixture/\"cpu\": \"25m\", \"memory\": \"64Mi\"/\"cpu\": \"25m\"}"
auto_vpa_daemonset_fixture="${auto_vpa_daemonset_fixture/\"cpu\": \"3\", \"memory\": \"2Gi\"/\"cpu\": \"1\"}"
assert_helm_rules_accept \
  'auto-vpa-generating-policy-daemonset' \
  "${auto_vpa_daemonset_fixture}" \
  'the catalog DaemonSet auto-vpa GeneratingPolicy is the reviewed exception'
auto_vpa_one_line_fixture="$(yq '.spec.generate[0].expression |= sub("\n *"; "")' <<<"${auto_vpa_generating_policy_fixture}")" ||
  fail 'could not rewrite the reviewed GeneratingPolicy on one line'
[ "${auto_vpa_one_line_fixture}" != "${auto_vpa_generating_policy_fixture}" ] ||
  fail 'the one-line GeneratingPolicy must differ from the reviewed one'
assert_helm_rules_accept \
  'auto-vpa-generating-policy-one-line' \
  "${auto_vpa_one_line_fixture}" \
  'a reviewed GeneratingPolicy that differs only in whitespace is the reviewed exception'

# #5125: a namespaceSelector that only excludes named namespaces keeps the
# reviewed shape; every other selector form voids it.
auto_vpa_namespace_exclusion_fixture="${auto_vpa_generating_policy_fixture/  matchConstraints:
/  matchConstraints:
    namespaceSelector:
      matchExpressions:
        - key: kubernetes.io/metadata.name
          operator: NotIn
          values: [\"kube-system\", \"kube-public\", \"kube-node-lease\", \"kyverno\"]
}"
[ "${auto_vpa_namespace_exclusion_fixture}" != "${auto_vpa_generating_policy_fixture}" ] ||
  fail 'the namespace-excluded GeneratingPolicy must differ from the reviewed one'
assert_helm_rules_accept \
  'auto-vpa-generating-policy-namespace-exclusion' \
  "${auto_vpa_namespace_exclusion_fixture}" \
  'a reviewed GeneratingPolicy that excludes named namespaces is the reviewed exception'

assert_namespace_exclusion_variant_rejected() {
  local fixture_name="$1"
  local fixture_body="$2"
  local failure_message="$3"

  [ "${fixture_body}" != "${auto_vpa_namespace_exclusion_fixture}" ] ||
    fail "${fixture_name}: the variant must differ from the namespace-excluded GeneratingPolicy"
  assert_helm_rules_reject \
    "${fixture_name}" \
    "${fixture_body}" \
    "${failure_message}" \
    'reject-cel-policy-producers'
}

assert_namespace_exclusion_variant_rejected \
  'generating-policy-namespace-empty-expressions' \
  "${auto_vpa_namespace_exclusion_fixture/      matchExpressions:
        - key: kubernetes.io\/metadata.name
          operator: NotIn
          values: \[\"kube-system\", \"kube-public\", \"kube-node-lease\", \"kyverno\"\]/      matchExpressions: []}" \
  'a namespaceSelector with no expressions must void the reviewed GeneratingPolicy shape'
assert_namespace_exclusion_variant_rejected \
  'generating-policy-namespace-match-labels' \
  "${auto_vpa_namespace_exclusion_fixture/      matchExpressions:/      matchLabels:
        team: platform
      matchExpressions:}" \
  'a namespaceSelector with matchLabels must void the reviewed GeneratingPolicy shape'
assert_namespace_exclusion_variant_rejected \
  'generating-policy-namespace-in-operator' \
  "${auto_vpa_namespace_exclusion_fixture/operator: NotIn/operator: In}" \
  'a namespaceSelector that selects namespaces must void the reviewed GeneratingPolicy shape'
assert_namespace_exclusion_variant_rejected \
  'generating-policy-namespace-exists-operator' \
  "${auto_vpa_namespace_exclusion_fixture/operator: NotIn/operator: Exists}" \
  'an Exists namespaceSelector must void the reviewed GeneratingPolicy shape'
assert_namespace_exclusion_variant_rejected \
  'generating-policy-namespace-other-key' \
  "${auto_vpa_namespace_exclusion_fixture/key: kubernetes.io\/metadata.name/key: team}" \
  'a namespaceSelector on another label must void the reviewed GeneratingPolicy shape'
assert_namespace_exclusion_variant_rejected \
  'generating-policy-namespace-empty-values' \
  "${auto_vpa_namespace_exclusion_fixture/values: \[\"kube-system\", \"kube-public\", \"kube-node-lease\", \"kyverno\"\]/values: []}" \
  'a namespaceSelector with no values must void the reviewed GeneratingPolicy shape'
assert_reviewed_generation_variant_rejected \
  'generating-policy-object-selector' \
  "${auto_vpa_generating_policy_fixture/  matchConstraints:
/  matchConstraints:
    objectSelector:
      matchLabels:
        app: x
}" \
  'an objectSelector must void the reviewed GeneratingPolicy shape'

helm_admin_network_policy_fixture=$'apiVersion: policy.networking.k8s.io/v1alpha1\nkind: AdminNetworkPolicy\nmetadata:\n  name: crossplane-world-egress\nspec:\n  priority: 10\n  subject:\n    namespaces:\n      matchLabels:\n        kubernetes.io/metadata.name: crossplane-system\n  egress:\n  - name: allow-world\n    action: Allow\n    to:\n    - networks: [0.0.0.0/0]'
assert_helm_rules_reject \
  'helm-crossplane-admin-network-policy' \
  "${helm_admin_network_policy_fixture}" \
  'the Helm-render guard must reject administrative policy egress selecting Crossplane' \
  'reject-crossplane-administrative-network-policies'

helm_unrelated_admin_network_policy_fixture=$'apiVersion: policy.networking.k8s.io/v1alpha1\nkind: BaselineAdminNetworkPolicy\nmetadata:\n  name: monitoring-egress\nspec:\n  subject:\n    namespaces:\n      matchLabels:\n        kubernetes.io/metadata.name: monitoring\n  egress:\n  - name: allow-world\n    action: Allow\n    to:\n    - networks: [0.0.0.0/0]'
assert_helm_rules_accept \
  'helm-unrelated-admin-network-policy' \
  "${helm_unrelated_admin_network_policy_fixture}" \
  'the Helm-render guard must honor an administrative policy namespace selector that excludes Crossplane'

helm_target_with_irrelevant_exclusion_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-target-with-irrelevant-exclusion\nspec:\n  rules:\n  - name: chart-target-with-irrelevant-exclusion\n    match:\n      resources:\n        kinds: [ConfigMap]\n    exclude:\n      resources:\n        kinds: [CiliumNetworkPolicy]\n        names: [allow-crossplane]\n        namespaces: [crossplane-system]\n    mutate:\n      targets:\n      - apiVersion: cilium.io/v2\n        kind: CiliumNetworkPolicy\n        name: allow-crossplane\n        namespace: crossplane-system\n      patchStrategicMerge:\n        spec:\n          egress:\n          - toEntities: [world]'
assert_helm_rules_reject \
  'helm-target-with-irrelevant-exclusion' \
  "${helm_target_with_irrelevant_exclusion_fixture}" \
  'an exclusion on the trigger must not hide an unsafe mutate-existing target' \
  'reject-kyverno-network-policy-mutations'

helm_unrelated_mutate_target_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-unrelated-mutate-target\nspec:\n  rules:\n  - name: chart-unrelated-mutate-target\n    match:\n      resources:\n        kinds: [CiliumNetworkPolicy]\n        names: [allow-crossplane]\n        namespaces: [crossplane-system]\n    mutate:\n      targets:\n      - apiVersion: v1\n        kind: ConfigMap\n        name: chart-state\n        namespace: monitoring\n      patchStrategicMerge:\n        metadata:\n          labels:\n            chart.example.com/reviewed: "true"'
assert_helm_rules_accept \
  'helm-unrelated-mutate-target' \
  "${helm_unrelated_mutate_target_fixture}" \
  'the Helm-render guard must evaluate mutate-existing targets instead of their triggers'

helm_clusterwide_namespace_exclusion_fixture=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: chart-clusterwide-namespace-exclusion\nspec:\n  rules:\n  - name: chart-clusterwide-namespace-exclusion\n    match:\n      resources:\n        kinds: [CiliumClusterwideNetworkPolicy]\n    exclude:\n      resources:\n        kinds: [CiliumClusterwideNetworkPolicy]\n        namespaces: [crossplane-system]\n    mutate:\n      patchStrategicMerge:\n        spec:\n          endpointSelector: {}\n          egress:\n          - toEntities: [world]'
assert_helm_rules_reject \
  'helm-clusterwide-namespace-exclusion' \
  "${helm_clusterwide_namespace_exclusion_fixture}" \
  'a namespace exclusion must not suppress checks for cluster-wide policy mutations' \
  'reject-kyverno-network-policy-mutations'

render_with_cleanup_policy="${effective_policy_render}"$'\n---\n'"${helm_cleanup_policy_fixture}"
if (assert_generated_policy_contract "${render_with_cleanup_policy}") >/dev/null 2>&1; then
  fail 'the aggregate guard must reject Kyverno policies that can delete allow-crossplane'
fi

render_with_deleting_policy="${effective_policy_render}"$'\n---\n'"${helm_deleting_policy_fixture}"
if (assert_generated_policy_contract "${render_with_deleting_policy}") >/dev/null 2>&1; then
  fail 'the aggregate guard must reject CEL deleting policies'
fi

# The static guard must see every policies.kyverno.io version, and apply the
# report-prune exception exactly as the Helm-render rule does.
beta_deleting_policy_fixture="${helm_deleting_policy_fixture/policies.kyverno.io\/v1/policies.kyverno.io/v1beta1}"
render_with_beta_deleting_policy="${effective_policy_render}"$'\n---\n'"${beta_deleting_policy_fixture}"
if (assert_generated_policy_contract "${render_with_beta_deleting_policy}") >/dev/null 2>&1; then
  fail 'the aggregate guard must reject a v1beta1 CEL deleting policy that reaches egress'
fi
for report_prune_widened in \
  "${report_prune_mixed_group_fixture}" \
  "${report_prune_second_rule_fixture}" \
  "${report_prune_wildcard_fixture}"; do
  if (assert_generated_policy_contract "${effective_policy_render}"$'\n---\n'"${report_prune_widened}") >/dev/null 2>&1; then
    fail 'the aggregate guard must void the report-prune exception once a deleting policy widens'
  fi
done
if ! (assert_generated_policy_contract "${effective_policy_render}"$'\n---\n'"${report_prune_policy_fixture}") >/dev/null 2>&1; then
  fail 'the aggregate guard must accept a deleting policy confined to policy reports'
fi

unexpected_generate_policy=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: generate-crossplane-world-egress\nspec:\n  rules:\n  - name: generate-world-egress\n    match:\n      resources:\n        kinds: [Namespace]\n    generate:\n      generateExisting: true\n      apiVersion: cilium.io/v2\n      kind: CiliumNetworkPolicy\n      name: allow-world\n      namespace: "{{request.object.metadata.name}}"\n      synchronize: true\n      data:\n        spec:\n          endpointSelector: {}\n          egress:\n          - toEntities: [world]'
render_with_unexpected_generate="${effective_policy_render}"$'\n---\n'"${unexpected_generate_policy}"
if (assert_generated_policy_contract "${render_with_unexpected_generate}") >/dev/null 2>&1; then
  fail 'the regression guard must reject an additional Kyverno-generated network policy'
fi

unrelated_generate_policy=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: generate-monitoring-network-policy\nspec:\n  rules:\n  - name: generate-monitoring-egress\n    match:\n      any:\n      - resources:\n          kinds: [Pod]\n    generate:\n      generateExisting: true\n      apiVersion: networking.k8s.io/v1\n      kind: NetworkPolicy\n      name: monitoring-egress\n      namespace: monitoring\n      synchronize: true\n      data:\n        spec:\n          podSelector: {}\n          egress:\n          - {}'
render_with_unrelated_generate="${effective_policy_render}"$'\n---\n'"${unrelated_generate_policy}"
if ! (assert_generated_policy_contract "${render_with_unrelated_generate}") >/dev/null 2>&1; then
  fail 'the regression guard must ignore Kyverno generators that cannot target Crossplane'
fi

positive_filtered_generate_policy=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: generate-filtered-network-policies\nspec:\n  rules:\n  - name: name-filtered\n    match:\n      resources:\n        kinds: [Namespace]\n        names: [monitoring]\n    generate:\n      apiVersion: cilium.io/v2\n      kind: CiliumNetworkPolicy\n      name: monitoring-egress\n      namespace: "{{request.object.metadata.name}}"\n      data:\n        spec:\n          endpointSelector: {}\n          egress:\n          - toEntities: [world]\n  - name: selector-filtered\n    match:\n      resources:\n        kinds: [Namespace]\n        selector:\n          matchLabels:\n            team: monitoring\n    generate:\n      apiVersion: networking.k8s.io/v1\n      kind: NetworkPolicy\n      name: monitoring-default-deny\n      namespace: "{{request.object.metadata.name}}"\n      data:\n        spec:\n          podSelector: {}\n          policyTypes: [Ingress, Egress]'
positive_filtered_foreach_policy=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: foreach-filtered-network-policy\nspec:\n  rules:\n  - name: foreach-name-filtered\n    match:\n      resources:\n        kinds: [Namespace]\n        names: [monitoring]\n    generate:\n      foreach:\n      - list: "[request.object.metadata.name]"\n        apiVersion: cilium.io/v2\n        kind: CiliumNetworkPolicy\n        name: monitoring-foreach-egress\n        namespace: "{{element}}"\n        data:\n          spec:\n            endpointSelector: {}\n            egress:\n            - toEntities: [world]'
render_with_positive_filters="${effective_policy_render}"$'\n---\n'"${positive_filtered_generate_policy}"$'\n---\n'"${positive_filtered_foreach_policy}"
if ! (assert_generated_policy_contract "${render_with_positive_filters}") >/dev/null 2>&1; then
  fail 'the regression guard must honor positive Kyverno name and selector filters, including foreach generation'
fi

foreach_generate_world_policy=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: foreach-crossplane-world-egress\nspec:\n  rules:\n  - name: foreach-generate-world-egress\n    match:\n      resources:\n        kinds: [Namespace]\n        names: [crossplane-system]\n    generate:\n      foreach:\n      - list: "[request.object.metadata.name]"\n        apiVersion: cilium.io/v2\n        kind: CiliumNetworkPolicy\n        name: allow-world-{{elementIndex}}\n        namespace: "{{element}}"\n        data:\n          spec:\n            endpointSelector: {}\n            egress:\n            - toEntities: [world]'
render_with_foreach_generate="${effective_policy_render}"$'\n---\n'"${foreach_generate_world_policy}"
if (assert_generated_policy_contract "${render_with_foreach_generate}") >/dev/null 2>&1; then
  fail 'the regression guard must reject foreach-generated Crossplane network policies'
fi

clone_list_world_policy=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: clone-list-crossplane-world-egress\nspec:\n  rules:\n  - name: clone-list-crossplane-world-egress\n    match:\n      resources:\n        kinds: [ConfigMap]\n    generate:\n      namespace: crossplane-system\n      cloneList:\n        namespace: attacker\n        kinds: [cilium.io/v2/CiliumNetworkPolicy]'
render_with_clone_list="${effective_policy_render}"$'\n---\n'"${clone_list_world_policy}"
if (assert_generated_policy_contract "${render_with_clone_list}") >/dev/null 2>&1; then
  fail 'the regression guard must reject cloneList-generated Crossplane network policies'
fi

foreign_clone_list_policy=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: clone-list-foreign-policy-kind\nspec:\n  rules:\n  - name: clone-list-foreign-policy-kind\n    match:\n      resources:\n        kinds: [ConfigMap]\n    generate:\n      namespace: crossplane-system\n      cloneList:\n        namespace: source\n        kinds: [example.io/v1/NetworkPolicy]'
render_with_foreign_clone_list="${effective_policy_render}"$'\n---\n'"${foreign_clone_list_policy}"
if ! (assert_generated_policy_contract "${render_with_foreign_clone_list}") >/dev/null 2>&1; then
  fail 'the aggregate guard must ignore cloneList kinds outside the Kubernetes and Cilium API groups'
fi

mutate_existing_world_policy=$'apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: mutate-crossplane-world-egress\nspec:\n  rules:\n  - name: mutate-existing-crossplane-policy\n    match:\n      resources:\n        kinds: [Namespace]\n        names: [crossplane-system]\n    mutate:\n      mutateExistingOnPolicyUpdate: true\n      targets:\n      - apiVersion: cilium.io/v2\n        kind: CiliumNetworkPolicy\n        name: allow-crossplane\n        namespace: crossplane-system\n      patchStrategicMerge:\n        spec:\n          egress:\n          - toEntities: [world]'
render_with_mutate_existing="${effective_policy_render}"$'\n---\n'"${mutate_existing_world_policy}"
if (assert_generated_policy_contract "${render_with_mutate_existing}") >/dev/null 2>&1; then
  fail 'the regression guard must reject Kyverno mutate-existing widening of allow-crossplane'
fi

additional_world_policy=$'apiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata:\n  name: additional-world-egress\n  namespace: crossplane-system\nspec:\n  endpointSelector: {}\n  egress:\n  - toEntities: [world]'
rendered_with_additional_world_policy="${effective_policy_render}"$'\n---\n'"${additional_world_policy}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_additional_world_policy}")" = "${expected_static_policy}" ]; then
  fail 'the regression guard must reject an additional Crossplane CiliumNetworkPolicy'
fi

standard_world_policy=$'apiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata:\n  name: additional-standard-world-egress\n  namespace: crossplane-system\nspec:\n  podSelector: {}\n  policyTypes: [Egress]\n  egress:\n  - {}'
rendered_with_standard_world_policy="${effective_policy_render}"$'\n---\n'"${standard_world_policy}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_standard_world_policy}")" = "${expected_static_policy}" ]; then
  fail 'the regression guard must reject an additional standard Crossplane NetworkPolicy'
fi

ingress_only_policies=$'apiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata:\n  name: ingress-only-standard\n  namespace: crossplane-system\nspec:\n  podSelector: {}\n  policyTypes: [Ingress]\n  ingress:\n  - {}\n---\napiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata:\n  name: ingress-only-cilium\n  namespace: crossplane-system\nspec:\n  endpointSelector: {}\n  ingress:\n  - fromEntities: [cluster]'
rendered_with_ingress_only_policies="${effective_policy_render}"$'\n---\n'"${ingress_only_policies}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_ingress_only_policies}")" != "${expected_static_policy}" ]; then
  fail 'the static guard must ignore ingress-only policies that cannot widen Crossplane egress'
fi

rendered_with_unrelated_namespaced_cilium="${effective_policy_render}"$'\n---\n'"${helm_unrelated_cilium_selector_fixture}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_unrelated_namespaced_cilium}")" != "${expected_static_policy}" ]; then
  fail 'the static guard must honor a Cilium identity selector that cannot select Crossplane pods'
fi

egress_deny_policy=$'apiVersion: cilium.io/v2\nkind: CiliumNetworkPolicy\nmetadata:\n  name: explicit-egress-deny\n  namespace: crossplane-system\nspec:\n  endpointSelector: {}\n  egressDeny:\n  - {}'
rendered_with_egress_deny="${effective_policy_render}"$'\n---\n'"${egress_deny_policy}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_egress_deny}")" = "${expected_static_policy}" ]; then
  fail 'the static guard must reject explicit Crossplane egress denies'
fi

rendered_with_foreign_static_policies="${effective_policy_render}"$'\n---\n'"${helm_foreign_static_policy_fixture}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_foreign_static_policies}")" != "${expected_static_policy}" ]; then
  fail 'the static guard must ignore policy-like kinds outside their enforcing API groups'
fi

rendered_with_cilium_specs="${effective_policy_render}"$'\n---\n'"${helm_cilium_specs_fixture}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_cilium_specs}")" = "${expected_static_policy}" ]; then
  fail 'the static guard must inspect every namespaced Cilium rule under specs'
fi

rendered_with_clusterwide_specs="${effective_policy_render}"$'\n---\n'"${helm_clusterwide_specs_fixture}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_clusterwide_specs}")" = "${expected_static_policy}" ]; then
  fail 'the static guard must inspect every cluster-wide Cilium rule under specs'
fi

rendered_with_admin_policy="${effective_policy_render}"$'\n---\n'"${helm_admin_network_policy_fixture}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_admin_policy}")" = "${expected_static_policy}" ]; then
  fail 'the static guard must include administrative policy egress selecting Crossplane'
fi

rendered_with_unrelated_admin_policy="${effective_policy_render}"$'\n---\n'"${helm_unrelated_admin_network_policy_fixture}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_unrelated_admin_policy}")" != "${expected_static_policy}" ]; then
  fail 'the static guard must honor administrative policy namespace selectors that exclude Crossplane'
fi

clusterwide_world_policy=$'apiVersion: cilium.io/v2\nkind: CiliumClusterwideNetworkPolicy\nmetadata:\n  name: additional-clusterwide-world-egress\nspec:\n  endpointSelector:\n    matchLabels:\n      k8s:io.kubernetes.pod.namespace: crossplane-system\n  egress:\n  - toEntities: [world]'
rendered_with_clusterwide_world_policy="${effective_policy_render}"$'\n---\n'"${clusterwide_world_policy}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_clusterwide_world_policy}")" = "${expected_static_policy}" ]; then
  fail 'the regression guard must reject a Cilium cluster-wide policy that can select Crossplane pods'
fi

unrelated_clusterwide_policy=$'apiVersion: cilium.io/v2\nkind: CiliumClusterwideNetworkPolicy\nmetadata:\n  name: monitoring-only-egress\nspec:\n  endpointSelector:\n    matchLabels:\n      k8s:io.kubernetes.pod.namespace: monitoring\n  egress:\n  - toEntities: [world]'
rendered_with_unrelated_clusterwide="${effective_policy_render}"$'\n---\n'"${unrelated_clusterwide_policy}"
if [ "$(static_crossplane_policy_inventory "${rendered_with_unrelated_clusterwide}")" != "${expected_static_policy}" ]; then
  fail 'the regression guard must ignore cluster-wide policies constrained to another namespace'
fi

if grep -Eq '^[[:space:]]*serverNames:' <<<"${policy}"; then
  fail 'Crossplane HTTPS egress must stay on the direct L3/L4 path, not the broken SNI proxy path'
fi

assert_no_unrestricted_egress() {
  local candidate_policy="$1"
  local cidr_allow_count

  if grep -Eq "^[[:space:]]*-[[:space:]]+['\"]?(world|all)['\"]?([[:space:]]+#.*)?$" <<<"${candidate_policy}" ||
    grep -Eq "^[[:space:]]*-[[:space:]]+toEntities:[[:space:]]*(\\[[[:space:]]*['\"]?(world|all)['\"]?[[:space:]]*\\]|['\"]?(world|all)['\"]?)([[:space:]]+#.*)?$" <<<"${candidate_policy}"; then
    fail 'Crossplane must not receive unrestricted world or all-entity egress'
  fi

  cidr_allow_count="$(
    yq e -N -r \
      '[.spec.egress[]? | select(has("toCIDR") or has("toCIDRSet"))] | length' \
      - <<<"${candidate_policy}"
  )" || fail 'Crossplane egress CIDR rules could not be inspected'
  if [ "${cidr_allow_count}" -ne 0 ]; then
    fail 'Crossplane must not receive CIDR-based egress'
  fi
}

https_egress_contract() {
  awk '
    /^  - toFQDNs:$/ { in_https_egress = 1 }
    in_https_egress && /^  - / && !/^  - toFQDNs:$/ { exit }
    in_https_egress { print }
  ' <<<"$1"
}

expected_https_egress=$'  - toFQDNs:\n    - matchName: ghcr.io\n    - matchName: pkg-containers.githubusercontent.com\n    - matchName: api.github.com\n    - matchName: xpkg.upbound.io\n    - matchName: d3qrbvrml4iuq4.cloudfront.net\n    - matchName: sts.eu-central-1.amazonaws.com\n    - matchName: iam.amazonaws.com\n    - matchName: email.eu-central-1.amazonaws.com\n    - matchName: api.ui.com\n    - matchName: healthchecks.io\n    - matchName: api.anthropic.com\n    - matchName: api.cloudflare.com\n    - matchName: accounts.devantler.tech\n    toPorts:\n    - ports:\n      - port: "443"\n        protocol: TCP'
readonly expected_https_egress

assert_direct_https_contract() {
  local candidate_policy="$1"
  local actual_contract

  actual_contract="$(https_egress_contract "${candidate_policy}")"
  [ "${actual_contract}" = "${expected_https_egress}" ] ||
    fail 'Crossplane HTTPS egress must remain the exact direct FQDN-scoped TCP/443 contract'
}

assert_kube_api_contract() {
  local candidate_policy="$1"
  local actual_contract
  local expected_contract

  actual_contract="$(
    awk '
      /^  - toEntities:$/ { in_kube_api_egress = 1 }
      in_kube_api_egress && /^  - / && !/^  - toEntities:$/ { exit }
      in_kube_api_egress { print }
    ' <<<"${candidate_policy}"
  )"
  expected_contract=$'  - toEntities:\n    - kube-apiserver\n    toPorts:\n    - ports:\n      - port: "6443"\n        protocol: TCP'
  [ "${actual_contract}" = "${expected_contract}" ] ||
    fail 'Crossplane Kubernetes API egress must remain the exact kube-apiserver entity rule on TCP/6443'
}

assert_egress_shape() {
  local candidate_policy="$1"
  local actual_rules
  local expected_rules

  actual_rules="$(
    yq e -N -r \
      '.spec.egress[] | keys | map(select(. != "toPorts")) | .[]' \
      - <<<"${candidate_policy}"
  )" || fail 'Crossplane egress rule shapes could not be inspected'
  expected_rules=$'toEntities\ntoFQDNs\ntoEndpoints\ntoEndpoints\ntoEndpoints\ntoEndpoints\ntoEndpoints'
  [ "${actual_rules}" = "${expected_rules}" ] ||
    fail 'Crossplane egress must contain only the reviewed Kubernetes API, HTTPS, DNS, OpenBao, Umami, mail server, and kagent rules'
}

dns_egress_contract() {
  awk '
    /^  - toEndpoints:$/ && !in_dns_egress { in_dns_egress = 1; print; next }
    in_dns_egress && (/^  [[:alnum:]_-]+:/ || /^  - /) { exit }
    in_dns_egress { print }
  ' <<<"$1"
}

assert_dns_contract() {
  local candidate_policy="$1"
  local actual_contract
  local expected_contract

  actual_contract="$(dns_egress_contract "${candidate_policy}")"
  expected_contract=$'  - toEndpoints:\n    - matchLabels:\n        k8s-app: kube-dns\n        k8s:io.kubernetes.pod.namespace: kube-system\n    toPorts:\n    - ports:\n      - port: "53"\n        protocol: UDP\n      - port: "53"\n        protocol: TCP\n      rules:\n        dns:\n        - matchName: ghcr.io\n        - matchName: pkg-containers.githubusercontent.com\n        - matchName: api.github.com\n        - matchName: xpkg.upbound.io\n        - matchName: d3qrbvrml4iuq4.cloudfront.net\n        - matchName: sts.eu-central-1.amazonaws.com\n        - matchName: iam.amazonaws.com\n        - matchName: email.eu-central-1.amazonaws.com\n        - matchName: api.ui.com\n        - matchName: healthchecks.io\n        - matchName: api.anthropic.com\n        - matchName: api.cloudflare.com\n        - matchName: accounts.devantler.tech\n        - matchPattern: \x27*.cluster.local\x27'
  [ "${actual_contract}" = "${expected_contract}" ] ||
    fail 'Crossplane DNS egress must remain the exact reviewed resolver, port, and name contract'
}

assert_policy_scope() {
  local candidate_policy="$1"
  local actual_scope
  local expected_scope

  actual_scope="$(awk '/^  namespace:|^  endpointSelector:/ { print }' <<<"${candidate_policy}")"
  expected_scope=$'  namespace: crossplane-system\n  endpointSelector: {}'
  [ "${actual_scope}" = "${expected_scope}" ] ||
    fail 'Crossplane egress must select every pod in only the crossplane-system namespace'
}

# The fourth rule reaches only OpenBao's API, in-cluster, for provider-vault
# (platform#7304). OpenBao's own ingress policy narrows it to that provider.
expected_openbao_egress='{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"openbao","k8s:io.kubernetes.pod.namespace":"openbao"}}],"toPorts":[{"ports":[{"port":"8200","protocol":"TCP"}]}]}'
readonly expected_openbao_egress

assert_openbao_contract() {
  local candidate_policy="$1"
  local actual_contract

  actual_contract="$(
    yq e -N -o=json -I=0 '.spec.egress[3]' - <<<"${candidate_policy}"
  )" || fail 'Crossplane OpenBao egress could not be inspected'
  [ "${actual_contract}" = "${expected_openbao_egress}" ] ||
    fail 'Crossplane OpenBao egress must remain the exact in-cluster API rule'
}

# The fifth rule reaches only Umami's API, in-cluster, for
# devantler-tech-provider-umami (monorepo#5328). Umami's own ingress policy
# narrows it to that provider.
expected_umami_egress='{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/name":"umami-primary","k8s:io.kubernetes.pod.namespace":"umami"}}],"toPorts":[{"ports":[{"port":"3000","protocol":"TCP"}]}]}'
readonly expected_umami_egress

assert_umami_contract() {
  local candidate_policy="$1"
  local actual_contract

  actual_contract="$(
    yq e -N -o=json -I=0 '.spec.egress[4]' - <<<"${candidate_policy}"
  )" || fail 'Crossplane Umami egress could not be inspected'
  [ "${actual_contract}" = "${expected_umami_egress}" ] ||
    fail 'Crossplane Umami egress must remain the exact in-cluster API rule'
}

# The sixth rule reaches only the mail server's private adapter, in-cluster,
# for devantler-tech-provider-stalwart (monorepo#5328). The mail server's own
# ingress policy narrows it to that provider.
expected_mail_egress='{"toEndpoints":[{"matchLabels":{"app":"private-mail","k8s:io.kubernetes.pod.namespace":"private-mail"}}],"toPorts":[{"ports":[{"port":"8082","protocol":"TCP"}]}]}'
readonly expected_mail_egress

assert_mail_contract() {
  local candidate_policy="$1"
  local actual_contract

  actual_contract="$(
    yq e -N -o=json -I=0 '.spec.egress[5]' - <<<"${candidate_policy}"
  )" || fail 'Crossplane mail server egress could not be inspected'
  [ "${actual_contract}" = "${expected_mail_egress}" ] ||
    fail 'Crossplane mail server egress must remain the exact in-cluster adapter rule'
}

# The seventh rule reaches only kagent's controller, in-cluster, for
# devantler-tech-provider-kagent (platform#8470). kagent's own ingress policy
# narrows it to that provider and the calls it needs.
expected_kagent_egress='{"toEndpoints":[{"matchLabels":{"app.kubernetes.io/component":"controller","k8s:io.kubernetes.pod.namespace":"kagent"}}],"toPorts":[{"ports":[{"port":"8083","protocol":"TCP"}]}]}'
readonly expected_kagent_egress

assert_kagent_contract() {
  local candidate_policy="$1"
  local actual_contract

  actual_contract="$(
    yq e -N -o=json -I=0 '.spec.egress[6]' - <<<"${candidate_policy}"
  )" || fail 'Crossplane kagent egress could not be inspected'
  [ "${actual_contract}" = "${expected_kagent_egress}" ] ||
    fail 'Crossplane kagent egress must remain the exact in-cluster API rule'
}

assert_no_unrestricted_egress "${policy}"
assert_direct_https_contract "${policy}"
assert_kube_api_contract "${policy}"
assert_egress_shape "${policy}"
assert_dns_contract "${policy}"
assert_policy_scope "${policy}"
assert_openbao_contract "${policy}"
assert_umami_contract "${policy}"
assert_mail_contract "${policy}"
assert_kagent_contract "${policy}"

# Prove the regression guard rejects scope, selector, resolver, transport,
# proxy, and broad egress drift instead of merely checking that reviewed
# entries are present.
wildcard_selector=$'- toFQDNs:\n    - matchPattern: "*.github.com"'
wildcard_policy="${policy/- toFQDNs:/${wildcard_selector}}"
if (assert_direct_https_contract "${wildcard_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject wildcard Crossplane FQDN selectors'
fi

extra_fqdn_rule=$'  - toFQDNs:\n    - matchPattern: "*"\n    toPorts:\n    - ports:\n      - port: "443"\n        protocol: TCP\n  - toEndpoints:'
extra_fqdn_policy="${policy/  - toEndpoints:/${extra_fqdn_rule}}"
if (assert_egress_shape "${extra_fqdn_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject additional Crossplane FQDN egress rules'
fi

block_world_rule=$'- toEntities:\n    - world\n  - toFQDNs:'
block_world_policy="${policy/- toFQDNs:/${block_world_rule}}"
if (assert_no_unrestricted_egress "${block_world_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject block-style world egress'
fi

flow_world_rule=$'- toEntities: [world]\n  - toFQDNs:'
flow_world_policy="${policy/- toFQDNs:/${flow_world_rule}}"
if (assert_no_unrestricted_egress "${flow_world_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject flow-style world egress'
fi

flow_all_policy="${policy/$'  - toEntities:\n    - kube-apiserver'/$'  - toEntities: [all]'}"
if (assert_no_unrestricted_egress "${flow_all_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject flow-style all-entity egress'
fi

commented_world_policy="${policy/kube-apiserver/world # unrestricted}"
if (assert_no_unrestricted_egress "${commented_world_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject commented world egress'
fi

commented_all_policy="${policy/$'  - toEntities:\n    - kube-apiserver'/$'  - toEntities: [all] # unrestricted'}"
if (assert_no_unrestricted_egress "${commented_all_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject commented all-entity egress'
fi

host_entity_policy="${policy/kube-apiserver/host}"
if (assert_kube_api_contract "${host_entity_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject a changed Kubernetes API entity'
fi

kube_api_port_rule=$'    - kube-apiserver\n    toPorts:\n    - ports:\n      - port: "6443"\n        protocol: TCP'
kube_api_any_port_policy="${policy/"${kube_api_port_rule}"/    - kube-apiserver}"
[ "${kube_api_any_port_policy}" != "${policy}" ] ||
  fail 'the any-port Kubernetes API fixture must differ from the policy'
if (assert_kube_api_contract "${kube_api_any_port_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject Kubernetes API egress on every port'
fi

widened_port_policy="${policy/port: \"443\"/port: \"8443\"}"
if (assert_direct_https_contract "${widened_port_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject a changed Crossplane egress port'
fi

https_port_rule=$'port: "443"\n        protocol: TCP'
https_udp_rule=$'port: "443"\n        protocol: UDP'
widened_protocol_policy="${policy/"${https_port_rule}"/${https_udp_rule}}"
[ "${widened_protocol_policy}" != "${policy}" ] ||
  fail 'the changed HTTPS protocol fixture must differ from the policy'
if (assert_direct_https_contract "${widened_protocol_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject a changed Crossplane egress protocol'
fi

l7_proxy_rule=$'port: "443"\n        protocol: TCP\n      rules:\n        http:\n        - method: GET'
l7_proxy_policy="${policy/"${https_port_rule}"/${l7_proxy_rule}}"
[ "${l7_proxy_policy}" != "${policy}" ] ||
  fail 'the HTTPS L7 fixture must differ from the policy'
if (assert_direct_https_contract "${l7_proxy_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject HTTPS L7 proxy rules'
fi

cidr_rule=$'- toCIDR:\n    - 0.0.0.0/0\n  - toEndpoints:'
cidr_policy="${policy/- toEndpoints:/${cidr_rule}}"
if (assert_no_unrestricted_egress "${cidr_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject CIDR-based Crossplane egress'
fi

cidr_set_rule=$'- toCIDRSet:\n    - cidr: 0.0.0.0/0\n  - toEndpoints:'
cidr_set_policy="${policy/- toEndpoints:/${cidr_set_rule}}"
if (assert_no_unrestricted_egress "${cidr_set_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject CIDR-set-based Crossplane egress'
fi

dns_rule_prefix=$'      rules:\n        dns:\n        - matchName: ghcr.io'
dns_without_ghcr_prefix=$'      rules:\n        dns:'
dns_missing_name_policy="${policy/${dns_rule_prefix}/${dns_without_ghcr_prefix}}"
if (assert_dns_contract "${dns_missing_name_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject an incomplete Crossplane DNS allow-list'
fi

openbao_port_policy="${policy/port: \"8200\"/port: \"8201\"}"
if (assert_openbao_contract "${openbao_port_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject a changed OpenBao egress port'
fi

openbao_namespace_policy="${policy/k8s:io.kubernetes.pod.namespace: openbao/k8s:io.kubernetes.pod.namespace: kube-system}"
if (assert_openbao_contract "${openbao_namespace_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject OpenBao egress to another namespace'
fi

openbao_any_port_policy="${policy/$'\n    toPorts:\n    - ports:\n      - port: "8200"\n        protocol: TCP'/}"
[ "${openbao_any_port_policy}" != "${policy}" ] ||
  fail 'the OpenBao any-port mutation must change the rendered policy'
if (assert_openbao_contract "${openbao_any_port_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject OpenBao egress on every port'
fi

umami_port_policy="${policy/port: \"3000\"/port: \"3001\"}"
[ "${umami_port_policy}" != "${policy}" ] ||
  fail 'the Umami port mutation must change the rendered policy'
if (assert_umami_contract "${umami_port_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject a changed Umami egress port'
fi

umami_namespace_policy="${policy/k8s:io.kubernetes.pod.namespace: umami/k8s:io.kubernetes.pod.namespace: kube-system}"
[ "${umami_namespace_policy}" != "${policy}" ] ||
  fail 'the Umami namespace mutation must change the rendered policy'
if (assert_umami_contract "${umami_namespace_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject Umami egress to another namespace'
fi

umami_any_pod_policy="${policy/$'\n        app.kubernetes.io/name: umami-primary'/}"
[ "${umami_any_pod_policy}" != "${policy}" ] ||
  fail 'the Umami any-pod mutation must change the rendered policy'
if (assert_umami_contract "${umami_any_pod_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject Umami egress to every pod in the namespace'
fi

mail_port_policy="${policy/port: \"8082\"/port: \"8080\"}"
[ "${mail_port_policy}" != "${policy}" ] ||
  fail 'the mail server port mutation must change the rendered policy'
if (assert_mail_contract "${mail_port_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject mail server egress to the management listener'
fi

mail_namespace_policy="${policy/k8s:io.kubernetes.pod.namespace: private-mail/k8s:io.kubernetes.pod.namespace: kube-system}"
[ "${mail_namespace_policy}" != "${policy}" ] ||
  fail 'the mail server namespace mutation must change the rendered policy'
if (assert_mail_contract "${mail_namespace_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject mail server egress to another namespace'
fi

mail_any_pod_policy="${policy/$'\n        app: private-mail'/}"
[ "${mail_any_pod_policy}" != "${policy}" ] ||
  fail 'the mail server any-pod mutation must change the rendered policy'
if (assert_mail_contract "${mail_any_pod_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject mail server egress to every pod in the namespace'
fi

kagent_port_policy="${policy/port: \"8083\"/port: \"8080\"}"
[ "${kagent_port_policy}" != "${policy}" ] ||
  fail 'the kagent port mutation must change the rendered policy'
if (assert_kagent_contract "${kagent_port_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject kagent egress to another port'
fi

kagent_any_pod_policy="${policy/$'\n        app.kubernetes.io/component: controller'/}"
[ "${kagent_any_pod_policy}" != "${policy}" ] ||
  fail 'the kagent any-pod mutation must change the rendered policy'
if (assert_kagent_contract "${kagent_any_pod_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject kagent egress to every pod in the namespace'
fi

wrong_namespace_policy="${policy/namespace: crossplane-system/namespace: other-system}"
if (assert_policy_scope "${wrong_namespace_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject a Crossplane policy in the wrong namespace'
fi

label_selector=$'endpointSelector:\n    matchLabels:\n      app: crossplane'
empty_selector_without_indent='endpointSelector: {}'
label_selector_policy="${policy/${empty_selector_without_indent}/${label_selector}}"
if (assert_policy_scope "${label_selector_policy}") >/dev/null 2>&1; then
  fail 'the regression guard must reject a non-empty Crossplane endpoint selector'
fi

printf 'PASS: Crossplane keeps direct HTTPS egress closed to the reviewed FQDN set\n'

exit 0
