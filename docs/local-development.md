# Local development

This is a small Talos-on-Docker test environment, not a copy of production.
Commands below are for your own adapted instance; do not use them against the
maintained production cluster.

## Prerequisites

Install these tools:

- [Docker](https://docs.docker.com/get-docker/) — runs the cluster on your
  machine.
- [KSail](https://github.com/devantler-tech/ksail) — creates and manages that
  cluster. CI uses the same tool to validate and security-scan manifests, but
  does not boot a cluster; running one is a local step.
- [SOPS](https://getsops.io) and [Age](https://github.com/FiloSottile/age) —
  encrypt your own secret values.

## Prepare your instance

> [!IMPORTANT]
> The committed secrets are encrypted for the maintained instance,
> so you cannot decrypt them. To run your own instance:
>
> 1. Fork this repo.
> 2. Create your own Age keys.
> 3. Update `.sops.yaml` in the repository root.
> 4. Replace every `*.enc.yaml` file under `k8s/` with your own values,
>    encrypted for your Age key. Changing the recipients alone cannot decrypt
>    the original values.
> 5. Supply your Age key to local SOPS and, if using Actions, your fork's GitHub
>    secrets as described in the [forking guide](TEMPLATING.md).

## Start the cluster

After replacing the instance-specific configuration and secrets in the
[forking guide](TEMPLATING.md), run:

```bash
ksail cluster create
ksail workload push
ksail workload reconcile
```

Ports 80 and 443 are mapped to localhost (via `extraPortMappings` in
[`ksail.yaml`](../ksail.yaml)). Add the relevant entries from
[`hosts`](../hosts) to your machine's hosts file so the local service names
resolve to `127.0.0.1`. The repository's hosts file does not configure name
resolution by itself.

The local cluster is a **thin test-bed**: somewhere to try one component before
promoting it to production, not a copy of production. It starts with core
infrastructure only — networking and gateway, DNS, TLS, Flux, policy, vertical
pod autoscaling, secrets, single sign-on, and the CloudNativePG operator. Note
that the operator is installed but no database is created: apps are opt-in, so a
plain local bring-up has no PostgreSQL instance running.

Everything heavier (observability, request-rate autoscaling, backup, runtime
security, the VM stack, …) and all apps are opt-in. For infrastructure,
uncomment the desired controllers, matching resources, and patches. For apps,
replace `resources: []` with the desired entries and add any required patches.
These files carry copy-paste templates; after editing them, re-run
`ksail workload push && ksail workload reconcile`:

- [`k8s/providers/docker/infrastructure/controllers/kustomization.yaml`](../k8s/providers/docker/infrastructure/controllers/kustomization.yaml)
- [`k8s/providers/docker/infrastructure/kustomization.yaml`](../k8s/providers/docker/infrastructure/kustomization.yaml)
- [`k8s/providers/docker/apps/kustomization.yaml`](../k8s/providers/docker/apps/kustomization.yaml)

## Clean up

Remove only the local test cluster:

```bash
ksail cluster delete
```

For checks that need no running cluster, see [validation](validation.md).

## What the local cluster runs

The local cluster is a **thin manual test-bed** — a small Talos cluster for trying a component out before promoting it to prod, not a full prod stand-in. By default it brings up only the **core infrastructure** (Cilium + Gateway API, CoreDNS, cert-manager/trust-manager, Flux, metrics-server, Kyverno + cluster-policies, VPA, OpenBao + External Secrets, the Dex/oauth2-proxy/auth-proxy SSO stack, and CloudNativePG) — enough for a working, reachable cluster with prod-like admission, secrets and SSO. Core infrastructure UIs are reachable via the `hosts` file's `*.platform.lan` → `127.0.0.1` mappings (e.g. `dex.platform.lan`, `flux.platform.lan`).

Heavier/optional infrastructure (observability, progressive delivery, autoscaling, backup/Velero + MinIO, runtime security, the VM stack, …) is **opt-in**: uncomment the controller you want — plus its `infrastructure`-layer resources and patch where noted — in the docker provider overlays (`k8s/providers/docker/infrastructure/controllers/kustomization.yaml` and `…/infrastructure/kustomization.yaml`), which carry copy-paste templates. **Apps** are opt-in the same way: replace `resources: []` in the docker apps overlay (`k8s/providers/docker/apps/kustomization.yaml`) with the entries you want — its comments carry a copy-paste template, including the `patches:` block needed for `actual-budget`. After any change, re-run `ksail workload push` + `ksail workload reconcile`. Only then do the opt-in routes respond — the apex `https://platform.lan` (served by the homepage app) and per-app subdomains such as `budget.platform.lan` or `whoami.platform.lan`.

## Timing Expectations and Warnings

**CRITICAL: NEVER CANCEL long-running cluster commands.** (These apply to full local/prod runs only — maintenance work uses static validation and does not run a cluster.)

- **`ksail cluster create`** — 3-5 minutes for full bootstrap. NEVER CANCEL. Timeout 10+ minutes.
- **Cluster create (provisioning step alone)** — ~30-45 seconds. NEVER CANCEL. Timeout 5+ minutes.
- **`ksail cluster delete`** — ~1-2 seconds. NEVER CANCEL. Timeout 2+ minutes.
- **Flux reconciliation** — 2-5 minutes per kustomization. NEVER CANCEL. Timeout 10+ minutes.
- **Tool installation** — 1-3 minutes total (apt update alone can take 30+ seconds). NEVER CANCEL. Timeout 5+ minutes.
- **`kubectl kustomize` build** — under 1 second.

## Known Limitations and Workarounds

### macOS Port Exposure

- LoadBalancer / virtual IPs are not directly reachable from macOS Docker Desktop (Docker VM isolation).
- Port mappings in `ksail.yaml` under `spec.cluster.talos.extraPortMappings` expose ports 80 and 443 from the Talos Docker container to the host.
- The `hosts` file maps the `*.platform.lan` names to `127.0.0.1`.

### SOPS Decryption Requirements

- Existing secrets cannot be decrypted without the maintained instance's Age keys.
- **Workaround:** fork the repository, create your own Age keys, and replace every `*.enc.yaml` file
  with your own values encrypted for your key, as in [Prepare your instance](#prepare-your-instance).

### CNI Configuration

- The Talos cluster starts with its default CNI disabled (via `talos-local/cluster/disable-default-cni-and-kube-proxy.yaml`).
- Nodes stay `NotReady` until Cilium is installed by KSail.
- This is expected — KSail handles CNI installation automatically.
