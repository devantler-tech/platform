# Secret Rotation Design

Status: **partly implemented**. Goal: automated rotation of platform secrets,
preferring **OpenBao-native** mechanisms. The OpenBao Database secrets engine
rotates the umami PostgreSQL credentials today (weekly blue/green handover by the
`umami-db-rotation` CronJob in `k8s/bases/infrastructure/openbao/db-rotation/`).
The engine's mount, its connection to the umami database and its static roles
are declared in Git as Crossplane managed resources
(`k8s/providers/hetzner/apps/openbao/`); no setup step configures them by hand.
FleetDM uses credentials synchronized from OpenBao KV.
This document covers the remaining rotation designs.

## Current state

- **OpenBao = KV v2, Kubernetes auth, OIDC (Dex) auth and the Database secrets
  engine.** The `vault-config` Job sets up KV and Kubernetes auth; the OIDC
  sign-in and the engine are declared in `k8s/providers/hetzner/apps/openbao/`.
  The engine holds static roles
  `umami`, `umami-blue` and `umami-green` on the `umami-postgres` connection.
- **Two sourcing paths coexist (mid-migration):**
  - **OpenBao → ESO**: generators (the `password-*` files in `k8s/bases/infrastructure/openbao/seed/`) seed OpenBao KV
    once; `ExternalSecret`s sync to consumer namespaces (1h refresh, 5m for
    Dex's shared client secret). Used by
    FleetDM database and cache, cloudflare token, R2.
  - **SOPS → Flux postBuild substitution** reads the cluster bootstrap Secret,
    which includes the Platform Dex client secret. The local sign-in proxy
    reads its cookie secret from the same source. Customer Dex's preview client
    uses OpenBao.
  - **ESO Password generator → Deployment Secret reference** supplies the production
    sign-in proxy's cookie key and rotates it every 30 days.

### PushSecret generator state

The `external-secret-generated-*` files in `k8s/bases/infrastructure/openbao/seed/`
use `refreshInterval: "0"`, and the comment implies a non-zero value would rotate.
**It would not.** ESO **v2.5.0**'s
[PushSecret reconciler](https://github.com/external-secrets/external-secrets/blob/v2.5.0/pkg/controllers/pushsecret/pushsecret_controller.go)
persists a `GeneratorState` (statemanager) and reuses the prior state, keeping
generator output **stable** across reconciles. Empirically: generated values have
been unchanged for days and there are no live `GeneratorState` instances.
**Conclusion: rotation needs an explicit mechanism, not a config flip.** Actual Budget's sign-in credential has one:
its `ExternalSecret`, not its `PushSecret`, makes a new value on a schedule, and the `PushSecret` replaces the old one.

## Feasibility by secret class

| Class | Secrets | OpenBao-native fit | Plan |
| --- | --- | --- | --- |
| **Database creds** | FleetDM MySQL and Valkey | Database engine for MySQL | Coordinated rotation is a separate change |
| **Internal random** | oauth2-proxy cookie secret | No native engine | ESO generates and rotates the key. Active sessions may need a new sign-in. |
| **Shared OIDC** | `dex_client_secret` | ❌ no native engine | Replaced by hand with a short consumer refresh, see below; automatic rotation needs an own client per app (#2663) |
| **Provider tokens** | cloudflare, hcloud, github, R2 | ❌ external system-of-record | Scheduled job calling provider API → write OpenBao; mostly out of scope |
| **Roots** | SOPS Age key, OpenBao unseal/root | ❌ | Manual runbook + calendar reminder |

## Business Site preview OIDC rotation

The preview client uses a create-only OpenBao entry. Dex and the portal pin the
same KV version. Dex loads its immutable Secret at startup. The portal's other
runtime inputs can refresh on schedule while the OIDC credential stays pinned.
The initial pinned rollout creates a separate immutable Secret and keeps the
existing preview credential projection through rollout and sign-in verification.
Retire the original projection in a later reviewed change after the rollback
window closes and no workload references it.

1. Provision a successor client ID and a new OpenBao entry with the declarative
   password generator. Give only the preview readers access to the successor
   entry and create a new immutable Dex Secret pinned to its create-only
   version. Keep the active client and its inputs in place.
2. Add the successor to Dex with the existing preview callback. Roll Dex through
   protected GitOps and verify all replicas are Ready with the successor
   configured before changing the portal.
3. In a subsequent rollout, update the preview portal's client ID and pinned
   credential reference together in its runtime ExternalSecret. Complete an
   authorized preview sign-in while the previous client remains available.
   Rollback switches both portal inputs back to the previous pair.
4. After the rollback window closes and in-flight sign-ins finish, remove the
   previous Dex registration and its matching `envVars` entry. Verify all Dex
   replicas become Ready before retiring the previous Secret and its
   ExternalSecret in a separate rollout.

## OpenBao-native rotation (chosen mechanism)

OpenBao's **Database secrets engine** supports **static roles** for MySQL/MariaDB
and Redis (via the Valkey-compatible plugin): OpenBao stores and **automatically
rotates the password of an existing database user** on a `rotation_period`. This
fits apps that read a credential from a `Secret` at startup (like fleetdm) —
unlike *dynamic* roles, which mint ephemeral users the app would have to re-fetch.

### FleetDM

FleetDM uses stable credentials synchronized from OpenBao KV. Set up coordinated
database and cache rotation separately from server initialization.

## Non-database secrets (not OpenBao-native)

- **oauth2-proxy cookie secret** rotates through an ESO Password generator.
  All production replicas read the same Secret at startup. Reloader rolls the
  Deployment when that Secret changes. Until the rollout completes, a sign-in
  may need to be retried.
  A fresh production cluster generates a new key after External Secrets becomes
  ready.
- **`dex_client_secret`** (Dex's shared `public-client`) — replaced by hand. Set a new random value in
  `k8s/clusters/prod/bootstrap/secret.enc.yaml` with `sops set`, without printing it, and merge the change.
  - Flux gives the new value to Dex first, then KSail, then the sign-in proxy, in that order of layers. Until the
    deploy reaches the last one, new sign-ins to KSail and to everything behind the proxy fail. Pick a quiet time,
    and fix a layer that fails in between first. Reloader restarts KSail.
  - OpenBao and the customer sign-in follow through OpenBao KV. The PushSecret and each ExternalSecret refresh every
    5 minutes, and the customer sign-in setup runs every 15 minutes. Until then a new sign-in through one of these
    can fail. Existing sessions continue.
  - Production Actual Budget has its own Dex client and is not affected. An environment that uses the base client
    must restart Actual Budget, which reads the value at startup.
  - OpenBao's own sign-in method cannot read the secret back: its provider writes a new value only if it is
    running when the synced Secret changes. After the change, check that sign-in to OpenBao through Dex works
    (#7359).
- **GitHub App client secret** (Dex's GitHub connectors) — a GitHub App accepts several client secrets at once.
  Create a second one, store it as `github_app_client_secret` in the same file, and merge. Dex restarts when its
  synced Secret changes, within about 2 hours. Delete the old secret in GitHub only after a new sign-in works.
- **Actual Budget's sign-in credential** (Dex client `actual-budget-oidc-v1`) — replaced every 90 days without
  anyone doing anything. ESO generates a new value and writes it to OpenBao within an hour. Dex and Actual Budget
  each read it within 5 minutes, and Reloader restarts them. Check a fresh sign-in about 75 minutes after a change.
  - A new sign-in can fail for a few minutes while only one of them has the new value. Signed-in sessions continue,
    apart from Actual Budget's own short restart.
  - If OpenBao cannot be reached, nothing changes until it can.
  - Reloader does not replay a change it missed, for example while its leader changes. If Dex or Actual Budget started
    before its Secret last changed and new sign-ins fail, restart that one.
  - Actual Budget stores the credential at startup only if Dex answers. If new sign-ins still fail after both have
    restarted, look for `OpenID configured!` in its startup log. If it is missing, restart Actual Budget.
  - To replace it early, for example after a leak, change the annotation or the spec of
    `generated-actual-budget-oidc-v1` in Git.
- **Provider tokens / roots** — manual or provider-API driven; document a runbook
  and a calendar reminder for the SOPS Age key and OpenBao unseal/root token.

## Rollout order

1. FleetDM database and cache credential rotation.
2. Later — OIDC coordination; provider-token jobs; root-secret runbook.
