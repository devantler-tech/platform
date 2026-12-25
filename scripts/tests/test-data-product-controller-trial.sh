#!/usr/bin/env bash
# Check the public sample and private registry in the layers Flux applies.
set -euo pipefail
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/helm-pull.shlib"
# shellcheck source=/dev/null
source "${root_dir}/scripts/tests/lib/khoist-chart.shlib"
scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT
# fail prints the violated trial invariant and stops the test.
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# The Docker provider intentionally deploys no applications.
readonly provider=hetzner
readonly expected_router="Host(\`data-products.\${domain}\`)|data-products"
kubectl kustomize "${root_dir}/k8s/providers/${provider}/apps" >"${scratch}/apps.yaml"
kubectl kustomize "${root_dir}/k8s/providers/${provider}/infrastructure" >"${scratch}/infrastructure.yaml"
kubectl kustomize "${root_dir}/k8s/providers/${provider}/infrastructure/controllers" >"${scratch}/controllers.yaml"
yq ea -o=json '[.]' "${scratch}/infrastructure.yaml" >"${scratch}/infrastructure.json"
yq ea -o=json '[.]' "${scratch}/controllers.yaml" >"${scratch}/controllers.json"
[[ "$(yq -N ea '[. | select(.kind == "HelmRelease" and .metadata.name == "data-product-controller")] | length' \
  "${scratch}/apps.yaml" "${scratch}/controllers.yaml")" == 0 ]] ||
  fail "${provider}: the data product release belongs exclusively to the KHoist stage"

# KHoist owns a stage of its own. The infrastructure stage keeps only its namespace.
[[ "$(jq '[.[] | select(.metadata.namespace == "data-product-controller")] | length' "${scratch}/infrastructure.json")" == 0 ]] ||
  fail "${provider}: KHoist objects must stay out of the infrastructure stage"
khoist_render_stage "${root_dir}/k8s/providers/${provider}/infrastructure/khoist" "${scratch}/khoist" ||
  fail "${provider}: the KHoist stage must render"
readonly stage="${scratch}/khoist/stage.json"

# Removing the stage must not delete its workloads. The five objects Helm took over from Flux
# stay marked as adopted, or the check for leftover objects fails the deploy. Helm must be
# able to delete them, so that turning a workload off in the values stops it.
yq -e '.spec.deletionPolicy == "Orphan"' "${root_dir}/k8s/clusters/prod/flux-kustomization-khoist.yaml" >/dev/null ||
  fail 'removing the KHoist stage must keep its workloads'
jq -e '[.[] | select(.metadata.annotations["helm.sh/resource-policy"] == null and
    .metadata.annotations["platform.devantler.tech/prune-orphan"] == "adopted") | "\(.kind)/\(.metadata.name)"] | sort ==
  ["Deployment/data-product-controller-contract-probe", "Deployment/data-product-controller-publisher-review",
   "Service/data-product-controller-publisher-review",
   "ServiceAccount/data-product-controller-contract-probe", "ServiceAccount/data-product-controller-publisher-review"]' \
  "${stage}" >/dev/null || fail "${provider}: the publisher and the probe must stay adopted and removable by Helm"

# Each release names its own verified image, and every workload runs that one.
jq -e '([.[] | select(.kind == "HelmRelease") | .spec.values.image | has("tag") or has("digest")] == [false]) and
  ([.[] | select(.kind == "Deployment") | .spec.template.spec.containers[0].image] |
    length == 4 and (unique | length == 1) and
    (.[0] | test("^ghcr\\.io/devantler-tech/khoist@sha256:[a-f0-9]{64}$")))' "${stage}" >/dev/null ||
  fail "${provider}: all four workloads must run the release's own verified image"

jq -e '[.[] | select(.kind == "HelmRelease" and .metadata.namespace == "data-product-controller")
  | ((.spec.values | has("registryUI") | not) and .spec.values.demoProduct.enabled == true
     and .spec.upgrade.chartNameChangeStrategy == "InPlaceUpdate"
     and (.spec.values | has("uiContract") | not)
     and (.spec.values | has("uiAppearance") | not)
     and .spec.values.demoProduct.publicBaseURL == "https://harbour-data.${domain}"
     and .spec.values.demoProduct.ksailReleases.enabled == true
     and ([.spec.values.engineProviders.enabled, .spec.values.provisionedSources.enabled,
           .spec.values.httpSource.enabled, .spec.values.composition.enabled,
           .spec.values.dcatCatalog.enabled]
          | all(. == false)) and .spec.values.contractProbe.enabled==true and .spec.values.connectorReadiness.enabled==true
     and .spec.values.contractReadiness.enabled==true)] == [true]' \
  "${stage}" >/dev/null || fail "${provider}: trial must keep the sample and KSail releases, drop presentation settings, retain independent readiness observation and publish the exact product URL"
jq -er '[.[] | select(.kind=="HelmRelease" and .metadata.name=="data-product-controller") |
  .spec.postRenderers[].kustomize.patches[] | select(.target.kind=="DataProduct" and .target.name=="harbour-observations")] |
  if length==1 then .[0].patch else error("ambiguous Harbour registration patch") end' \
  "${stage}" >"${scratch}/product-patch.yaml"
yq -o=json '.' "${scratch}/product-patch.yaml" >"${scratch}/product-patch.json"
jq -e '[.[] | select(.path=="/spec/connector")] == [{op:"add",path:"/spec/connector",
  value:{adapter:"deployment/v1",resourceRef:{apiVersion:"apps/v1",kind:"Deployment",name:"data-product-controller-harbour"}}}] and
  ([.[] | select(.path=="/spec/contractChecks")] == [{op:"add",path:"/spec/contractChecks",
    value:[{output:"observations",resourceRef:{apiVersion:"apps/v1",kind:"Deployment",name:"data-product-controller-contract-probe"}}]}])' \
  "${scratch}/product-patch.json" >/dev/null || fail "${provider}: Helm-owned Harbour must observe its exact serving and independent contract Deployments"

jq -e '[.[] | select(.kind == "HTTPRoute" and .spec.hostnames == ["data-products.${domain}"])] as $routes |
  ($routes | length) == 1 and
  ($routes[0].spec.rules | length) == 1 and
  $routes[0].spec.rules[0].matches == [{"path":{"type":"PathPrefix","value":"/"}}] and
  $routes[0].spec.rules[0].backendRefs == [{"name":"oauth2-proxy","namespace":"oauth2-proxy","port":80}] and
  $routes[0].metadata.annotations["gethomepage.dev/enabled"] == "true" and
  $routes[0].metadata.annotations["gethomepage.dev/group"] == "Data"' \
  "${stage}" >/dev/null || fail "${provider}: every registry path must pass through SSO and appear under Data on Homepage"

# Keep the documentation discoverable once, in Products, rather than alongside
# the analytics tools. Check the rendered Homepage payload, not source spelling.
yq -r 'select(.kind == "ConfigMap" and .metadata.namespace == "homepage" and .metadata.name == "homepage") |
  .data."services.yaml"' "${scratch}/apps.yaml" |
  yq -o=json '.' >"${scratch}/homepage-services.json"
jq -e '[.[] | to_entries[] | .key as $group | .value[] | to_entries[]
  | select(.value.href == "https://khoist.devantler.tech")
  | {group: $group, name: .key}] == [{group: "Products", name: "KHoist Docs"}]' \
  "${scratch}/homepage-services.json" >/dev/null ||
  fail "${provider}: KHoist documentation must appear exactly once under Products"

jq -e '[.[] | select(.kind == "HTTPRoute" and .spec.hostnames == ["harbour-data.${domain}"])] as $routes |
  ($routes | length) == 1 and
  ($routes[0].spec.rules | length) == 1 and
  $routes[0].spec.rules[0].matches == [{"path":{"type":"PathPrefix","value":"/"}}] and
  $routes[0].spec.rules[0].backendRefs == [{"name":"data-product-controller-harbour","port":80}] and
  [$routes[0].spec.rules[0].filters[] | select(.type == "RequestHeaderModifier")
    | .requestHeaderModifier.remove | map(ascii_downcase) | sort] == [["authorization","cookie"]] and
  ([$routes[0].spec.rules[].filters[] | select(.type == "URLRewrite")] | length) == 0' \
  "${stage}" >/dev/null || fail "${provider}: public sample must retain root paths and remove browser credentials"

jq -e '[.[] | select(.kind == "ReferenceGrant" and .metadata.namespace == "oauth2-proxy")
  | select(.spec.to == [{"group":"","kind":"Service","name":"oauth2-proxy"}])
  | .spec.from[] | select(.namespace == "data-product-controller" and .kind == "HTTPRoute"
    and .group == "gateway.networking.k8s.io")] | length == 1' \
  "${scratch}/controllers.json" >/dev/null || fail "${provider}: SSO backend reference must be authorized narrowly"

yq -r 'select(.kind == "ConfigMap" and .metadata.name == "auth-proxy-config") |
  .data."dynamic.yaml"' "${scratch}/controllers.yaml" >"${scratch}/auth.yaml"
[[ "$(yq -r '.http.routers.data-products | [.rule, .service] | join("|")' "${scratch}/auth.yaml")" == "${expected_router}" ]] ||
  fail "${provider}: authenticated registry host must have its own upstream router"
[[ "$(yq -r '.http.services.data-products.loadBalancer.servers[0].url' "${scratch}/auth.yaml")" == 'http://data-product-controller.data-product-controller.svc.cluster.local:80' ]] ||
  fail "${provider}: registry upstream must reach the controller Service"

jq -e '[.[] | select(.kind == "CiliumNetworkPolicy" and .metadata.name == "allow-auth-proxy")
  | .spec.egress[] | select(.toEndpoints == [{"matchLabels":{
    "k8s:io.kubernetes.pod.namespace":"data-product-controller",
    "k8s:app.kubernetes.io/name":"data-product-controller",
    "k8s:app.kubernetes.io/instance":"data-product-controller",
    "k8s:app.kubernetes.io/component":"controller"}}])
  | .toPorts] == [[{"ports":[{"port":"8082","protocol":"TCP"}]}]]' \
  "${scratch}/controllers.json" >/dev/null || fail "${provider}: auth-proxy egress must reach only the registry component port"

jq -e '[.[] | select(.kind == "CiliumNetworkPolicy" and .metadata.namespace == "data-product-controller")
  | .metadata.name] | sort == ["allow-data-product-controller", "allow-data-product-controller-contract-probe", "allow-data-product-controller-harbour", "allow-data-product-controller-publisher-review"]' \
  "${stage}" >/dev/null || fail "${provider}: no additional namespace policy may bypass the component boundary"
jq -e '[.[] | select(.kind == "CiliumNetworkPolicy" and .metadata.namespace == "data-product-controller")
  | select(.spec.endpointSelector.matchLabels["k8s:app.kubernetes.io/component"] == "controller")
  | .spec.ingress] == [[{"fromEndpoints":[{"matchLabels":{"app":"auth-proxy",
    "k8s:io.kubernetes.pod.namespace":"oauth2-proxy"}}],
    "toPorts":[{"ports":[{"port":"8082","protocol":"TCP"}]}]}]]' \
  "${stage}" >/dev/null || fail "${provider}: controller must admit registry traffic only after SSO"
jq -e '[.[] | select(.kind == "CiliumNetworkPolicy" and .metadata.namespace == "data-product-controller")
  | select(.spec.endpointSelector.matchLabels["k8s:app.kubernetes.io/component"] == "harbour-product")
  | .spec.ingress] == [[{"fromEntities":["ingress"],
    "toPorts":[{"ports":[{"port":"8080","protocol":"TCP"}]}]}]]' \
  "${stage}" >/dev/null || fail "${provider}: public ingress must reach only the sample component port"
jq -e '[.[] | select(.kind == "NetworkPolicy" and .metadata.namespace == "data-product-controller")
  | .spec] == [{"podSelector":{},"policyTypes":["Ingress","Egress"]}]' \
  "${stage}" >/dev/null || fail "${provider}: namespace default-deny must stay active"
jq -e '[.[] | select(.kind=="Deployment" and .metadata.name=="data-product-controller-contract-probe")] as $probe |
  ($probe|length)==1 and $probe[0].spec.replicas==2 and ($probe[0].metadata.labels|has("platform.devantler.tech/replica-floor")|not) and
  $probe[0].spec.template.metadata.annotations=={"coroot.com/scrape-metrics":"true","coroot.com/metrics-port":"8081","coroot.com/metrics-path":"/metrics","coroot.com/metrics-scheme":"http"} and
  ($probe[0].spec.template.spec | .serviceAccountName=="data-product-controller-contract-probe" and .automountServiceAccountToken==false and
    (.volumes//[])==[] and (.initContainers//[])==[] and (.imagePullSecrets//[])==[] and
    (.containers|length)==1 and (.containers[0] | .name=="contract-probe" and .command==["/contract-probe"] and (.args//[])==[] and
      .env==[{name:"CONTRACT_PROBE_URL",value:"https://harbour-data.${domain}/openapi.json"},{name:"CONTRACT_READINESS_ENABLED",value:"true"}] and
      .readinessProbe.httpGet.path=="/readyz" and .livenessProbe.httpGet.path=="/healthz" and
      .securityContext.runAsNonRoot==true and .securityContext.readOnlyRootFilesystem==true and .securityContext.capabilities.drop==["ALL"])) and
  ([.[]|select(.kind=="ServiceAccount" and .metadata.name=="data-product-controller-contract-probe")|.automountServiceAccountToken]==[false]) and
  ([.[]|select((.kind=="Service" or .kind=="HTTPRoute") and .metadata.name=="data-product-controller-contract-probe")]|length)==0' \
  "${stage}" >/dev/null || fail "${provider}: the independent probe must have two replicas and remain token-free and private"
jq -e '[.[] | select(.kind=="Deployment" and .metadata.name=="data-product-controller-contract-probe"
    and .metadata.namespace=="data-product-controller")] as $probe |
  [.[] | select(.kind=="PodDisruptionBudget" and .metadata.name=="data-product-controller-contract-probe"
    and .metadata.namespace=="data-product-controller")] as $budgets |
  ($probe|length)==1 and ($budgets|length)==1 and $budgets[0].apiVersion=="policy/v1" and
  $budgets[0].spec.maxUnavailable==1 and $budgets[0].spec.minAvailable==null and
  $budgets[0].spec.selector=={matchLabels:$probe[0].spec.selector.matchLabels}' \
  "${stage}" >/dev/null || fail "${provider}: the activated contract probe must retain one replica during voluntary disruption"
jq -e '[.[]|select(.kind=="Role" and .metadata.name=="data-product-readiness-observer")|.rules] ==
  [[{apiGroups:["apps"],resources:["deployments"],resourceNames:["data-product-controller-harbour","data-product-controller-contract-probe"],verbs:["get"]}]] and
  ([.[]|select(.kind=="RoleBinding" and .metadata.name=="data-product-readiness-observer") |
    {roleRef,subjects}]==[{roleRef:{apiGroup:"rbac.authorization.k8s.io",kind:"Role",name:"data-product-readiness-observer"},
      subjects:[{kind:"ServiceAccount",name:"data-product-controller",namespace:"data-product-controller"}]}])' \
  "${stage}" >/dev/null || fail "${provider}: observation must grant GET on exactly two Deployments to the controller"
jq -e '[.[]|select(.kind=="CiliumNetworkPolicy" and .metadata.name=="allow-data-product-controller-contract-probe")|(.specs==null or .specs==[])] == [true] and
  [.[]|select(.kind=="CiliumNetworkPolicy" and .metadata.name=="allow-data-product-controller-contract-probe")|.spec] ==
  [{endpointSelector:{matchLabels:{"k8s:app.kubernetes.io/name":"data-product-controller","k8s:app.kubernetes.io/instance":"data-product-controller","k8s:app.kubernetes.io/component":"contract-probe"}},
    ingress:[{fromEndpoints:[{matchLabels:{"k8s:io.kubernetes.pod.namespace":"observability","app.kubernetes.io/managed-by":"coroot-operator","app.kubernetes.io/part-of":"coroot","app.kubernetes.io/component":"coroot-cluster-agent"}}],toPorts:[{ports:[{port:"8081",protocol:"TCP"}]}]}],
    egress:[{toFQDNs:[{matchName:"harbour-data.${domain}"}],toPorts:[{ports:[{port:"443",protocol:"TCP"}]}]},
      {toEndpoints:[{matchLabels:{"k8s:io.kubernetes.pod.namespace":"kube-system","k8s-app":"kube-dns"}}],
       toPorts:[{ports:[{port:"53",protocol:"UDP"},{port:"53",protocol:"TCP"}],rules:{dns:[{matchName:"harbour-data.${domain}"}]}}]}]}]' \
  "${stage}" >/dev/null || fail "${provider}: contract probe access must select only its collector, sample HTTPS host and DNS lookup"
# Recovery executes the candidate workflow after checking out main. Either
# owner can declare an active controller, so both must require its test.
yq -r '.jobs."heal-prod-on-failure".steps[] |
  select(.name == "🧪 Validate the data product trial before recovery deploy") | .run' \
  "${root_dir}/.github/workflows/ci.yaml" >"${scratch}/recovery-step.sh"
[[ -s "${scratch}/recovery-step.sh" ]] || fail 'recovery trial validation step is missing'
legacy="${scratch}/legacy-main"
legacy_apps="${legacy}/k8s/bases/apps/kustomization.yaml"
legacy_infrastructure="${legacy}/k8s/providers/hetzner/infrastructure/kustomization.yaml"
mkdir -p "$(dirname "${legacy_apps}")" "$(dirname "${legacy_infrastructure}")"
printf 'resources:\n  - wedding-app/\n' >"${legacy_apps}"
printf 'resources:\n  - ../../../bases/infrastructure/\n' >"${legacy_infrastructure}"
if ! (cd "${legacy}" && bash -euo pipefail "${scratch}/recovery-step.sh") \
  >"${scratch}/legacy-recovery.log" 2>&1; then
  cat "${scratch}/legacy-recovery.log" >&2
  fail 'main without the trial must recover without a candidate-only test file'
fi
for ownership in apps infrastructure; do
  case "${ownership}" in
    apps)
      active_file="${legacy_apps}"
      component_path=data-product-controller/
      ;;
    infrastructure)
      active_file="${legacy_infrastructure}"
      component_path=../../../bases/infrastructure/controllers/khoist/namespace/
      ;;
  esac
  COMPONENT_PATH="${component_path}" yq -i '.resources += [strenv(COMPONENT_PATH)]' "${active_file}"
  if (cd "${legacy}" && bash -euo pipefail "${scratch}/recovery-step.sh") \
    >"${scratch}/active-recovery.log" 2>&1; then
    fail "active trial at ${component_path} must not recover without its required validation file"
  fi
  grep -qF 'test-data-product-controller-trial.sh' "${scratch}/active-recovery.log" ||
    fail "active recovery at ${component_path} must fail for the missing trial validation file"
  COMPONENT_PATH="${component_path}" yq -i '.resources |= map(select(. != strenv(COMPONENT_PATH)))' "${active_file}"
done
printf 'resources: [unterminated\n' >"${legacy_infrastructure}"
if (cd "${legacy}" && bash -euo pipefail "${scratch}/recovery-step.sh") \
  >"${scratch}/invalid-recovery.log" 2>&1; then
  fail 'an unreadable app gate must not permit recovery validation to be skipped'
fi
printf 'PASS: registry SSO, credential-free sample, component policies and checkout-aware recovery validation\n'
