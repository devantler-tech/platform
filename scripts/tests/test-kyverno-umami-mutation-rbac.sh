#!/usr/bin/env bash

set -euo pipefail

# shellcheck source=scripts/tests/lib/rendered-resource.shlib
source "$(dirname "${BASH_SOURCE[0]}")/lib/rendered-resource.shlib"

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly kyverno_dir="${root_dir}/k8s/bases/infrastructure/controllers/kyverno"
readonly umami_dir="${root_dir}/k8s/bases/infrastructure/umami"
readonly hetzner_apps_dir="${root_dir}/k8s/providers/hetzner/apps"
readonly hetzner_controllers_dir="${root_dir}/k8s/providers/hetzner/infrastructure/controllers"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# Kyverno sets the Umami primary's fields while it answers that Deployment's own
# admission request, which needs no write grant (#4997). Kubernetes RBAC cannot
# limit patch/update on a Deployment to metadata, so ANY Deployment write lets a
# compromised background-controller token rewrite workload pod templates. Assert no
# Role or ClusterRole grants it, except the one for the CSI sidecars, which
# test-add-existing-longhorn-baseline-context.sh covers. It counts whether or not the rule
# pins resourceNames -- a blanket rule (the shape that
# shipped before #2721) carries no resourceNames at all, so a resourceNames-only
# check cannot see the broadest, most dangerous form.
#
# Comparisons use anchored test() rather than ==: in yq, `. == "*"` is a GLOB and
# matches every string, which would silently match rules that hold no wildcard.
assert_no_deployment_write() {
  local rendered="$1"
  local label="$2"
  local offenders

  offenders="$(yq -r '
    select(.kind == "ClusterRole" or .kind == "Role")
    | select((.kind == "Role" and .metadata.namespace == "longhorn-system" and
        .metadata.name == "kyverno:background-controller:mutate-csi-sidecars") | not)
    | select([ .rules[]?
        | select([.apiGroups[]? | select(test("^(apps|\*)$"))] | length > 0)
        | select([.resources[]? | select(test("^(deployments|\*)$"))] | length > 0)
        | select([.verbs[]? | select(test("^(create|delete|deletecollection|patch|update|\*)$"))] | length > 0)
      ] | length > 0)
    | .metadata.name
  ' "${rendered}")" || fail "${label} must render for the Deployment write check"

  if [[ -n "${offenders//[[:space:]]/}" ]]; then
    fail "${label} must not grant Deployment write to Kyverno: ${offenders//$'\n'/ }"
  fi
}

rendered_file="$(mktemp)"
trap 'rm -f "${rendered_file}"' EXIT

kubectl kustomize "${kyverno_dir}" >"${rendered_file}" ||
  fail 'the Kyverno controller base must render'

umami_namespace="$(extract_resource Namespace umami <"${rendered_file}")" ||
  fail 'the infrastructure-controllers layer must create the Umami namespace'

[[ "$(yq -r '.metadata.labels."pod-security.kubernetes.io/enforce"' <<<"${umami_namespace}")" == 'restricted' ]] ||
  fail 'the early Umami namespace must retain restricted Pod Security enforcement'

assert_no_deployment_write "${rendered_file}" 'the Kyverno controller base'

# Prove the check can fail: the grants it exists to refuse must be found.
for refused in Role ClusterRole; do
  {
    cat "${rendered_file}"
    printf -- '---\nkind: %s\nmetadata:\n  name: refused\nrules:\n  - apiGroups: [apps]\n    resources: [deployments]\n    resourceNames: [umami-umami-primary]\n    verbs: [patch]\n' "${refused}"
  } >"${rendered_file}.${refused}"
  if (assert_no_deployment_write "${rendered_file}.${refused}" 'the control') 2>/dev/null; then
    fail "the Deployment write check must refuse a ${refused} that names one Deployment"
  fi
  rm -f "${rendered_file}.${refused}"
done

umami_rendered_file="$(mktemp)"
trap 'rm -f "${rendered_file}" "${umami_rendered_file}"' EXIT
kubectl kustomize "${umami_dir}" >"${umami_rendered_file}" ||
  fail 'the Umami app base must render'
if extract_resource Namespace umami <"${umami_rendered_file}" >/dev/null; then
  fail 'the Umami app layer must not co-own the namespace that the Kyverno controller layer creates'
fi

hetzner_apps_rendered_file="$(mktemp)"
hetzner_controllers_rendered_file="$(mktemp)"
trap 'rm -f "${rendered_file}" "${umami_rendered_file}" "${hetzner_apps_rendered_file}" "${hetzner_controllers_rendered_file}"' EXIT
kubectl kustomize "${hetzner_apps_dir}" >"${hetzner_apps_rendered_file}" ||
  fail 'the Hetzner apps overlay must render without patching the moved Umami namespace'
kubectl kustomize "${hetzner_controllers_dir}" >"${hetzner_controllers_rendered_file}" ||
  fail 'the Hetzner infrastructure-controllers overlay must render'

assert_no_deployment_write "${hetzner_controllers_rendered_file}" 'the Hetzner infrastructure-controllers overlay'

if extract_resource Namespace umami <"${hetzner_apps_rendered_file}" >/dev/null; then
  fail 'the Hetzner apps layer must not co-own the Umami namespace'
fi
hetzner_umami_namespace="$(extract_resource Namespace umami <"${hetzner_controllers_rendered_file}")" ||
  fail 'the Hetzner infrastructure-controllers layer must render the Umami namespace'
[[ "$(yq -r '.metadata.labels."pod-security.devantler.tech/user-namespaces"' <<<"${hetzner_umami_namespace}")" == 'enabled' ]] ||
  fail 'the Hetzner infrastructure-controllers layer must preserve Umami user-namespace opt-in'

echo 'Kyverno has no write access to any Deployment but the CSI sidecars.'
