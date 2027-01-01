#!/usr/bin/env bash
# Prove the public token issuer's proxy (devantler-tech/monorepo ADR 0020, decision 10; #6606) can
# serve exactly the issuer's two public documents, and that only the Gateway can reach it.
#
# 1. Static: one route publishes exactly the two documents, to read, only the Gateway reaches the
#    proxy, the proxy reaches only the API server, its account has no binding, and its arguments are exactly the reviewed ones. Each way to
#    loosen that is refused.
# 2. The API server's issuers: exactly the reviewed ones, in their reviewed order, in one patch. The first
#    signs. Dropping the former one cuts pods that still hold its tokens off from the API server, so
#    this fails until that is decided (#6606).
# 3. Behaviour: runs the Deployment's own pinned image with its own arguments, and proves it refuses
#    every other path, every other method and every other Host before the API server sees them.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
app="${root}/k8s/bases/infrastructure/oidc-issuer"
readonly mail_issuer_patch='k8s/providers/hetzner/infrastructure/stalwart/server/patches/enable-native-oidc.yaml'
readonly aws_identity_dir='k8s/providers/hetzner/infrastructure/operations/aws-workload-identity'
readonly ses_identity_dir='k8s/providers/hetzner/infrastructure/operations/aws-ses-workload-identity'
readonly site_sender_role='k8s/providers/hetzner/apps/business-site-ses/role.yaml'
readonly identity_sender_role='k8s/providers/hetzner/apps/customer-identity-ses/role.yaml'
readonly mail_sender_role='k8s/bases/components/mail-sender/role.yaml'
readonly relay_rotation_role='k8s/providers/hetzner/apps/ses-relay-rotation/role.yaml'
readonly issuer_mentions='oidc-issuer|oidc\.(\$\{[A-Za-z_]+[}:]|platform\.devantler\.tech)'
# Under TMPDIR, so a local Docker VM that shares only the home folder can mount it.
work="$(mktemp -d "${TMPDIR:-/tmp}/oidc-issuer.XXXXXX")"
container=''
completed=0
# Remove the container and the work directory, and fail any exit that did not reach the PASS.
cleanup() {
  if [[ -n "${container}" ]]; then
    docker rm -f "${container}" >/dev/null 2>&1 || true
  fi
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: oidc issuer: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT
fail() {
  printf 'FAIL: oidc issuer: %s\n' "$1" >&2
  exit 1
}
for tool in curl docker jq kubectl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

# Literal on purpose: Flux fills in the domain, and the backslash belongs to the regular expression.
# shellcheck disable=SC2016
args_want='["proxy","--address=0.0.0.0","--port=8001","--accept-hosts=^oidc\\.\\Q${domain}\\E$","--accept-paths=^/(\\.well-known/openid-configuration|openid/v1/jwks)$","--reject-methods=^.?.?$,^.....+$,^[^G]..$,^G[^E].$,^GE[^T]$,^[^H]...$,^H[^E]..$,^HE[^A].$,^HEA[^D]$"]'

# check <rendered.json>: an array of the app's documents. Prints the first reason it is not acceptable.
check() {
  local docs="$1"
  # shellcheck disable=SC2016
  local rules='
    def kind($k): [.[] | select(.kind == $k)];
    def one($k): kind($k) | if length == 1 then .[0] else {} end;
    one("Deployment") as $d | $d.spec.template.spec as $pod | ($pod.containers // [] | .[0] // {}) as $c |
    one("CiliumNetworkPolicy") as $cnp | one("Service") as $svc | one("HTTPRoute").spec as $route |
    {"app.kubernetes.io/name": "oidc-issuer", "app.kubernetes.io/instance": "oidc-issuer"} as $labels |
    if ([.[].kind] | sort) != ["CiliumNetworkPolicy", "Deployment", "HTTPRoute", "Namespace", "NetworkPolicy", "PodDisruptionBudget", "Service", "ServiceAccount"]
      then "the app is not exactly the proxy and its route: \([.[].kind] | sort | join(" "))"
    elif any(.[]; .kind != "Namespace" and .metadata.namespace != "oidc-issuer") then "a resource is outside the namespace"
    elif one("Namespace").metadata.labels["pod-security.kubernetes.io/enforce"] != "restricted" then "the namespace is not restricted"
    elif one("ServiceAccount").automountServiceAccountToken != false or $pod.automountServiceAccountToken != false then "the token is mounted automatically"
    elif $pod.serviceAccountName != "oidc-issuer" then "the proxy does not run as its own account"
    elif ($pod.containers | length) != 1 or ($pod | has("initContainers")) or ($pod | has("hostNetwork")) then "the pod runs more than the proxy"
    elif ($c.image | test("^docker\\.io/alpine/k8s:[^@]+@sha256:[0-9a-f]{64}$") | not) then "the image is not digest-pinned"
    elif $c.command != ["kubectl"] then "the proxy is not kubectl"
    elif $c.args != $want then "the proxy arguments are not the reviewed ones"
    elif $c.securityContext.readOnlyRootFilesystem != true or $c.securityContext.allowPrivilegeEscalation != false or
      $c.securityContext.capabilities.drop != ["ALL"] or $c.securityContext.runAsNonRoot != true then "the container is not locked down"
    elif [$pod.volumes[] | select(has("projected")) | .projected.sources[] | select(has("serviceAccountToken")) | .serviceAccountToken] !=
      [{"path": "token", "expirationSeconds": 3600}] then "the proxy has no single projected, hour-long token"
    elif any($pod.volumes[]; has("secret") or has("hostPath")) then "the pod mounts a secret or the host"
    elif $cnp.spec.endpointSelector.matchLabels != ($labels | with_entries(.key |= "k8s:" + .)) then "the policy does not select the proxy"
    elif $cnp.spec.enableDefaultDeny != {"ingress": true, "egress": true} then "the policy is not deny-by-default both ways"
    elif $cnp.spec.ingress != [{"fromEntities": ["ingress"], "toPorts": [{"ports": [{"port": "8001", "protocol": "TCP"}]}]}]
      then "something besides the Gateway may reach the proxy"
    elif $route.parentRefs != [{"name": "platform", "namespace": "kube-system", "sectionName": "https"}] then "the route is not on the HTTPS listener alone"
    elif $route.hostnames != ["oidc.${domain}"] then "the route answers for another host"
    elif ($route.rules | length) != 1 or ($route.rules[0] | keys) != ["backendRefs", "filters", "matches"] then "the route has more than its one rule"
    elif $route.rules[0].matches != [{"method": "GET", "path": {"type": "Exact", "value": "/.well-known/openid-configuration"}},
      {"method": "GET", "path": {"type": "Exact", "value": "/openid/v1/jwks"}}] then "the route publishes more than the two documents"
    elif $route.rules[0].backendRefs != [{"name": "oidc-issuer", "port": 80}] then "the route leads elsewhere"
    elif [$route.rules[0].filters[] | .type] != ["RequestHeaderModifier", "ResponseHeaderModifier"] or
      $route.rules[0].filters[0].requestHeaderModifier != {"remove": ["Authorization", "Cookie",
        "Impersonate-User", "Impersonate-Uid", "Impersonate-Group", "Sec-WebSocket-Protocol", "Audit-ID"]}
      then "a caller can pass its own credential or identity on"
    elif $route.rules[0].filters[1].responseHeaderModifier != {
      "remove": ["Audit-Id", "X-Kubernetes-Pf-Flowschema-Uid", "X-Kubernetes-Pf-Prioritylevel-Uid"],
      "set": [{"name": "Strict-Transport-Security", "value": "max-age=63072000; includeSubDomains; preload"}, {"name": "X-Content-Type-Options", "value": "nosniff"}]}
      then "the answer is not cleaned as reviewed"
    elif $cnp.spec.egress != [{"toEntities": ["kube-apiserver"], "toPorts": [{"ports": [{"port": "443", "protocol": "TCP"}, {"port": "6443", "protocol": "TCP"}]}]}]
      then "the proxy reaches more than the API server"
    elif one("NetworkPolicy").spec != {"podSelector": {}, "policyTypes": ["Ingress", "Egress"]} then "the namespace is not closed by default"
    elif $svc.spec.type != "ClusterIP" or $svc.spec.selector != $labels or
      $svc.spec.ports != [{"name": "http", "port": 80, "targetPort": "http", "protocol": "TCP"}] then "the Service does not lead to the proxy alone"
    elif $d.spec.replicas != 2 or one("PodDisruptionBudget").spec != {"maxUnavailable": 1, "selector": {"matchLabels": $labels}}
      then "one node drain can take the issuer down"
    else empty end'
  jq -r --argjson want "${args_want}" "${rules}" "${docs}"
}

kubectl kustomize "${app}" | yq -o=json -I=0 '.' | jq -s '.' >"${work}/app.json" || fail 'the app does not render'
reason="$(check "${work}/app.json")" || fail 'the checks did not run'
[[ -z "${reason}" ]] || fail "${reason}"
grep -Fxq '  - ../../../bases/infrastructure/oidc-issuer/' "${root}/k8s/providers/hetzner/infrastructure/kustomization.yaml" ||
  fail 'the issuer is missing from production infrastructure'
# A cloud trust declaration consumes the issuer's tokens without publishing a route.
# Only the reviewed issuer fields may name it, and each role names one STS audience and one subject.
aws_issuer_consumer() {
  local file="$1" kind="$2" name="$3" subject="${4:-}"
  yq -N -o=json -I=0 'explode(.)' "${file}" 2>/dev/null |
    jq -se --arg kind "${kind}" --arg name "${name}" --arg subject "${subject}" --arg mentions "${issuer_mentions}" '
      def without_provider_name: del(.metadata.annotations["crossplane.io/external-name"]);
      "oidc.platform.devantler.tech" as $host |
      ("arn:aws:iam::939001610192:oidc-provider/" + $host) as $arn |
      select(length == 1) | .[0] |
      select(.apiVersion == "iam.aws.m.upbound.io/v1beta1" and .kind == $kind and
        .metadata.name == $name and .metadata.namespace == "aws") |
      if $kind == "Role" then
        select((.spec.forProvider.assumeRolePolicy | fromjson) == {
          Version:"2012-10-17", Statement:[{
            Effect:"Allow", Principal:{Federated:$arn}, Action:"sts:AssumeRoleWithWebIdentity",
            Condition:{StringEquals:{($host+":aud"):"sts.amazonaws.com",($host+":sub"):$subject}}
          }]
        }) | del(.spec.forProvider.assumeRolePolicy) |
        if $name == "platform-workload-identity-iam-canary" then
          select((.spec.forProvider.inlinePolicy | map(.policy |= fromjson)) == [{
            name:"read-platform-issuer",
            policy:{Version:"2012-10-17", Statement:[{Effect:"Allow",Action:"iam:GetOpenIDConnectProvider",Resource:$arn}]}
          }]) | del(.spec.forProvider.inlinePolicy)
        elif $name == "platform-workload-identity-ses-canary" then
          select((.spec.forProvider.inlinePolicy | map(.policy |= fromjson)) == [{
            name:"read-company-mail-identity",
            policy:{Version:"2012-10-17", Statement:[{
              Effect:"Allow", Action:["ses:GetEmailIdentity", "ses:ListTagsForResource"],
              Resource:"arn:aws:ses:eu-central-1:939001610192:identity/devantler.tech"
            }]}
          }]) | del(.spec.forProvider.inlinePolicy)
        elif $name == "ses-relay-rotation" then
          select((.spec.forProvider | keys) == ["description","inlinePolicy","maxSessionDuration"] and
            .spec.forProvider.maxSessionDuration == 3600 and
            (.spec.forProvider.inlinePolicy | map(.policy |= fromjson)) == [{
              name:"list-relay-access-keys",
              policy:{Version:"2012-10-17", Statement:[{
                Effect:"Allow", Action:"iam:ListAccessKeys", Resource:"arn:aws:iam::939001610192:user/email/email-smtp"
              }]}
            }]) | del(.spec.forProvider.inlinePolicy)
        elif $name == "mail-sender-PROJECT" then
          select((.spec.forProvider | keys) == ["description","inlinePolicy","maxSessionDuration","tags"] and
            .spec.forProvider.maxSessionDuration == 3600 and
            (.spec.forProvider.inlinePolicy | map(.policy |= fromjson)) == [{
              name:"write-to-the-customer",
              policy:{Version:"2012-10-17", Statement:[{
                Effect:"Allow", Action:["ses:SendEmail", "ses:SendRawEmail"],
                Resource:[
                  "arn:aws:ses:eu-central-1:939001610192:identity/devantler.tech",
                  "arn:aws:ses:eu-central-1:939001610192:configuration-set/mail-sender-${aws:PrincipalTag/project}"
                ],
                Condition:{
                  StringEquals:{
                    "ses:TenantName":"${aws:PrincipalTag/project}",
                    "ses:FromAddress":"${aws:PrincipalTag/project}@send.devantler.tech",
                    "ses:FeedbackAddress":"postmaster@devantler.tech"
                  },
                  "ForAllValues:StringEquals":{"ses:Recipients":"${aws:PrincipalTag/recipient}"},
                  Null:{"ses:Recipients":"false"}
                }
              }]}
            }]) | del(.spec.forProvider.inlinePolicy)
        else . end
      else
        select(.spec.forProvider.url == ("https://" + $host) and .spec.forProvider.clientIdList == ["sts.amazonaws.com"]) |
        del(.spec.forProvider.url) |
        if $name == "platform-workload-identity-readback" then
          select(.metadata.annotations["crossplane.io/external-name"] == $arn and .spec.managementPolicies == ["Observe"]) |
          without_provider_name
        else . end
      end |
      tostring | test($mentions) | not' >/dev/null 2>&1
}

# Files outside the app may refer to this issuer only through reviewed consumer settings.
# Nothing there may answer for this host, open the namespace or bind its account.
# named_elsewhere <root>: the files outside the app, below <root>/k8s, that name the issuer.
named_elsewhere() {
  local broker="$1/k8s/bases/infrastructure/github-credentials" file want
  grep -rlE "${issuer_mentions}" "$1/k8s" |
    while IFS= read -r file; do
      want=''
      case "${file}" in
        "$1/k8s/bases/infrastructure/oidc-issuer/"* | \
          "$1/k8s/providers/hetzner/infrastructure/kustomization.yaml") continue ;;
        "$1/${aws_identity_dir}/open-id-connect-provider.yaml")
          if aws_issuer_consumer "${file}" OpenIDConnectProvider platform-workload-identity; then continue; fi
          ;;
        "$1/${aws_identity_dir}/open-id-connect-provider-readback.yaml")
          if aws_issuer_consumer "${file}" OpenIDConnectProvider platform-workload-identity-readback; then continue; fi
          ;;
        "$1/${aws_identity_dir}/role-canary.yaml")
          if aws_issuer_consumer "${file}" Role platform-workload-identity-iam-canary system:serviceaccount:crossplane-system:provider-aws-iam; then continue; fi
          ;;
        "$1/${ses_identity_dir}/role-ses-canary.yaml")
          if aws_issuer_consumer "${file}" Role platform-workload-identity-ses-canary system:serviceaccount:crossplane-system:provider-aws-sesv2; then continue; fi
          ;;
        "$1/${aws_identity_dir}/validating-admission-policy-aws-workload-identity.yaml")
          if yq -N -o=json -I=0 '.' "${file}" 2>/dev/null |
            jq -se --arg mentions "${issuer_mentions}" '
              length == 1 and (.[0] |
                .kind == "ValidatingAdmissionPolicy" and .metadata.name == "restrict-aws-workload-identity-issuer" and
                [.spec.variables[] | select(.name == "issuerHost")] ==
                  [{name: "issuerHost", expression: ("\u0027oidc.platform.devantler.tech\u0027")}] and
                ([del(.spec.variables[0]) | .. | strings | select(test($mentions))] | length == 0))' >/dev/null; then continue; fi
          ;;
        "$1/${site_sender_role}")
          if aws_issuer_consumer "${file}" Role business-site-ses system:serviceaccount:business-site:business-site-ses; then continue; fi
          ;;
        "$1/${identity_sender_role}")
          if aws_issuer_consumer "${file}" Role customer-identity-ses system:serviceaccount:customer-identity:customer-identity-ses; then continue; fi
          ;;
        "$1/${mail_sender_role}")
          if aws_issuer_consumer "${file}" Role mail-sender-PROJECT system:serviceaccount:PROJECT:mail-sender; then continue; fi
          ;;
        "$1/${mail_issuer_patch}")
          if yq -N -o=json -I=0 '.' "${file}" 2>/dev/null |
            jq -se --arg issuer "--oidc-issuer=https://dex.\${domain}" '. == [[
              {op:"test",path:"/spec/template/spec/initContainers/1/name",value:"configure"},
              {op:"add",path:"/spec/template/spec/initContainers/1/args/-",value:$issuer}
            ]]' >/dev/null; then
            continue
          fi
          ;;
        "$1/k8s/providers/hetzner/apps/openbao/auth-backend-flux-sops.yaml")
          if yq -N -o=json -I=0 '.' "${file}" 2>/dev/null |
            jq -se --arg issuer 'https://oidc.${domain}' '
              length == 1 and (.[0] | .kind == "AuthBackend" and .apiVersion == "jwt.vault.m.upbound.io/v1alpha1" and
                .metadata.namespace == "openbao" and .metadata.name == "flux-sops" and
                .spec.forProvider == {type: "jwt", path: "flux-sops", boundIssuer: $issuer, oidcDiscoveryUrl: $issuer} and
                ([del(.spec.forProvider) | .. | strings | select(contains($issuer))] | length == 0))' >/dev/null; then continue; fi
          ;;
        "$1/k8s/providers/hetzner/infrastructure/controllers/openbao/cilium-network-policy-flux-issuer.yaml")
          if yq -N -o=json -I=0 '.' "${file}" 2>/dev/null |
            jq -se --arg issuer 'oidc.${domain}' '
              length == 1 and (.[0] | .kind == "CiliumNetworkPolicy" and .apiVersion == "cilium.io/v2" and .metadata.namespace == "openbao" and
                .metadata.name == "allow-flux-sops-issuer-discovery" and .spec == {
                  endpointSelector: {matchLabels: {"app.kubernetes.io/name": "openbao", "app.kubernetes.io/instance": "openbao"}},
                  egress: [{toFQDNs: [{matchName: $issuer}], toPorts: [{ports: [{port: "443", protocol: "TCP"}]}]}]
                } and ([del(.spec.egress) | .. | strings | select(contains($issuer))] | length == 0))' >/dev/null; then continue; fi
          ;;
        "${broker}/runtime/broker/config-map-gate.yaml") want='ConfigMap github-broker' ;;
        "${broker}/runtime/broker/deployment.yaml") want='Deployment github-broker' ;;
        "${broker}/cilium-network-policy.yaml") want='CiliumNetworkPolicy github-broker' ;;
        "$1/${relay_rotation_role}")
          if aws_issuer_consumer "${file}" Role ses-relay-rotation system:serviceaccount:ses-relay-rotation:ses-relay-rotation; then continue; fi
          ;;
      esac
      [[ -n "${want}" && "$(yq -N '.kind + " " + .metadata.namespace' "${file}" 2>/dev/null)" == "${want}" ]] || printf '%s\n' "${file}"
    done
}
# open_routes <root>: the routes that would answer for any host, or for every name below the domain. Only
# the redirect of plain HTTP may: it is on the HTTP listener alone.
open_routes() {
  grep -rlE 'kind["'"'"']?: *["'"'"']?(HTTPRoute|GRPCRoute|TLSRoute)' "$1/k8s" | while IFS= read -r file; do
    # A list is a patch, not an object. A file that cannot be read counts as open.
    { yq -N -o=json -I=0 'select(tag == "!!map") | select(.kind == "HTTPRoute" or .kind == "GRPCRoute" or .kind == "TLSRoute")' "${file}" 2>/dev/null ||
      printf '{}\n'; } | jq -r --arg file "${file#"$1/"}" 'select((.spec.hostnames // []) == [] or any(.spec.hostnames[]; startswith("*")))
        | select([$file, .metadata.name, [.spec.parentRefs[]?.sectionName]] != ["k8s/bases/infrastructure/gateway/http-route.yaml", "http-redirect", ["http"]]) | $file'
  done
}
[[ -z "$(open_routes "${root}")" ]] || fail "a route answers for any host: $(open_routes "${root}")"
elsewhere="$(named_elsewhere "${root}")"
[[ -z "${elsewhere}" ]] || fail "something outside the app names the issuer: ${elsewhere}"

count=0
while IFS= read -r line; do
  mkdir -p "${work}/elsewhere-${count}/k8s/bases/x"
  printf '%b' "${line}" >"${work}/elsewhere-${count}/k8s/bases/x/other.yaml"
  [[ -n "$(named_elsewhere "${work}/elsewhere-${count}")$(open_routes "${work}/elsewhere-${count}")" ]] || fail "a file outside the app may answer for the issuer: ${line}"
  count=$((count + 1))
done <<'CASES'
kind: HTTPRoute\nspec:\n  hostnames: ["oidc.${domain}"]\n
kind: HTTPRoute\nspec:\n  hostnames:\n    - 'oidc.${domain}'\n
kind: HelmRelease\nspec:\n  values:\n    httpRoute:\n      hostnames:\n        - oidc.${domain}\n
patches:\n  - patch: |-\n      - op: add\n        path: /spec/hostnames/-\n        value: oidc.${domain}\n
kind: CiliumNetworkPolicy\nmetadata:\n  namespace: oidc-issuer\n
kind: CiliumClusterwideNetworkPolicy\nspec:\n  endpointSelector:\n    matchLabels:\n      k8s:io.kubernetes.pod.namespace: oidc-issuer\n
kind: ClusterRoleBinding\nsubjects:\n  - {kind: ServiceAccount, name: oidc-issuer, namespace: oidc-issuer}\n
kind: ReferenceGrant\nmetadata: {name: x, namespace: oidc-issuer}\n
kind: HTTPRoute\nspec: {hostnames: [oidc.platform.devantler.tech]}\n
kind: HTTPRoute\nspec: {hostnames: ["oidc.${other_domain}"]}\n
{"kind": "HTTPRoute", "metadata": {"name": "x"}, "spec": {}}\n
kind: HTTPRoute\nmetadata: {name: x}\nspec: {hostnames: ["*.${domain}"]}\n
kind: HTTPRoute\nmetadata: {name: x}\nspec: {parentRefs: [{name: platform}]}\n
kind: GRPCRoute\nmetadata: {name: x}\nspec: {hostnames: []}\n
kind: HTTPRoute\nmetadata: {name: http-redirect}\nspec: {parentRefs: [{name: platform, sectionName: https}]}\n
kind: HTTPRoute\nspec: {hostnames: [
a: b\n---\nkind: TLSRoute\nmetadata: {name: x}\nspec: {hostnames: ["*"]}\n
CASES
# The broker's three files are excepted only as what they are.
while IFS=$'\t' read -r name line; do
  mkdir -p "${work}/elsewhere-${count}/k8s/bases/infrastructure/github-credentials/runtime/broker"
  printf '%b' "${line}" >"${work}/elsewhere-${count}/k8s/bases/infrastructure/github-credentials/${name}"
  [[ -n "$(named_elsewhere "${work}/elsewhere-${count}")" ]] || fail "a broker file may name the issuer: ${name} ${line}"
  count=$((count + 1))
done <<'CASES'
runtime/broker/config-map-gate.yaml	kind: HTTPRoute\nmetadata: {namespace: github-broker}\nspec: {hostnames: ["oidc.${domain}"]}\n
runtime/broker/config-map-gate.yaml	kind: ConfigMap\nmetadata: {namespace: github-broker}\ndata: {a: "oidc.${domain}"}\n---\nkind: HTTPRoute\nmetadata: {namespace: github-broker}\n
runtime/broker/deployment.yaml	kind: Deployment\nmetadata: {namespace: oidc-issuer}\n
cilium-network-policy.yaml	kind: CiliumNetworkPolicy\nmetadata: {namespace: oidc-issuer}\n
cilium-network-policy.yaml	kind: CiliumClusterwideNetworkPolicy\nmetadata: {name: oidc-issuer}\n
runtime/broker/http-route.yaml	kind: HTTPRoute\nmetadata: {namespace: github-broker}\nspec: {hostnames: ["oidc.${domain}"]}\n
CASES

mail_fixture="${work}/elsewhere-${count}"
mkdir -p "${mail_fixture}/${mail_issuer_patch%/*}"
cp "${root}/${mail_issuer_patch}" "${mail_fixture}/${mail_issuer_patch}"
[[ -z "$(named_elsewhere "${mail_fixture}")" ]] || fail 'the mail setup must use the exact Dex argument'
printf '%s\n' '- op: add' '  path: /spec/hostnames/-' '  value: oidc.platform.devantler.tech' >>"${mail_fixture}/${mail_issuer_patch}"
[[ -n "$(named_elsewhere "${mail_fixture}")" ]] || fail 'the mail setup patch may name the public token issuer'
count=$((count + 1))

# An approved AWS location cannot introduce an issuer reference outside the exact trust fields.
while IFS=$'\t' read -r path mutation; do
  [[ -f "${root}/${path}" ]] || continue
  fixture="${work}/elsewhere-${count}"
  mkdir -p "${fixture}/${path%/*}"
  yq -N -o=json -I=0 '.' "${root}/${path}" | jq "${mutation}" >"${fixture}/${path}"
  [[ -n "$(named_elsewhere "${fixture}")" ]] || fail "an AWS consumer may widen issuer trust: ${path}"
  count=$((count + 1))
done <<CASES
${site_sender_role}	.spec.forProvider.assumeRolePolicy |= (fromjson | .Statement[0].Condition.StringEquals["oidc.platform.devantler.tech:sub"] = "*" | tostring)
${site_sender_role}	.metadata.annotations.alternate = "oidc.platform.devantler.tech"
${identity_sender_role}	.spec.forProvider.assumeRolePolicy |= (fromjson | .Statement[0].Condition.StringEquals["oidc.platform.devantler.tech:sub"] = "system:serviceaccount:business-site:business-site-ses" | tostring)
${mail_sender_role}	.spec.forProvider.assumeRolePolicy |= (fromjson | .Statement[0].Condition.StringEquals["oidc.platform.devantler.tech:sub"] = "system:serviceaccount:*:mail-sender" | tostring)
${mail_sender_role}	.spec.forProvider.inlinePolicy[0].policy |= (fromjson | del(.Statement[0].Condition["ForAllValues:StringEquals"]) | tostring)
${mail_sender_role}	.spec.forProvider.inlinePolicy[0].policy |= (fromjson | .Statement[0].Action = "ses:*" | tostring)
${mail_sender_role}	.spec.forProvider.managedPolicyArns = ["arn:aws:iam::aws:policy/AdministratorAccess"]
${aws_identity_dir}/role-canary.yaml	.spec.forProvider.inlinePolicy[0].policy |= (fromjson | .Statement[0].Action = "iam:*" | tostring)
${ses_identity_dir}/role-ses-canary.yaml	.spec.forProvider.inlinePolicy[0].policy |= (fromjson | .Statement[0].Action += ["ses:SendEmail"] | tostring)
${ses_identity_dir}/role-ses-canary.yaml	.spec.forProvider.inlinePolicy[0].policy |= (fromjson | .Statement[0].Resource = "*" | tostring)
${ses_identity_dir}/role-ses-canary.yaml	.spec.forProvider.assumeRolePolicy |= (fromjson | .Statement[0].Condition.StringEquals["oidc.platform.devantler.tech:sub"] = "system:serviceaccount:crossplane-system:provider-aws-iam" | tostring)
${aws_identity_dir}/open-id-connect-provider.yaml	.spec.forProvider.clientIdList += ["unreviewed.example"]
${aws_identity_dir}/open-id-connect-provider-readback.yaml	.spec.managementPolicies += ["Update"]
${relay_rotation_role}	.spec.forProvider.assumeRolePolicy |= (fromjson | .Statement[0].Condition.StringEquals["oidc.platform.devantler.tech:aud"] = "*" | tostring)
${relay_rotation_role}	.spec.forProvider.assumeRolePolicy |= (fromjson | .Statement[0].Condition.StringEquals["oidc.platform.devantler.tech:sub"] = "system:serviceaccount:customer-identity:customer-identity-ses" | tostring)
${relay_rotation_role}	.spec.forProvider.inlinePolicy[0].policy |= (fromjson | .Statement[0].Resource = "*" | tostring)
${relay_rotation_role}	.spec.forProvider.inlinePolicy[0].policy |= (fromjson | .Statement[0].Action = "iam:CreateAccessKey" | tostring)
${relay_rotation_role}	.spec.forProvider.managedPolicyArns = ["arn:aws:iam::aws:policy/AdministratorAccess"]
CASES

# The preflight identity is a standalone render. The production apps root must
# omit its namespace, account and role until the protected workload is ready.
kubectl kustomize "${root}/${relay_rotation_role%/*}" |
  yq -N -o=json -I=0 '.' | jq -se '
    length == 3 and
    any(.[]; .kind == "Role" and .metadata.name == "ses-relay-rotation" and .metadata.namespace == "aws") and
    any(.[]; .kind == "Namespace" and .metadata.name == "ses-relay-rotation" and
      .metadata.labels["pod-security.kubernetes.io/enforce"] == "restricted") and
    any(.[]; .kind == "ServiceAccount" and .metadata.name == "ses-relay-rotation" and
      .metadata.namespace == "ses-relay-rotation" and .automountServiceAccountToken == false)' >/dev/null ||
  fail 'the relay rotation preflight is missing its restricted identity'
kubectl kustomize "${root}/k8s/providers/hetzner/apps" |
  yq -N -o=json -I=0 '.' | jq -se '
    length > 0 and all(.[]; .metadata.name != "ses-relay-rotation" and .metadata.namespace != "ses-relay-rotation")' >/dev/null ||
  fail 'the relay rotation preflight must remain outside the production apps render'

while IFS=$'\t' read -r mutation want; do
  jq "${mutation}" "${work}/app.json" >"${work}/mutant.json" || fail "the mutation does not apply: ${mutation}"
  jq -e --slurp '.[0] != .[1]' "${work}/app.json" "${work}/mutant.json" >/dev/null || fail "the mutation changed nothing: ${mutation}"
  got="$(check "${work}/mutant.json")" || fail "the checks did not run for: ${mutation}"
  [[ "${got}" == *"${want}"* ]] || fail "the mutation was not refused for its reason: ${mutation} (got: ${got:-accepted})"
  count=$((count + 1))
done <<'CASES'
. += [{"kind":"HTTPRoute","metadata":{"name":"other","namespace":"oidc-issuer"}}]	not exactly the proxy and its route
. += [{"kind":"ClusterRoleBinding","metadata":{"name":"oidc-issuer","namespace":"oidc-issuer"}}]	not exactly the proxy and its route
(.[] | select(.kind == "CiliumNetworkPolicy") | .spec.ingress) = [{"fromEntities":["ingress"]}]	besides the Gateway
(.[] | select(.kind == "CiliumNetworkPolicy") | .spec.ingress[0].fromEntities) = ["world"]	besides the Gateway
(.[] | select(.kind == "CiliumNetworkPolicy") | .spec.ingress) += [{"fromEndpoints":[{}]}]	besides the Gateway
(.[] | select(.kind == "HTTPRoute") | .spec.parentRefs[0].sectionName) = "http"	HTTPS listener alone
(.[] | select(.kind == "HTTPRoute") | .spec.hostnames) += ["example.com"]	another host
(.[] | select(.kind == "HTTPRoute") | .spec.rules) += [{"backendRefs":[{"name":"oidc-issuer","port":80}]}]	more than its one rule
(.[] | select(.kind == "HTTPRoute") | .spec.rules[0].timeouts) = {"request":"0s"}	more than its one rule
(.[] | select(.kind == "HTTPRoute") | .spec.rules[0].matches[0].path) = {"type":"PathPrefix","value":"/"}	more than the two documents
(.[] | select(.kind == "HTTPRoute") | .spec.rules[0].matches) += [{"path":{"type":"Exact","value":"/api"}}]	more than the two documents
(.[] | select(.kind == "HTTPRoute") | .spec.rules[0].matches[1]) |= del(.method)	more than the two documents
(.[] | select(.kind == "HTTPRoute") | .spec.rules[0].backendRefs[0].name) = "other"	leads elsewhere
(.[] | select(.kind == "HTTPRoute") | .spec.rules[0].filters[0].requestHeaderModifier.remove) -= ["Authorization"]	its own credential
(.[] | select(.kind == "HTTPRoute") | .spec.rules[0].filters[0].requestHeaderModifier.set) = [{"name":"Impersonate-User","value":"x"}]	its own credential
(.[] | select(.kind == "HTTPRoute") | .spec.rules[0].filters) |= .[1:]	its own credential
(.[] | select(.kind == "HTTPRoute") | .spec.rules[0].filters[1].responseHeaderModifier.remove) -= ["Audit-Id"]	not cleaned
(.[] | select(.kind == "HTTPRoute") | .spec.rules[0].filters[1].responseHeaderModifier.set) |= .[1:]	not cleaned
(.[] | select(.kind == "CiliumNetworkPolicy") | .spec.enableDefaultDeny.ingress) = false	deny-by-default
(.[] | select(.kind == "CiliumNetworkPolicy") | .spec.egress[0].toEntities) = ["world"]	more than the API server
(.[] | select(.kind == "CiliumNetworkPolicy") | .spec.egress) += [{"toEntities":["world"]}]	more than the API server
(.[] | select(.kind == "CiliumNetworkPolicy") | .spec.endpointSelector.matchLabels) = {}	does not select the proxy
(.[] | select(.kind == "NetworkPolicy") | .spec.policyTypes) = ["Egress"]	closed by default
(.[] | select(.kind == "Namespace") | .metadata.labels) = {}	not restricted
(.[] | select(.kind == "ServiceAccount") | .automountServiceAccountToken) = true	mounted automatically
(.[] | select(.kind == "Deployment") | .spec.template.spec.automountServiceAccountToken) = true	mounted automatically
(.[] | select(.kind == "Deployment") | .spec.template.spec.serviceAccountName) = "default"	its own account
(.[] | select(.kind == "Deployment") | .spec.template.spec.containers[0].args[4]) = "--accept-paths=^/.*"	not the reviewed ones
(.[] | select(.kind == "Deployment") | .spec.template.spec.containers[0].args[3]) = "--accept-hosts=.*"	not the reviewed ones
(.[] | select(.kind == "Deployment") | .spec.template.spec.containers[0].args) |= .[0:5]	not the reviewed ones
(.[] | select(.kind == "Deployment") | .spec.template.spec.containers[0].args) += ["--disable-filter=true"]	not the reviewed ones
(.[] | select(.kind == "Deployment") | .spec.template.spec.containers[0].image) = "docker.io/alpine/k8s:1.37.2"	digest-pinned
(.[] | select(.kind == "Deployment") | .spec.template.spec.containers) += [{"name":"extra"}]	more than the proxy
(.[] | select(.kind == "Deployment") | .spec.template.spec.hostNetwork) = true	more than the proxy
(.[] | select(.kind == "Deployment") | .spec.template.spec.containers[0].securityContext.readOnlyRootFilesystem) = false	locked down
(.[] | select(.kind == "Deployment") | .spec.template.spec.volumes) += [{"name":"s","secret":{"secretName":"s"}}]	mounts a secret
(.[] | select(.kind == "Deployment") | .spec.template.spec.volumes[1].projected.sources[0].serviceAccountToken.expirationSeconds) = 86400	hour-long token
(.[] | select(.kind == "Deployment") | .spec.replicas) = 1	one node drain
(.[] | select(.kind == "Service") | .spec.type) = "LoadBalancer"	lead to the proxy alone
CASES

# issuer_config <talos directory>: prints the first reason the API server's issuer settings are not acceptable.
readonly former_issuer=https://5.75.215.250:6443 public_issuer=https://oidc.platform.devantler.tech
issuer_config() {
  local patch="$1/control-planes/accept-public-token-issuer.yaml" file documents others
  [[ -f "${patch}" ]] || {
    echo 'the issuer patch is missing'
    return
  }
  [[ "$(yq -o=json -I=0 '.' "${patch}")" == "{\"cluster\":{\"apiServer\":{\"extraArgs\":{\"service-account-issuer\":[\"${public_issuer}\",\"${former_issuer}\"],\"service-account-jwks-uri\":\"${public_issuer}/openid/v1/jwks\"}}}}" ]] ||
    {
      echo "the API server's issuers are not the reviewed ones"
      return
    }
  # Talos merges extraArgs key by key, so the same flag in another patch would replace this list, and a
  # deletion ($patch) or a JSON patch (a list) could take it away. So every other file KSail could load,
  # whatever it is called, is parsed, and may set only what the reviewed patches set today: of the
  # documents these kinds, of the cluster's settings these two, of the API server's these three, of
  # its environment only the soft memory limit in MiB, and of its flags these. Talos 1.14 can also
  # configure the API server in documents of its own, and those kinds are refused. Two generated
  # documents may be deleted, by a patch that says nothing else: kube-proxy's and the kubelet's.
  # Every other key is plain text, and a placeholder KSail expands before parsing is only a bare
  # variable: a default would bring text of its own.
  while IFS= read -r -d '' file; do
    [[ "${file}" != "${patch}" ]] || continue
    if grep -oE '[$][{][^}]*[}]?' "${file}" | grep -vE '^[$][{][A-Z0-9_]+[}]$' >/dev/null; then
      echo "another patch has a placeholder with text of its own (${file})"
      return
    fi
    documents="$(yq -o=json -I=0 'explode(.)' "${file}" 2>/dev/null)" && [[ -n "${documents}" ]] || {
      echo "another patch cannot be read: ${file}"
      return
    }
    others="$(jq -rse '
      def beyond($allowed): [keys_unsorted[]] - $allowed | if length > 0 then join(" ") else empty end;
      [.[] | select(. != null) |
        if type != "object" then "a patch that is not a mapping"
        elif . == {apiVersion: "v1alpha1", kind: "KubeProxyConfig", "$patch": "delete"}
          or . == {apiVersion: "v1alpha1", kind: "KubeletConfig", "$patch": "delete"} then empty
        else
          (.. | objects | keys_unsorted[] | select(test("^[A-Za-z0-9._/-]+$") | not) | "another patch has a key that is not plain: \(.)"),
          ({(.kind // "machine and cluster" | tostring): 1} | beyond(["machine and cluster", "HostnameConfig", "ImageVerificationConfig",
            "KubeControllerManagerConfig", "KubeSchedulerConfig", "SecurityProfileConfig",
            "NetworkDefaultActionConfig", "NetworkRuleConfig", "RawVolumeConfig", "VolumeConfig"]) | "another patch is a document of another kind: \(.)"),
          (.cluster // {} | beyond(["apiServer", "network"]) | "another patch sets more of the cluster: \(.)"),
          (.cluster.apiServer // {} | beyond(["auditPolicy", "env", "extraArgs"]) | "another patch sets more of the API server: \(.)"),
          (.cluster.apiServer.env // {} | to_entries[] |
            select(.key != "GOMEMLIMIT" or (.value | type != "string" or (test("\\A[1-9][0-9]{3}MiB\\z") | not))) |
            "another patch sets the environment of the API server: \(.key)"),
          (.cluster.apiServer.extraArgs // {} | beyond(["oidc-client-id", "oidc-groups-claim", "oidc-groups-prefix",
            "oidc-issuer-url", "oidc-username-claim", "oidc-username-prefix", "feature-gates", "runtime-config",
            "audit-log-maxage", "audit-log-maxbackup", "audit-log-maxsize", "audit-log-path"]) |
            "another patch sets other flags of the API server: \(.)")
        end] | if length == 0 then "none" else .[0] end' <<<"${documents}" 2>/dev/null)" || {
      echo "another patch cannot be judged: ${file}"
      return
    }
    [[ "${others}" == none ]] || {
      echo "${others} (${file})"
      return
    }
  done < <(find "$1" \( -type f -o -type l \) -print0)
}
# KSail renders production from this folder alone.
[[ "$(yq '.spec.cluster.distributionConfig' "${root}/ksail.prod.yaml")" == talos ]] ||
  fail 'production is not rendered from talos/, so nothing here guards its API server'
reason="$(issuer_config "${root}/talos")"
[[ -z "${reason}" ]] || fail "${reason}"
cp -R "${root}/talos" "${work}/talos"
patch="${work}/talos/control-planes/accept-public-token-issuer.yaml"
while IFS=$'\t' read -r mutation want; do
  cp "${root}/talos/control-planes/accept-public-token-issuer.yaml" "${patch}"
  yq -i "${mutation}" "${patch}"
  got="$(issuer_config "${work}/talos")"
  [[ "${got}" == *"${want}"* ]] || fail "the issuer change was not refused: ${mutation} (got: ${got:-accepted})"
  count=$((count + 1))
done <<'CASES'
del(.cluster.apiServer.extraArgs["service-account-issuer"][0])	not the reviewed ones
del(.cluster.apiServer.extraArgs["service-account-issuer"][1])	not the reviewed ones
.cluster.apiServer.extraArgs["service-account-issuer"] |= reverse	not the reviewed ones
.cluster.apiServer.extraArgs["service-account-issuer"] += ["https://issuer.example"]	not the reviewed ones
del(.cluster.apiServer.extraArgs["service-account-jwks-uri"])	not the reviewed ones
.cluster.apiServer.extraArgs["service-account-jwks-uri"] = "https://issuer.example/openid/v1/jwks"	not the reviewed ones
.cluster.apiServer.extraArgs["api-audiences"] = "https://oidc.platform.devantler.tech"	not the reviewed ones
.cluster.apiServer.extraArgs["anonymous-auth"] = "true"	not the reviewed ones
CASES
cp "${root}/talos/control-planes/accept-public-token-issuer.yaml" "${patch}"
# Another patch, with that name and content, must be refused for that reason.
readonly second_keys='cluster:\n  apiServer:\n    extraArgs:\n'
while IFS=$'\t' read -r name want content; do
  mkdir "${work}/second-${count}"
  cp -R "${root}/talos" "${work}/second-${count}/talos"
  printf '%b' "${content//KEYS/${second_keys}}" >"${work}/second-${count}/talos/${name}"
  got="$(issuer_config "${work}/second-${count}/talos")"
  [[ "${got}" == *"${want}"* ]] || fail "another patch may change the issuers: ${name} ${content} (got: ${got:-accepted})"
  count=$((count + 1))
done <<'CASES'
cluster/second.yaml	other flags	KEYS      service-account-issuer: https://issuer.example\n
control-planes/second.yml	other flags	KEYS      service-account-issuer: https://issuer.example\n
control-planes/second	other flags	KEYS      service-account-issuer: https://issuer.example\n
cluster/second.yaml	other flags	machine: {}\n---\nKEYS      service-account-issuer: https://issuer.example\n
control-planes/second.json	other flags	{"cluster":{"apiServer":{"extraArgs":{"service-account-issuer":"https://issuer.example"}}}}
control-planes/second.yaml	other flags	KEYS      "service\\u002daccount-issuer": https://issuer.example\n
control-planes/second.yaml	other flags	KEYS      service_account_jwks_uri: https://issuer.example\n
control-planes/second.yaml	other flags	KEYS      service-account-signing-endpoint: /run/signer.sock\n
control-planes/second.yaml	other flags	KEYS      service-account-max-token-expiration: 24h\n
control-planes/second.yaml	other flags	KEYS      api-audiences: https://issuer.example\n
control-planes/second.yaml	other flags	KEYS      anonymous-auth: "true"\n
control-planes/second.yaml	not plain	KEYS      anonymous-auth=true: ""\n
control-planes/second.yaml	not plain	KEYS      $patch: delete\n
control-planes/second.yaml	not plain	cluster:\n  apiServer:\n    $patch: delete\n
control-planes/second.yaml	not plain	$patch: delete\n
control-planes/second.yaml	text of its own	cluster:\n  apiServer:\n    "${X:-$patch}": delete\n
control-planes/second.yaml	text of its own	machine:\n  env:\n    A: "${X:-b}"\n
control-planes/second.yaml	not plain	KEYS      service-account-is${NOPE}suer: https://issuer.example\n
control-planes/second.yaml	not plain	KEYS      !!binary c2VydmljZS1hY2NvdW50LWlzc3Vlcg==: https://issuer.example\n
control-planes/second.yaml	the environment	cluster:\n  apiServer:\n    env:\n      A: b\n
control-planes/second.yaml	the environment	cluster:\n  apiServer:\n    env:\n      GOMEMLIMIT: 4000MiB\n      HTTPS_PROXY: http://proxy.example\n
control-planes/second.yaml	the environment	cluster:\n  apiServer:\n    env:\n      GOMEMLIMIT: 4000\n
control-planes/second.yaml	the environment	cluster:\n  apiServer:\n    env:\n      GOMEMLIMIT: 1MiB\n
control-planes/second.yaml	the environment	cluster:\n  apiServer:\n    env:\n      GOMEMLIMIT: "4000MiB\\nA"\n
control-planes/second.yaml	the environment	cluster:\n  apiServer:\n    env:\n      GOMEMLIMIT: "4000MiB\\n"\n
control-planes/second.yaml	the environment	cluster:\n  apiServer:\n    env:\n      - GOMEMLIMIT\n
control-planes/second.yaml	more of the API server	cluster:\n  apiServer:\n    extraVolumes:\n      - hostPath: /a\n        mountPath: /b\n
control-planes/second.yaml	other flags	KEYS      audit-policy-file: /etc/kubernetes/audit/audit-policy.yaml\n
control-planes/second.yaml	more of the cluster	cluster:\n  controlPlane:\n    endpoint: https://issuer.example:6443\n
control-planes/second.yaml	more of the cluster	cluster:\n  serviceAccount:\n    key: c2VjcmV0\n
control-planes/second.yaml	another kind	apiVersion: v1alpha1\nkind: KubeAPIServerConfig\n
control-planes/second.yaml	another kind	apiVersion: v1alpha1\nkind: KubeAuthenticationConfig\n
cluster/second.yaml	another kind	machine: {}\n---\napiVersion: v1alpha1\nkind: KubeAPIServerConfig\n
control-planes/second.yaml	not plain	apiVersion: v1alpha1\nkind: KubeAPIServerConfig\n$patch: delete\n
control-planes/second.yaml	not plain	apiVersion: v1alpha1\nkind: KubeAuthenticationConfig\n$patch: delete\n
control-planes/second.yaml	not plain	apiVersion: v1alpha1\nkind: KubeProxyConfig\n$patch: delete\nextraArgs: {}\n
control-planes/second.yaml	another kind	apiVersion: v1alpha1\nkind: KubeletConfig\nextraArgs: {}\n
control-planes/second.yaml	more of the cluster	cluster:\n  controllerManager:\n    extraArgs: {}\n
control-planes/second.yaml	not a mapping	- op: remove\n  path: /cluster/apiServer/extraArgs\n
control-planes/second.json	not a mapping	[{"op":"remove","path":"/cluster/apiServer/extraArgs"}]
control-planes/second.yaml	cannot be read	cluster: [\n
control-planes/second.yaml	cannot be judged	cluster:\n  apiServer:\n    - extraArgs\n
CASES

# The proxy's own image and arguments, with Flux's substitution done. Outside the cluster it needs a
# kubeconfig; this one points at a closed port, so a request it lets through fails upstream (not 403)
# and one it refuses gets 403.
host=oidc.platform.example.test
image="$(jq -r '.[] | select(.kind == "Deployment") | .spec.template.spec.containers[0].image' "${work}/app.json")"
args=()
# shellcheck disable=SC2016
while IFS= read -r arg; do args+=("${arg//'${domain}'/platform.example.test}"); done < <(jq -r '.[]' <<<"${args_want}")
mkdir -p "${work}/kube"
printf 'apiVersion: v1\nkind: Config\nclusters: [{name: c, cluster: {server: "http://127.0.0.1:9"}}]\nusers: [{name: u, user: {}}]\ncontexts: [{name: x, context: {cluster: c, user: u}}]\ncurrent-context: x\n' \
  >"${work}/kube/config"
chmod -R a+rX "${work}" "${work}/kube"
# shellcheck source=/dev/null
source "${root}/scripts/tests/lib/pinned-download.shlib"
docker_download pull --quiet "${image}" >/dev/null || fail "${image} was not downloaded"
container="oidc-issuer-$$-${RANDOM}"
docker run --pull=never -d --name "${container}" --user 65532:65532 --read-only --tmpfs /tmp --cap-drop ALL \
  --security-opt no-new-privileges --mount "type=bind,src=${work}/kube,dst=/kube,readonly" -e HOME=/tmp \
  -p "127.0.0.1::8001" --entrypoint kubectl "${image}" "${args[@]}" --kubeconfig=/kube/config >/dev/null
url=''
for attempt in $(seq 1 30); do
  ports="$(docker port "${container}" 8001/tcp 2>/dev/null || true)"
  address="${ports%%$'\n'*}"
  if [[ -n "${address}" ]] && curl -sS -o /dev/null --max-time 5 -H "Host: ${host}" "http://${address}/" 2>/dev/null; then
    url="http://${address}"
    break
  fi
  sleep 1
done
[[ -n "${url}" ]] || fail "the proxy did not answer after ${attempt} tries: $(docker logs "${container}" 2>&1 | tail -c 600)"
# status <method> <path> [host]: the proxy's status, following a redirect only within the proxy.
status() {
  local method=(-X "$1")
  if [[ "$1" == HEAD ]]; then method=(-I); fi
  curl -sS -o /dev/null -w '%{http_code}' --max-time 10 --path-as-is "${method[@]}" -H "Host: ${3:-${host}}" "${url}$2" || true
}
documents=(/.well-known/openid-configuration /openid/v1/jwks)
for path in "${documents[@]}"; do
  got="$(status GET "${path}")"
  [[ "${got}" =~ ^5[0-9][0-9]$ ]] || fail "the proxy does not pass GET ${path} on to the API server (${got})"
  for method in POST PUT PATCH DELETE OPTIONS TRACE PROPFIND CONNECTX; do
    [[ "$(status "${method}" "${path}")" == 403 ]] || fail "the proxy lets ${method} ${path} through"
  done
  for other in elsewhere.example oidc.platformXexample.test oidc.platform.exampleXtest oidcXplatform.example.test.evil.example "evil-${host}" "${host}.evil.example"; do
    [[ "$(status GET "${path}" "${other}")" == 403 ]] || fail "the proxy accepts Host ${other}"
  done
done
for path in / /api /api/v1 /apis /apis/apps /version /version/ /healthz /livez /readyz /openapi /openapi/v3 /metrics /openid /openid/v1 /openid/v2 /openid/v3 /.well-known/ \
  /.well-known/openid-configuration/ /.well-known/openid-configurationx /openid/v1/jwks/ /openid/v1/jwks/x /openid/v1/jwksx \
  /x/.well-known/openid-configuration /api/v1/secrets /api/v1/namespaces/default/pods/x/exec /%2e%2e/api \
  '/openid/v1/jwks%2f..%2f..%2f..%2fapi' '/openid/v1/jwks%00' '/openid/v1/jwks;x'; do
  got="$(status GET "${path}")"
  [[ "${got}" == 403 || "${got}" == 400 ]] || fail "the proxy answers ${path} (${got})"
done
# A path the server cleans first is redirected, never passed on; the cleaned path is checked again.
for path in //api '/openid/v1/../v2' '/openid/v1/jwks/../../../api/v1/secrets'; do
  got="$(status GET "${path}")"
  [[ "${got}" =~ ^(301|307|308|400|403)$ ]] || fail "the proxy answers ${path} (${got})"
done

grep -Fq 'bash scripts/tests/test-oidc-issuer.sh' "${root}/.github/workflows/ci.yaml" || fail 'CI does not run this test'
grep -Fq "'scripts/tests/test-oidc-issuer.sh'" "${root}/.github/workflows/ci.yaml" || fail 'a change to this test does not run it'

grep -Fq "'talos/**'" "${root}/.github/workflows/ci.yaml" || fail 'a change to the issuers does not run this test'

completed=1
printf 'oidc issuer: PASS (published; %s loosenings refused)\n' "${count}"
