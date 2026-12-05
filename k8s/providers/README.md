# Providers

One overlay per place the platform runs. Each takes the shared
[bases](../bases) and adds what is specific to that place.

| Provider               | Used by                                                      | What it changes                                                                                                   |
| ---------------------- | ------------------------------------------------------------ | ----------------------------------------------------------------------------------------------------------------- |
| [`docker/`](docker)    | The local test cluster ([`clusters/local`](../clusters/local)) | Core infrastructure only. Heavier components and all apps are opt-in.                                             |
| [`hetzner/`](hetzner)  | Production ([`clusters/prod`](../clusters/prod))             | Everything the bases' `kustomization.yaml` files list, plus production-only resources such as external DNS, Crossplane and tenant deployments. |

Each provider has the same three layers as the bases: `bootstrap/`,
`infrastructure/` (with `infrastructure/controllers/` applied first) and
`apps/`. Each layer's `kustomization.yaml` does two things. It lists resources:
the bases it includes and the provider's own additions, such as `external-dns/`
in production. And it patches an included base resource where this provider
must differ: usually with a file in a `patches/` folder, often inside the
component's own folder, and sometimes with a short inline block.

After a merge and successful production deployment, Flux reconciles the
`hetzner/` overlay. The `docker/` overlay affects locally started clusters.

Preview the effect of an overlay change from the repository root. Choose
`prod` for `hetzner/` or `local` for `docker/`.

```bash
bash scripts/preview-gitops.sh prod HEAD
```

See [effective GitOps preview](../../docs/validation.md#preview-the-effective-gitops-configuration)
for prerequisites and comparisons between Git revisions.
