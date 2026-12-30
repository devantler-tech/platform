# Devantler Tech Platform ☸️⛴️

A self-hosted Kubernetes platform for Devantler Tech's business services and
personal applications. This repository contains the configuration for that live
platform, shared as a reference—not a ready-to-use distribution.

The goal is affordable production infrastructure: redundant cluster nodes,
replicated storage, backups, monitoring, and reviewed deployments without a
managed Kubernetes control-plane fee. You still own its operation and recovery.

Want to build a similar platform for yourself? Start with
[platform-template](https://github.com/devantler-tech/platform-template), the
reusable template for creating your own instance.

Changes are reviewed in Git. [Flux](https://fluxcd.io) applies the published
configuration to the cluster automatically.
[KSail](https://github.com/devantler-tech/ksail) manages the Talos clusters and
the workload lifecycle.

## What's included

- **Compute:** Talos Linux on Hetzner Cloud, with a smaller Docker-based local
  test environment.
- **Networking:** Cilium, Gateway API, Cloudflare DNS, and certificate
  management.
- **Access and secrets:** Dex single sign-on, OpenBao, External Secrets, and
  SOPS-encrypted bootstrap secrets.
- **Storage:** Longhorn volumes and CloudNativePG-managed PostgreSQL.
- **Operations:** Coroot observability, autoscaling, progressive delivery, and
  backup/recovery tooling.
- **Applications:** shared platform services and tenant apps deployed from their
  own repositories.

The local environment includes only core infrastructure by default; applications
and heavier components are opt-in. See the
[architecture guide](docs/architecture.md) for the component inventory,
environment differences, and how the layers fit together.
When reviewing a GitOps change, start with the
[rendered production preview](docs/validation.md#preview-the-effective-gitops-configuration).

## What does it cost?

The configured six-node Hetzner baseline is approximately **€87/month for
compute and networking, excluding VAT** at public prices checked on
11 October 2026. This includes three control-plane nodes, three workers, a load
balancer, and IPv4 addresses—not just worker compute. As deployed, the platform
also keeps one warm spare worker for fast scale-up, which brings it to about
**€103/month**.

Storage, backups, domains, autoscaled capacity, and operator time are additional.
See the [cost breakdown](docs/costs.md) for unit prices, a storage example, and
the trade-offs behind the estimate. It is a starting budget, not an all-in bill
or a managed-service equivalent.

## Start here

- **Find a service:** use the [GitOps service index](docs/architecture.md#find-a-service)
  to locate its shared manifests, production overrides, and runbook.
- **Explore the design:** read the [architecture guide](docs/architecture.md)
  and browse [shared components](k8s/bases),
  [provider overlays](k8s/providers), and [cluster definitions](k8s/clusters).
- **Build your own platform:** follow the template's
  [bootstrap guide](https://github.com/devantler-tech/platform-template/blob/main/docs/BOOTSTRAP.md).
  To adapt this reference instance directly instead, see
  [customization](docs/TEMPLATING.md) and
  [local development](docs/local-development.md). Its committed secrets cannot
  be decrypted with your keys; replace them with your own encrypted values.
- **Host an application:** follow [tenant onboarding](docs/TENANTS.md).
- **Contribute a change:** start with [CONTRIBUTING.md](CONTRIBUTING.md).
  Most checks do not require a running cluster.

## Operating the platform

- [Cluster access](docs/oidc-kubectl.md)
- [Developer platform and workflow self-service](docs/developer-platform.md)
- [Secrets and rotation](docs/secret-rotation.md)
- [Storage and data retention](docs/deletion-and-data-retention.md)
- [Backups and disaster recovery](docs/dr/README.md)
- [Production recovery](docs/operations/production-recovery.md)

More topic-specific guides and design decisions live in [docs/](docs).

[Devantler Tech](https://devantler.tech/), a small software business in Denmark,
builds and runs this platform. We also build
[web apps](https://devantler.tech/web-apps/) and
[integrations](https://devantler.tech/integrations/) for others at a fixed price.

## License

All rights reserved: you can read this repository, but it is not open source. See the
[copyright notice](LICENSE.md), which also covers third-party material.
