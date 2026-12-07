# UniFi network management

The UniFi network is managed declaratively as a platform tenant. The desired
state lives in its own repository,
[`devantler-tech/unifi`](https://github.com/devantler-tech/unifi), as Crossplane
**Managed Resources** (`Client`, `TrafficRoute`, `Record`, … from the
[`provider-upjet-unifi`](https://github.com/devantler-tech/provider-upjet-unifi)
provider). Every release of that repository publishes its `deploy/` folder as a signed
OCI artifact; on the cluster, a Flux `OCIRepository` follows the newest stable
release, a Flux `Kustomization` applies the resources into the `unifi` namespace,
and the Crossplane provider continuously
reconciles each one against the controller API. The Managed Resource _is_ the
state (observed status in `.status.atProvider`); there is no Terraform and no
separate state store.

```
devantler-tech/unifi (Crossplane Managed Resources)
   │  signed release artifact (oci://ghcr.io/devantler-tech/unifi/manifests)
   │  Flux OCIRepository (newest stable release) + Kustomization
   │  (namespace: unifi, runs as the unifi SA)
   ▼
provider-upjet-unifi (Crossplane, crossplane-system)
   │  reconciles Client / TrafficRoute / Record through the UniFi Cloud Connector
   ▼
https://api.ui.com  ──▶  UniFi console   (no route from Hetzner to the controller needed)
```

Broadening coverage (VLANs/WLANs/firewall) and a cross-resource reference for
`TrafficRoute.networkId` are tracked in the `provider-upjet-unifi` issues.

## Where it lives

| Piece                                                                                                                                                     | Path                                               |
| --------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------- |
| Provider install (prod): `Provider` + `DeploymentRuntimeConfig` + `ManagedResourceActivationPolicy`                                                       | `k8s/providers/hetzner/infrastructure/crossplane/` |
| Tenant (ns, SA/RBAC, netpol, namespaced `SecretStore`, `ProviderConfig`, credential + WireGuard `ExternalSecret`s, `OCIRepository`, Flux `Kustomization`) | `k8s/providers/hetzner/apps/unifi/`                |
| OpenBao read policy (`infra-unifi-readonly`), as a Crossplane `Policy`                                                                                    | `k8s/providers/hetzner/apps/openbao/`              |
| Dedicated `unifi` auth role, as a Crossplane `AuthBackendRole`                                                                                            | `k8s/providers/hetzner/apps/openbao/`              |
| Placeholder seeding (Job)                                                                                                                                 | `k8s/bases/infrastructure/openbao/config/job.yaml` |
| Registered in the apps overlay                                                                                                                            | `k8s/providers/hetzner/apps/kustomization.yaml`    |

It is a **regular tenant in the apps layer**, reconciled by the shared `apps`
Flux Kustomization like wedding-app/github-config; the provider itself installs in
the **infrastructure** layer (a `pkg.crossplane.io` `Provider` needs the Crossplane
CRDs first — the same controller-then-CR ordering as `provider-upjet-github`). It
lives in the **hetzner** overlay because it is prod-only: both the provider and the
controller API it reaches are Hetzner-only, so the UniFi CRDs are absent on
local/CI clusters. The provider declares **SafeStart**, so its
ManagedResourceDefinitions install inactive; the
`managed-resource-activation-policy-unifi.yaml` activates only the namespaced
(`*.unifi.m.crossplane.io`) `Client`/`TrafficRoute`/`Record` MRDs actually used.

The tenant's Flux `Kustomization` runs **as the namespace-scoped `unifi`
ServiceAccount** (a plain `Role` over the UniFi MR API groups — no cluster RBAC),
so the Managed Resources are applied with least privilege. The tenant repo is
**public** and holds **no secrets** — its release artifact is public, so the
`OCIRepository` pulls it without a credential.

The tenant follows its own signed releases
([ADR 0019](https://github.com/devantler-tech/monorepo/blob/main/docs/adr/0019-tenants-follow-their-signed-release-tags.md)):
a UniFi release reaches the cluster within minutes with no Platform change, and a
pre-release never does. The signature is the trust: the `OCIRepository` accepts only
an artifact keylessly signed by a workflow of `devantler-tech/unifi` itself on a
`v<semver>` release tag, which only its release process can create, from `main`.
`scripts/validate-eks-ci-role-policy` refuses any other artifact, identity or
selector. A bad release is fixed by the next one. To stop on a known-good release
instead, set `spec.ref.semver` to that one version (`"1.2.3"`) in a reviewed PR and
remove the pin once a fixed release exists. While that PR is on its way, the
maintainer may `flux suspend kustomization unifi -n unifi`; resume it only after
`kubectl -n unifi get ocirepository unifi` reports Ready at the pinned version.
Whatever a release contains, the patches and admission guards below keep every
live UniFi object.

## Credentials flow + the one gate

The UniFi Site Manager API key and the gateway WireGuard keys live in **OpenBao** and are
pulled into the `unifi` namespace by `ExternalSecret`s through the tenant's own
**namespaced** `openbao` `SecretStore` (not the shared cluster store — the
`restrict-tenant-secret-stores` Kyverno policy blocks tenants from it), authorised
by the dedicated `unifi` OpenBao auth role (only `infra-unifi-readonly`).

```
vault-config Job  ── seeds PLACEHOLDERS (only if absent) ──▶
OpenBao  secret/infrastructure/unifi/controller   {api_key, api_url (unused placeholder)}
         secret/infrastructure/unifi/wireguard    {private_key, peer_public_key}
   │  ExternalSecrets via the namespaced `openbao` SecretStore (unifi role)
   ▼
unifi-controller-credentials Secret (a JSON blob)  ◄─ ProviderConfig.spec.credentials.secretRef
cluster-wireguard Secret {private-key, peer-public-key}  ◄─ VPN Client's *SecretRef
   │
   ▼
provider-upjet-unifi (crossplane-system)  ──▶  https://api.ui.com  ──▶  console
```

The `ProviderConfig` credentials Secret holds one JSON document the provider
forwards to the underlying SDK: `{"api_key":"…","cloud_connector":"true","site":"default"}`
(the `ExternalSecret` template builds it from the OpenBao `api_key`; every value is a
string). `cloud_connector` routes every request through `https://api.ui.com`, which
proxies to the console, so the provider ignores `api_url` and `allow_insecure`, and
with no `hardware_id` it manages the first console the account owns.
The vault-config Job writes placeholders **only when the path is absent**, so a later
Job re-run never clobbers the real value. No SOPS, no PushSecret.

**Gate:** overwrite the placeholders in place via the **OpenBao UI** (or CLI):

- `secret/infrastructure/unifi/controller` — `api_key`: a **UniFi Site Manager API
  key with write scope** (unifi.ui.com → API, Site + Application scope), **not** a
  local Limited-Admin controller key, which `api.ui.com` refuses. `api_url` stays an
  unused placeholder.
- `secret/infrastructure/unifi/wireguard` — the gateway's `private_key` and the
  Talos server's `peer_public_key` (needed only once the WireGuard tunnel is set
  up — see [`wireguard-vpn-access.md`](wireguard-vpn-access.md)).

The `ExternalSecret`s re-sync automatically (1h refresh). OpenBao is backed up
(Raft snapshots → R2 via Velero), so the manually-set values are durable.

## Adopt-first adoption (do not skip)

A Managed Resource reconciles toward the controller continuously, so bring live
network config under management **adopt-first** — never let the first reconcile
create a duplicate:

1. Write the Managed Resource to match what already exists on the controller.
2. Annotate it `crossplane.io/external-name: <unifi-id>` (the controller's internal
   `_id`) so Crossplane binds the live object instead of creating a new one.
3. **(Safest) observe first:** annotate it
   `platform.devantler.tech/unifi-management: observe-only` and let it reconcile; the
   Platform applies it with `spec.managementPolicies: ["Observe"]`. Confirm
   `kubectl -n unifi get <kind> <name> -o yaml` shows `Synced=True`, `Ready=True`, and
   a `.status.atProvider` matching the live object. **Only then** remove the annotation
   to manage it. The annotation is what counts: the Platform replaces a
   tenant-declared `spec.managementPolicies` on every managed resource (see
   _Deletion_ below), so `["Observe"]` declared without the annotation is widened.
   Declaring both, as the tenant runbook does, is harmless. Set the annotation on
   the resource itself: one added through `commonAnnotations` or a transformer lands
   after the Platform's patches and is refused at admission.
4. Only now edit fields to change the network, in a follow-up commit.

A genuinely **new** object (nothing to adopt — everything in the repo today) needs
no annotation; Crossplane creates it. See the tenant repo's
[`docs/runbook.md`](https://github.com/devantler-tech/unifi/blob/main/docs/runbook.md)
for the full procedure and how to find a live object's `_id`.

> **Deletion:** the Platform Flux `Kustomization` prunes like every other one, and
> its `unifi` ServiceAccount may delete the Managed Resources it applies. The
> Platform applies every Managed Resource **without** the `Delete` management policy
> (`["Observe", "Create", "Update", "LateInitialize"]`, the Crossplane v2 form of
> `deletionPolicy: Orphan`), so removing a resource from the tenant repository
> deletes the Managed Resource and leaves the live UniFi object in place,
> unmanaged. Those patches run at render time inside the tenant's kustomization,
> so the separate UniFi apply, observe-only and prune ValidatingPolicy guards enforce the same
> outcome at admission: the `unifi` ServiceAccount cannot apply a Managed Resource
> with `Delete` or `*`, nor prune one whose live policies still have them. A source
> compromise or an accidental removal therefore cannot delete network config; it
> fails the Kustomization instead. Deleting a live UniFi object is a deliberate act in UniFi itself,
> after its Managed Resource has been removed from the tenant repository and pruned.

## Validation notes (confirm on the live cluster)

- **Provider health.** `kubectl get providers,providerconfigs.unifi.m.crossplane.io -A`
  — the `Provider` should be Installed+Healthy and the `ProviderConfig default` present
  in the `unifi` namespace. The provider needs its package image published
  (`ghcr.io/devantler-tech/provider-upjet-unifi`).
- **No tenant pods.** The provider runs in `crossplane-system`; the `unifi` namespace
  holds only Managed Resources, the `ProviderConfig`, and credential Secrets — hence
  the `default-deny` NetworkPolicy with no per-workload allow needed.
- **Egress to the UniFi Cloud.** The provider pod (crossplane-system) reaches the
  console only through `https://api.ui.com`; if a `Client`/`Record` stays
  `Synced=False` with a dial or 401 error, confirm that egress, that the key is a
  write-scoped Site Manager key, and that the console is online in unifi.ui.com.
