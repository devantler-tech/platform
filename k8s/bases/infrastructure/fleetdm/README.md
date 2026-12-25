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
`fleet-config`, which runs Fleet's own tool every six hours.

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
property `api-token`. The job uses it within the hour. To replace the key, create
a second user, store its key, wait for a successful run, then delete the first
user in the dashboard.

### Stop the job before a repair by hand

Flux restores the schedule, so suspend Flux first, then the schedule. A running
job keeps its settings, so delete it too:

```sh
kubectl --context oidc@prod -n fleetdm patch kustomization fleet-config --type merge -p '{"spec":{"suspend":true}}'
kubectl --context oidc@prod -n fleetdm patch cronjob fleet-config --type merge -p '{"spec":{"suspend":true}}'
kubectl --context oidc@prod -n fleetdm get jobs
kubectl --context oidc@prod -n fleetdm delete job <fleet-config-number>
```

After the repair, declare the same change in the repository. Then run the two
patch commands again with `"suspend":false`.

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
