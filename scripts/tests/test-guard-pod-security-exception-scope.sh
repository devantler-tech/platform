#!/usr/bin/env bash
#
# Pins guard-pod-security-exception-scope.sh in all THREE directions.
#
#   exit 0  the exception covers exactly the namespaces the mutation does not reach
#   exit 1  the two have drifted, in either direction
#   exit 2  the guard could not check — a missing file, a policy that changed shape, or
#           a list that came back empty
#
# The assertions that matter are not the happy path:
#
#   * A SECOND WAY TO NARROW THE POLICY. The guard reads one match condition. Another
#     condition or a selector would leave namespaces out behind its back.
#   * A LIST IT CANNOT READ IN FULL must never be compared in part.
#   * A VACUOUS PASS. An empty NotIn compared against anything must not read as
#     agreement, and an empty-vs-empty comparison must never be reported as OK.
#
# Every fixture is derived from the REAL files and mutates exactly one thing, so a
# failure can only be caused by the case it belongs to.

set -uo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
guard="$repo_root/scripts/guard-pod-security-exception-scope.sh"
policy_src="$repo_root/k8s/bases/infrastructure/cluster-policies/best-practices/add-security-context.yaml"
exception_src="$repo_root/k8s/bases/infrastructure/cluster-security-exceptions/pod-security-mutations.yaml"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

failures=0
assertions=0

run_guard() { # <policy> <exception>
  if GUARD_OUT="$("$guard" "$1" "$2" 2>&1)"; then
    GUARD_RC=0
  else
    GUARD_RC=$?
  fi
}

assert_rc() { # <label> <expected> <actual>
  assertions=$((assertions + 1))
  if [ "$2" = "$3" ]; then
    printf '  ok   %s (exit %s)\n' "$1" "$3"
  else
    printf '  FAIL %s: expected exit %s, got %s\n' "$1" "$2" "$3"
    printf '%s\n' "$GUARD_OUT" | sed 's/^/       | /'
    failures=$((failures + 1))
  fi
}

assert_mentions() { # <label> <needle>
  assertions=$((assertions + 1))
  if grep -Fq -- "$2" <<<"$GUARD_OUT"; then
    printf '  ok   %s (names %s)\n' "$1" "$2"
  else
    printf '  FAIL %s: output does not name %s\n' "$1" "$2"
    printf '%s\n' "$GUARD_OUT" | sed 's/^/       | /'
    failures=$((failures + 1))
  fi
}

# A fixture that failed to BUILD is the trap that makes an ablation look clean: the
# file is unchanged, the guard passes, and the assertion reads as robustness. Every
# fixture below is therefore diffed against its source and must actually differ.
assert_fixture_changed() { # <label> <src> <fixture>
  assertions=$((assertions + 1))
  if cmp -s "$2" "$3"; then
    printf '  FAIL %s: fixture is byte-identical to its source, so this case never ran\n' "$1"
    failures=$((failures + 1))
    return 1
  fi
  printf '  ok   %s (fixture built)\n' "$1"
  return 0
}

printf 'guard-pod-security-exception-scope\n'

# --------------------------------------------------------------- the real tree --
run_guard "$policy_src" "$exception_src"
assert_rc 'the committed tree agrees' 0 "$GUARD_RC"
assert_mentions 'reports the unreached count' '11 namespace(s) unreached'

# cert-manager and keda keep the user of their image, but the policy does reach them.
for ns in cert-manager keda; do
  assertions=$((assertions + 1))
  if grep -Fq -- "$ns" <<<"$GUARD_OUT"; then
    printf '  FAIL image users: %s was reported as a difference\n' "$ns"
    failures=$((failures + 1))
  else
    printf '  ok   image users: %s not reported\n' "$ns"
  fi
done

# ------------------------------------------------- drift: mutation side gains a ns --
fixture="$scratch/policy-extra-exclusion.yaml"
yq '.spec.matchConditions[0].expression |= sub("'"'velero'"'"; "'"'velero', 'guard-fixture-added-to-mutation'"'")' \
  "$policy_src" >"$fixture"
if assert_fixture_changed 'mutation-gains-a-namespace' "$policy_src" "$fixture"; then
  run_guard "$fixture" "$exception_src"
  assert_rc 'a namespace excluded by the mutation but absent from the exception fails' 1 "$GUARD_RC"
  assert_mentions 'names the added namespace' 'guard-fixture-added-to-mutation'
fi

# ------------------------------------------ drift: mutation drops a ns, exception keeps it --
fixture="$scratch/policy-dropped-exclusion.yaml"
yq '.spec.matchConditions[0].expression |= sub("'"'velero', "'"; "")' \
  "$policy_src" >"$fixture"
if assert_fixture_changed 'mutation-drops-a-namespace' "$policy_src" "$fixture"; then
  run_guard "$fixture" "$exception_src"
  assert_rc 'a namespace the mutation now reaches but the exception still excludes fails' 1 "$GUARD_RC"
  assert_mentions 'names the dropped namespace' 'velero'
fi

# ------------------------------------------------ fail-closed: the policy changed shape --
uncheckable() { # <label> <yq expression> <needle>
  fixture="$scratch/policy-$1.yaml"
  yq "$2" "$policy_src" >"$fixture"
  if assert_fixture_changed "$1" "$policy_src" "$fixture"; then
    run_guard "$fixture" "$exception_src"
    assert_rc "$1 is uncheckable" 2 "$GUARD_RC"
    assert_mentions "$1 says why" "$3"
  fi
}
uncheckable second-condition '.spec.matchConditions += [{"name": "x", "expression": "true"}]' 'may narrow its scope'
uncheckable renamed-condition '.spec.matchConditions[0].name = "x"' 'may narrow its scope'
uncheckable no-conditions 'del(.spec.matchConditions)' 'may narrow its scope'
uncheckable namespace-selector '.spec.matchConstraints.namespaceSelector.matchLabels.x = "y"' 'may narrow its scope'
uncheckable excluded-rules '.spec.matchConstraints.excludeResourceRules = []' 'may narrow its scope'
uncheckable another-policy '.metadata.name = "x"' 'may narrow its scope'
uncheckable old-kind '.kind = "ClusterPolicy"' 'may narrow its scope'
uncheckable wider-condition '.spec.matchConditions[0].expression += " && true"' 'no longer one plain list'
uncheckable two-lists '.spec.matchConditions[0].expression |= sub("\]\)$"; "] || object.metadata.name in ['"'x'"'])")' 'no longer one plain list'
uncheckable empty-list '.spec.matchConditions[0].expression |= sub("\[.*\]"; "[]")' 'could not read every namespace'
uncheckable unreadable-entry '.spec.matchConditions[0].expression |= sub("'"'velero'"'"; "variables.velero")' 'could not read every namespace'

# ---------------------------------------------------- fail-closed: empty NotIn set --
fixture="$scratch/exception-empty-notin.yaml"
yq '(.spec.match.namespaceSelector.matchExpressions[] | select(.key == "kubernetes.io/metadata.name" and .operator == "NotIn") | .values) = []' \
  "$exception_src" >"$fixture"
if assert_fixture_changed 'exception-empty-notin' "$exception_src" "$fixture"; then
  run_guard "$policy_src" "$fixture"
  assert_rc 'an empty NotIn is UNCHECKABLE, never a vacuous pass' 2 "$GUARD_RC"
fi

# -------------------------------------------- fail-closed: the NotIn expression moved --
fixture="$scratch/exception-operator-changed.yaml"
yq '(.spec.match.namespaceSelector.matchExpressions[] | select(.operator == "NotIn") | .operator) = "In"' \
  "$exception_src" >"$fixture"
if assert_fixture_changed 'exception-operator-changed' "$exception_src" "$fixture"; then
  run_guard "$policy_src" "$fixture"
  assert_rc 'a NotIn that became In is UNCHECKABLE' 2 "$GUARD_RC"
fi

# ------------------------------------------------------- fail-closed: unreadable input --
printf 'this: [is: not: valid: yaml\n' >"$scratch/broken.yaml"
run_guard "$scratch/broken.yaml" "$exception_src"
assert_rc 'unparseable policy is exit 2' 2 "$GUARD_RC"

run_guard "$scratch/does-not-exist.yaml" "$exception_src"
assert_rc 'a missing policy file is exit 2' 2 "$GUARD_RC"
assert_mentions 'says the file is missing' 'not found'

run_guard "$policy_src" "$scratch/does-not-exist.yaml"
assert_rc 'a missing exception file is exit 2' 2 "$GUARD_RC"

printf '\n%d assertion(s), %d failure(s)\n' "$assertions" "$failures"
[ "$failures" -eq 0 ]
