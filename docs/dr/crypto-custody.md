# Cryptographic custody

This is the deep dive on the *cryptographic* artifacts that protect the
platform: how each one is generated, where it must be kept, what an
attacker who steals it could do, and what we do when it is lost.

The companion docs are [runbook.md](runbook.md) (scenarios &amp; commands)
and [openbao.md](openbao.md) (OpenBao-specific DR).

> A consistent risk model across the document: **possession of a private
> key ≈ full impersonation of whatever that key signs or decrypts.** All
> recommendations below follow from that.

---

## The roots of trust at a glance

| Root of trust | Used to… | If a copy leaks | If all copies are lost |
| -------------------------- | ------------------------------------------------------------------ | ------------------------------------------------------------ | ----------------------------------------------------------------- |
| **SOPS Age private keys** | decrypt every `*.enc.yaml` in this repo (per-env) | decrypt all committed secrets — rotate underlying values | re-encrypt every `*.enc.yaml` with a new recipient |
| **Talos cluster PKI** | issue node certs, sign kubelet/etcd identities, bootstrap workers | impersonate any cluster component | full cluster rebuild — re-runs of `ksail cluster create` |
| **OpenBao unseal key** | decrypt the OpenBao master key (which encrypts every KV entry) | unseal OpenBao and read every secret | open the newest locked copy in the recovery bucket, taken at or before the snapshot being restored (`scripts/open-openbao-unseal-copy.sh`, see [openbao.md](openbao.md)); Velero leaves the `openbao-unseal` Secret out of its backups; if every copy is gone, re-initialize OpenBao and re-seed the KV (existing encrypted data is unrecoverable) |
| **OpenBao root token** | bypass every OpenBao policy | full control of OpenBao | re-mint with the unseal key (`bao operator generate-root`); if both are gone, re-initialize OpenBao |
| **Velero repository password** | encrypt the Kopia repositories that hold Velero's volume backups at its `default` location; one password serves every namespace | with read access to the recovery bucket, read those volume backups | OpenBao keeps it at `infrastructure/velero/repository`, so restore OpenBao from a snapshot taken after it was stored (the first is that of 7 December 2026); if every copy is gone, the volume data already at `default` cannot be opened, and new backups need a new `r2_recovery_prefix_velero` ([velero-cnpg.md](velero-cnpg.md)) |
| **cosign signing identity** | sign the platform OCI artifact published to GHCR | publish artifacts the cluster will trust as ours | re-sign on next CI run (no on-disk key — see below) |
| **Hetzner Cloud token** | provision / destroy nodes; reconfigure Cloud LB and firewall | destroy infrastructure; pivot via the LB | mint a new one in the Hetzner console; rotate `HCLOUD_TOKEN` |
| **Cloudflare API token** | manage DNS for the platform domain | redirect prod traffic; mint Origin CA certs | mint a new one in the Cloudflare dashboard |
| **Actual Budget E2EE password** | client-side key to encrypt/decrypt an Actual budget file | decrypt that budget's financial data | the budget is **permanently unrecoverable** — the server never held the key |
| **ZITADEL master key** | encrypt the customer identity provider's signing keys and stored secrets (`customer-identity` namespace) | with a database copy, decrypt those keys and secrets — rotate them in ZITADEL | restored `customer-identity-db` backups cannot be used; customer accounts are recreated |
| **ZITADEL setup user key** | sign the setup CronJob's tokens as ZITADEL's `zitadel-setup` system API user (instance owner) | administer the customer identity provider — delete `customer-identity/zitadel-setup-key` so cert-manager issues a new key | nothing to recover: cert-manager issues a new key and ZITADEL trusts the new certificate |

The rest of this document walks each row in detail.

---

## SOPS Age keys

**What:** an age keypair per environment, used by SOPS to wrap the
per-file data key in every `*.enc.yaml` matching the corresponding
`creation_rules` entry in [`.sops.yaml`](../../.sops.yaml).

The local cluster uses its own recipient under `k8s/clusters/local/`. Production
and Hetzner provider manifests share a post-quantum hybrid recipient under
`k8s/clusters/prod/` and `k8s/providers/hetzner/`. Any additional encrypted path
requires an explicit creation rule.

### Custody recommendations

1. **Primary copy:** developer workstation at `~/.config/sops/age/keys.txt`
   (this is where SOPS looks by default and what the `ksail` CLI uses).
2. **Hot backup:** a password manager you actually use (1Password, Bitwarden,
   the macOS Keychain), so a wiped laptop does not become a recovery
   incident.
3. **Cold backup:** offline. Two non-trivial options, in order of
   preference:
   - **Hardware-backed Age key via [`age-plugin-yubikey`](https://github.com/str4d/age-plugin-yubikey)** — a YubiKey 5 series generates the X25519 key on-device and never exports it; `.sops.yaml` records the `age1yubikey1…` identity. Loss of the YubiKey = key loss, so always provision *two* (primary + cold backup) and add both as recipients. SOPS supports any number of recipients.
   - **Printed paper** — print the complete identity on an air-gapped printer and
     store it in a safe. The production identity starts with
     `AGE-SECRET-KEY-PQ-1`.
4. **GitHub Actions secret** (`SOPS_AGE_KEY` in the `prod` environment) —
   set by the maintainer and changed whenever the key rotates. Deploys and a
   rebuild read it. The cluster's own copy, `flux-system/sops-age`, is written
   from it too: by KSail when it creates the cluster or sets Flux up again, and
   by the **Sync Flux SOPS Key** workflow, which brings a rotation to the
   running cluster (Scenario 6 in [runbook.md](runbook.md)).

### Rotation hygiene

After every rotation, **run `sops updatekeys` on every encrypted file**.
Skipping a file leaves the retired recipient still wrapped in its data key,
and any holder of the retired private half can still decrypt that file. The
gitleaks workflow added in [PR #1616](https://github.com/devantler-tech/platform/pull/1616)
does not catch this — it's an Age-specific failure mode.
The production rotation covers the files Flux reads. For a rotation covering
all encrypted files, run the command below. It runs `sops updatekeys` once per
file because older versions such as SOPS v3.8.1 process only the first file
argument. [Production rotation](runbook.md#scenario-6--sops-age-key-rotation) ·
[SOPS v3.8.1 source](https://github.com/getsops/sops/blob/v3.8.1/cmd/sops/main.go#L509-L519)

```sh
git ls-files '*.enc.yaml' '*.enc.yml' | xargs -n1 sops updatekeys --yes
```

Run it as the final step of every rotation. If you forget, the periodic
audit script below catches it.

### Audit script (optional, run weekly)

```sh
# List every Age recipient currently embedded in any *.enc.yaml file.
# Anything that is NOT in .sops.yaml is a stale recipient and must be
# stripped with `sops updatekeys --yes <file>`.
for f in $(git ls-files '*.enc.yaml'); do
  grep -oE 'age1[a-z0-9]+' "$f"
done | sort -u
```

Compare to the `age:` values in `.sops.yaml`. Discrepancies = stale wraps.

---

## Talos cluster PKI

**What:** the Talos cluster CA (`machine.ca`) plus the per-node certificates
that derive from it. Used to authenticate the Talos API (`apid`),
`kube-apiserver`, etcd peers, and kubelets.

**Where it lives:** the `talosconfig` file written to `~/.talos/config` by
`ksail cluster create`. The PKI for nodes is embedded in each node's machine
config, generated by Talos at boot from a cluster secret bundle.

### Why this is a third root of trust

Even with a perfect SOPS setup, an attacker who steals the *talosconfig*
can:

- Read and modify any node's machine config (rotate kubelet certs, install
  arbitrary kernel extensions, exfiltrate etcd snapshots).
- Restart nodes into maintenance mode and reset machine secrets.

So the talosconfig is functionally equivalent to root on every node.

### Talos PKI custody

The talosconfig is **regenerable** as long as the cluster exists — `ksail`
re-derives it from the cluster's running PKI on demand. So the custody
posture is:

1. **Do not commit it to git.** It is `.gitignore`d via the default
   `~/.talos/config` location.
2. **Keep the root copy out of the ambient Talos configuration.** Store it in
   the locked iCloud Note on the trusted operator device and in the approved
   OpenBao break-glass path. Day-to-day `~/.talos/config` carries only
   `os:reader`; see [Talos API access](../talos-access.md).

   Replacing a workstation therefore recovers the root credential and then
   steps back down to the reader identity. Both halves are required, because
   `./scripts/run-ksail-prod.sh cluster update` and
   `talosctl config merge <talosconfig>` each write a **root** context to
   `~/.talos/config`:

   1. Recover the root material into a short-lived mode-`0600` file outside
      `~/.talos`, either from a custody store or by re-running
      `./scripts/run-ksail-prod.sh cluster update` (which
      regenerates it from the cluster's running PKI) and moving the result
      out of `~/.talos/config`.
   2. Restore that file to both custody stores if it changed.
   3. Generate a fresh `os:reader` configuration from it and install that as
      `~/.talos/config`, per
      [Talos API access](../talos-access.md#reader-configuration).
   4. Remove the short-lived root file, then confirm `talosctl config info`
      reports `Roles: os:reader`.

   Talos does not have SSH-equivalent — see DR Scenario 4
   in [runbook.md](runbook.md) for the rebuild-from-zero path when no
   talosconfig copy exists anywhere.
3. **CI:** stored as the `TALOS_CONFIG` secret in the GitHub `prod`
   environment. Refreshed by [runbook.md Scenario 9](runbook.md) after
   any cluster rebuild.

### What to do if it leaks

A leak of the talosconfig is a **cluster-rebuild event**, not a rotation
event:

1. Provision a new cluster from scratch (`ksail cluster create` against a
   fresh Hetzner project, or a separate naming scheme).
2. Restore application data from Velero/CNPG (Scenarios 4–5).
3. Cut DNS over to the new cluster, then destroy the old one (so the leaked
   credentials lose their target).

There is no "rotate the cluster CA in-place" workflow for Talos; the PKI is
bound to the cluster secret bundle generated at `ksail cluster create` time.

### What to do if it is *lost* (no copies remaining)

Practically the same — rebuild from zero. But this is *much* easier than
the leak case because there is no time pressure to outrun the attacker, and
the existing cluster keeps serving traffic until DNS cuts over.

### The service-account signing key and external federation

The cluster secret bundle also holds the key that signs every service-account
token. The Anthropic federation serves the agents' kagent lanes and the Anthropic
Crossplane provider's own sign-in; OpenAI's serves the kagent lanes. Each trusts the
cluster's issuer, `https://oidc.platform.devantler.tech`, with the issuer's public
keys **registered inline**. Both compare the issuer's name as text and
fetch nothing, and each rule or provider binds one issuer, so the registered name must be
exactly the one the API server signs with
(`talos/control-planes/accept-public-token-issuer.yaml`, first value). The model proxy exchanges a
service-account token for each model access token, so the registered keys must
match the cluster's.

**When the two names differ** every exchange is rejected (HTTP 401). The model proxy starts on
a placeholder token for each provider, so a rejection fails only that provider's model calls
and never holds up a production deploy. Restore the registered name, then restart the proxy
(step 4 below).

**Re-register the issuer's keys after anything that replaces the cluster secret
bundle:** a rebuild from zero, a restore into a new cluster, or a
service-account key rotation. Until then every exchange is rejected and the lanes
make no model calls, and the token broker refuses the platform's own workloads
(below). GitHub's callers and everything inside the cluster go on.

1. Read the issuer and its current keys with the maintainer's OIDC identity,
   which the `oidc-service-account-issuer-discovery` binding allows:

   ```sh
   kubectl get --raw /.well-known/openid-configuration
   kubectl get --raw /openid/v1/jwks
   ```

2. In the Anthropic Console, replace the inline keys of the federation issuer
   `platform-prod` with that JWKS. Two rules use it, and their subjects and
   audience (`https://api.anthropic.com`) stay as they are: the model proxy's
   (`system:serviceaccount:kagent-credentials:model-proxy`) and the Crossplane
   provider's `org:admin` sign-in rule
   (`system:serviceaccount:crossplane-system:provider-anthropic`). Only the
   Console can change this issuer, because an `org:admin` rule uses it. Then put
   the same key in `deploy/federation-issuer.yaml` of `devantler-tech/anthropic`,
   so that the observed issuer matches Git again.
3. In the OpenAI dashboard (Settings, Organization, Security, Workload Identity
   Provider), replace the `platform` provider's uploaded keys with the same JWKS.
   Its issuer and audience (`https://api.openai.com/v1`) and the mapping's subject
   (`system:serviceaccount:kagent-credentials:model-proxy`) stay as they are.
4. Restart the model proxy, so both its refreshers exchange at once. After a
   rejection a refresher waits for its next identity token, which can take most
   of an hour:

   ```sh
   kubectl -n kagent-credentials rollout restart deployment/model-proxy
   ```

5. Confirm both of the model proxy's token refreshers, `openai-token-refresher`
   and `anthropic-token-refresher`, log `exchanged a rotated identity token`.
   The Crossplane provider retries on its own: confirm the four
   `anthropic.m.crossplane.io` resources in namespace `anthropic` show `SYNCED`
   `True` again.

**The provider's sign-in IDs** live in OpenBao at `secret/infrastructure/anthropic/federation`,
properties `organization_id` and `federation_rule_id` (the provider's `org:admin` rule). They
identify but grant nothing, and the `anthropic` ExternalSecret copies them to the
`anthropic-federation` Secret. If that rule is ever re-created in the Console, or the record is
lost, write it again with a token that may write there:

```sh
bao kv put -mount=secret infrastructure/anthropic/federation \
  organization_id=<organization ID> federation_rule_id=<fdrl_… rule ID>
```

The model proxy's own IDs come from the provider: the `model-proxy-anthropic-federation` PushSecret in
namespace `anthropic` keeps them in OpenBao at `secret/apps/kagent/anthropic-federation-ids`. If a rebuild
restores a snapshot without that record (from before 23 December 2026), nothing waits for it: once the
provider is signed in, the push writes it within an hour. Reloader does not restart a pod for a Secret that is
new, so wait until `ExternalSecret/anthropic-federation` in namespace `kagent-credentials` is `SecretSynced`,
which can take another hour, and then restart the model proxy as in step 4.

**The token broker's gate pins the same public key**, as `local_jwks` of the
`platform` provider in `k8s/bases/infrastructure/github-credentials/runtime/broker/config-map-gate.yaml`,
together with `scripts/tests/github-broker-gate.reviewed.json`. It trusts that key
until the pin changes, whatever the cluster signs with, and octo-sts keeps every key
it has once seen until it restarts. So after a **leak**:

1. First replace the pinned key, in both files, with a public key made for this and
   whose private half is thrown away, and deploy that. The holder of the leaked key is
   refused from then on, and the reload of the broker's pods clears what octo-sts
   remembers:

   ```sh
   openssl genrsa 2048 2>/dev/null | openssl rsa -noout -modulus 2>/dev/null |
     cut -d= -f2 | xxd -r -p | openssl base64 -A | tr '+/' '-_' | tr -d '='
   ```

   The output is the new `n`. Change the `kid` too.
2. Then change the cluster's key.
3. Pin the new public key, through a reviewed change.

After a planned change of the key, steps 2 and 3 are enough. Until the pin is the new
key, the agents' and Crossplane's tokens are refused and GitHub's callers go on.

AWS IAM retrieves public signing keys from the issuer's discovery endpoint.
After recovery, confirm the endpoint publishes the recovered cluster's keys
and check that the IAM and SES workload identity readbacks reconcile. The SES
readbacks observe the existing company mail identity and its MAIL FROM settings
through the SES provider. Verify both providers across session renewal before
switching the AWS tenant's active provider configurations.

A leaked signing key lets its holder mint service-account tokens, including
ones the federation accepts, so it is the same cluster-rebuild event as a
leaked talosconfig. One of those tokens signs in through the provider's `org:admin`
rule, so its holder can act as an Anthropic organization admin. **First**, in the
Anthropic Console, remove the leaked key from the issuer `platform-prod`; every
new Anthropic exchange then fails, which stops the lanes' Claude calls and the
provider, until the new cluster's keys are registered. This does not end access
through tokens already issued: each stays valid until it expires, at most the
rule's token lifetime (3,600 seconds unless the rule sets another). Treat changes
in the organization during that window as possibly the holder's, and check its
workspaces, service accounts, keys and federation rules once it has passed. Then
rebuild, and re-register only the new cluster's keys.

---

## OpenBao unseal key &amp; root token

This is covered in detail in [openbao.md](openbao.md); summary here for
completeness:

- **Unseal key** is a Shamir 1-of-1 share stored in the `openbao-unseal`
  Kubernetes Secret. The **Lock OpenBao Unseal Key** workflow keeps a copy
  locked to the recovery key in the recovery bucket, and a rebuild restores
  the Secret from it. The Secret carries `velero.io/exclude-from-backup`, so
  new Velero backups leave the keys out; older backups age out after 14 days.
- **Root token** is stored in the same Secret; it should be revoked after
  every cluster bootstrap and re-minted only on demand via the unseal key.
- **Changing both**: the **Change OpenBao Keys** workflow replaces the unseal
  key and the root token, revokes the old token and starts a new keyring term,
  printing neither ([openbao.md](openbao.md#change-the-unseal-key-and-root-token)).
- Future direction (planned in Phase 1.4 of the hardening series): migrate
  to **transit auto-unseal** so the unseal key lives in a second, narrowly
  scoped Bao that is itself sealed by an HSM-style root. That eliminates
  the "one Secret = the whole vault" failure mode.

---

## cosign signing identity (keyless via Fulcio / Rekor)

**What:** the OCI artifact published to `ghcr.io/devantler-tech/platform/manifests`
by `cd.yaml` will (after Phase 2.1) be signed with cosign **keyless**
signing — Fulcio mints a short-lived certificate bound to the GitHub
Actions OIDC identity of this workflow, the signature is recorded in
Rekor, and the certificate's `Subject Alternative Name` is the workflow
URI (e.g. `https://github.com/devantler-tech/platform/.github/workflows/cd.yaml@refs/heads/main`).

**Implication:** there is no private key on disk. The root of trust is the
combination of:

1. **Fulcio's CA** — public, federated, audited.
2. **Sigstore's transparency log (Rekor)** — public, append-only.
3. **The `matchOIDCIdentity` regex** in the consumer-side `OCIRepository`
   `spec.verify` — this is the actual policy decision: "trust signatures
   that Fulcio issued to *this* workflow."

The `matchOIDCIdentity` regex is therefore the closest thing to a
"signing key" in this architecture. **Treat it as a security
configuration value with the same review discipline as
`.sops.yaml`.** A PR that loosens the regex (e.g. removes the `refs/tags`
constraint) should be reviewed as carefully as one that adds a new SOPS
recipient.

### Recovery scenarios

- **Workflow secret leaks:** there is no secret to leak — there is no
  signing key. The worst an attacker who steals a one-shot OIDC token
  could do is sign **one** artifact, and the signature would be recorded
  in Rekor with a timestamp. Detection is via the Rekor entry's
  timestamp + OIDC subject; **mitigation is on the consumer side** — pin
  Flux's `OCIRepository.spec.verify.matchOIDCIdentity` to a stricter
  pattern (e.g. include `refs/tags/v[0-9]+` to reject signatures from
  non-release runs) so the rogue artifact's signature no longer
  validates. Flux's verify schema does not natively support Rekor
  log-index exclusions; the policy lever you actually have is the
  `matchOIDCIdentity` regex and a `secretRef` containing trusted CA
  bundles.
- **GitHub identity gets compromised (the org / workflow itself):** the
  attacker can sign artifacts that will validate against the existing
  `matchOIDCIdentity`. Mitigation: tighten the regex (pin to a specific
  commit SHA range, e.g. `@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$`), and
  pin the consumer `OCIRepository.spec.ref.digest` to a known-good
  release so future tag pushes from the compromised identity are
  ignored until the regex catches up.

The reference architecture for keyless cosign verification is documented
upstream at <https://docs.sigstore.dev/cosign/verifying/verify/>.

---

## Actual Budget end-to-end-encryption password

**What:** a user-chosen password from which the Actual Budget **client** derives
the key that encrypts a budget file. It is a fundamentally different kind of
secret from the rest of this document: it is **not** a platform-managed key and
the sync-server never possesses it. When E2EE is enabled, the client derives the
key locally, re-encrypts the budget, and uploads only ciphertext plus non-secret
metadata (`keyId`, `keySalt`, an encrypted `testContent`) — so the server holds
no material that can decrypt the data. That is what makes it *end-to-end*, and
it is also why there is no declarative "enable encryption" switch: turning it on
is a one-time client action (see the
[actual-budget app README](../../k8s/bases/apps/actual-budget/README.md)).

**Where it lives:** OpenBao at `apps/actual-budget/encryption` (property
`password`), seeded create-only with a placeholder by
`push-secret-seed-actual-budget-encryption.yaml`. Unlike every other secret in
this platform, **nothing in-cluster reads it back** — no ExternalSecret
materialises it — because only a client can use it. OpenBao is purely the
durable record so the password is not lost.

### Budget password custody

Treat it like the SOPS Age keys: a primary copy in OpenBao, plus at least one
off-cluster copy in a password manager you actually use. It is short (a
human-typed passphrase), so a printed cold backup is trivial.

### If the Budget password leaks

Rotate it: in the Actual UI, disable then re-enable encryption with a new
password (this re-encrypts the file), and update the OpenBao entry. Anyone who
captured the old ciphertext *and* the old password could decrypt the data as it
was, so also consider the exposed transactions compromised.

### If all copies of the Budget password are lost

The budget file's server-side data is **permanently unrecoverable** — there is
no reset, no recovery, no operator override, because the platform never held the
key. The only fallback is an *unencrypted* copy of the budget that predates
encryption (a local device that still has it, or a pre-E2EE export). This is the
strongest reason to keep the OpenBao entry backed up.

---

## ZITADEL master key

ZITADEL (customer sign-in for the business-site portal) encrypts its signing keys and stored
secrets with a 32-character master key. The key is generated once in-cluster and written to
OpenBao `apps/customer-identity/zitadel` (property `masterkey`) by a create-only PushSecret
(`k8s/bases/infrastructure/openbao/seed/push-secret-push-customer-identity-zitadel-masterkey.yaml`).
OpenBao is its custody of record: an existing value is never replaced, and
`customer-identity/zitadel-masterkey` is read back from it.

- **Restore order:** restore OpenBao first ([openbao.md](openbao.md)), then `customer-identity-db`
  from its R2 backups. A fresh OpenBao would generate a new key that cannot read the restored database.
- **After a database restore:** the restored database can hold an older secret for the customer
  Dex's client than `customer-identity/customer-dex-zitadel-client`. Nothing has to be done by
  hand: the setup CronJob proves the stored secret against ZITADEL on every run and issues a new one
  within 15 minutes when ZITADEL refuses it.
- **Rotation:** not supported by ZITADEL for an existing database. Treat the key as permanent.

## ZITADEL setup user key

The setup CronJob (`k8s/bases/apps/customer-identity/cron-job-setup.yaml`) reaches
ZITADEL's APIs as the system API user `zitadel-setup`, whose only role is `IAM_OWNER` on the instance.
ZITADEL trusts the public key in cert-manager's certificate `customer-identity/zitadel-setup-key`.
It mounts only `tls.crt`; only the CronJob's signer container mounts `tls.key`, and no Role grants
reading the Secret.

- **Custody:** the cluster only. The key is not backed up and needs no backup: a rebuild issues a new
  one, and ZITADEL trusts whatever certificate it mounts.
- **Rotation:** automatic. cert-manager issues a new key 30 days before the 90-day certificate expires,
  and Reloader restarts ZITADEL to read it. To rotate at once, delete the Secret.

---

## Cross-references

- [`runbook.md`](runbook.md) — operational scenarios (rotation steps, full
  rebuild).
- [`openbao.md`](openbao.md) — OpenBao-specific DR (seal/unseal,
  backup/restore).
- [`../secret-rotation.md`](../secret-rotation.md) — design of the
  rotation pipeline (OpenBao Database engine, static roles, ESO refresh).
- [`../../SECURITY.md`](../../SECURITY.md) — public-facing vulnerability
  disclosure policy.
