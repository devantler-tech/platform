#!/usr/bin/env bash
# The first-party RBAC dispositions in .trivyignore.yaml rest on facts about how each role is
# BOUND and what it can do — not on the rules trivy reads. This test is what keeps those facts true.
#
# WHY THIS EXISTS
# trivy evaluates a ClusterRole's rules in isolation, so it reports every grant as cluster-wide.
# Four first-party roles are dispositioned in .trivyignore.yaml (#2990) because a fact outside the
# rules makes the grant safe:
#
#   tenant-base-edit  — aggregated into tenant-edit and bound ONLY by a namespace-scoped
#                       RoleBinding, so its secrets and networking grants cannot leave the tenant's
#                       own namespace.
#   cluster-reader    — its non-core rule uses resources ["*"], but every rule grants
#                       get/list/watch only, and the core ("") group enumerates its
#                       resources so Secrets are out of reach.
#   kro-*-rgd         — aggregated into a KRO controller that runs with rbac.mode `aggregation` and
#                       therefore holds no standing access of its own.
#
# Each of those is a PREMISE, and a disposition that outlives its premise is a silent hole: the
# finding stays suppressed while the reason for suppressing it has gone. Nothing else would fail —
# the scan still runs and the count does not move, which reads exactly like nothing happened.
#
# So this test asserts the premises, not the prose:
#   * no ClusterRoleBinding anywhere under k8s/ binds the tenant role (checked recursively, so a
#     binding nested inside a ResourceGraphDefinition template counts too);
#   * cluster-reader grants no verb outside get/list/watch, and its core-group rules never
#     wildcard resources or name secrets;
#   * KRO keeps rbac.mode `aggregation` and both RGD roles keep the aggregation label;
#   * each disposition stays scoped to its own file, never loses its paths key, and no pair beyond
#     the reviewed matrix appears.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly ignorefile="$repo_root/.trivyignore.yaml"

command -v yq >/dev/null 2>&1 || {
  printf 'yq is required to check the first-party RBAC disposition premises\n' >&2
  exit 1
}

readonly tenant_role='k8s/bases/infrastructure/cluster-roles/tenant-base-edit.yaml'
readonly reader_role='k8s/bases/infrastructure/cluster-roles/cluster-reader.yaml'
readonly kro_tenant='k8s/bases/infrastructure/resource-graph-definitions/tenant/cluster-role.yaml'
readonly kro_webapp='k8s/bases/infrastructure/resource-graph-definitions/webapp/cluster-role.yaml'
readonly kro_release='k8s/bases/infrastructure/controllers/kro/helm-release.yaml'
readonly kyverno_role='k8s/bases/infrastructure/controllers/kyverno/role.yaml'
readonly vault_config_role='k8s/bases/infrastructure/openbao/config/role.yaml'

status=0

# ---------------------------------------------------------------- structure --
# id:path pairs that must exist, each scoped to exactly that one file.
readonly pairs=(
  "KSV-0041:$tenant_role"
  "KSV-0056:$tenant_role"
  "KSV-0046:$reader_role"
  "KSV-0048:$tenant_role"
  "KSV-0049:$tenant_role"
  "KSV-0048:$kyverno_role"
  "KSV-0048:$kro_webapp"
  "KSV-0113:$vault_config_role"
)
for pair in "${pairs[@]}"; do
  check="${pair%%:*}"
  path="${pair#*:}"
  n="$(yq "[.misconfigurations[] | select(.id == \"$check\") | select((.paths // []) | contains([\"$path\"]))] | length" "$ignorefile" 2>/dev/null || printf '0')"
  if [ "${n:-0}" -lt 1 ]; then
    printf 'MISSING DISPOSITION: %s is not dispositioned for %s\n' "$check" "$path" >&2
    status=1
  fi
done

# The KRO pair is one entry covering both RGD roles.
kro_n="$(yq "[.misconfigurations[] | select(.id == \"KSV-0056\") | select((.paths // []) | contains([\"$kro_tenant\", \"$kro_webapp\"]))] | length" "$ignorefile" 2>/dev/null || printf '0')"
if [ "${kro_n:-0}" -lt 1 ]; then
  printf 'MISSING DISPOSITION: KSV-0056 does not cover both KRO RGD cluster roles\n' >&2
  status=1
fi

# No entry naming a first-party role may be unscoped, which would suppress it everywhere.
while IFS= read -r n; do
  if [ "${n:-1}" -eq 0 ]; then
    printf 'UNSCOPED SKIP: a first-party RBAC entry has no paths key\n' >&2
    status=1
  fi
done < <(yq '.misconfigurations[] | select(.id == "KSV-0041" or .id == "KSV-0046" or .id == "KSV-0048" or .id == "KSV-0049" or .id == "KSV-0056" or .id == "KSV-0113") | (.paths // []) | length' "$ignorefile")

# Nothing beyond the reviewed matrix. The check ids here are also dispositioned for the two vendored
# operator bundles, so those two paths are expected; ANY other first-party pair is an unreviewed
# suppression, and it must fail here rather than being noticed only if someone re-reads the file.
readonly reviewed_pairs=(
  "KSV-0041:$tenant_role"
  "KSV-0056:$tenant_role"
  "KSV-0056:$kro_tenant"
  "KSV-0056:$kro_webapp"
  "KSV-0046:$reader_role"
  "KSV-0048:$tenant_role"
  "KSV-0049:$tenant_role"
  "KSV-0048:$kyverno_role"
  "KSV-0048:$kro_webapp"
  "KSV-0113:$vault_config_role"
  # Premises asserted in section 6 below.
  "KSV-0113:k8s/bases/infrastructure/substrate/role.yaml"
  "KSV-0113:k8s/bases/apps/customer-identity/role.yaml"
  "KSV-0113:k8s/providers/hetzner/infrastructure/agents/shared/github-token/role.yaml"
  "KSV-0113:k8s/bases/infrastructure/github-credentials/crossplane/role.yaml"
  "KSV-0048:k8s/providers/hetzner/infrastructure/controllers/longhorn/role-kyverno-mutate-csi-sidecars.yaml"
  "KSV-0048:k8s/providers/hetzner/infrastructure/controllers/longhorn/role-kyverno-mutate-longhorn-csi-plugin.yaml"
  "KSV-0048:k8s/providers/hetzner/infrastructure/controllers/longhorn/role-kyverno-mutate-longhorn-engine-image.yaml"
  "KSV-0049:k8s/bases/infrastructure/controllers/prune-protected-orphan-alert/role.yaml"
  "KSV-0053:k8s/bases/apps/tenants/world-at-ruin/role-operator.yaml"
  # Premises asserted in section 7 below.
  "KSV-0048:k8s/bases/infrastructure/controllers/khoist/role.yaml"
  "KSV-0056:k8s/bases/infrastructure/controllers/khoist/role.yaml"
  "KSV-0113:k8s/bases/infrastructure/controllers/khoist/role.yaml"
)
while IFS= read -r pair; do
  [ -n "$pair" ] || continue
  known=0
  for rp in "${reviewed_pairs[@]}"; do
    if [ "$pair" = "$rp" ]; then
      known=1
      break
    fi
  done
  if [ "$known" -eq 0 ]; then
    printf 'UNREVIEWED DISPOSITION: %s is not one of the reviewed first-party verdicts\n' "$pair" >&2
    status=1
  fi
done < <(yq -N '.misconfigurations[] | select(.id == "KSV-0041" or .id == "KSV-0046" or .id == "KSV-0048" or .id == "KSV-0049" or .id == "KSV-0053" or .id == "KSV-0056" or .id == "KSV-0113" or .id == "KSV-0114") | .id + ":" + (.paths // [])[]' "$ignorefile")

# ----------------------------------------------------------------- premises --
# 1. The tenant role is never bound cluster-wide. Recursive, so a ClusterRoleBinding nested in an
#    RGD resource template is caught as well as a top-level one.
bindings=0
while IFS= read -r -d '' file; do
  found="$(yq -N "[.. | select(tag == \"!!map\") | select(.kind == \"ClusterRoleBinding\") | select((.roleRef.name // \"\") == \"tenant-edit\" or (.roleRef.name // \"\") == \"tenant-base-edit\")] | length" "$file" 2>/dev/null || printf '0')"
  # A multi-document file yields one count per document.
  for c in $found; do
    [ "${c:-0}" -gt 0 ] && bindings=$((bindings + c))
  done
done < <(find "$repo_root/k8s" -type f \( -name '*.yaml' -o -name '*.yml' \) -print0)
if [ "$bindings" -ne 0 ]; then
  printf 'PREMISE BROKEN: %d ClusterRoleBinding(s) bind the tenant role; the KSV-0041/KSV-0056 dispositions on %s assume namespace-scoped RoleBindings only\n' "$bindings" "$tenant_role" >&2
  status=1
fi

# The tenant disposition also claims the role cannot exec into the pods it manages. That is an
# asserted fact like any other, so it is checked rather than trusted: adding pods/exec (or any
# exec-family subresource) would let a namespace-admin grant reach into running containers, and
# would silently falsify the statement while the finding stayed suppressed.
while IFS= read -r res; do
  [ -n "$res" ] || continue
  case "$res" in
    pods/exec | pods/attach | pods/portforward | pods/proxy | services/proxy | */exec | */attach)
      printf 'PREMISE BROKEN: %s grants %s; the KSV-0048/KSV-0049 dispositions state the role omits the exec-family subresources\n' "$tenant_role" "$res" >&2
      status=1
      ;;
  esac
done < <(yq -N '.. | select(tag == "!!map") | select(.kind == "ClusterRole") | select(.metadata.name == "tenant-base-edit") | .rules[].resources[]' "$repo_root/$tenant_role")
# 2. cluster-reader stays read-only.
while IFS= read -r verb; do
  [ -n "$verb" ] || continue
  case "$verb" in
    get | list | watch) ;;
    *)
      printf 'PREMISE BROKEN: cluster-reader grants verb %s; the KSV-0046 disposition assumes get/list/watch only\n' "$verb" >&2
      status=1
      ;;
  esac
done < <(yq -N '.. | select(tag == "!!map") | select(.kind == "ClusterRole") | select(.metadata.name == "cluster-reader") | .rules[].verbs[]' "$repo_root/$reader_role")

# 2b. cluster-reader's CORE-group rules stay resource-enumerated.
#     Read-only is necessary but NOT sufficient: KSV-0046 is about breadth, and a get/list/watch
#     grant on core `secrets` would read every Secret in the cluster while passing check 2 above.
#     The protection is that the core ("") group enumerates its resources instead of wildcarding —
#     so assert exactly that, rather than trusting the prose. Non-core groups may wildcard
#     resources; the core group is where Secrets live.
while IFS= read -r rule; do
  [ -n "$rule" ] || continue
  groups="${rule%%|*}"
  resources="${rule#*|}"
  core=0
  old_ifs="$IFS"
  set -f # a resource may literally be "*"; without this, word-splitting globs it away
  IFS=','
  for g in $groups; do
    [ -z "$g" ] && core=1
  done
  # A rule whose apiGroups list is exactly [""] joins to the empty string, so the loop above sees
  # no fields at all; catch that case explicitly.
  [ -z "$groups" ] && core=1
  for r in $resources; do
    if [ "$core" -eq 1 ] && { [ "$r" = '*' ] || [ "$r" = 'secrets' ]; }; then
      IFS="$old_ifs"
      printf 'PREMISE BROKEN: cluster-reader grants core-group resource %s; the KSV-0046 disposition assumes the core group enumerates resources so Secrets stay out of reach\n' "$r" >&2
      status=1
      IFS=','
    fi
  done
  IFS="$old_ifs"
  set +f
done < <(yq -N '.. | select(tag == "!!map") | select(.kind == "ClusterRole") | select(.metadata.name == "cluster-reader") | .rules[] | ((.apiGroups // []) | join(",")) + "|" + ((.resources // []) | join(","))' "$repo_root/$reader_role")

# 3. KRO holds no standing access, and both RGD roles are aggregated into it.
mode="$(yq -N '.spec.values.rbac.mode // ""' "$repo_root/$kro_release" 2>/dev/null || printf '')"
if [ "$mode" != "aggregation" ]; then
  printf 'PREMISE BROKEN: KRO rbac.mode is %s, not aggregation; the KSV-0056 disposition on the RGD roles assumes the controller has no standing access\n' "${mode:-unset}" >&2
  status=1
fi
for role in "$kro_tenant" "$kro_webapp"; do
  label="$(yq -N '.metadata.labels["rbac.kro.run/aggregate-to-controller"] // ""' "$repo_root/$role" 2>/dev/null || printf '')"
  if [ "$label" != "true" ]; then
    printf 'PREMISE BROKEN: %s no longer carries the KRO aggregation label\n' "$role" >&2
    status=1
  fi
done

# 4. The Kyverno background-controller grant stays a namespaced, resourceNames-pinned Role.
#    The KSV-0048 disposition on it rests on three separable facts, so assert each: it is a Role
#    (not a ClusterRole), it lives in the umami namespace, and every rule is pinned to the one
#    generated Deployment with a verb set that cannot create or destroy a workload. Widening any
#    one of them — a missing resourceNames, an added `create`, a promotion to ClusterRole — turns
#    this into write access over arbitrary workload pod templates, which is exactly what the
#    role's own header warns about.
kyverno_kind="$(yq -N '.kind // ""' "$repo_root/$kyverno_role" 2>/dev/null || printf '')"
if [ "$kyverno_kind" != "Role" ]; then
  printf 'PREMISE BROKEN: %s is a %s, not a namespaced Role; the KSV-0048 disposition assumes it cannot leave the umami namespace\n' "$kyverno_role" "${kyverno_kind:-unset}" >&2
  status=1
fi
kyverno_ns="$(yq -N '.metadata.namespace // ""' "$repo_root/$kyverno_role" 2>/dev/null || printf '')"
if [ "$kyverno_ns" != "umami" ]; then
  printf 'PREMISE BROKEN: %s is namespaced to %s, not umami\n' "$kyverno_role" "${kyverno_ns:-unset}" >&2
  status=1
fi
# The grant is ONE rule over apps/deployments and nothing else. Without this, a rule pinned to the
# same resourceNames but naming statefulsets — or a second rule entirely — satisfies every check
# below while reaching a different workload kind.
kyverno_rules="$(yq -N '.rules | length' "$repo_root/$kyverno_role" 2>/dev/null || printf '0')"
if [ "${kyverno_rules:-0}" -ne 1 ]; then
  printf 'PREMISE BROKEN: %s declares %s rules; the KSV-0048 disposition assumes exactly one\n' "$kyverno_role" "${kyverno_rules:-unset}" >&2
  status=1
fi
while IFS= read -r shape; do
  if [ "$shape" != "apps/deployments" ]; then
    printf 'PREMISE BROKEN: a rule in %s targets [%s], not apps/deployments; the KSV-0048 disposition assumes the one generated Deployment\n' "$kyverno_role" "${shape:-<empty>}" >&2
    status=1
  fi
done < <(yq -N '.rules[] | ((.apiGroups // []) | join(",")) + "/" + ((.resources // []) | join(","))' "$repo_root/$kyverno_role")
# Every rule must name the one Deployment. An empty resourceNames yields the literal below.
while IFS= read -r names; do
  if [ "$names" != "umami-umami-primary" ]; then
    printf 'PREMISE BROKEN: a rule in %s is pinned to [%s], not to umami-umami-primary alone; the KSV-0048 disposition assumes it can reach exactly one Deployment\n' "$kyverno_role" "${names:-<unpinned>}" >&2
    status=1
  fi
done < <(yq -N '.rules[] | ((.resourceNames // []) | join(","))' "$repo_root/$kyverno_role")
while IFS= read -r verb; do
  [ -n "$verb" ] || continue
  case "$verb" in
    get | update | patch) ;;
    *)
      printf 'PREMISE BROKEN: %s grants verb %s; the KSV-0048 disposition assumes get/update/patch only, so the grant can neither create nor delete a workload\n' "$kyverno_role" "$verb" >&2
      status=1
      ;;
  esac
done < <(yq -N '.rules[].verbs[]' "$repo_root/$kyverno_role")

# 5. The vault-config grant stays a namespaced Role that cannot enumerate or read the namespace's
#    other Secrets. The KSV-0113 disposition concedes one unscoped verb — `create`, which RBAC
#    cannot restrict by resourceNames — and its safety rests on everything else being scoped. So
#    assert the shape rather than the prose: a rule may grant only create/get/update/patch, and
#    any rule that is NOT resourceNames-scoped may grant nothing except create. That admits the
#    documented residual and fails on any widening of it, including a `get` that loses its pin.
vault_kind="$(yq -N '.kind // ""' "$repo_root/$vault_config_role" 2>/dev/null || printf '')"
if [ "$vault_kind" != "Role" ]; then
  printf 'PREMISE BROKEN: %s is a %s, not a namespaced Role; the KSV-0113 disposition assumes it cannot leave the openbao namespace\n' "$vault_config_role" "${vault_kind:-unset}" >&2
  status=1
fi
vault_ns="$(yq -N '.metadata.namespace // ""' "$repo_root/$vault_config_role" 2>/dev/null || printf '')"
if [ "$vault_ns" != "openbao" ]; then
  printf 'PREMISE BROKEN: %s is namespaced to %s, not openbao\n' "$vault_config_role" "${vault_ns:-unset}" >&2
  status=1
fi
# Both rules must be core-group Secret rules, and there must be exactly two of them. Without this,
# a third rule — or a rule over some other group/resource — rides along unexamined, and the verb
# whitelist below would happily approve `create` on something that is not a Secret at all.
vault_rules="$(yq -N '.rules | length' "$repo_root/$vault_config_role" 2>/dev/null || printf '0')"
if [ "${vault_rules:-0}" -ne 2 ]; then
  printf 'PREMISE BROKEN: %s declares %s rules; the KSV-0113 disposition assumes exactly two (unscoped create, scoped read/write)\n' "$vault_config_role" "${vault_rules:-unset}" >&2
  status=1
fi
while IFS= read -r shape; do
  if [ "$shape" != "/secrets" ]; then
    printf 'PREMISE BROKEN: a rule in %s targets [%s], not the core group secrets; the KSV-0113 disposition is about Secrets in openbao only\n' "$vault_config_role" "${shape:-<empty>}" >&2
    status=1
  fi
done < <(yq -N '.rules[] | ((.apiGroups // []) | join(",")) + "/" + ((.resources // []) | join(","))' "$repo_root/$vault_config_role")

# A WHITELIST, deliberately: the blacklist this replaced named list/watch/delete and therefore
# missed every other widening — most importantly a literal `*`, which grants all of them at once.
# `set -f` is what makes that case reachable at all: without it the unquoted split glob-expands `*`
# into filenames, none of which match, so the check passes over the broadest possible grant.
while IFS= read -r rule; do
  [ -n "$rule" ] || continue
  rule_names="${rule%%|*}"
  rule_verbs="${rule#*|}"
  # Exact equality, not merely non-empty: a rule scoped to some OTHER Secret name is still scoped,
  # so a non-empty test would approve read/write on a Secret nobody reviewed.
  if [ -n "$rule_names" ] && [ "$rule_names" != "openbao-unseal" ]; then
    printf 'PREMISE BROKEN: %s scopes a rule to [%s], not openbao-unseal; the KSV-0113 disposition assumes that one Secret\n' "$vault_config_role" "$rule_names" >&2
    status=1
  fi
  old_ifs="$IFS"
  set -f
  IFS=','
  for v in $rule_verbs; do
    [ -n "$v" ] || continue
    case "$v" in
      create | get | update | patch) ;;
      *)
        IFS="$old_ifs"
        printf 'PREMISE BROKEN: %s grants %s on secrets; the KSV-0113 disposition assumes create/get/update/patch only, so the identity cannot enumerate or destroy Secrets in openbao\n' "$vault_config_role" "$v" >&2
        status=1
        IFS=','
        ;;
    esac
    if [ -z "$rule_names" ] && [ "$v" != "create" ]; then
      IFS="$old_ifs"
      printf 'PREMISE BROKEN: %s grants %s in a rule with no resourceNames; the KSV-0113 disposition assumes create is the ONLY unscoped verb\n' "$vault_config_role" "$v" >&2
      status=1
      IFS=','
    fi
  done
  IFS="$old_ifs"
  set +f
done < <(yq -N '.rules[] | ((.resourceNames // []) | join(",")) + "|" + ((.verbs // []) | join(","))' "$repo_root/$vault_config_role")

# 6. The single-rule namespaced Roles dispositioned after #2990 (Longhorn retrofit, orphan alert,
#    World at Ruin trial). Each disposition rests on the same three facts as the umami Kyverno role
#    above: a namespaced Role, exactly one rule over the reviewed group/resources, pinned to the
#    reviewed resourceNames, with verbs drawn only from the reviewed set. A whitelist under
#    `set -f`, for the reason the vault-config check gives: a literal `*` must not glob away.
# args: <check> <role path> <namespace> <group/resources> <resourceNames csv, empty = unpinned> <verbs>
assert_single_rule_role() {
  local check="$1" role="$2" want_ns="$3" want_shape="$4" want_names="$5" allowed="$6"
  local kind ns rules shape names verb
  kind="$(yq -N '.kind // ""' "$repo_root/$role" 2>/dev/null || printf '')"
  ns="$(yq -N '.metadata.namespace // ""' "$repo_root/$role" 2>/dev/null || printf '')"
  rules="$(yq -N '.rules | length' "$repo_root/$role" 2>/dev/null || printf '0')"
  if [ "$kind" != "Role" ] || [ "$ns" != "$want_ns" ] || [ "${rules:-0}" -ne 1 ]; then
    printf 'PREMISE BROKEN: %s is a %s in %s with %s rule(s); the %s disposition assumes one rule in a Role in %s\n' \
      "$role" "${kind:-unset}" "${ns:-unset}" "${rules:-unset}" "$check" "$want_ns" >&2
    status=1
    return
  fi
  shape="$(yq -N '.rules[0] | ((.apiGroups // []) | join(",")) + "/" + ((.resources // []) | join(","))' "$repo_root/$role")"
  names="$(yq -N '.rules[0] | ((.resourceNames // []) | join(","))' "$repo_root/$role")"
  if [ "$shape" != "$want_shape" ] || [ "$names" != "$want_names" ]; then
    printf 'PREMISE BROKEN: %s targets [%s] pinned to [%s]; the %s disposition assumes [%s] pinned to [%s]\n' \
      "$role" "$shape" "${names:-<unpinned>}" "$check" "$want_shape" "${want_names:-<unpinned>}" >&2
    status=1
  fi
  set -f
  while IFS= read -r verb; do
    [ -n "$verb" ] || continue
    case " $allowed " in
      *" $verb "*) ;;
      *)
        printf 'PREMISE BROKEN: %s grants verb %s; the %s disposition assumes only: %s\n' "$role" "$verb" "$check" "$allowed" >&2
        status=1
        ;;
    esac
  done < <(yq -N '.rules[0].verbs[]' "$repo_root/$role")
  set +f
}

readonly longhorn_dir='k8s/providers/hetzner/infrastructure/controllers/longhorn'
assert_single_rule_role KSV-0048 "$longhorn_dir/role-kyverno-mutate-csi-sidecars.yaml" longhorn-system \
  'apps/deployments' 'csi-attacher,csi-provisioner,csi-resizer,csi-snapshotter' 'get patch update'
assert_single_rule_role KSV-0048 "$longhorn_dir/role-kyverno-mutate-longhorn-csi-plugin.yaml" longhorn-system \
  'apps/daemonsets' 'longhorn-csi-plugin' 'get patch update'
assert_single_rule_role KSV-0048 "$longhorn_dir/role-kyverno-mutate-longhorn-engine-image.yaml" longhorn-system \
  'apps/daemonsets' 'engine-image-ei-493e04e7' 'get patch update'
assert_single_rule_role KSV-0049 'k8s/bases/infrastructure/controllers/prune-protected-orphan-alert/role.yaml' observability \
  '/configmaps' 'prune-protected-orphan-alert-state' 'get patch'
assert_single_rule_role KSV-0113 'k8s/bases/infrastructure/substrate/role.yaml' ate-system '/secrets' \
  'substrate-actor-id-ca,substrate-actor-id-jwt,substrate-egress-mitm-ca,substrate-service-dns-ca,substrate-pod-identity-ca,substrate-postgres-ca' 'get'
assert_single_rule_role KSV-0113 'k8s/bases/apps/customer-identity/role.yaml' customer-identity '/secrets' \
  'customer-dex-zitadel-client,business-portal-zitadel-token,crossplane-zitadel-token' 'get patch'
assert_single_rule_role KSV-0113 'k8s/providers/hetzner/infrastructure/agents/shared/github-token/role.yaml' agentic-engineer '/secrets' \
  'brokered-github-token' 'patch'
assert_single_rule_role KSV-0113 'k8s/bases/infrastructure/github-credentials/crossplane/role.yaml' github-config '/secrets' \
  'brokered-github-credentials' 'patch'
readonly war_role='k8s/bases/apps/tenants/world-at-ruin/role-operator.yaml'
assert_single_rule_role KSV-0053 "$war_role" world-at-ruin '/pods/portforward,pods/exec' '' 'create'

# 7. KHoist's deploy account holds exactly its two reviewed roles: one in its own namespace without a
#    wildcard or an exec-family subresource, and a cluster-wide one that reaches none of the
#    dispositioned kinds. test-isolated-chart-namespace-rules.sh covers what the chart itself renders.
if ! khoist="$(kubectl kustomize "$repo_root/k8s/providers/hetzner/infrastructure/khoist" | yq ea -o=json '[.]' | jq -c .)" ||
  ! jq -e '
    def names: [.subjects[]? | "\(.kind)/\(.namespace)/\(.name)"];
    "data-product-controller-deploy" as $n |
    ([.[] | select(.kind == "Role" and .metadata.name == $n)] |
      length == 1 and .[0].metadata.namespace == "data-product-controller" and
      all(.[0].rules[]; all(.apiGroups[], .resources[], .verbs[]; . != "*") and all(.resources[]; contains("/") | not))) and
    ([.[] | select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding") |
        select((.roleRef.kind == "Role" and .roleRef.name == $n) or any(.subjects[]?; .name == $n))] |
      map([.kind, .metadata.namespace, .roleRef.kind, .roleRef.name, names]) | sort ==
      [["ClusterRoleBinding", null, "ClusterRole", $n, ["ServiceAccount/data-product-controller/\($n)"]],
       ["RoleBinding", "data-product-controller", "Role", $n, ["ServiceAccount/data-product-controller/\($n)"]]]) and
    all(.[] | select((.kind == "Role" or .kind == "ClusterRole") and .metadata.name == $n) | .rules[];
      all(.verbs[]; IN("escalate", "bind", "impersonate") | not)) and
    ([.[] | select(.kind == "ClusterRole")] | length == 1 and .[0].metadata.name == $n and
      ([.[0].rules[].resources[]] | unique) == ["clusterrolebindings", "clusterroles", "customresourcedefinitions",
        "dataproducts", "dataproducts/status"] and
      all(.[0].rules[]; all(.apiGroups[], .verbs[]; . != "*"))) and
    all(.[] | select(.kind == "Deployment"); .spec.template.spec.serviceAccountName != $n)' <<<"$khoist" >/dev/null; then
  printf 'PREMISE BROKEN: the KHoist deploy account reaches beyond its reviewed roles; the KSV-0048, KSV-0056 and KSV-0113 dispositions assume exactly two bindings, no wildcard and no exec\n' >&2
  status=1
fi

# The World at Ruin exception is owner-only: every binding of the role names exactly one subject,
# the owner's OIDC user. A ServiceAccount or group subject would extend exec beyond the owner.
# Read the rendered production layers, so a binding or a subject patch from any directory counts.
war_subjects=''
for layer in apps infrastructure infrastructure/controllers infrastructure/khoist infrastructure/operations; do
  if ! rendered="$(kubectl kustomize "$repo_root/k8s/providers/hetzner/$layer")"; then
    printf 'PREMISE UNREAD: could not render k8s/providers/hetzner/%s\n' "$layer" >&2
    exit 1
  fi
  war_subjects+="$(yq -N 'select(.kind == "RoleBinding" and .roleRef.name == "world-at-ruin-zone-trial-operator")
    | .subjects[] | .kind + ":" + .name' <<<"$rendered")"
done
# The literal Flux substitution placeholder is the reviewed subject, so it must not expand here.
# shellcheck disable=SC2016
if [ "$war_subjects" != 'User:oidc:${admin_email}' ]; then
  printf 'PREMISE BROKEN: %s is bound to [%s]; the KSV-0053 disposition assumes the owner OIDC user alone\n' "$war_role" "${war_subjects:-<unbound>}" >&2
  status=1
fi

[ "$status" -eq 0 ] || exit 1
printf 'first-party RBAC dispositions hold: tenant role never cluster-bound, cluster-reader read-only, KRO aggregation-scoped, kyverno grant pinned to one Deployment, vault-config unscoped only for create\n'
