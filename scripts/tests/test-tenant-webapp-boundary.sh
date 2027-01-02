#!/usr/bin/env bash
# Offline real-admission controls for the optional tenant WebApp capability.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
fail() {
  printf 'tenant WebApp boundary: %s\n' "$*" >&2
  exit 1
}
graph="$root/k8s/bases/infrastructure/resource-graph-definitions/tenant/resource-graph-definition.yaml"
policy_dir="$root/k8s/bases/infrastructure/cluster-policies/best-practices"
parent="$policy_dir/restrict-tenant-webapps.yaml"
children="$policy_dir/restrict-webapp-child-ownership.yaml"
deletion="$policy_dir/restrict-webapp-child-deletion.yaml"
retention="$policy_dir/restrict-kro-deletion-policy.yaml"
preview_parent="$policy_dir/restrict-tenant-previews.yaml"
preview_namespace="$policy_dir/restrict-business-site-preview-namespace.yaml"
role="$root/k8s/bases/infrastructure/cluster-roles/tenant-webapp-edit.yaml"

# The production layer must deny the Gateway identity at the preview pods.
# This deny must leave the authenticated proxy eligible for a later allow rule.
kubectl kustomize "$root/k8s/providers/hetzner/infrastructure" >"$scratch/production.yaml" || fail 'production infrastructure must render'
yq -o=json -I=0 'select(.kind == "CiliumClusterwideNetworkPolicy" and .metadata.name == "deny-gateway-to-business-site-preview")' "$scratch/production.yaml" | jq -es '
  length == 1 and .[0].spec == {
    endpointSelector: {matchLabels: {"k8s:io.kubernetes.pod.namespace": "business-site-dev"}},
    enableDefaultDeny: {ingress: false},
    ingressDeny: [{fromEntities: ["ingress"]}]
  }
' >/dev/null || fail 'preview pods must deny direct Gateway ingress in the production render'

yq -o=json -I=0 'select(.kind == "GeneratingPolicy" and .metadata.name == "add-ns-quota")' "$scratch/production.yaml" | jq -es '
  length == 1 and (.[0].spec |
    .matchConstraints == {resourceRules:[{apiGroups:[""],apiVersions:["v1"],operations:["CREATE","UPDATE"],resources:["namespaces"]}]} and
    [.matchConditions[].name] == ["exclude-system-namespaces","exclude-terminating-namespaces"] and
    (.matchConditions[0].expression |
      test("^!\\(object\\.metadata\\.name in \\[(\"[a-z-]+\",? ?)+\\]\\)$") and (contains("\"business-site-dev\"") | not)) and
    .matchConditions[1].expression == "!has(object.metadata.deletionTimestamp)" and
    .evaluation.synchronize.enabled == true and (.generate | length) == 1 and
    (.generate[0].expression | contains("\"ResourceQuota\"") and contains("\"requests.cpu\"") and contains("\"requests.memory\"")))
' >/dev/null || fail 'the platform quota generator must cover the preview namespace'

GITHUB_OUTPUT="$scratch/version" bash "$root/.github/scripts/kyverno-version.sh"
engine_version="$(cd "$root/scripts/tests/tenant-webapp-admission" && go list -m -f '{{.Version}}' github.com/kyverno/kyverno)"
[[ "$(<"$scratch/version")" == "release=$engine_version" ]] || fail 'the admission engine must match the reviewed Kyverno CLI pin'
for policy in "$parent" "$children" "$deletion" "$preview_parent" "$preview_namespace"; do
  [[ "$(yq -r '.spec.failurePolicy' "$policy")" == Fail ]] || fail 'admission lookup/evaluation failures must fail closed'
done
yq -o=json '.spec.values.admissionController.rbac.clusterRole.extraResources' "$root/k8s/bases/infrastructure/controllers/kyverno/helm-release.yaml" | jq -e 'map(select(.apiGroups == ["kro.run"])) == [{apiGroups:["kro.run"],resources:["webapps"],verbs:["get"]}]' >/dev/null || fail 'admission may read only the owning WebApp'
# KRO may delete a child only while its owning WebApp is being deleted. The
# preview route condition uses the admitted immutable target, so it cannot
# prune a child from a live parent. Keep mutable and collection conditions out.
route_gate="\${schema.spec.name != 'business-site-dev'}"
yq -o=json '.spec.resources' "$root/k8s/bases/infrastructure/resource-graph-definitions/webapp/resource-graph-definition.yaml" | jq -e --arg gate "$route_gate" '
  map(.id) == ["deployment","service","httpRoute"] and
  all(.[]; .forEach == null and ((.includeWhen // []) == (if .id == "httpRoute" then [$gate] else [] end)))
' >/dev/null || fail 'WebApp children must be fixed for the life of their parent'

[[ "$(yq -r '.spec.schema.spec.webApp' "$graph")" == 'boolean | default=false' ]] || fail 'the optional capability must default false'
role_filter='
  .kind == "ClusterRole" and .metadata.name == "tenant-webapp-edit" and
  ((.metadata.labels // {}) | keys | all((endswith("/aggregate-to-tenant-edit")|not) and (startswith("rbac.kro.run/aggregate-to-")|not) and (startswith("rbac.authorization.k8s.io/aggregate-to-")|not))) and
  .rules == [{apiGroups:["kro.run"],resources:["webapps"],verbs:["get","list","watch","create","update","patch","delete"]}]
'
yq -o=json '.' "$role" | jq -e "$role_filter" >/dev/null || fail 'the dedicated role must grant WebApps only, without aggregation'
tenant_selector="$(yq -r '.aggregationRule.clusterRoleSelectors[].matchLabels | keys | .[]' "$root/k8s/bases/infrastructure/cluster-roles/tenant-edit.yaml")"
for aggregation_key in "$tenant_selector" rbac.kro.run/aggregate-to-controller rbac.authorization.k8s.io/aggregate-to-edit; do
  if yq -o=json '.' "$role" | jq --arg key "$aggregation_key" '.metadata.labels[$key]="true"' | jq -e "$role_filter" >/dev/null; then
    fail "the role guard admitted the real aggregation selector $aggregation_key"
  fi
done
webapp_gate="\${schema.spec.webApp && schema.metadata.name != schema.spec.name + '-dev'}"
yq -o=json '.spec.resources[] | select(.id == "webAppBinding")' "$graph" | jq -e --arg gate "$webapp_gate" '
  .includeWhen == [$gate] and
  .template.kind == "RoleBinding" and
  .template.metadata.namespace == "${tenantNamespace.metadata.name}" and
  .template.roleRef == {apiGroup:"rbac.authorization.k8s.io",kind:"ClusterRole",name:"tenant-webapp-edit"} and
  .template.subjects == [{kind:"ServiceAccount",name:"${serviceAccount.metadata.name}",namespace:"${tenantNamespace.metadata.name}"}]
' >/dev/null || fail 'the enabled capability must add only the namespaced binding'

count=0
check() {
  local label="$1" policy="$2" object="$3" old="$4" actor="$5" operation="$6" expected="$7"
  local subresource="${8:-}" parents="${9:-[]}" lookup_failure="${10:-}" lookups="${11:-[]}"
  jq -nc --arg label "$label" --arg policy "$(yq -r '.metadata.name' "$policy")" --argjson object "$object" --argjson old "$old" --arg actor "$actor" --arg operation "$operation" --arg expected "$expected" --arg subresource "$subresource" --argjson parents "$parents" --arg lookupFailure "$lookup_failure" --argjson lookups "$lookups" \
    '{label:$label,policy:$policy,object:$object,oldObject:$old,actor:$actor,operation:$operation,expected:$expected,subresource:$subresource,parents:$parents,lookupFailure:$lookupFailure,lookups:$lookups}' >>"$scratch/requests.jsonl"
  count=$((count + 1))
}

tenant='system:serviceaccount:tenant-a:tenant-a'
kro='system:serviceaccount:kro-system:kro'
flux='system:serviceaccount:flux-system:kustomize-controller'
app='{"apiVersion":"kro.run/v1alpha1","kind":"WebApp","metadata":{"name":"tenant-a","namespace":"tenant-a"},"spec":{"name":"tenant-a","image":"example.invalid/fixture:v1"}}'
check own-create "$parent" "$app" null "$tenant" CREATE pass
check normal-update "$parent" "$(jq '.spec.image="example.invalid/fixture:v2"' <<<"$app")" "$app" "$tenant" UPDATE pass
check missing-target "$parent" "$(jq 'del(.spec.name)' <<<"$app")" null "$tenant" CREATE fail
check foreign-target "$parent" "$(jq '.spec.name="foreign"' <<<"$app")" null "$tenant" CREATE fail
check colliding-parent "$parent" "$(jq '.metadata.name="second-parent"' <<<"$app")" null "$tenant" CREATE fail
check retarget "$parent" "$(jq '.spec.name="foreign"' <<<"$app")" "$app" "$tenant" UPDATE fail
preview_app="$(jq '.metadata={name:"business-site-dev",namespace:"business-site-dev"}|.spec.name="business-site-dev"|.spec.host="dev.devantler.tech"' <<<"$app")"
check reserved-preview-webapp "$parent" "$preview_app" null "$flux" CREATE pass
check preview-webapp-cannot-retarget "$parent" "$(jq '.spec.name="business-site"' <<<"$preview_app")" "$preview_app" "$flux" UPDATE fail
check ordinary-webapp-cannot-target-preview "$parent" "$(jq '.spec.name="business-site-dev"' <<<"$app")" "$app" "$tenant" UPDATE fail
check kro-metadata "$parent" "$(jq '.metadata.finalizers=["kro.run/finalizer"]|.metadata.labels={"applyset.kubernetes.io/parent":"fixture"}' <<<"$app")" "$app" "$kro" UPDATE pass
check kro-spec-change "$parent" "$(jq '.spec.image="example.invalid/fixture:v2"' <<<"$app")" "$app" "$kro" UPDATE fail
check kro-status "$parent" "$(jq '.status={state:"ACTIVE"}' <<<"$app")" "$app" "$kro" UPDATE pass status
check kro-status-spec-change "$parent" "$(jq '.spec.image="example.invalid/fixture:v2"' <<<"$app")" "$app" "$kro" UPDATE fail status
pilot="$(jq '.metadata={name:"wedding-app",namespace:"flux-system"}|.spec.name="wedding-app"' <<<"$app")"
check platform-pilot "$parent" "$pilot" null "$flux" CREATE pass
check platform-pilot-maintenance "$parent" "$pilot" "$pilot" "$kro" UPDATE pass
check forged-platform "$parent" "$pilot" null 'system:serviceaccount:tenant-a:kustomize-controller' CREATE fail
check unsupported-platform-parent "$parent" "$(jq '.metadata.name="other"' <<<"$pilot")" null "$flux" CREATE fail
owned_app="$(jq '.metadata.labels={"kro.run/state":"ACTIVE","applyset.kubernetes.io/parent":"fixture"}' <<<"$app")"
check retained-parent-metadata "$parent" "$owned_app" "$owned_app" "$tenant" UPDATE pass
check forged-parent-metadata "$parent" "$owned_app" null "$tenant" CREATE fail
check removed-parent-metadata "$parent" "$app" "$owned_app" "$tenant" UPDATE fail
check changed-parent-metadata "$parent" "$(jq '.metadata.labels["applyset.kubernetes.io/parent"]="other"' <<<"$owned_app")" "$owned_app" "$tenant" UPDATE fail
annotated_app="$(jq '.metadata.annotations={"kro.run/fixture":"controller"}' <<<"$app")"
check forged-parent-annotation "$parent" "$annotated_app" null "$tenant" CREATE fail
check retained-parent-annotation "$parent" "$annotated_app" "$annotated_app" "$tenant" UPDATE pass
check removed-parent-annotation "$parent" "$app" "$annotated_app" "$tenant" UPDATE fail
finalized_app="$(jq '.metadata.finalizers=["kro.run/finalizer"]' <<<"$app")"
check forged-parent-finalizer "$parent" "$finalized_app" null "$tenant" CREATE fail
check removed-parent-finalizer "$parent" "$app" "$finalized_app" "$tenant" UPDATE fail
check retained-parent-finalizer "$parent" "$finalized_app" "$finalized_app" "$tenant" UPDATE pass
check controller-finalizer-cleanup "$parent" "$app" "$finalized_app" "$kro" UPDATE pass

child='{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"tenant-a","namespace":"tenant-a","labels":{"kro.run/instance-id":"11111111-1111-1111-1111-111111111111","kro.run/instance-name":"tenant-a","kro.run/instance-namespace":"tenant-a","kro.run/instance-group":"kro.run","kro.run/instance-version":"v1alpha1","kro.run/instance-kind":"WebApp","kro.run/node-id":"deployment","applyset.kubernetes.io/part-of":"fixture-membership"}},"spec":{"replicas":1}}'
for kind in Deployment Service HTTPRoute; do
  case "$kind" in
    Deployment)
      api='apps/v1'
      node=deployment
      ;;
    Service)
      api=v1
      node=service
      ;;
    HTTPRoute)
      api='gateway.networking.k8s.io/v1'
      node=httpRoute
      ;;
  esac
  object="$(jq --arg api "$api" --arg kind "$kind" --arg node "$node" '.apiVersion=$api|.kind=$kind|.metadata.labels["kro.run/node-id"]=$node' <<<"$child")"
  check "$kind-create" "$children" "$object" null "$kro" CREATE pass
  check "$kind-update" "$children" "$object" "$object" "$kro" UPDATE pass
  unowned="$(jq 'del(.metadata.labels)' <<<"$object")"
  check "$kind-unowned-collision" "$children" "$object" "$unowned" "$kro" UPDATE fail
  check "$kind-forged-labels" "$children" "$object" null "$tenant" CREATE fail
  check "$kind-removed-labels" "$children" "$unowned" "$object" "$tenant" UPDATE fail
  check "$kind-ordinary-workload" "$children" "$unowned" null "$tenant" CREATE pass
done
for key in 'kro.run/instance-id' 'kro.run/instance-name' 'kro.run/instance-namespace' 'kro.run/instance-group' 'kro.run/instance-version' 'kro.run/node-id' 'applyset.kubernetes.io/part-of'; do
  changed="$(jq --arg key "$key" '.metadata.labels[$key]="foreign"' <<<"$child")"
  check "foreign-existing-$key" "$children" "$child" "$changed" "$kro" UPDATE fail
  check "removed-$key" "$children" "$(jq --arg key "$key" 'del(.metadata.labels[$key])' <<<"$child")" null "$kro" CREATE fail
done
check foreign-existing-kind "$children" "$child" "$(jq '.metadata.labels["kro.run/instance-kind"]="Tenant"' <<<"$child")" "$kro" UPDATE fail
check removed-kind-on-update "$children" "$(jq 'del(.metadata.labels["kro.run/instance-kind"])' <<<"$child")" "$child" "$kro" UPDATE fail
check foreign-child-namespace "$children" "$(jq '.metadata.namespace="foreign"' <<<"$child")" null "$kro" CREATE fail
check foreign-child-name "$children" "$(jq '.metadata.name="foreign"' <<<"$child")" null "$kro" CREATE fail
check controller-version-maintenance "$children" "$(jq '.metadata.labels["kro.run/kro-version"]="0.9.3"' <<<"$child")" "$(jq '.metadata.labels["kro.run/kro-version"]="0.9.2"' <<<"$child")" "$kro" UPDATE pass
check pilot-child "$children" "$(jq '.metadata.name="wedding-app"|.metadata.namespace="wedding-app"|.metadata.labels["kro.run/instance-name"]="wedding-app"|.metadata.labels["kro.run/instance-namespace"]="flux-system"' <<<"$child")" null "$kro" CREATE pass
owner="$(jq '.metadata.uid="11111111-1111-1111-1111-111111111111"|.metadata.deletionTimestamp="2026-10-20T00:00:00Z"|.metadata.finalizers=["kro.run/finalizer"]' <<<"$app")"
for kind in Deployment Service HTTPRoute; do
  case "$kind" in
    Deployment)
      api='apps/v1'
      node=deployment
      ;;
    Service)
      api=v1
      node=service
      ;;
    HTTPRoute)
      api='gateway.networking.k8s.io/v1'
      node=httpRoute
      ;;
  esac
  object="$(jq --arg api "$api" --arg kind "$kind" --arg node "$node" '.apiVersion=$api|.kind=$kind|.metadata.labels["kro.run/node-id"]=$node' <<<"$child")"
  check "$kind-owned-cleanup" "$deletion" null "$object" "$kro" DELETE pass '' "[$owner]"
  check "$kind-active-owner-collision" "$deletion" null "$object" "$kro" DELETE fail '' "[$(jq 'del(.metadata.deletionTimestamp)' <<<"$owner")]"
  check "$kind-replacement-owner" "$deletion" null "$object" "$kro" DELETE fail '' "[$(jq '.metadata.uid="22222222-2222-2222-2222-222222222222"' <<<"$owner")]"
  check "$kind-unowned-collision-rollback" "$deletion" null "$(jq 'del(.metadata.labels)' <<<"$object")" "$kro" DELETE fail '' "[$owner]"
  check "$kind-missing-owner" "$deletion" null "$object" "$kro" DELETE error
  check "$kind-forbidden-owner" "$deletion" null "$object" "$kro" DELETE error '' "[$owner]" forbidden
  check "$kind-tenant-owned-deletion" "$deletion" null "$object" "$tenant" DELETE fail '' "[$owner]"
  check "$kind-flux-owned-deletion" "$deletion" null "$object" "$flux" DELETE fail '' "[$owner]"
  unowned="$(jq 'del(.metadata.labels)' <<<"$object")"
  check "$kind-tenant-unowned-deletion" "$deletion" null "$unowned" "$tenant" DELETE pass
  check "$kind-flux-unowned-deletion" "$deletion" null "$unowned" "$flux" DELETE pass
done
pilot_child="$(jq '.metadata.name="wedding-app"|.metadata.namespace="wedding-app"|.metadata.labels["kro.run/instance-name"]="wedding-app"|.metadata.labels["kro.run/instance-namespace"]="flux-system"' <<<"$child")"
pilot_owner="$(jq '.metadata.name="wedding-app"|.metadata.namespace="flux-system"' <<<"$owner")"
check pilot-cleanup "$deletion" null "$pilot_child" "$kro" DELETE pass '' "[$pilot_owner]"
check active-pilot-collision-rollback "$deletion" null "$pilot_child" "$kro" DELETE fail '' "[$(jq 'del(.metadata.deletionTimestamp)' <<<"$pilot_owner")]"

prod_tenant='{"apiVersion":"kro.run/v1alpha1","kind":"Tenant","metadata":{"name":"business-site","namespace":"flux-system"},"spec":{"name":"business-site"}}'
kubectl kustomize "$root/k8s/providers/hetzner/apps" >"$scratch/apps.yaml" || fail 'production apps must render'
preview_tenant="$(
  yq -o=json -I=0 'select(.kind == "Tenant" and .metadata.name == "business-site-dev")' "$scratch/apps.yaml" |
    jq -ces 'if length == 1 then .[0] else error("expected the reserved source-only preview Tenant") end'
)" || fail 'the reserved preview Tenant must be declared in the production apps layer'
reserved_namespace='{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"business-site-dev","labels":{"app.kubernetes.io/managed-by":"kro","kro.run/instance-kind":"Tenant","kro.run/instance-name":"business-site-dev","kro.run/instance-namespace":"flux-system","kro.run/node-id":"tenantNamespace","pod-security.kubernetes.io/enforce":"restricted"}}}'
unrelated_namespace="$(jq '.metadata.name="unrelated-dev"' <<<"$reserved_namespace")"
check production-tenant "$preview_parent" "$prod_tenant" null "$flux" CREATE pass '' '[]' servererror
check reserved-production-name "$preview_parent" "$(jq '.spec.name += "-dev"' <<<"$prod_tenant")" null "$flux" CREATE fail
check preview-source "$preview_parent" "$preview_tenant" null "$flux" CREATE pass
check preview-tenant-actor "$preview_parent" "$preview_tenant" null "$tenant" CREATE fail
check preview-repository-actor "$preview_parent" "$preview_tenant" null "$kro" CREATE fail
check preview-outside-platform "$preview_parent" "$(jq '.metadata.namespace="tenant-a"' <<<"$preview_tenant")" null "$flux" CREATE fail
check another-preview "$preview_parent" "$(jq '.metadata.name="other-dev" | .spec.name="other"' <<<"$preview_tenant")" null "$flux" CREATE fail
check preview-kro-status "$preview_parent" "$(jq '.status.state="ACTIVE"' <<<"$preview_tenant")" "$preview_tenant" "$kro" UPDATE pass status
check preview-kro-spec "$preview_parent" "$(jq '.spec.resourceQuota.pods="100"' <<<"$preview_tenant")" "$preview_tenant" "$kro" UPDATE fail
preview_with_extra_quota="$(jq '.spec.resourceQuota.enabled=true' <<<"$preview_tenant")"
check preview-with-extra-quota "$preview_parent" "$preview_with_extra_quota" null "$flux" CREATE fail
check preview-return-to-standard-quota "$preview_parent" "$preview_tenant" "$preview_with_extra_quota" "$flux" UPDATE pass
check preview-without-source-hold "$preview_parent" "$(jq 'del(.spec.source)' <<<"$preview_tenant")" null "$flux" CREATE fail
check preview-with-webapp "$preview_parent" "$(jq '.spec.webApp=true' <<<"$preview_tenant")" null "$flux" CREATE fail
check preview-with-external-dns "$preview_parent" "$(jq '.spec.externalDns=true' <<<"$preview_tenant")" null "$flux" CREATE fail
check preview-with-application "$preview_parent" "$(jq '.spec.source.reconcileApplication=true' <<<"$preview_tenant")" "$preview_tenant" "$flux" UPDATE fail
check preview-namespace-collision "$preview_parent" "$preview_tenant" null "$flux" CREATE fail '' '[]' '' "[$reserved_namespace]"
retained_namespace="$(jq '.metadata.labels["platform.devantler.tech/purpose"]="business-site-practice" | .metadata.annotations["kustomize.toolkit.fluxcd.io/prune"]="disabled"' <<<"$reserved_namespace")"
check rollback-to-retained-practice "$preview_parent" "$preview_tenant" null "$flux" CREATE pass '' '[]' '' "[$retained_namespace]"
check rollback-without-retention "$preview_parent" "$preview_tenant" null "$flux" CREATE fail '' '[]' '' "[$(jq 'del(.metadata.annotations)' <<<"$retained_namespace")]"
check rollback-without-restrictions "$preview_parent" "$preview_tenant" null "$flux" CREATE fail '' '[]' '' "[$(jq 'del(.metadata.labels["pod-security.kubernetes.io/enforce"])' <<<"$retained_namespace")]"
check rollback-by-tenant "$preview_parent" "$preview_tenant" null "$tenant" CREATE fail '' '[]' '' "[$retained_namespace]"
check preview-unrelated-namespace "$preview_parent" "$preview_tenant" null "$flux" CREATE pass '' '[]' '' "[$unrelated_namespace]"
check preview-namespace-read-refused "$preview_parent" "$preview_tenant" null "$flux" CREATE error '' '[]' forbidden
check preview-namespace-read-failed "$preview_parent" "$preview_tenant" null "$flux" CREATE error '' '[]' servererror
check preview-namespace-from-declared-graph "$preview_namespace" "$reserved_namespace" null "$kro" CREATE pass
check preview-namespace-from-other-graph "$preview_namespace" "$(jq '.metadata.labels["kro.run/instance-name"]="other"' <<<"$reserved_namespace")" null "$kro" CREATE fail
check preview-namespace-from-wrong-actor "$preview_namespace" "$reserved_namespace" null "$flux" CREATE fail
check preview-namespace-without-restrictions "$preview_namespace" "$(jq 'del(.metadata.labels["pod-security.kubernetes.io/enforce"])' <<<"$reserved_namespace")" null "$kro" CREATE fail
check unrelated-namespace "$preview_namespace" "$unrelated_namespace" null "$flux" CREATE pass
retained_namespace="$(jq '.metadata.annotations["kro.run/deletion-policy"]="Orphaned"' <<<"$reserved_namespace")"
released_namespace="$(jq 'del(.metadata.labels, .metadata.annotations)' <<<"$retained_namespace")"
check kro-retains-practice "$retention" "$retained_namespace" "$reserved_namespace" "$kro" UPDATE pass
check flux-can-reconcile-practice "$retention" "$retained_namespace" "$retained_namespace" "$flux" UPDATE pass
check flux-cannot-set-retention "$retention" "$retained_namespace" "$reserved_namespace" "$flux" UPDATE fail
check kro-releases-practice "$retention" "$released_namespace" "$retained_namespace" "$kro" UPDATE pass
check flux-cannot-remove-retention "$retention" "$released_namespace" "$retained_namespace" "$flux" UPDATE fail
check kro-cannot-retain-other-namespace "$retention" "$(jq '.metadata.name="fixture"' <<<"$retained_namespace")" null "$kro" CREATE fail
check kro-cannot-retain-other-kind "$retention" "$(jq '.kind="Service" | .metadata.namespace="business-site-dev"' <<<"$retained_namespace")" null "$kro" CREATE fail
check kro-cannot-retain-unowned-practice "$retention" "$(jq 'del(.metadata.labels)' <<<"$retained_namespace")" null "$kro" CREATE fail
check kro-cannot-delete-practice-without-retention "$retention" null "$reserved_namespace" "$kro" DELETE fail
check retention-does-not-block-other-namespaces "$retention" null "$unrelated_namespace" "$kro" DELETE skip

# The CLI's UPDATE adapter clones object into oldObject and drops subresources.
# Feed the unmodified requests directly to the same pinned compiler/engine.
(
  cd "$root/scripts/tests/tenant-webapp-admission"
  go test -mod=readonly -count=1 -timeout=60s ./...
  go run -mod=readonly . "$parent" "$children" "$deletion" "$preview_parent" "$preview_namespace" "$retention" <"$scratch/requests.jsonl"
)
printf 'Tenant WebApp boundary: %d controls submitted.\n' "$count"
