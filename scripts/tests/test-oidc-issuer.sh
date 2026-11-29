#!/usr/bin/env bash
# Prove the public token issuer's proxy (devantler-tech/monorepo ADR 0020, decision 10; #6606) can
# serve exactly the issuer's two public documents, and that nothing can reach it yet.
#
# 1. Static: the rendered app is dark (no route, no ingress rule), the proxy reaches only the API
#    server, its account has no binding, and its arguments are exactly the reviewed ones. Each way to
#    loosen that is refused.
# 2. The API server's issuers: exactly the reviewed ones, in their reviewed order, in one patch. The first
#    signs. Dropping the former one cuts pods that still hold its tokens off from the API server, so
#    this fails until that is decided (#6606).
# 3. Behaviour: runs the Deployment's own pinned image with its own arguments, and proves it refuses
#    every other path, every other method and every other Host before the API server sees them.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
app="${root}/k8s/providers/hetzner/apps/oidc-issuer"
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
    one("CiliumNetworkPolicy") as $cnp | one("Service") as $svc |
    {"app.kubernetes.io/name": "oidc-issuer", "app.kubernetes.io/instance": "oidc-issuer"} as $labels |
    if ([.[].kind] | sort) != ["CiliumNetworkPolicy", "Deployment", "Namespace", "NetworkPolicy", "PodDisruptionBudget", "Service", "ServiceAccount"]
      then "the app is not exactly the dark proxy: \([.[].kind] | sort | join(" "))"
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
    elif ($cnp.spec | has("ingress")) then "the proxy is not dark: something may reach it"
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
grep -Fxq '  - oidc-issuer/' "${root}/k8s/providers/hetzner/apps/kustomization.yaml" || fail 'the app is not in the production apps overlay'
# Dark means no route anywhere, not only in this app.
if grep -rlE 'oidc-issuer|oidc\.\$\{domain\}' "${root}/k8s" --include='*.yaml' | grep -v "^${app}/" | grep -vFx "${root}/k8s/providers/hetzner/apps/kustomization.yaml" | grep -q .; then
  fail 'something outside the app names the issuer, so it may no longer be dark'
fi

count=0
while IFS=$'\t' read -r mutation want; do
  jq "${mutation}" "${work}/app.json" >"${work}/mutant.json" || fail "the mutation does not apply: ${mutation}"
  jq -e --slurp '.[0] != .[1]' "${work}/app.json" "${work}/mutant.json" >/dev/null || fail "the mutation changed nothing: ${mutation}"
  got="$(check "${work}/mutant.json")" || fail "the checks did not run for: ${mutation}"
  [[ "${got}" == *"${want}"* ]] || fail "the mutation was not refused for its reason: ${mutation} (got: ${got:-accepted})"
  count=$((count + 1))
done <<'CASES'
. += [{"kind":"HTTPRoute","metadata":{"name":"oidc-issuer","namespace":"oidc-issuer"}}]	not exactly the dark proxy
. += [{"kind":"ClusterRoleBinding","metadata":{"name":"oidc-issuer","namespace":"oidc-issuer"}}]	not exactly the dark proxy
(.[] | select(.kind == "CiliumNetworkPolicy") | .spec.ingress) = [{"fromEntities":["ingress"]}]	not dark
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
  # deletion ($patch) or a JSON patch (a list) could take it away. KSail also loads .yml and .json. So
  # every other file here is parsed, whatever it is called, and judged by its decoded keys: a spelling
  # grep would miss (an escape, an anchor, an alias) decodes to the same key.
  while IFS= read -r -d '' file; do
    [[ "${file}" != "${patch}" ]] || continue
    documents="$(yq -o=json -I=0 'explode(.)' "${file}" 2>/dev/null)" && [[ -n "${documents}" ]] || {
      echo "another patch cannot be read: ${file}"
      return
    }
    others="$(jq -rse 'if any(.[]; type != "object" and . != null) then "a patch that is not a mapping"
      else [.[] | .. | objects | keys[] | select(test("^([$]patch|service-account-(issuer|jwks-uri|signing-key-file|key-file)|api-audiences|anonymous-auth)$"))] |
        if length == 0 then "none" else "another patch sets or deletes the API server'"'"'s token settings: " + join(" ") end end' <<<"${documents}")" || {
      echo "another patch cannot be judged: ${file}"
      return
    }
    [[ "${others}" == none ]] || {
      echo "${others} (${file})"
      return
    }
  done < <(find "$1" \( -type f -o -type l \) -print0)
}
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
# second <file> <reason> <content>: another patch with that name and content must be refused for that reason.
second() {
  mkdir "${work}/second-${count}"
  cp -R "${root}/talos" "${work}/second-${count}/talos"
  printf '%b' "$3" >"${work}/second-${count}/talos/$1"
  got="$(issuer_config "${work}/second-${count}/talos")"
  [[ "${got}" == *"$2"* ]] || fail "a second patch may change the issuers: $1 $3 (got: ${got:-accepted})"
  count=$((count + 1))
}
readonly set_issuer='cluster:\n  apiServer:\n    extraArgs:\n      service-account-issuer: https://issuer.example\n'
second cluster/second.yaml 'another patch sets' "${set_issuer}"
second control-planes/second.yml 'another patch sets' "${set_issuer}"
second control-planes/second.json 'another patch sets' '{"cluster":{"apiServer":{"extraArgs":{"service-account-issuer":"https://issuer.example"}}}}'
second control-planes/second 'another patch sets' "${set_issuer}"
second cluster/second.yaml 'another patch sets' 'machine: {}\n---\n'"${set_issuer}"
second control-planes/second.yaml 'another patch sets' 'cluster:\n  apiServer:\n    extraArgs:\n      "service\\u002daccount-issuer": https://issuer.example\n'
second control-planes/second.yaml 'another patch sets' 'x: &a\n  service-account-issuer: https://issuer.example\ncluster:\n  apiServer:\n    extraArgs:\n      <<: *a\n'
second control-planes/second.yaml 'another patch sets' 'cluster:\n  apiServer:\n    extraArgs:\n      $patch: delete\n'
second control-planes/second.yaml 'another patch sets' 'cluster:\n  apiServer:\n    $patch: delete\n'
second control-planes/second.yaml 'not a mapping' '- op: remove\n  path: /cluster/apiServer/extraArgs\n'
second control-planes/second.json 'not a mapping' '[{"op":"remove","path":"/cluster/apiServer/extraArgs"}]'
second control-planes/second.yaml 'cannot be read' 'cluster: [\n'
second control-planes/second.yaml 'another patch sets' 'cluster:\n  apiServer:\n    extraArgs:\n      api-audiences: https://issuer.example\n'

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
container="oidc-issuer-$$-${RANDOM}"
docker run -d --name "${container}" --user 65532:65532 --read-only --tmpfs /tmp --cap-drop ALL \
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
printf 'oidc issuer: PASS (dark; %s loosenings refused)\n' "${count}"
