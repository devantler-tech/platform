#!/usr/bin/env bash
# Exercise two independent registrations, the production parent and real Kyverno.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
base=scripts/tests/hosted-domain
fixtures=tests/restrict-hosted-domains
policies=k8s/bases/infrastructure/cluster-policies/best-practices
fail() {
  echo "FAIL: $*" >&2
  exit 1
}

kubectl kustomize k8s/providers/hetzner/infrastructure | yq -N -o=json '
  select(.kind == "Gateway" or .kind == "ClusterRole" or .kind == "ValidatingPolicy" or
    (.kind == "HTTPRoute" and .metadata.name == "http-redirect"))' >"$work/infra"
jq 'select(.kind == "Gateway" and .metadata.name == "platform")' "$work/infra" >"$work/gateway"
jq -se '
  length == 1 and .[0].metadata.namespace == "kube-system" and
  .[0].spec.allowedListeners.namespaces == {from:"Selector",selector:{matchExpressions:[
    {key:"app.kubernetes.io/managed-by",operator:"In",values:["ksail","kro"]},
    {key:"platform.devantler.tech/hosted-domain",operator:"Exists"},
    {key:"platform.devantler.tech/hosted-domain",operator:"NotIn",values:[""]}
  ]}} and
  ([.[0].spec.listeners[] | select(.protocol == "HTTP")] |
   length == 1 and .[0].name == "http" and .[0].port == 80 and .[0].allowedRoutes.namespaces.from == "Same")
' "$work/gateway" >/dev/null || fail "shared listener boundary"
jq -se '
  any(.[]; .kind == "HTTPRoute" and .metadata.name == "http-redirect" and
    .spec.rules[0].filters[0].requestRedirect == {scheme:"https",statusCode:301}) and
  any(.[]; .kind == "ValidatingPolicy" and .metadata.name == "restrict-hosted-domains" and
    .spec.failurePolicy == "Fail" and .spec.validationActions == ["Deny"] and
    .spec.matchConstraints.resourceRules == [{apiGroups:["gateway.networking.k8s.io"],apiVersions:["*"],
      operations:["CREATE","UPDATE"],resources:["listenersets"]}]) and
  all(.[] | select(.kind == "ClusterRole" and
      (.metadata.labels["devantler.tech/aggregate-to-tenant-edit"] == "true" or .metadata.name == "tenant-webapp-edit")) |
      .rules[] | select(any(.resources[]; . == "namespaces" or . == "tenants" or . == "listenersets" or . == "*"));
      all(.verbs[]; . == "get" or . == "list" or . == "watch")) and
  ([.[] | select(.kind == "ClusterRole" and
     .metadata.labels["devantler.tech/aggregate-to-tenant-edit"] == "true") | .rules[] |
     select(any(.apiGroups[]; . == "gateway.networking.k8s.io" or . == "*")) | .resources[]] |
     sort == ["httproutes","referencegrants"])
' "$work/infra" >/dev/null || fail "redirect, policy or tenant RBAC"

for project in corner-bakery harbour-gym; do
  kubectl kustomize "$base/$project" | yq -N -o=json >"$work/$project"
done
# Keep the reviewed Tenant intact and the local input out of the cluster.
yq -N -o=json "$base/harbour-gym/tenant.yaml" >"$work/tenant"
jq -se --slurpfile tenant "$work/tenant" '[.[] | select(.kind == "Tenant")] == $tenant' "$work/harbour-gym" >/dev/null ||
  fail "changed the registered Tenant"
jq -se 'all(.[]; .kind != "Tenant")' "$work/corner-bakery" >/dev/null || fail "leaked local build input"
yq -o=json k8s/bases/components/hosted-domain/project/replacement-transformer-hosted-domain.yaml |
  jq -e 'all(.replacements[].targets[]; .select.kind as $k |
    ($k | length) > 0 and (["Tenant", "WebApp", "ResourceGraphDefinition"] | all(.[]; test("^(" + $k + ")$") | not)))' >/dev/null ||
  fail "transformer could overwrite a reviewed graph or instance"
cat "$work/corner-bakery" "$work/harbour-gym" >"$work/sites"
kubectl kustomize k8s/providers/hetzner/apps | yq -N -o=json >"$work/apps"
valid() {
  jq -ne --slurpfile apps "$1" --slurpfile gateway "$work/gateway" -f "$base/check.jq" >/dev/null
}
valid "$work/apps" || fail "invalid or overlapping production domain"
valid "$work/sites" || fail "two independent projects"
jq -se '
  [.[] | select(.kind == "HTTPRoute" and .metadata.name == "hosted-domain") | .spec.rules[0].backendRefs] ==
  [[{name:"web",port:8080}],[{name:"site",port:80}]]
' "$work/sites" >/dev/null || fail "declaration did not select the local Service and port"
# Change every occurrence together so only the ownership check can detect a collision.
for reserved in bakery.example login.devantler.tech; do
  sed "s/gym[.]example/$reserved/g" "$work/sites" >"$work/conflict"
  if valid "$work/conflict"; then fail "accepted duplicate or reserved approval"; fi
done
# Exercise the legacy-listener check without naming an existing site.
jq '.spec.listeners += [{hostname:"gym.example"}]' "$work/gateway" >"$work/conflict"
if jq -ne --slurpfile apps "$work/sites" --slurpfile gateway "$work/conflict" -f "$base/check.jq" >/dev/null; then
  fail "claimed a manually managed name"
fi

# Flux deploys the generated route. Check its hosts even before KRO sets the label.
jq 'if .kind == "HTTPRoute" and .metadata.name == "hosted-domain"
    then .spec.hostnames[0]="unapproved.example" else . end' "$work/sites" >"$work/conflict"
if valid "$work/conflict"; then fail "generated route outside its approval"; fi

cp "$fixtures/user-info.yaml" "$work/user.yaml"
cp "$fixtures/values.yaml" "$work/values.yaml"
apply_case() {
  local rc=0 pass=0 deny=0 skip=0
  case $2 in pass) pass=1 ;; fail) deny=1 ;; skip) skip=1 ;; esac
  kyverno apply "$1" -r "$work/resource.json" -f "$work/values.yaml" --userinfo "$work/user.yaml" \
    --remove-color >"$work/result" 2>&1 || rc=$?
  if [[ $rc != "$deny" ]] || ! grep -Fq "pass: $pass, fail: $deny, warn: 0, error: 0, skip: $skip" "$work/result"; then
    cat "$work/result" >&2
    fail "$case_name ($1, expected $2)"
  fi
}
# The same request must change outcome when its protection is removed.
probe() {
  local case_name=$1
  jq "$2" "$work/input" >"$work/resource.json"
  apply_case "$policy" "$3"
  yq "$4" "$policy" >"$work/without.yaml"
  apply_case "$work/without.yaml" "$5"
  echo "$case_name: $3 -> $5"
}
deny() {
  probe "$2" "$3" fail "del(.spec.validations[$1])" pass
}

policy="$policies/restrict-hosted-domains.yaml"
jq 'select(.kind == "ListenerSet")' "$work/corner-bakery" >"$work/input"
case_name="approved listener"
cp "$work/input" "$work/resource.json"
apply_case "$policy" pass
deny 1 "ListenerSet foreign" '.spec.listeners[0].hostname="gym.example"'
deny 1 "ListenerSet platform" '.spec.listeners[0].hostname="login.devantler.tech"'
deny 1 "ListenerSet first claimant" '.spec.listeners[0].hostname="unclaimed.example"'
deny 1 "ListenerSet wildcard" '.spec.listeners[0].hostname="*.bakery.example"'
deny 1 "missing hostname" 'del(.spec.listeners[1].hostname)'
deny 1 "forged approval" '.metadata.labels["platform.devantler.tech/hosted-domain"]="gym.example" | .spec.listeners[0].hostname="gym.example"'
deny 2 "foreign parent" '.spec.parentRef.namespace = "other"'
deny 2 "another set" '.metadata.name = "second"'
deny 3 "plain HTTP" '.spec.listeners[1] |= (.protocol = "HTTP" | .port = 80 | del(.tls))'
deny 3 "alternate port" '.spec.listeners[0].port = 8443'
deny 3 "pass through" '.spec.listeners[0].tls.mode = "Passthrough"'
deny 4 "foreign Secret" '.spec.listeners[1].tls.certificateRefs[0].name = "hosted-harbour-gym"'
deny 4 "extra Secret" '.spec.listeners[1].tls.certificateRefs += [{name:"other"}]'
deny 5 "all namespaces" '.spec.listeners[0].allowedRoutes.namespaces.from = "All"'
deny 5 "namespace selector" '.spec.listeners[0].allowedRoutes.namespaces = {from:"Selector",selector:{}}'
deny 6 "implicit route kinds" 'del(.spec.listeners[0].allowedRoutes.kinds)'
deny 6 "extra route kind" '.spec.listeners[1].allowedRoutes.kinds += [{kind:"GRPCRoute"}]'
deny 6 "another API group" '.spec.listeners[1].allowedRoutes.kinds[0].group = "other.example"'
sed 's/bakery[.]example/portal.devantler.tech/g' "$fixtures/values.yaml" >"$work/values.yaml"
deny 0 "reserved zone" '.spec.listeners[0].hostname="portal.devantler.tech" | .spec.listeners[1].hostname="www.portal.devantler.tech"'
yq 'del(.namespaceSelector[0].labels."platform.devantler.tech/hosted-domain")' "$fixtures/values.yaml" >"$work/values.yaml"
deny 1 "missing namespace approval" '.'
yq '.userInfo.username="system:serviceaccount:flux-system:kustomize-controller"' "$fixtures/user-info.yaml" >"$work/user.yaml"
case_name="registration before KRO copies approval"
cp "$work/input" "$work/resource.json"
apply_case "$policy" pass
deny 1 "platform listener mismatch" '.spec.listeners[0].hostname = "unapproved.example"'

policy="$policies/restrict-tenant-route-hostnames.yaml"
cp "$fixtures/user-info.yaml" "$work/user.yaml"
cp "$fixtures/values.yaml" "$work/values.yaml"
jq 'select(.kind == "HTTPRoute" and .metadata.name == "hosted-domain")' "$work/corner-bakery" >"$work/input"
probe "approved pair" . skip 'del(.spec.matchConditions[0])' fail
deny -1 "no platform approval" '.spec.hostnames=["corner-bakery.platform.devantler.tech"]'
deny -1 "foreign domain" '.spec.hostnames=["gym.example"]'
deny -1 "first claimant" '.spec.hostnames=["unclaimed.example"]'
deny -1 "wildcard" '.spec.hostnames=["*.bakery.example"]'
deny -1 "missing hostnames" 'del(.spec.hostnames)'
deny -1 "empty hostnames" '.spec.hostnames=[]'
deny -1 "forged route approval" '.metadata.labels["platform.devantler.tech/hosted-domain"]="gym.example" | .spec.hostnames=["gym.example"]'
deny -1 "unenrolled namespace" '.metadata.namespace="unlisted"'
for zone in devantler.tech platform.lan; do
  sed "s/bakery[.]example/portal.$zone/g" "$fixtures/values.yaml" >"$work/values.yaml"
  guard="!d.endsWith('.$zone') &&" probe "mistaken $zone approval" ".spec.hostnames=[\"portal.$zone\"]" fail \
    '.spec.matchConditions[0].expression |= (split(strenv(guard)) | join(""))' skip
done

# Use an actual approved WebApp route, unchanged, before and after enrolment.
legacy=tests/restrict-tenant-route-hostnames
yq -N -o=json 'select(.metadata.name == "approved-staging-hostname")' "$legacy/resources.yaml" >"$work/input"
project=$(jq -er '.metadata.namespace' "$work/input")
approved=$(jq -er '.spec.hostnames[0]' "$work/input")
export entry="'$approved', "
retire='.spec.validations[].expression |= (split(strenv(entry)) | join(""))'
rule=$(yq '.spec.validations | to_entries[] | select(.value.expression | contains(strenv(entry))) | .key' "$policy")
USER_ID="system:serviceaccount:$project:$project" yq '.userInfo.username=strenv(USER_ID)' "$legacy/user-info.yaml" >"$work/user.yaml"
cp "$legacy/values.yaml" "$work/values.yaml"
probe "original platform address" . pass "$retire" fail
deny "$rule" "unenrolled custom address" '.spec.hostnames=["bakery.example"]'
PROJECT="$project" yq '(.namespaceSelector[] | select(.name == strenv(PROJECT)).labels."platform.devantler.tech/hosted-domain") = "bakery.example"' \
  "$legacy/values.yaml" >"$work/values.yaml"
deny "$rule" "allow-listed project, foreign domain" '.spec.hostnames=["gym.example"]'
deny "$rule" "allow-listed project, missing hostnames" 'del(.spec.hostnames)'
deny "$rule" "allow-listed project, empty hostnames" '.spec.hostnames=[]'
for actor in project KRO; do
  if [[ $actor == KRO ]]; then cp tests/restrict-webapp-child-ownership/user-info.yaml "$work/user.yaml"; fi
  probe "$actor platform address" . pass "$retire" fail
  probe "$actor hosted address" '.spec.hostnames=["www.bakery.example"]' skip 'del(.spec.matchConditions[0])' fail
  probe "$actor mixed route" '.spec.hostnames+=["bakery.example"]' fail \
    '.spec.matchConditions[0].expression |= sub("hostnames.all", "hostnames.exists")' skip
done
