# FleetDM

FleetDM provides device inventory and management. The production infrastructure
stage runs the Fleet server, MySQL, and Valkey. The [Hetzner overlay](../../../providers/hetzner/infrastructure/fleetdm)
puts MySQL on the `hcloud` storage class and gives platform maintainers access
to the Fleet service through Kubernetes port forwarding.

## Server setup

The Fleet service is internal. Open the dashboard through the Kubernetes API:

```sh
kubectl --context oidc@prod -n fleetdm port-forward svc/fleetdm-service 8080:8080
```

Open [the Fleet dashboard](http://localhost:8080) in your browser. The CLI
binds the forward to loopback by default. Check
[the server's health endpoint](http://localhost:8080/healthz) before setup.

The public [device endpoint](http-route.yaml) stays out of the production
assembly until the enrollment rollout. Fleet starts in its free tier. The
[license secret](external-secret-fleet-license.yaml) is available for a future
Premium setup. Device enrollment and configuration are managed separately.

## Data and credentials

Fleet runs one server replica. Its init container runs database preparation
with the same Fleet image and database credentials as the server. MySQL
persists the Fleet database on production block storage. Valkey is an
authenticated cache backed by ephemeral storage.

[OpenBao seed resources](../openbao/seed) generate the initial database and
cache passwords and the server private key. External Secrets publishes them to
the Fleet namespace at their existing paths in OpenBao. The server requires its
private key before startup. Keep that key stable when backing up or restoring
the service. MySQL uses its scoped server account and the OpenBao KV credential.
