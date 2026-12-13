# Bases

Shared resources that every provider and cluster builds on. Nothing here is
applied directly: a provider overlay in [`../providers`](../providers) includes
the parts it wants, and a cluster in [`../clusters`](../clusters) selects one
provider.

| Directory                          | Holds                                                                                            |
| ---------------------------------- | ------------------------------------------------------------------------------------------------ |
| [`bootstrap/`](bootstrap)          | Values Flux substitutes into the other layers, plus the limit ranges and priority classes they need. |
| [`infrastructure/`](infrastructure) | Platform services: controllers first, then the resources that depend on them.                    |
| [`apps/`](apps)                    | Applications and tenant deployments.                                                             |
| [`components/`](components)        | Kustomize components that overlays opt in to, such as Flux defaults for every HelmRelease.       |

See the [architecture guide](../../docs/architecture.md#how-the-layers-fit-together)
for Flux stages and the [service index](../../docs/architecture.md#find-a-service)
for shared and production configuration paths.

Change a base when every consumer of the resource should get the change. For a
difference that belongs to one provider, add a patch in that provider's overlay
instead. The naming and layout rules are in
[AGENTS.md](../../AGENTS.md#file-and-directory-naming-conventions).

Preview the effective production configuration for a base change from the
repository root. The preview includes cluster wiring and provider overrides.

```bash
bash scripts/preview-gitops.sh prod HEAD
```

See [effective GitOps preview](../../docs/validation.md#preview-the-effective-gitops-configuration)
for prerequisites, local previews, and comparisons between Git revisions.
