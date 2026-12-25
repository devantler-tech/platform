#!/usr/bin/env bash
# Guards the oauth2-proxy login round-trip on every host it fronts.
#
# oauth2-proxy finishes a login at /oauth2/callback on the host the user started
# from, then returns them to the page they asked for as a path on that host. So
# oauth2-proxy must not be given a fixed redirect_url, and no route may replace
# that page with a fixed X-Auth-Request-Redirect. Dex only accepts a
# callback it has registered exactly, so every host an HTTPRoute sends to
# oauth2-proxy needs both exact HTTPS default-port forms on Dex's public-client:
# `https://<host>/oauth2/callback` and `https://<host>:443/oauth2/callback`.
# Without it, logging in on that host stops at Dex with "Unregistered
# redirect_uri". The reverse also holds: an entry whose route is gone is a
# callback Dex keeps accepting for no reason, so it must be removed with the
# route. The two company mail callbacks are also needed while Flux switches
# their HTTPRoutes and the reviewed shared-proxy grant is still present.
#
# Read the routes from the cluster's rendered Flux stages. Keep variable
# references intact so the shared Dex client can be compared across clusters.
# Read oauth2-proxy's own route hostname from its HelmRelease values.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "${script_dir}/../.." && pwd)"
readonly repo_root

readonly clusters=(prod local)
readonly dex_file='k8s/bases/infrastructure/controllers/dex/helm-release.yaml'

workdir="$(mktemp -d)"
trap 'rm -rf "${workdir}"' EXIT

fail() {
  printf '::error::%s\n' "$1" >&2
  exit 1
}

die() {
  fail "$1"
}

# shellcheck source=scripts/flux-render.shlib
source "${repo_root}/scripts/flux-render.shlib"

# Every HTTPRoute that sends traffic to the oauth2-proxy Service. A backendRef
# with no namespace means the route's own namespace, and one with no kind means
# a core Service, per the Gateway API defaults. `$ns` is a yq variable, not a
# shell one.
# shellcheck disable=SC2016
readonly fronted_routes='
  select(.kind == "HTTPRoute")
  | .metadata.namespace as $ns
  | select(
      [ .spec.rules[]?.backendRefs[]?
        | select(
            (.group // "") == ""
            and (.kind // "Service") == "Service"
            and .name == "oauth2-proxy"
            and (.namespace // $ns) == "oauth2-proxy")
      ] | length > 0)'

hosts_of() {
  yq eval -N "${fronted_routes} | .spec.hostnames[]" "$1" | sort -u
}

# Flux applies the shared Dex registrations before the public routes. Keep
# the old registrations for both mail hosts while the old grant is present
# and both routes are configured for the dedicated proxy. Once cleanup
# removes that grant, these registrations must be gone.
mail_cutover_hosts() {
  jq -r '
    def dedicated_route($namespace; $name; $host):
      any(.[]; .kind == "HTTPRoute" and .metadata.namespace == $namespace
        and .metadata.name == $name and .spec.hostnames == [$host]
        and any(.spec.rules[]?;
          (.matches // []) == [] and
          .backendRefs == [{name: "oauth2-proxy-mail", namespace: "oauth2-proxy", port: 80}]));
    def shared_mail_grant:
      any(.[]; .kind == "ReferenceGrant" and .metadata.namespace == "oauth2-proxy"
        and .metadata.name == "allow-oauth2-proxy-backends"
        and .spec.to == [{group: "", kind: "Service", name: "oauth2-proxy"}]
        and ([.spec.from[] | select(.group == "gateway.networking.k8s.io"
          and .kind == "HTTPRoute" and (.namespace == "bulwark" or .namespace == "private-mail"))
          | .namespace] | sort) == ["bulwark", "private-mail"]);
    if shared_mail_grant and dedicated_route("bulwark"; "bulwark"; "mail.${domain}")
        and dedicated_route("private-mail"; "private-mail"; "stalwart.${domain}")
    then "mail.${domain}", "stalwart.${domain}" else empty end
  ' "$1"
}

# Every fronted route that sets X-Auth-Request-Redirect, as namespace/name. A
# filter runs on its whole rule or, under a backendRef, on the requests sent to
# that backend, so both levels are read.
# shellcheck disable=SC2016
readonly fixed_redirect_routes="${fronted_routes}"'
  | select(
      [ .spec.rules[]?
        | (.filters[]?, .backendRefs[]?.filters[]?)
        | select(.type == "RequestHeaderModifier")
        | ((.requestHeaderModifier.set // []) + (.requestHeaderModifier.add // []))[]
        | select(.name | downcase == "x-auth-request-redirect")
      ] | length > 0)
  | .metadata.namespace + "/" + .metadata.name'

# --- Self-test the route selector ------------------------------------------
# A selector that matches nothing would make every check below pass over an
# empty set, so prove it picks exactly the routes it should on a fixture first.
cat >"${workdir}/fixture.yaml" <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: fronted, namespace: app}
spec:
  hostnames: [fronted.example]
  rules:
    - backendRefs: [{name: oauth2-proxy, namespace: oauth2-proxy, port: 80}]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: same-namespace, namespace: oauth2-proxy}
spec:
  hostnames: [same-namespace.example]
  rules:
    - backendRefs: [{name: oauth2-proxy, port: 80}]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: direct, namespace: app}
spec:
  hostnames: [direct.example]
  rules:
    - backendRefs: [{name: app, port: 80}]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: other-namespace, namespace: app}
spec:
  hostnames: [other-namespace.example]
  rules:
    - backendRefs: [{name: oauth2-proxy, port: 80}]
EOF
fixture_hosts="$(hosts_of "${workdir}/fixture.yaml" | tr '\n' ' ')"
[[ "${fixture_hosts}" == 'fronted.example same-namespace.example ' ]] ||
  fail "the oauth2-proxy route selector picked '${fixture_hosts}' from its fixture instead of 'fronted.example same-namespace.example'; fix the selector before trusting this test"

cat >"${workdir}/fixed-fixture.yaml" <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: rule-level, namespace: app}
spec:
  rules:
    - filters:
        - type: RequestHeaderModifier
          requestHeaderModifier: {set: [{name: X-Auth-Request-Redirect, value: /}]}
      backendRefs: [{name: oauth2-proxy, namespace: oauth2-proxy, port: 80}]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: backend-level, namespace: app}
spec:
  rules:
    - backendRefs:
        - name: oauth2-proxy
          namespace: oauth2-proxy
          port: 80
          filters:
            - type: RequestHeaderModifier
              requestHeaderModifier: {add: [{name: x-auth-request-redirect, value: /}]}
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: other-header, namespace: app}
spec:
  rules:
    - backendRefs:
        - name: oauth2-proxy
          namespace: oauth2-proxy
          port: 80
          filters:
            - type: RequestHeaderModifier
              requestHeaderModifier: {set: [{name: X-Forwarded-Prefix, value: /}]}
EOF
fixture_fixed="$(yq eval -N "${fixed_redirect_routes}" "${workdir}/fixed-fixture.yaml" | tr '\n' ' ')"
[[ "${fixture_fixed}" == 'app/rule-level app/backend-level ' ]] ||
  fail "the X-Auth-Request-Redirect selector picked '${fixture_fixed}' from its fixture instead of 'app/rule-level app/backend-level'; fix the selector before trusting this test"

# --- Render every layer Flux reconciles --------------------------------------
all_hosts="${workdir}/all-hosts.txt"
: >"${all_hosts}"

for cluster in "${clusters[@]}"; do
  cluster_work="${workdir}/${cluster}"
  flux_render_cluster "${repo_root}/k8s" "${repo_root}/k8s/clusters/${cluster}" "${cluster_work}"
  rendered="${cluster_work}/rendered.yaml"
  yq -p=json -o=yaml '.[] | splitDoc' "${cluster_work}/all.json" >"${rendered}" ||
    fail "${cluster}: could not read the resources rendered by Flux"

  if [[ "${cluster}" == prod ]]; then
    jq -e --arg name oauth2-proxy-cookie --arg ns oauth2-proxy '
      def named($kind):
        map(select(.kind == $kind and .metadata.namespace == $ns and .metadata.name == $name));
      named("Password") as $generators |
      named("ExternalSecret") as $secrets |
      ([.[] | select(.kind == "HelmRelease" and .metadata.namespace == $ns and .metadata.name == $ns)]) as $releases |
      $releases[0].spec.values as $values |
      [$values.extraEnv[]? | select(.name == "OAUTH2_PROXY_COOKIE_SECRET")] as $keyEnv |
      $values.deploymentAnnotations["secret.reloader.stakater.com/reload"] as $reload |
      ($keyEnv != []) as $active |
      ($generators | length) == 1 and ($secrets | length) == 1 and ($releases | length) == 1 and
      $releases[0].metadata.annotations["kustomize.toolkit.fluxcd.io/prune"] == "disabled" and
      (if $active then
        $keyEnv == [{name:"OAUTH2_PROXY_COOKIE_SECRET",valueFrom:{secretKeyRef:{name:$name,key:"cookie-secret"}}}] and
        $reload == $name and ($values.config | has("cookieSecret") | not) and
        $values.config.requiredSecretKeys == ["client-id","client-secret"]
      else
        $reload == null and ($values.config.cookieSecret | type == "string" and length > 0) and
        ($values.config | has("requiredSecretKeys") | not)
      end) and
      ($generators[0] |
        .apiVersion == "generators.external-secrets.io/v1alpha1" and
        .spec.length == 32 and .spec.encoding == "base64url" and .spec.secretKeys == ["cookie-secret"]) and
      ($secrets[0] |
        .apiVersion == "external-secrets.io/v1" and .spec.refreshPolicy == "Periodic" and
        .spec.refreshInterval == (if $active then "720h" else "15m" end) and
        .spec.target.name == $name and .spec.target.creationPolicy == "Owner" and
        (if $active then
          .spec.target.template == null
        else
          .spec.target.template.mergePolicy == "Merge" and
          .spec.target.template.metadata.labels["reconcile.fluxcd.io/watch"] == "Enabled"
        end) and
        .spec.dataFrom == [{sourceRef:{generatorRef:{
          apiVersion:"generators.external-secrets.io/v1alpha1",kind:"Password",name:$name
        }}}])
    ' "${cluster_work}/all.json" >/dev/null ||
      fail "prod: the sign-in key generator, refresh cadence, Secret reference and reload annotation must match the rollout stage"
  fi

  # Client preview is an operator mode in the regular portal.
  yq eval -N -o=json '.' "${rendered}" | jq -es '
    def host: "dev.devantler.tech";
    def listener: "https-dev-devantler-tech";
    def tlsSecret: "business-site-preview-tls";
    all(.[]; if .kind == "HTTPRoute" then all(.spec.hostnames[]?; . != host)
      elif .kind == "Gateway" then all(.spec.listeners[]?; .hostname != host and .name != listener)
      elif .kind == "Certificate" then .spec.secretName != tlsSecret and all(.spec.dnsNames[]?; . != host)
      elif .kind == "HelmRelease" and .metadata.name == "oauth2-proxy" then
        all(.spec.values.extraEnv[]?; .name != "OAUTH2_PROXY_WHITELIST_DOMAINS" or (.value | split(",") | index(host)) == null)
      else true end)
  ' >/dev/null || fail "${cluster}: the retired preview host still has ingress or a sign-in redirect"

  preview_forwarder="$(yq eval -N -r '
    select(.kind == "ConfigMap" and .metadata.name == "auth-proxy-config" and .metadata.namespace == "oauth2-proxy") |
    .data."dynamic.yaml"
  ' "${rendered}")"
  yq eval -o=json '.' - <<<"$preview_forwarder" | jq -e '
    .http.routers["business-site-preview"]==null and .http.services["business-site-preview"]==null
  ' >/dev/null || fail "${cluster}: the authenticated forwarder still exposes the retired preview application"
  yq eval -N -o=json '.' "${rendered}" | jq -es '
    all(.[] | select(.kind=="CiliumNetworkPolicy" and .metadata.name=="allow-auth-proxy") |
      .spec.egress[].toEndpoints[]?; .matchLabels["k8s:io.kubernetes.pod.namespace"]!="business-site-dev")
  ' >/dev/null || fail "${cluster}: the forwarder still reaches the preview namespace"

  # A route that names no hostname inherits the listener's, so this test cannot
  # tell which callback it needs. Refuse it rather than skip it.
  unnamed="$(yq eval -N "${fronted_routes} | select((.spec.hostnames // []) | length == 0) | .metadata.namespace + \"/\" + .metadata.name" "${rendered}")"
  [[ -z "${unnamed}" ]] ||
    fail "${cluster}: these HTTPRoutes send traffic to oauth2-proxy without naming a hostname, so their login callback cannot be checked: ${unnamed//$'\n'/, }"

  # oauth2-proxy prefers an X-Auth-Request-Redirect header over the page the
  # user asked for, so a route that sets one sends every login to that one URL.
  fixed="$(yq eval -N "${fixed_redirect_routes}" "${rendered}")"
  [[ -z "${fixed}" ]] ||
    fail "${cluster}: these HTTPRoutes send every login through oauth2-proxy to one fixed URL, dropping the page the user asked for. Remove their X-Auth-Request-Redirect header: ${fixed//$'\n'/, }"

  hosts="$(hosts_of "${rendered}")"
  if [[ "${cluster}" == prod && -z "${hosts}" ]]; then
    fail 'the production Flux stages put no host behind oauth2-proxy; either the SSO wiring changed shape or this test stopped seeing it'
  fi

  # oauth2-proxy's own route is rendered by its chart, so read its hostname from
  # the HelmRelease values.
  own_hosts="$(yq eval -N 'select(.kind == "HelmRelease" and .metadata.name == "oauth2-proxy" and .metadata.namespace == "oauth2-proxy") | .spec.values.gatewayApi.hostnames[]' "${rendered}")"
  [[ -n "${own_hosts}" ]] ||
    fail "${cluster}: the oauth2-proxy HelmRelease names no gatewayApi hostname; its own callback host can no longer be derived"

  # oauth2-proxy must finish each login on the host it started from. A fixed
  # redirect_url brings every login back through one host, where the path
  # oauth2-proxy returns the user to belongs to no app. The callback it derives
  # instead is https — the scheme Dex registers — only while cookie_secure is set.
  o2p="$(yq eval -N 'select(.kind == "HelmRelease" and .metadata.name == "oauth2-proxy" and .metadata.namespace == "oauth2-proxy") | .spec.values' "${rendered}")"
  o2p_config="$(yq eval -N '.config.configFile // ""' - <<<"${o2p}")"
  [[ -n "${o2p_config}" ]] ||
    fail "${cluster}: the oauth2-proxy HelmRelease has no config.configFile; its login settings moved, so this test is checking nothing"
  if grep -Eq '^[[:space:]]*redirect_url[[:space:]]*=' <<<"${o2p_config}" ||
    grep -Eq 'redirect[-_]url' <<<"$(yq eval -N '.extraArgs // ""' - <<<"${o2p}")" ||
    grep -qx 'OAUTH2_PROXY_REDIRECT_URL' <<<"$(yq eval -N '.extraEnv[]?.name // ""' - <<<"${o2p}")"; then
    fail "${cluster}: oauth2-proxy sets a fixed redirect_url, so every login finishes on one host and returns the user to a path on a host that serves no app. Remove it from k8s/bases/infrastructure/controllers/oauth2-proxy/release/helm-release.yaml; oauth2-proxy then finishes each login on the host it started from"
  fi
  value_end='[[:space:]]*(#.*)?$'
  grep -Eq "^[[:space:]]*cookie_secure[[:space:]]*=[[:space:]]*true${value_end}" <<<"${o2p_config}" ||
    fail "${cluster}: oauth2-proxy must set cookie_secure = true: it is what makes the login callback it derives https, the only scheme Dex has registered"

  # The SSO cookies stay host-only, and the __Host- prefix makes the browser
  # enforce it: no other host under the same site can plant one. The browser
  # refuses a __Host- cookie unless it is Secure (above), has Path=/ and has
  # no Domain. oauth2-proxy also reads cookie settings from the chart's
  # config.cookieName value (rendered as a flag), from extraArgs flags and from
  # OAUTH2_PROXY_COOKIE_* variables, all of which win over the config file, so
  # none of them may set one.
  grep -Eq "^[[:space:]]*cookie_name[[:space:]]*=[[:space:]]*(\"__Host-[^\"]+\"|'__Host-[^']+')${value_end}" <<<"${o2p_config}" ||
    fail "${cluster}: oauth2-proxy's cookie_name must start with __Host-, so the browser keeps the SSO cookies to the host that set them and refuses one planted by another host under the same site"
  if grep -Eq '^[[:space:]]*cookie_path[[:space:]]*=' <<<"${o2p_config}" &&
    ! grep -Eq "^[[:space:]]*cookie_path[[:space:]]*=[[:space:]]*(\"/\"|'/')${value_end}" <<<"${o2p_config}"; then
    fail "${cluster}: oauth2-proxy sets a cookie_path other than /; the browser drops a __Host- cookie with any other path, so nobody could stay signed in"
  fi
  if grep -Eq '^[[:space:]]*cookie_domains?[[:space:]]*=' <<<"${o2p_config}" &&
    ! grep -Eq "^[[:space:]]*cookie_domains[[:space:]]*=[[:space:]]*\[[[:space:]]*\]${value_end}" <<<"${o2p_config}"; then
    fail "${cluster}: oauth2-proxy sets a cookie domain; the browser drops a __Host- cookie that carries a Domain, so nobody could stay signed in"
  fi
  # The reads fail the test when they fail; a grep that finds nothing is the
  # expected case, so only the greps may come back empty.
  # These checks hold the cookie to the HelmRelease's own spec.values, so
  # everything else that could change what the pod reads is refused: the chart
  # ignores config.configFile when config.existingConfig is set, alphaConfig is
  # enabled or a --config/--alpha-config flag names another file; envFrom can
  # bring OAUTH2_PROXY_COOKIE_* in from a ConfigMap or Secret; and Flux merges
  # spec.valuesFrom over the values and applies spec.postRenderers to the
  # rendered Deployment. The production key reference was checked above.
  o2p_release="$(yq eval -N 'select(.kind == "HelmRelease" and .metadata.name == "oauth2-proxy" and .metadata.namespace == "oauth2-proxy") | .spec' "${rendered}")"
  o2p_values_from_count="$(yq eval -N '(.valuesFrom // []) | length' - <<<"${o2p_release}")"
  o2p_post_renderer_count="$(yq eval -N '(.postRenderers // []) | length' - <<<"${o2p_release}")"
  o2p_cookie_name_value="$(yq eval -N '.config.cookieName // ""' - <<<"${o2p}")"
  o2p_existing_config="$(yq eval -N '.config.existingConfig // ""' - <<<"${o2p}")"
  o2p_alpha_config="$(yq eval -N '.alphaConfig.enabled // false' - <<<"${o2p}")"
  o2p_env_from_count="$(yq eval -N '(.envFrom // []) | length' - <<<"${o2p}")"
  o2p_args="$(yq eval -N '.extraArgs // ""' - <<<"${o2p}")"
  o2p_env_names="$(yq eval -N '.extraEnv[]?.name // ""' - <<<"${o2p}")"
  cookie_overrides="$(
    [[ -z "${o2p_cookie_name_value}" ]] || echo config.cookieName
    [[ -z "${o2p_existing_config}" ]] || echo config.existingConfig
    [[ "${o2p_alpha_config}" == false ]] || echo alphaConfig.enabled
    [[ "${o2p_env_from_count}" == 0 ]] || echo envFrom
    [[ "${o2p_values_from_count}" == 0 ]] || echo spec.valuesFrom
    [[ "${o2p_post_renderer_count}" == 0 ]] || echo spec.postRenderers
    { grep -Eo '(^|[^[:alnum:]_])(alpha-)?config([[:space:]]*:|=)' <<<"${o2p_args}" || true; } | sed 's/.*/extraArgs --config or --alpha-config/'
    { grep -Eo 'cookie[-_](name|secure|domains?|path)' <<<"${o2p_args}" || true; } | sed 's/^/extraArgs /'
    { grep -E '^OAUTH2_PROXY_COOKIE_(NAME|SECURE|DOMAINS?|PATH)$' <<<"${o2p_env_names}" || true; } | sed 's/^/extraEnv /'
  )"
  [[ -z "${cookie_overrides}" ]] ||
    fail "${cluster}: oauth2-proxy's cookie settings are overridden outside its config file, where this test cannot hold them to the __Host- rules: ${cookie_overrides//$'\n'/, }"

  registered="$(yq eval -N 'select(.kind == "HelmRelease" and .metadata.name == "dex" and .metadata.namespace == "dex") | .spec.values.config.staticClients[] | select(.id == "public-client") | .redirectURIs[]' "${rendered}")"
  [[ -n "${registered}" ]] ||
    fail "${cluster}: no Dex public-client redirectURIs were rendered; the Dex client moved or was renamed, so this test is checking nothing"
  cutover_hosts="$(mail_cutover_hosts "${cluster_work}/all.json")"

  missing=()
  while IFS= read -r host; do
    [[ -n "${host}" ]] || continue
    grep -qxF -- "https://${host}/oauth2/callback" <<<"${registered}" ||
      missing+=("https://${host}/oauth2/callback")
    grep -qxF -- "https://${host}:443/oauth2/callback" <<<"${registered}" ||
      missing+=("https://${host}:443/oauth2/callback")
  done < <(printf '%s\n%s\n%s\n' "${hosts}" "${own_hosts}" "${cutover_hosts}" | sort -u)

  if ((${#missing[@]} > 0)); then
    fail "${cluster}: the shared proxy still needs these login callbacks, which Dex would reject with 'Unregistered redirect_uri'. Add each to the public-client redirectURIs in ${dex_file}: ${missing[*]}"
  fi

  printf '%s\n%s\n%s\n' "${hosts}" "${own_hosts}" "${cutover_hosts}" >>"${all_hosts}"
  printf '%s\n' "${registered}" >"${workdir}/${cluster}-registered.txt"
done

# Extract only the two exact HTTPS default-port callback forms. An arbitrary
# port, userinfo or wildcard must not be normalized into an authorized host.
callback_host() {
  local authority
  [[ "$1" =~ ^https://([^/]+)/oauth2/callback$ ]] || return 1
  authority="${BASH_REMATCH[1]}"
  case "$authority" in
    *:443) authority="${authority%:443}" ;;
  esac
  [[ -n "$authority" && "$authority" != *:* && "$authority" != *@* && "$authority" != *\** ]] || return 1
  printf '%s\n' "$authority"
}

for uri in https://fronted.example/oauth2/callback https://fronted.example:443/oauth2/callback; do
  [[ "$(callback_host "$uri")" == fronted.example ]] || fail 'the callback selector rejected a valid HTTPS default-port form'
done
for uri in http://fronted.example/oauth2/callback https://fronted.example:8443/oauth2/callback \
  https://fronted.example:443:443/oauth2/callback https://user@fronted.example:443/oauth2/callback \
  'https://*.example:443/oauth2/callback' https://fronted.example:443/other/callback; do
  if callback_host "$uri" >/dev/null; then fail 'the callback selector admitted an unrelated origin, port or path'; fi
done

# --- No callback outlives its route ----------------------------------------
# The Dex client is shared across clusters, so an entry is live while any
# cluster still fronts its host.
sort -u -o "${all_hosts}" "${all_hosts}"
stale=()
while IFS= read -r uri; do
  [[ "${uri}" == */oauth2/callback ]] || continue
  host="$(callback_host "$uri")" || fail "Dex accepts a non-default HTTPS oauth2-proxy callback: ${uri}"
  grep -qxF -- "${host}" "${all_hosts}" || stale+=("${uri}")
done < <(sort -u "${workdir}"/*-registered.txt)

if ((${#stale[@]} > 0)); then
  fail "Dex still accepts an oauth2-proxy login callback on hosts that no longer need the shared proxy. Remove each from the public-client redirectURIs in ${dex_file}: ${stale[*]}"
fi

printf 'PASS: Dex accepts the exact shared oauth2-proxy callbacks for all %d active or cutover hosts\n' \
  "$(grep -c . "${all_hosts}")"
