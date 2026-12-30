# How a hosted site proves its two names

The [Gateway](hosted-domain-gateway.md) accepts plain HTTP routes only from `kube-system`.
Each site gets a Certificate, a TLS Secret and an Issuer for just its two names there.
Issuers [share an ACME account Secret](https://github.com/cert-manager/cert-manager/blob/v1.22.0/pkg/issuer/acme/setup.go#L135-L151)
created on first use. Projects have no access to either key. Keep the account when removing a site.

## Why the solver runs there

The [ListenerSet fallback](https://cert-manager.io/docs/usage/gateway/#https-only-listenerset-with-shared-gateway-http-listener)
exists in cert-manager v1.22.0. Its [shim](https://github.com/cert-manager/cert-manager/blob/v1.22.0/pkg/controller/certificate-shim/sync.go)
sets the parent Gateway on the Certificate. [The order controller](https://github.com/cert-manager/cert-manager/blob/v1.22.0/pkg/controller/acmeorders/util.go#L197-L242)
replaces matching issuer references, losing `sectionName` and port. The challenge would
still run in the project's namespace, where `allowedRoutes.namespaces.from: Same` prevents
its route from attaching to `http`. A local Issuer avoids the ban on ClusterIssuer references
in `restrict-tenant-issuer-refs`, but cannot make that route attach.

Use the [Gateway HTTP-01 solver](https://cert-manager.io/docs/configuration/acme/http01/#configuring-the-http-01-gateway-api-solver)
with an explicit `kube-system/platform` parent and `sectionName: http`.
The production controller [enables Gateway API discovery](https://github.com/cert-manager/cert-manager/blob/v1.22.0/pkg/controller/context.go#L462-L496)
and [disables the annotation controller](https://github.com/cert-manager/cert-manager/blob/v1.22.0/cmd/controller/app/options/options.go#L273-L324).
The alpha ListenerSet shim stays off. Existing
[chart grants](https://github.com/cert-manager/cert-manager/blob/v1.22.0/deploy/charts/cert-manager/templates/rbac.yaml#L183-L203)
let cert-manager create and clean up these objects without changing tenant roles.

## Admission and traffic

- The [solver Pod](https://github.com/cert-manager/cert-manager/blob/v1.22.0/pkg/issuer/acme/http/pod.go)
  has resource requests and limits, no host access or API token, a non-root
  user and RuntimeDefault seccomp. Its container drops all capabilities, is
  read-only and disallows privilege escalation. The chart supplies
  `quay.io/jetstack/cert-manager-acmesolver:v1.22.0`. It has a version tag and
  falls outside the first-party Kyverno and Talos signature rules.
  Kyverno admission excludes `kube-system`. In a tenant namespace, the existing
  Pod mutation adds the container-level `runAsNonRoot` that
  `validate-pod-security` requires. The tenant network floor would still deny
  ingress without a specific rule.
- The [Service](https://github.com/cert-manager/cert-manager/blob/v1.22.0/pkg/issuer/acme/http/service.go#L111-L147)
  uses ClusterIP to avoid the NodePort default. Domain and token labels select a single
  challenge. Neither the Service nor the
  [HTTPRoute](https://github.com/cert-manager/cert-manager/blob/v1.22.0/pkg/issuer/acme/http/httproute.go)
  uses reserved WebApp labels or dashboard annotations. In a project namespace,
  `restrict-tenant-route-hostnames` would apply even to a route created by cert-manager.
  Only the exact challenge path wins over the site's prefix redirect.
- `kube-system` has no generated network floor. A project-specific Cilium rule
  isolates only the labelled solver pods, allows traffic from the `ingress`
  identity on TCP 8089 and grants no egress. Envoy consumes the PROXY header
  before forwarding the ordinary HTTP request.
- The [controller self-check](https://github.com/cert-manager/cert-manager/blob/v1.22.0/pkg/issuer/acme/http/http.go#L169-L235)
  must read the token first. Existing policy covers DNS through the Cilium
  DNS proxy and HTTPS to the CA. Each declaration adds TCP 80 only to addresses
  learned for the two exact names, restricted to GET requests for challenge
  tokens ([Cilium example](https://github.com/cilium/cilium/blob/v1.20.5/examples/kubernetes/servicemesh/envoy/client-egress-l7-http.yaml)).
  [The provider controller](https://github.com/hetznercloud/hcloud-cloud-controller-manager/blob/v1.39.3/hcloud/load_balancers.go#L188-L222)
  sets `ipMode: Proxy` and [Cilium skips non-VIP frontends](https://github.com/cilium/cilium/blob/v1.20.5/pkg/loadbalancer/reflectors/conversions.go#L277-L283).
  The self-check therefore goes through the external load balancer, which
  adds the required PROXY header.

After a chart or policy change, run `bash scripts/tests/test-hosted-domain-solver.sh`
against sample challenge objects. At first use verify admission, the self-check and
the public token response. Investigate any failed self-check before retrying issuance.
