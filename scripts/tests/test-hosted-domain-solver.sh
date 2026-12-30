#!/usr/bin/env bash
# Check cert-manager's challenge objects and both HTTP-01 network paths offline.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fixture=tests/hosted-domain-solver
policies=k8s/bases/infrastructure/cluster-policies/best-practices

bash scripts/validate-kyverno-fixture-evaluation.sh "$fixture"

# Compare admission in a project. The Pod needs the existing mutation.
yq 'select(.kind == "Pod") | .metadata.namespace = "corner-bakery"' "$fixture/resources.yaml" >"$work/tenant.yaml"
kyverno apply "$policies/add-security-context.yaml" -r "$work/tenant.yaml" -o "$work/mutated.yaml"
yq -e '.spec.containers[0].securityContext.runAsNonRoot == true' "$work/mutated.yaml" >/dev/null
kyverno apply "$policies"/{validate-pod-security,validate-host-restrictions,restrict-tenant-image-repositories,disallow-floating-image-tags}.yaml \
  -r "$work/mutated.yaml" -f "$fixture/values.yaml" --userinfo "$fixture/user-info.yaml" |
  grep -F 'pass: 4, fail: 0, warn: 0, error: 0, skip: 0'

# Both ownership checks pass. The approved hostname and two homepage rules
# skip. The Gateway still accepts HTTP only from its own namespace.
yq 'select(.kind == "HTTPRoute" or .kind == "Service") | .metadata.namespace = "corner-bakery" |
  (select(.kind == "HTTPRoute") | .spec.rules[0].backendRefs[0].namespace) = "corner-bakery"' \
  "$fixture/resources.yaml" >"$work/project-solver.yaml"
kyverno apply "$policies"/{restrict-tenant-route-hostnames,restrict-webapp-child-ownership,require-homepage-href-for-non-root-routes,restrict-homepage-service-groups}.yaml \
  -r "$work/project-solver.yaml" -f "$fixture/values.yaml" --userinfo "$fixture/user-info.yaml" |
  grep -F 'pass: 2, fail: 0, warn: 0, error: 0, skip: 3'

kubectl kustomize k8s/providers/hetzner/infrastructure/controllers |
  yq -N -o=json 'select(.metadata.namespace == "cert-manager" and (.metadata.name == "cert-manager" or .metadata.name == "allow-cert-manager"))' >"$work/controller.json"
kubectl kustomize scripts/tests/hosted-domain/corner-bakery | yq -N -o=json >"$work/project.json"
yq -N -o=json "$fixture/resources.yaml" >"$work/challenge.json"

jq -se --slurpfile sample "$work/challenge.json" '
  def one($kind; $ns):
    map(select(.kind == $kind and .metadata.namespace == $ns)) |
    if length == 1 then .[0] else error("Expected one " + $ns + "/" + $kind) end;
  def policy($name): map(select(.metadata.name == $name)) | one("CiliumNetworkPolicy"; "cert-manager").spec;
  one("HelmRelease"; "cert-manager").spec as $chart |
  one("Issuer"; "kube-system").spec.acme as $acme |
  policy("allow-cert-manager") as $base |
  policy("hosted-corner-bakery") as $controller |
  one("CiliumNetworkPolicy"; "kube-system").spec as $network |
  ($sample | one("Pod"; "kube-system")) as $pod |
  ($sample | one("Service"; "kube-system")) as $svc |
  ($sample | one("HTTPRoute"; "kube-system").spec) as $route |
  $route.rules[0] as $rule | $pod.spec.containers[0] as $container |
  $acme.solvers[0].http01.gatewayHTTPRoute as $solver |
  $controller.egress[0].toPorts[0].rules.http[0] as $http |
  $chart.values.config == {gatewayAPI:{enabled:true},controllers:["*","-gateway-shim"]} and
  ($chart.values | has("acmesolver") | not) and
  $container.image == ("quay.io/jetstack/cert-manager-acmesolver:" + $chart.chart.spec.version) and
  $acme.server == "https://acme-v02.api.letsencrypt.org/directory" and
  any($base.egress[]; any(.toFQDNs[]?; .matchName == "acme-v02.api.letsencrypt.org") and
    any(.toPorts[].ports[]; .port == "443" and .protocol == "TCP")) and
  any($base.egress[]; any(.toEndpoints[]?; .matchLabels["k8s-app"] == "kube-dns") and
    any(.toPorts[]; .rules.dns == [{matchPattern:"*"}])) and
  $acme.privateKeySecretRef == {name:"acme-hosted-http01-account"} and
  ($acme.solvers | length) == 1 and
  $acme.solvers[0].selector == {dnsNames:["bakery.example","www.bakery.example"]} and
  $solver.serviceType == "ClusterIP" and $svc.spec.type == $solver.serviceType and
  $solver.parentRefs == [{group:"gateway.networking.k8s.io",kind:"Gateway",name:"platform",namespace:"kube-system",sectionName:"http"}] and
  $route.parentRefs == $solver.parentRefs and $rule.matches[0].path.type == "Exact" and
  $rule.backendRefs[0].name == $svc.metadata.name and $rule.backendRefs[0].port == $svc.spec.ports[0].port and
  $svc.spec.ports[0].targetPort == $container.ports[0].containerPort and
  $pod.spec.automountServiceAccountToken == false and $pod.spec.securityContext.runAsNonRoot and
  $pod.spec.securityContext.seccompProfile.type == "RuntimeDefault" and
  $container.securityContext == {allowPrivilegeEscalation:false,readOnlyRootFilesystem:true,capabilities:{drop:["ALL"]}} and
  $solver.podTemplate.metadata.labels == {"platform.devantler.tech/hosted-project":"corner-bakery"} and
  ($pod.metadata.labels | contains($svc.spec.selector) and contains($network.endpointSelector.matchLabels)) and
  $network == {
    endpointSelector:{matchLabels:($solver.podTemplate.metadata.labels + {"acme.cert-manager.io/http01-solver":"true"})},
    ingress:[{fromEntities:["ingress"],toPorts:[{ports:[{port:"8089",protocol:"TCP"}]}]}],
    egress:[{}]
  } and
  $controller == {
    endpointSelector:{matchLabels:{"app.kubernetes.io/name":"cert-manager","app.kubernetes.io/component":"controller"}},
    egress:[{toFQDNs:[{matchName:"bakery.example"},{matchName:"www.bakery.example"}],
      toPorts:[{ports:[{port:"80",protocol:"TCP"}],rules:{http:[$http]}}]}]
  } and
  $http.method == "^GET$" and
  ($rule.matches[0].path.value | test($http.path)) and
  (["/", "/.well-known/acme-challenge/", "/.well-known/acme-challenge/token/extra",
    "/.well-known/acme-challenge/token?query"] | all(.[]; test($http.path) | not))
' "$work/controller.json" "$work/project.json" >/dev/null ||
  {
    echo "HTTP-01 controller, challenge or network contract changed" >&2
    exit 1
  }
