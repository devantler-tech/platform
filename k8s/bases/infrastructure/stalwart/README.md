# Stalwart

Stalwart provides platform email. The [production Flux stage](../../../clusters/prod/flux-kustomization-infrastructure-services.yaml)
reconciles the [Stalwart entry point](../../../providers/hetzner/infrastructure/stalwart).
The entry point combines these shared packages with production routing, DNS, and
startup patches for the migrated store.

In production, Flux waits for the AWS tenant to publish the SMTP credential.
The Stalwart stage reconciles the mail-specific OpenBao grants alongside the
server. [Mail access policies](access/)

| Directory | Holds |
| --- | --- |
| [Server](server) | StatefulSet, service, and base configuration |
| [Administration](administration) | Administration route, certificate, and account setup |
| [Client identity](client-identity) | [Proxy transport](client-identity/proxy), selected by production, and the [direct transport](client-identity/direct) alternative |
| [Storage](storage) | Namespace and original claim |
| [Encrypted storage](encrypted-storage) | Encrypted storage classes and claims |
| [Access](access) | OpenBao grants for aliases, drift checks, and encrypted storage |
| [Drift check](drift-check) | Management access and scheduled configuration verification |
| [Dex relay](dex-relay) | Optional private path to the configured issuer |

[Bulwark webmail](../../../providers/hetzner/apps/bulwark) has its own deployment.

## Operations

The protected deployment checks pruning protection and resource identity
before transferring Flux ownership. After applying the new revision, it checks
that the new stage is the sole owner and that the original UIDs survived.
[Deployment verification](../../../../.github/actions/deploy-prod/action.yml) · [Pruning preflight](https://github.com/devantler-tech/platform/actions/runs/48868672466)

- [Company email](../../../../docs/adr/email.md)
- [Client transport](../../../../docs/operations/email-proxy-identity.md)
- [Storage encryption](../../../../docs/operations/email-storage-encryption.md)
- [Mail server upgrade and recovery](../../../../docs/operations/email-server-upgrade.md)
