# Hosted domains on the shared Gateway

The project's [ListenerSet](https://gateway-api.sigs.k8s.io/guides/user-guides/listener-set/)
names `kube-system/platform`. Its HTTPS [HTTPRoute](https://docs.cilium.io/en/stable/network/servicemesh/gateway-api/listenerset/)
must name the local ListenerSet. A route naming only the Gateway cannot reach those listeners.

## What the pinned versions do

[KSail v7.225.12](https://github.com/devantler-tech/ksail/blob/v7.225.12/go.mod#L143)
[installs](https://github.com/devantler-tech/ksail/blob/v7.225.12/pkg/svc/installer/cni/cilium/installer.go#L70-L94)
the [Gateway API v1.6.3 bundle](https://github.com/devantler-tech/ksail/blob/v7.225.12/pkg/svc/installer/cni/cilium/gateway_api.go#L36-L58)
before Cilium on a new cluster. An older cluster can still serve the bundle it was created with:
production serves v1.5.1. Both include the [v1 ListenerSet API](https://github.com/kubernetes-sigs/gateway-api/blob/v1.5.1/apis/v1/listenerset_types.go).
[Cilium v1.20.5](https://github.com/cilium/cilium/blob/v1.20.5/Documentation/network/servicemesh/gateway-api/listenerset.rst)
detects that CRD at operator startup. Gateway API is already enabled. On an upgraded cluster,
verify it serves `listenersets.gateway.networking.k8s.io` at v1 and the operator detected it.
Restart the operator if the CRD arrived after startup.

The Gateway [selects namespaces](https://github.com/cilium/cilium/blob/v1.20.5/operator/pkg/gateway-api/loading/loading.go#L667-L738)
that may add listeners. Each delegated listener accepts only its namespace's HTTPRoutes.
Gateway listeners take precedence, then the oldest ListenerSet wins.
The [ListenerSet policy](../../k8s/bases/infrastructure/cluster-policies/best-practices/restrict-hosted-domains.yaml)
rejects unapproved names even on the first claim.

## Why the certificate lives in kube-system

The [receiver guard](../../scripts/gateway-receiver-binding/binding.go) requires one HTTP
listener on port 80 with `from: Same`. Only TLS chains have the
[load balancer peer check](gateway-receiver-boundary.md). The [HTTP-01 solver](hosted-domain-solver.md)
therefore runs with the Gateway. A `ReferenceGrant` lets only the project's ListenerSets
reference the [named Secret](https://github.com/cilium/cilium/blob/v1.20.5/operator/pkg/gateway-api/helpers/referencegrants.go#L25-L53)
in `kube-system` without giving the project the private key.

Cilium [filters out](https://github.com/cilium/cilium/blob/v1.20.5/operator/pkg/gateway-api/status_listener.go#L96-L142)
listeners with [missing Secrets or malformed PEM](https://github.com/cilium/cilium/blob/v1.20.5/operator/pkg/gateway-api/status_listener.go#L628-L698)
before [programming Envoy](https://github.com/cilium/cilium/blob/v1.20.5/operator/pkg/gateway-api/gateway_reconcile.go#L154-L184).
Pending issuance leaves the other listeners in place. The operator
[watches cross-namespace references](https://github.com/cilium/cilium/blob/v1.20.5/operator/pkg/gateway-api/secretsync_test.go#L26-L101)
and [updates or removes its copy](https://github.com/cilium/cilium/blob/v1.20.5/operator/pkg/secretsync/secretsync_reconcile.go#L31-L104)
in `cilium-secrets`. Renewal writes the same source Secret. An expired certificate can
still be programmed, so check expiry independently of listener status.

The [deployment route check](../../scripts/verify-gateway-routes-applied.sh) covers direct
Gateway routes, including the HTTP redirect and active solver routes. These attach even
while DNS or issuance is pending. Verify the ListenerSet's HTTPS route separately.

## What to verify on a test domain

- Confirm the controller's HTTP self-check goes through the public load balancer with
  `ipMode: Proxy` and returns with the [required PROXY header](ingress-client-address.md).
- During renewal, verify the exact challenge path returns the token and ordinary HTTP
  paths redirect to HTTPS on the same host. Cilium [groups routes by hostname](https://github.com/cilium/cilium/blob/v1.20.5/operator/pkg/model/translation/envoy_route_configuration.go#L35-L69).
  The solver's host takes precedence over the shared catch-all redirect. The site's
  own redirect covers ordinary paths because
  [exact paths sort before prefixes](https://github.com/cilium/cilium/blob/v1.20.5/operator/pkg/model/translation/envoy_virtual_host.go#L61-L85).
- Check each listener's `Accepted`, `ResolvedRefs` and `Programmed` conditions, its attached
  route and the certificate served for each name. Time both names from DNS change to valid
  HTTPS. Check an existing site throughout issuance, renewal and
  [removal](offboard-hosted-project.md).
