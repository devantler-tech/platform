#!/usr/bin/env bash
#
# Fail when the pod-security exception's scope stops matching the mutation it names
# as its compensating control.
#
# #2824 exists because these two scopes drifted apart in silence: the exception
# suppressed C-0016/C-0055 cluster-wide while the Kyverno mutation it cites,
# `add-security-context`, applied to a narrower set of namespaces. The narrowing made them
# agree — and left that agreement resting on a code comment. Both directions of drift
# read as compliance:
#
#   * a namespace ADDED to the mutation's exclusions but not to the exception ⇒ the
#     exception suppresses controls where nothing injects the fields. That is the
#     original defect, reintroduced.
#   * a namespace REMOVED from the mutation's exclusions but left in the exception ⇒
#     controls stay enforced where the mutation now runs, producing findings that are
#     not real gaps and inviting someone to "fix" them by widening the exception.
#
# Neither shows up as a failing check anywhere else, which is why this guard exists.
#
# The policy names the namespaces it leaves out in one place, the match condition
# `outside-excluded-namespaces`. That is the whole answer only while nothing else
# narrows the policy, so a second condition, a selector or an excluded resource rule is
# exit 2 until this guard is taught to read it.
#
# cert-manager and keda get every field but runAsUser and runAsGroup, so the policy
# reaches them and the exception covers them.
#
# 🔴 FAIL CLOSED. Every input this guard cannot read is exit 2, never a quiet pass. An
# empty set compared against an empty set is the failure mode that makes a guard look
# green forever, so each list is required to be non-empty before the comparison.
#
# Exit codes:
#   0  the two sets are equal
#   1  they diverge — the differing namespaces and their side are named
#   2  cannot check: bad usage, a missing or unparseable file, a policy that
#      changed shape, or a list that came back empty

set -uo pipefail

die() {
  printf 'guard-pod-security-exception-scope: %s\n' "$*" >&2
  exit 2
}

[ "$#" -le 2 ] || die "usage: $0 [<policy-file> <exception-file>]"
command -v yq >/dev/null 2>&1 || die "yq is required but not installed"

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)" ||
  die "could not resolve the repository root"

policy_file="${1:-$repo_root/k8s/bases/infrastructure/cluster-policies/best-practices/add-security-context.yaml}"
exception_file="${2:-$repo_root/k8s/bases/infrastructure/cluster-security-exceptions/pod-security-mutations.yaml}"

[ -f "$policy_file" ] || die "mutation policy '$policy_file' not found"
[ -f "$exception_file" ] || die "exception '$exception_file' not found"

# Each read is asserted separately. A combined pipeline would let one silent empty
# result be absorbed by the next stage, which is the shape this guard fails closed on.
read_list() { # <label> <file> <yq-expression>
  local label="$1" file="$2" expr="$3" out
  out="$(yq -r "$expr" "$file" 2>/dev/null | grep -v '^null$' | sed '/^[[:space:]]*$/d' | sort -u)" ||
    die "could not read $label from '$file' — unparseable YAML, or the expression no longer matches"
  [ -n "$out" ] ||
    die "$label came back EMPTY in '$file'; refusing to compare an empty set, which would pass vacuously"
  printf '%s\n' "$out"
}

shape="$(yq -r '[.kind, .metadata.name,
  (.spec.matchConditions | length), .spec.matchConditions[0].name,
  (.spec.matchConstraints | keys | join("+"))] | join(" ")' "$policy_file" 2>/dev/null)" ||
  die "could not read the shape of '$policy_file' — unparseable YAML"
[ "$shape" = 'MutatingPolicy add-security-context 1 outside-excluded-namespaces resourceRules' ] ||
  die "'$policy_file' is not the policy this guard knows how to read (got '$shape'): something other than outside-excluded-namespaces may narrow its scope"

condition="$(yq -r '.spec.matchConditions[0].expression' "$policy_file")" ||
  die "could not read the outside-excluded-namespaces condition from '$policy_file'"
prefix="!(object.metadata.?namespace.orValue('') in ["
[[ "$condition" == "$prefix"*"])" && "${condition#"$prefix"}" != *"]"*"])" ]] ||
  die "outside-excluded-namespaces in '$policy_file' is no longer one plain list of namespaces"
unreached="$(printf '%s' "${condition#"$prefix"}" | sed 's/\])$//' | tr ',' '\n' |
  sed -n "s/^[[:space:]]*'\([a-z0-9-]*\)'[[:space:]]*\$/\1/p" | sort -u)"
# Every entry has to come through, or a name in another spelling would be dropped.
entries="$(printf '%s' "$condition" | tr -cd ',' | wc -c)"
[[ -n "$unreached" && "$(printf '%s\n' "$unreached" | wc -l)" -eq "$((entries + 1))" ]] ||
  die "could not read every namespace from outside-excluded-namespaces in '$policy_file'"

exception_not_in="$(read_list \
  'the exception NotIn namespace set' "$exception_file" \
  '.spec.match.namespaceSelector.matchExpressions[] | select(.key == "kubernetes.io/metadata.name" and .operator == "NotIn") | .values[]')" || exit 2

status=0

report_diff() { # <label> <left> <right> <left-name> <right-name>
  local only_left only_right
  only_left="$(comm -23 <(printf '%s\n' "$2") <(printf '%s\n' "$3"))"
  only_right="$(comm -13 <(printf '%s\n' "$2") <(printf '%s\n' "$3"))"
  [ -z "$only_left" ] && [ -z "$only_right" ] && return 0
  printf 'guard-pod-security-exception-scope: %s\n' "$1" >&2
  if [ -n "$only_left" ]; then
    printf '  only in %s:\n' "$4" >&2
    printf '%s\n' "$only_left" | sed 's/^/    - /' >&2
  fi
  if [ -n "$only_right" ]; then
    printf '  only in %s:\n' "$5" >&2
    printf '%s\n' "$only_right" | sed 's/^/    - /' >&2
  fi
  return 1
}

report_diff \
  'the exception no longer covers exactly the namespaces the mutation does not reach' \
  "$unreached" "$exception_not_in" \
  'the namespaces add-security-context leaves out' \
  "the exception's NotIn values" || status=1

if [ "$status" -ne 0 ]; then
  printf 'guard-pod-security-exception-scope: the exception and its compensating mutation have drifted; fix whichever side is wrong rather than widening the exception\n' >&2
  exit 1
fi

printf 'guard-pod-security-exception-scope: OK — %d namespace(s) unreached by the mutation, matched exactly by the exception\n' \
  "$(printf '%s\n' "$unreached" | wc -l | tr -d ' ')"
