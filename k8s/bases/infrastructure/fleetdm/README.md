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
assembly until the enrollment rollout. Fleet runs in the free tier.

## Configuration

[devantler-tech/fleetdm](https://github.com/devantler-tech/fleetdm) holds every
setting, policy, report, label and script. Its signed releases reach the cluster
by themselves ([registration](../tenants/fleetdm)). Each one contains the CronJob
`fleet-config`, which runs Fleet's own tool every six hours. It runs in the
namespace `fleet-config`, where it can reach the server's web port, but not the
server's Secrets or database.

The job only reports while `APPLY` in that repository is `"false"`. When it is
`"true"`, the job deletes from Fleet what the repository does not declare. Do not
change settings in the dashboard: the next run undoes them.

### Set up the job's key

The free tier has no narrower role than administrator for this job, so its key is
an administrator key. Create it once, with the port forward from
[Server setup](#server-setup) open and
[`fleetctl`](https://fleetdm.com/docs/get-started/anatomy#fleetctl) installed in
the server's version:

```sh
fleetctl config set --address http://localhost:8080
fleetctl login
fleetctl user create --name 'Configuration job' --api-only --global-role admin
```

Store the printed key in OpenBao, in the secret `apps/fleetdm/config` under the
property `api-token`. The cluster reads it within the hour. Then start a run and
read its result. If the log says that the container is still being created, ask
for it again:

```sh
kubectl --context oidc@prod -n fleet-config create job fleet-config-manual --from=cronjob/fleet-config
kubectl --context oidc@prod -n fleet-config logs -f job/fleet-config-manual
```

Delete the job once you have read its result:

```sh
kubectl --context oidc@prod -n fleet-config delete job fleet-config-manual
```

To replace the key, create a second user and store its key. Wait until the
ExternalSecret's last refresh is later than that, start a run as above, and
delete the first user in the dashboard only when the run succeeds:

```sh
kubectl --context oidc@prod -n fleet-config get externalsecret fleet-config-credentials -o jsonpath='{.status.refreshTime}'
```

After a rebuild without the old key, only this job waits for a new one.

### Stop the job before a repair by hand

Flux restores the schedule, so suspend Flux first, then the schedule. A running
job keeps its settings, so delete it too. The first command needs its
`--field-manager`: without it, the platform's own Flux stage undoes the
suspension at its next run:

```sh
kubectl --context oidc@prod -n fleet-config patch kustomization fleet-config --field-manager=flux-client-side-apply --type merge -p '{"spec":{"suspend":true}}'
kubectl --context oidc@prod -n fleet-config patch cronjob fleet-config --type merge -p '{"spec":{"suspend":true}}'
kubectl --context oidc@prod -n fleet-config get jobs
kubectl --context oidc@prod -n fleet-config delete job <fleet-config-number>
```

After the repair, declare the same change in the repository and release it. The
job would undo the repair with the older release, so first check that the cluster
has the new one. This must print its version:

```sh
kubectl --context oidc@prod -n fleet-config get ocirepository fleet-config -o jsonpath='{.status.artifact.revision}'
```

Then run the first patch command with `"suspend":false`. That also restores the
schedule. This must print the same version:

```sh
kubectl --context oidc@prod -n fleet-config get kustomization fleet-config -o jsonpath='{.status.lastAppliedRevision}'
```

If the CronJob is still suspended, run the second patch command with
`"suspend":false` too.

## Data and credentials

Fleet runs one server replica. Its init container runs database preparation
with the same Fleet image and database credentials as the server. MySQL
persists the Fleet database on production block storage. Valkey is an
authenticated cache backed by ephemeral storage.

[OpenBao seed resources](../openbao/seed) generate the initial database and
cache passwords and the server private key. External Secrets publishes them to
the Fleet namespace at their existing paths in OpenBao. The secret that devices
enroll with is generated the same way. The server requires its
private key before startup. Keep that key stable when backing up or restoring
the service. MySQL uses its scoped server account and the OpenBao KV credential.
