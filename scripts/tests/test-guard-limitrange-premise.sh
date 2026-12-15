#!/usr/bin/env bash
#
# Pins the LimitRange-premise guard's verdict in all THREE directions.
#
# The guard's job is to make a suppression that rests on "a LimitRange supplies
# this at admission" impossible to keep in an overlay that ships no such
# LimitRange. The cases that matter are therefore:
#
#   exit 1  the premise is invoked, and the overlay shipping the file has no
#           LimitRange in that namespace — the real defect
#   exit 0  the premise is invoked and the overlay DOES ship one, INCLUDING when
#           the LimitRange is reached through a nested kustomization rather than
#           named directly (the graph step the bad inference skipped)
#   exit 2  the guard could not check — missing root, unparseable kustomization,
#           or a premised skip on a resource that states no namespace
#
# Two of these are anti-vacuity cases rather than behaviours: a tree with no
# premised suppression, and a suppression whose reason is about something else,
# must both come back clean WITHOUT being reported as "checked". A matcher that
# silently matched nothing would otherwise be indistinguishable from a healthy
# tree — which is the same failure the guard itself exists to prevent.
#
# Every fixture carries its OWN provider name, filename and namespace, so an
# assertion can only be satisfied by the case it belongs to.

set -uo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
guard="$repo_root/scripts/guard-limitrange-premise.sh"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

failures=0
assertions=0

run_guard() { # <root> [<trivyignore>]
  # Capture the status with `if` rather than toggling `set -e`: this file runs under
  # `set -uo pipefail` with NO errexit, so `set -e` here would ENABLE a mode the script
  # never had and let a later setup failure kill the run instead of being reported
  # through the assertion summary.
  if GUARD_OUT="$("$guard" "$@" 2>&1)"; then
    GUARD_RC=0
  else
    GUARD_RC=$?
  fi
}

# A LimitRange base, shared in shape by every fixture that has one.
make_limitrange_base() { # <root> <namespace>
  mkdir -p "$1/bases/limit-ranges"
  cat >"$1/bases/limit-ranges/kustomization.yaml" <<YAML
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - range.yaml
YAML
  cat >"$1/bases/limit-ranges/range.yaml" <<YAML
apiVersion: v1
kind: LimitRange
metadata:
  name: default-limitrange
  namespace: $2
spec:
  limits:
    - type: Container
      default:
        cpu: "2"
YAML
}

# The Flux layer roots the guard seeds its walk from. Every fixture needs these:
# the guard reads clusters/base rather than hardcoding the layers, so a tree with
# no layer definition is "cannot determine what is deployed" (exit 2), not clean.
# Only the `infrastructure` layer is declared here because that is the path every
# fixture's provider overlay lives at; `bootstrap` is deliberately included with a
# cluster-scoped path so the fixtures also pin that a NON-provider layer is skipped
# rather than having a provider name substituted into it.
make_layer_roots() { # <root>
  mkdir -p "$1/clusters/base"
  cat >"$1/clusters/base/flux-kustomization-infrastructure.yaml" <<YAML
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: infrastructure
spec:
  path: providers/__PROVIDER__/infrastructure
YAML
  cat >"$1/clusters/base/flux-kustomization-bootstrap.yaml" <<YAML
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: bootstrap
spec:
  path: clusters/__CLUSTER__/bootstrap
YAML
}

# One provider shipping one annotated workload. <extra> is spliced into the
# overlay's resource list, so neighbouring cases differ in exactly one line.
make_provider() { # <root> <provider> <workload-basename> <namespace> <skip-reason> <extra-resource>
  local root=$1 prov=$2 base=$3 ns=$4 reason=$5 extra=$6
  make_layer_roots "$root"
  mkdir -p "$root/providers/$prov/infrastructure"
  {
    printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n'
    printf '  - %s.yaml\n' "$base"
    [ -n "$extra" ] && printf '  - %s\n' "$extra"
  } >"$root/providers/$prov/infrastructure/kustomization.yaml"
  cat >"$root/providers/$prov/infrastructure/$base.yaml" <<YAML
apiVersion: apps/v1
kind: Deployment
metadata:
  name: $base
  namespace: $ns
  annotations:
    checkov.io/skip1: "$reason"
spec:
  replicas: 1
YAML
}

expect() { # <case> <expected-rc> <root> [<needle>] [<trivyignore>]
  local case_name=$1 want=$2 root=$3 needle=${4-}
  assertions=$((assertions + 1))
  run_guard "$root" ${5+"$5"}
  if [ "$GUARD_RC" -ne "$want" ]; then
    printf 'FAIL %s: expected exit %s, got %s\n%s\n' "$case_name" "$want" "$GUARD_RC" "$GUARD_OUT" >&2
    failures=$((failures + 1))
    return
  fi
  if [ -n "$needle" ] && ! printf '%s' "$GUARD_OUT" | grep -qF -- "$needle"; then
    printf 'FAIL %s: exit %s was right, but the report never named %s\n%s\n' \
      "$case_name" "$want" "$needle" "$GUARD_OUT" >&2
    failures=$((failures + 1))
    return
  fi
  printf 'ok   %s (exit %s)\n' "$case_name" "$want"
}

# --- 1. THE DEFECT: premise invoked, overlay ships no LimitRange -------------
missing="$scratch/missing"
make_provider "$missing" local-without-range-provider unshielded-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" ""
make_limitrange_base "$missing" kube-system # present in the tree, but NOT referenced
expect 'premise-without-limitrange-fails' 1 "$missing" 'unshielded-dns'

# The report must name the overlay that lacks it, not merely the file: the fix
# lives in the kustomization, not in the annotated workload.
run_guard "$missing"
assertions=$((assertions + 1))
if printf '%s' "$GUARD_OUT" | grep -qF 'local-without-range-provider' && printf '%s' "$GUARD_OUT" | grep -qF 'kube-system'; then
  printf 'ok   failure-report-names-provider-and-namespace\n'
else
  printf 'FAIL failure-report-names-provider-and-namespace\n%s\n' "$GUARD_OUT" >&2
  failures=$((failures + 1))
fi

# --- 2. THE FIX: same tree, overlay now references the base -----------------
shipped="$scratch/shipped"
make_provider "$shipped" hosted-with-range-provider shielded-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" \
  "../../../bases/limit-ranges/"
make_limitrange_base "$shipped" kube-system
expect 'premise-with-limitrange-passes' 0 "$shipped" 'shielded-dns'

# --- 3. The LimitRange reached only through a NESTED kustomization ----------
# The whole defect was an inference about reachability, so a guard that only
# looked one level deep would reproduce it.
nested="$scratch/nested"
make_provider "$nested" nested-range-provider deep-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" \
  "../../../bases/aggregate/"
make_limitrange_base "$nested" kube-system
mkdir -p "$nested/bases/aggregate"
cat >"$nested/bases/aggregate/kustomization.yaml" <<YAML
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../limit-ranges/
YAML
expect 'limitrange-reached-through-nested-base' 0 "$nested" 'deep-dns'

# --- 4. WRONG NAMESPACE: a LimitRange that does not cover this resource -----
# Shipping *a* LimitRange is not the claim; shipping one into the annotated
# resource's namespace is.
wrong_namespace_case="$scratch/wrong_namespace_case"
make_provider "$wrong_namespace_case" different-namespace-provider misplaced-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" \
  "../../../bases/limit-ranges/"
make_limitrange_base "$wrong_namespace_case" some-other-namespace
expect 'limitrange-in-another-namespace-fails' 1 "$wrong_namespace_case" 'misplaced-dns'

# --- 5. ANTI-VACUITY: a skip whose reason is about something else -----------
unrelated="$scratch/unrelated"
make_provider "$unrelated" unrelated-reason-provider plain-dns kube-system \
  "CKV_K8S_38=CoreDNS resolves cluster DNS by watching Services via the API server" ""
expect 'unrelated-skip-is-not-matched' 0 "$unrelated" 'no suppression'

# --- 6. ANTI-VACUITY: no suppression at all --------------------------------
bare="$scratch/bare"
make_layer_roots "$bare"
mkdir -p "$bare/providers/bare-workload-provider/infrastructure"
cat >"$bare/providers/bare-workload-provider/infrastructure/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: []
YAML
expect 'empty-tree-reports-nothing-checked' 0 "$bare" 'no suppression'

# --- 7. COULD-NOT-CHECK: unparseable kustomization -------------------------
broken="$scratch/broken"
make_provider "$broken" invalid-kustomization-provider broken-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" ""
printf 'resources: [ this is not\n  valid: yaml: at all\n' \
  >"$broken/providers/invalid-kustomization-provider/infrastructure/kustomization.yaml"
expect 'unparseable-kustomization-is-exit-2' 2 "$broken" 'invalid-kustomization-provider'

# --- 8. COULD-NOT-CHECK: no providers directory ----------------------------
missing_providers_case="$scratch/missing_providers_case"
mkdir -p "$missing_providers_case/bases"
expect 'missing-providers-dir-is-exit-2' 2 "$missing_providers_case" 'providers'

# --- 9. COULD-NOT-CHECK: premised skip on a namespace-less resource --------
missing_namespace_case="$scratch/missing_namespace_case"
make_layer_roots "$missing_namespace_case"
mkdir -p "$missing_namespace_case/providers/missing-namespace-provider/infrastructure"
cat >"$missing_namespace_case/providers/missing-namespace-provider/infrastructure/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - namespaceless.yaml
YAML
cat >"$missing_namespace_case/providers/missing-namespace-provider/infrastructure/namespaceless.yaml" <<'YAML'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: namespaceless
  annotations:
    checkov.io/skip1: "CKV_K8S_11=the default-limitrange supplies the CPU limit at admission"
spec:
  replicas: 1
YAML
expect 'premised-skip-without-namespace-is-exit-2' 2 "$missing_namespace_case" 'namespaceless'

# --- 10. COULD-NOT-CHECK: a reachable LimitRange candidate that will not parse ---
# A parse failure is an inability to check. Skipping it would let the file contribute
# no namespace, and the guard would then report a DEFINITE premise violation over input
# it could not read — a wrong verdict, not a missing one.
invalid_range_case="$scratch/invalid_range_case"
make_provider "$invalid_range_case" invalid-range-provider unparseable-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" \
  "../../../bases/limit-ranges/"
make_limitrange_base "$invalid_range_case" kube-system
printf 'apiVersion: v1\nkind: [ LimitRange\n  bad: yaml: here\n' >"$invalid_range_case/bases/limit-ranges/range.yaml"
expect 'unparseable-reachable-limitrange-is-exit-2' 2 "$invalid_range_case" 'range.yaml'

# --- 11. COULD-NOT-CHECK: a kustomize namespace transformer -----------------
# `namespace:` rewrites every resource below it, so the namespace read from the file is
# no longer the one that must match. The guard refuses rather than comparing the wrong one.
namespace_transformer_case="$scratch/namespace_transformer_case"
make_provider "$namespace_transformer_case" namespace-transformer-provider transformed-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" \
  "../../../bases/limit-ranges/"
make_limitrange_base "$namespace_transformer_case" kube-system
printf 'namespace: somewhere-else\n' >>"$namespace_transformer_case/providers/namespace-transformer-provider/infrastructure/kustomization.yaml"
expect 'namespace-transformer-is-exit-2' 2 "$namespace_transformer_case" 'namespace transformer'

# --- 12. An ABSOLUTE resources entry still resolves to the file it names ------
# `canonicalize` joins every entry onto the naming kustomization's directory. An entry
# that is already absolute must not be joined — the combined path names nothing, the graph
# walk misses the LimitRange it does reach, and the guard reports a premise violation that
# is not there. That is a FALSE exit 1: the most expensive verdict this guard can give,
# because it fails a build over a suppression that is in fact well-founded.
absolute_entry_case="$scratch/absolute_entry_case"
make_provider "$absolute_entry_case" absolute-entry-provider absolute-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" \
  "$scratch/absolute_entry_case/bases/limit-ranges/"
make_limitrange_base "$absolute_entry_case" kube-system
expect 'absolute-resources-entry-resolves' 0 "$absolute_entry_case" 'absolute-dns'

# --- 13. A MULTI-DOCUMENT file resolves the namespace PER DOCUMENT -----------
# `values` is read from every document in the file, but the namespace was taken from
# the FIRST one. A file whose annotated document is not document 0 — the ordinary shape
# of an operator bundle, and already the shape of cdi-operator.yaml and
# kubevirt-operator.yaml in this repo — is then checked against the wrong namespace, or
# against no namespace at all when document 0 states none. Both readings are wrong about
# a file the guard reports as checked.
#
# Here document 0 is a namespaceless cluster-scoped object and the annotated Deployment
# in document 1 states `multidoc-ns`, where the LimitRange is shipped. The correct
# verdict is exit 0.
multidoc="$scratch/multidoc"
make_layer_roots "$multidoc"
mkdir -p "$multidoc/providers/multi-document-provider/infrastructure"
{
  printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n'
  printf '  - bundle-dns.yaml\n'
  printf '  - %s\n' "$multidoc/bases/limit-ranges/"
} >"$multidoc/providers/multi-document-provider/infrastructure/kustomization.yaml"
cat >"$multidoc/providers/multi-document-provider/infrastructure/bundle-dns.yaml" <<'YAML'
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: bundle-dns-reader
rules: []
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: bundle-dns
  namespace: multidoc-ns
  annotations:
    checkov.io/skip1: "CKV_K8S_11=the multidoc-ns default-limitrange supplies the CPU limit at admission"
spec:
  replicas: 1
YAML
make_limitrange_base "$multidoc" multidoc-ns
expect 'multidoc-namespace-resolves-per-document' 0 "$multidoc" 'bundle-dns'

# --- 14. A LimitRange that supplies no default CPU does NOT satisfy the premise ---
# The suppressed control is CKV_K8S_11 ("CPU limits should be set") and the reason
# says the limit arrives at admission. Only `.spec.limits[].default.cpu` makes that
# true: a range carrying only `defaultRequest`, only `max`, or only a memory default
# leaves admission supplying no CPU limit at all, so the suppression is unfounded
# while a namespace-only check still calls it satisfied. That is the fail-open this
# guard exists to prevent, one field in.
capless="$scratch/capless"
make_provider "$capless" missing-cpu-limit-provider capless-dns capless-ns \
  'CKV_K8S_11=the capless-ns default-limitrange supplies the CPU limit at admission' \
  '../../../bases/limit-ranges/'
mkdir -p "$capless/bases/limit-ranges"
cat >"$capless/bases/limit-ranges/kustomization.yaml" <<YAML
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - range.yaml
YAML
cat >"$capless/bases/limit-ranges/range.yaml" <<YAML
apiVersion: v1
kind: LimitRange
metadata:
  name: default-limitrange
  namespace: capless-ns
spec:
  limits:
    - type: Container
      defaultRequest:
        cpu: 15m
      max:
        memory: 1Gi
YAML
expect 'limitrange-without-default-cpu-fails' 1 "$capless" 'capless-dns'
# --- 16. THE DEFECT THIS FIX CLOSES: a LimitRange in an UNREFERENCED subtree ---
# The overlay ships the annotated workload but does NOT reference limit-ranges/.
# `find` reaches that subtree's kustomization.yaml, the Flux layer graph does not.
# Seeding from `find` therefore credited the provider with a LimitRange it never
# deploys and PASSED — a fail-open suppression. Seeded from the layer root, the
# subtree is correctly invisible and the premise is reported as unshielded.
unreferenced_subtree_case="$scratch/unreferenced_subtree_case"
make_provider "$unreferenced_subtree_case" unreferenced-subtree-provider orphan-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" ""
mkdir -p "$unreferenced_subtree_case/providers/unreferenced-subtree-provider/infrastructure/opt-in"
cat >"$unreferenced_subtree_case/providers/unreferenced-subtree-provider/infrastructure/opt-in/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - range.yaml
YAML
cat >"$unreferenced_subtree_case/providers/unreferenced-subtree-provider/infrastructure/opt-in/range.yaml" <<'YAML'
apiVersion: v1
kind: LimitRange
metadata:
  name: default-limitrange
  namespace: kube-system
spec:
  limits:
    - type: Container
      default:
        cpu: "2"
YAML
expect 'unreferenced-subtree-limitrange-does-not-shield' 1 "$unreferenced_subtree_case" 'orphan-dns'

# --- 17. THE PAIRED CONTROL: the SAME subtree, now REFERENCED, does shield ----
# Differs from case 16 in exactly one line — the overlay's `resources:` entry — so
# a pass here can only be attributed to reachability, not to the fixture shape.
referenced_subtree_case="$scratch/referenced_subtree_case"
make_provider "$referenced_subtree_case" referenced-subtree-provider adopted-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" "opt-in"
mkdir -p "$referenced_subtree_case/providers/referenced-subtree-provider/infrastructure/opt-in"
cat >"$referenced_subtree_case/providers/referenced-subtree-provider/infrastructure/opt-in/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - range.yaml
YAML
cat >"$referenced_subtree_case/providers/referenced-subtree-provider/infrastructure/opt-in/range.yaml" <<'YAML'
apiVersion: v1
kind: LimitRange
metadata:
  name: default-limitrange
  namespace: kube-system
spec:
  limits:
    - type: Container
      default:
        cpu: "2"
YAML
expect 'referenced-subtree-limitrange-does-shield' 0 "$referenced_subtree_case" 'adopted-dns'

# --- 18. COULD-NOT-CHECK: no Flux layer definitions to seed from -------------
# Without clusters/base the guard cannot know which paths a provider deploys.
# That must be exit 2, never a clean 0: an unknown deployment surface and a clean
# tree would otherwise be indistinguishable — the property this guard's header
# calls out explicitly.
missing_layer_case="$scratch/missing_layer_case"
make_provider "$missing_layer_case" missing-layer-provider blind-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" ""
rm -rf "$missing_layer_case/clusters"
expect 'missing-layer-definitions-is-exit-2' 2 "$missing_layer_case" 'flux-kustomization'

# --- 19. A CLUSTER-SCOPED layer (bootstrap) also shields ---------------------
# The bootstrap layer root is `clusters/__CLUSTER__/bootstrap`, not
# `providers/__PROVIDER__/...`, yet it reaches a provider overlay one hop in. The
# guard skipped every cluster-scoped layer, so a LimitRange shipped there was
# invisible and its premised suppression was reported as unshielded — a FALSE
# violation that fails the build on correct work (#3271).
boot="$scratch/boot"
make_provider "$boot" bootstrap-source-provider boot-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" ""
mkdir -p "$boot/clusters/one/bootstrap" "$boot/providers/bootstrap-source-provider/bootstrap/limit-ranges"
cat >"$boot/clusters/one/bootstrap/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../../../providers/bootstrap-source-provider/bootstrap
YAML
cat >"$boot/providers/bootstrap-source-provider/bootstrap/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - limit-ranges/
YAML
cat >"$boot/providers/bootstrap-source-provider/bootstrap/limit-ranges/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - range.yaml
YAML
cat >"$boot/providers/bootstrap-source-provider/bootstrap/limit-ranges/range.yaml" <<'YAML'
apiVersion: v1
kind: LimitRange
metadata:
  name: default-limitrange
  namespace: kube-system
spec:
  limits:
    - type: Container
      default:
        cpu: "2"
YAML
expect 'bootstrap-layer-limitrange-does-shield' 0 "$boot" 'boot-dns'

# --- 20. THE PAIRED FAIL-OPEN CONTROL: another provider's bootstrap does NOT --
# Widening to cluster-scoped layers is only safe if a cluster root seeds the ONE
# provider its own graph reaches. Seeding every cluster into every provider would
# let one provider's LimitRange satisfy another's suppression — fail-OPEN, the
# direction this guard exists to avoid. Differs from case 19 in exactly one line:
# the cluster tree points at `separate-bootstrap-provider`, while the suppression is `bootstrap-source-provider`'s.
other_provider_bootstrap_case="$scratch/other_provider_bootstrap_case"
make_provider "$other_provider_bootstrap_case" bootstrap-source-provider lonely-dns kube-system \
  "CKV_K8S_11=the kube-system default-limitrange supplies the CPU limit at admission" ""
mkdir -p "$other_provider_bootstrap_case/clusters/one/bootstrap" "$other_provider_bootstrap_case/providers/separate-bootstrap-provider/bootstrap/limit-ranges"
cat >"$other_provider_bootstrap_case/clusters/one/bootstrap/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../../../providers/separate-bootstrap-provider/bootstrap
YAML
cat >"$other_provider_bootstrap_case/providers/separate-bootstrap-provider/bootstrap/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - limit-ranges/
YAML
cat >"$other_provider_bootstrap_case/providers/separate-bootstrap-provider/bootstrap/limit-ranges/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - range.yaml
YAML
cat >"$other_provider_bootstrap_case/providers/separate-bootstrap-provider/bootstrap/limit-ranges/range.yaml" <<'YAML'
apiVersion: v1
kind: LimitRange
metadata:
  name: default-limitrange
  namespace: kube-system
spec:
  limits:
    - type: Container
      default:
        cpu: "2"
YAML
expect 'other-providers-bootstrap-limitrange-does-not-shield' 1 "$other_provider_bootstrap_case" 'lonely-dns'

# --- 21-28. THE SAME PREMISE AS A TRIVY DISPOSITION (#3272) -------------------
# A `.trivyignore.yaml` entry opts in with the `[limitrange-premise]` statement marker. Each
# fixture here is a repository root holding k8s/ and the ignore file beside it, and its
# workload carries NO checkov annotation, so only the trivy entry can make the guard check it.
make_trivy_case() { # <case-root> <provider> <workload-basename> <namespace> <extra-resource> <entries-yaml>
  local case_root=$1 prov=$2 base=$3 ns=$4 extra=$5 entries=$6 root="$1/k8s"
  make_layer_roots "$root"
  mkdir -p "$root/providers/$prov/infrastructure"
  {
    printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n'
    printf '  - %s.yaml\n' "$base"
    [ -n "$extra" ] && printf '  - %s\n' "$extra"
  } >"$root/providers/$prov/infrastructure/kustomization.yaml"
  cat >"$root/providers/$prov/infrastructure/$base.yaml" <<YAML
apiVersion: apps/v1
kind: Deployment
metadata:
  name: $base
  namespace: $ns
spec:
  replicas: 1
YAML
  printf 'misconfigurations:\n%s\n' "$entries" >"$case_root/.trivyignore.yaml"
}

premised_entry() { # <paths-yaml-lines>
  printf '  - id: KSV-0011\n'
  [ -n "$1" ] && printf '    paths:\n%s\n' "$1"
  printf '    statement: >-\n      [limitrange-premise] The kube-system default-limitrange supplies the CPU limit at admission.\n'
}

# 21. THE DEFECT: a premised trivy entry in an overlay that ships no LimitRange. Before the
# guard read .trivyignore.yaml this tree passed with nothing checked.
t_missing="$scratch/t-missing"
make_trivy_case "$t_missing" trivy-without-range-provider trivy-unshielded kube-system "" \
  "$(premised_entry '      - k8s/providers/trivy-without-range-provider/infrastructure/trivy-unshielded.yaml')"
make_limitrange_base "$t_missing/k8s" kube-system # present in the tree, but NOT referenced
expect 'trivy-premise-without-limitrange-fails' 1 "$t_missing/k8s" '(trivy KSV-0011)'

# 22. THE FIX: the overlay references the LimitRange base.
t_shipped="$scratch/t-shipped"
make_trivy_case "$t_shipped" trivy-with-range-provider trivy-shielded kube-system "../../../bases/limit-ranges/" \
  "$(premised_entry '      - k8s/providers/trivy-with-range-provider/infrastructure/trivy-shielded.yaml')"
make_limitrange_base "$t_shipped/k8s" kube-system
expect 'trivy-premise-with-limitrange-passes' 0 "$t_shipped/k8s" 'trivy-shielded.yaml — provider trivy-with-range-provider'

# 23. NEGATIVE CONTROL: KSV-0039's statement discusses LimitRanges without resting on one,
# and its paths are unscoped. Without the marker it is not premise-bearing, so the tree is
# clean with nothing checked rather than demanding a LimitRange for every file.
t_ksv0039="$scratch/t-ksv0039"
make_trivy_case "$t_ksv0039" trivy-prose-provider trivy-prose kube-system "" "$(
  printf '  - id: KSV-0039\n    statement: >-\n'
  printf '      LimitRange is namespace-scoped but this check evaluates each file independently, including\n'
  printf '      resources that cannot carry a LimitRange and the LimitRange manifests themselves.\n'
)"
expect 'trivy-ksv0039-prose-is-not-premise-bearing' 0 "$t_ksv0039/k8s" 'no suppression'

# The marker only counts where it OPENS the statement: prose that names it, the way a
# statement explaining the marker does, must not opt the entry in.
t_named="$scratch/t-named"
make_trivy_case "$t_named" trivy-named-provider trivy-named kube-system "" "$(
  printf '  - id: KSV-0011\n    paths:\n      - k8s/providers/trivy-named-provider/infrastructure/trivy-named.yaml\n'
  printf '    statement: >-\n      Accepted upstream default. The [limitrange-premise] marker is not used here.\n'
)"
expect 'trivy-marker-named-in-prose-is-not-premise-bearing' 0 "$t_named/k8s" 'no suppression'

# 24. A GLOB is expanded the way trivy scopes the entry, not read as a literal path.
t_glob="$scratch/t-glob"
make_trivy_case "$t_glob" trivy-glob-provider trivy-globbed kube-system "" \
  "$(premised_entry '      - k8s/providers/*/infrastructure/**/*.yaml')"
expect 'trivy-glob-paths-are-expanded' 1 "$t_glob/k8s" 'trivy-globbed.yaml (trivy KSV-0011)'

# The same glob resolves where `shopt -s globstar` fails, as it does on bash 3.2 (still the
# macOS system bash). The exported function stands in for that bash in the guard's process.
# shellcheck disable=SC2329 # invoked by the guard's process, which imports it via export -f
shopt() {
  case " $* " in *' globstar '*) return 1 ;; esac
  builtin shopt "$@"
}
export -f shopt
expect 'trivy-glob-paths-are-expanded-without-globstar' 1 "$t_glob/k8s" 'trivy-globbed.yaml (trivy KSV-0011)'
unset -f shopt

# 25. COULD-NOT-CHECK: a premised entry that names no paths covers every file, and a
# premise holds per namespace.
trivy_without_paths_case="$scratch/t-no-path-list"
make_trivy_case "$trivy_without_paths_case" trivy-without-paths-provider trivy-everywhere kube-system "" "$(premised_entry '')"
expect 'trivy-premise-without-paths-is-exit-2' 2 "$trivy_without_paths_case/k8s" 'no paths'

# 26. COULD-NOT-CHECK: a path that matches no file leaves the premise unchecked.
trivy_without_matching_path_case="$scratch/t-without-matching-path"
make_trivy_case "$trivy_without_matching_path_case" trivy-unused-path-provider trivy-present kube-system "" \
  "$(premised_entry '      - k8s/providers/trivy-unused-path-provider/infrastructure/renamed.yaml')"
expect 'trivy-premise-path-matching-nothing-is-exit-2' 2 "$trivy_without_matching_path_case/k8s" 'matches no file'

# 27. COULD-NOT-CHECK: an entry whose paths reach no workload has no namespace to check.
trivy_without_workload_case="$scratch/t-without-workload"
make_trivy_case "$trivy_without_workload_case" trivy-without-workload-provider trivy-unused kube-system "" \
  "$(premised_entry '      - k8s/providers/trivy-without-workload-provider/infrastructure/kustomization.yaml')"
expect 'trivy-premise-reaching-no-workload-is-exit-2' 2 "$trivy_without_workload_case/k8s" 'matches no workload'

# 28. COULD-NOT-CHECK: an ignore file named explicitly must exist.
expect 'named-trivyignore-missing-is-exit-2' 2 "$t_shipped/k8s" 'trivyignore not found' "$scratch/no-such.yaml"

printf '\n%d assertion(s), %d failure(s)\n' "$assertions" "$failures"
[ "$failures" -eq 0 ] || exit 1
