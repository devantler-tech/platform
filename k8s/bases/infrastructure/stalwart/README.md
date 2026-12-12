# Stalwart

Stalwart provides platform email. The [production infrastructure overlay](../../../providers/hetzner/infrastructure)
selects the [Stalwart entrypoint](../../../providers/hetzner/infrastructure/stalwart).
It combines the shared packages with production routing, DNS, and startup patches
for the migrated store.

In production, Flux waits for `infrastructure-tenants` to provide the SMTP
credential and the OpenBao grants for aliases and encrypted storage before it
starts `infrastructure-stalwart`. [Infrastructure access policies](../openbao/infrastructure-access/)

| Directory | Holds |
| --- | --- |
| [Server](server) | StatefulSet, service, and base configuration |
| [Administration](administration) | Administration route, certificate, and account setup |
| [Client identity](client-identity) | [Proxy transport](client-identity/proxy), selected by production, and the [direct transport](client-identity/direct) alternative |
| [Storage](storage) | Namespace and original claim |
| [Encrypted storage](encrypted-storage) | Encrypted storage classes and claims |

[Bulwark webmail](../../../providers/hetzner/apps/bulwark) has its own deployment.

## Operations

- [Company email](../../../../docs/adr/email.md)
- [Client transport](../../../../docs/operations/email-proxy-identity.md)
- [Storage encryption](../../../../docs/operations/email-storage-encryption.md)
- [Mail server upgrade and recovery](../../../../docs/operations/email-server-upgrade.md)
