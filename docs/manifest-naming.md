# Manifest naming conventions

Enforced by the shared `devantler-tech/.github/actions/validate-naming` action in the
`naming` job in `ci.yaml`. Validation is enabled by default, and CI requires its
completed-scan output. Repository-owned roots and exceptions live in
[`.github/manifest-naming.yaml`](../.github/manifest-naming.yaml); the `talos*` root
pattern includes new machine-config environments automatically. Run the same
pinned gate locally before a manifest PR, with Go installed:

```bash
actions_dir="$(mktemp -d)"
git clone --quiet --depth 1 --branch v7.12.0 https://github.com/devantler-tech/.github.git "$actions_dir"
git -C "$actions_dir" checkout --quiet --detach e1681322e671f8e277c5e230a57fe66cdf1a612d
GOWORK=off go -C "$actions_dir/actions/validate-naming" run -mod=readonly . \
  --root "$PWD" --config .github/manifest-naming.yaml
```

Go setup and dependency downloads need network access; validation itself is
offline and never contacts a cluster.

- **Directories are kebab-case**, named after the **application/component** *or* a **CR Kind in plural**.
  Co-locate a component's own CRs in its folder by default; break a CR out into a `‹kind-plural›/` folder
  only when it cannot live with its component (see the two reasons under [Infrastructure File Structure
  Convention](../AGENTS.md#infrastructure-file-structure-convention)). `‹kind-plural›` is the **kebab-cased
  plural of the Kind** (`VerticalPodAutoscaler → vertical-pod-autoscalers/`, `LimitRange → limit-ranges/`)
  — a folder that groups ≥2 instances of one non-workload Kind under any other name is flagged.
- **One Kubernetes resource per file** — patch fragments included. The only exception is a vendored upstream operator bundle, listed in the configuration's `multi-resource-files` (today `k8s/bases/infrastructure/controllers/cdi/cdi-operator.yaml` and `k8s/bases/infrastructure/controllers/kubevirt/kubevirt-operator.yaml`).
- **Component-folder files are named after their resource Kind, kebab-cased**: `‹kind›.yaml` (e.g.
  `helm-release.yaml`, `http-route.yaml`, `cilium-network-policy.yaml`, `service-account.yaml`). When a folder
  holds more than one of a Kind, qualify each with a purpose: `‹kind›-‹purpose›.yaml` (e.g.
  `external-secret-db-backup.yaml`). The Kind→kebab map is acronym-aware: `HTTPRoute → http-route`,
  `OCIRepository → oci-repository`, `CiliumNetworkPolicy → cilium-network-policy`, `PodDisruptionBudget →
  pod-disruption-budget`.
- **CR-folder files** omit the folder-implied Kind and are named `‹verb›-‹purpose›.yaml` (e.g. `restrict-tenant-secret-stores.yaml`).
- A **Flux `Kustomization` CR** (`kustomize.toolkit.fluxcd.io`) is named `flux-kustomization.yaml` or `flux-kustomization-<purpose>.yaml`; the `flux-` prefix disambiguates it from the kustomize **build** file, which must stay exactly `kustomization.yaml` (`kustomize.config.k8s.io`).
- Under `k8s/clusters/`, name Flux Kustomization manifests `flux-kustomization-<layer>-<purpose>.yaml`. Use
  `deploy` for the layer's shared entry point and the substage's purpose for other files. For example,
  `flux-kustomization-infrastructure-controllers-deploy.yaml`,
  `flux-kustomization-infrastructure-operations.yaml`, and `flux-kustomization-apps-tests.yaml` group related
  files by layer. Name the four deployment resources after their layers and use `bootstrap-*`,
  `infrastructure-*`, or `apps-*` for substages. Use an explicit dependency when a later stage needs an earlier
  stage to be Ready. Keep independent operational checks outside the serving deployment chain. See the [Flux
  deployment graph](architecture.md#how-the-layers-fit-together).
- **Patch fragments** are overlay inputs, not deployed resources. They live under a `patches/` directory (a
  `*-patch.yaml` loose next to a kustomization is flagged as misplaced) and follow the **CR-folder naming
  convention**: an intent-describing `‹verb›-‹purpose›.yaml` (e.g. `enable-oidc.yaml`,
  `enforce-wireguard-strict-mode.yaml`) that neither leads with the patched Kind nor carries a `-patch` suffix
  — the folder already says it's a patch. One-resource-per-file applies to them too; a patch on a Flux
  `Kustomization` CR keeps the `flux-kustomization` prefix (e.g. `flux-kustomization-protect-wedding-db.yaml`).
- **Talos machine-config patches** (`talos/`, `talos-local/`) follow the same spirit: **one YAML document per
  file** and intent-describing `‹verb›-‹purpose›.yaml` names (e.g. `enable-apparmor.yaml`,
  `block-ingress-by-default.yaml`, `allow-apid-ingress.yaml`). They are Talos config fragments, not Kubernetes
  manifests, so the k8s-specific rules — Kind-led filenames, `patches/` placement, the `flux-kustomization`
  prefix — are the only parts that don't apply. Ingress-firewall rule files stay **one `NetworkRuleConfig` per
  file**, but keep the rule *count* low by consolidating ports into an existing rule when protocol + subnets
  match (see the ENOBUFS note in `talos/control-planes/allow-public-ingress.yaml`).
