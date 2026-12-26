# OpenBao Secrets Vault — Disaster Recovery

## Overview

OpenBao runs as a raft (Integrated Storage) cluster. Three artifacts make it
recoverable:

1. **Raft snapshots** — the `vault-snapshot` CronJob saves a
   `bao operator raft snapshot` daily (newest 14
   kept) and mirrors them under `openbao-snapshots/` in the recovery bucket
   (Cloudflare R2 in prod, MinIO locally). The `r2_recovery_bucket` setting
   names the bucket. Its credential has its own OpenBao key,
   `recovery/r2-credential`, which the `vault-snapshot-r2` ExternalSecret
   reads through the `recovery-credential` SecretStore in the `openbao`
   namespace. That store's role, `recovery-credential-reader`, reads only
   this key. Apart from the operator's `admin` sign-in, the only other role
   that reaches it is Velero's reader ([velero-cnpg.md](velero-cnpg.md)): Velero's
   `default` backup location is in the same bucket. While the key is absent,
   the `vault-config` Job copies the credential into it, inside OpenBao, from
   the path `r2_recovery_credential` names; a value already there is never
   replaced, so a rotation writes the key itself ([runbook](runbook.md),
   Scenario 7). The copy leaves its source in place: the same value stays at
   that path, readable there as before, until a later step removes it.
   In prod that is the `platform-recovery` bucket, with a
   credential of its own, copied from `infrastructure/backup/recovery-r2`;
   the GitHub `prod` environment holds a copy as `RECOVERY_R2_ACCESS_KEY_ID`
   and `RECOVERY_R2_SECRET_ACCESS_KEY`, so a rebuild can write it to the
   fresh vault before it fetches a snapshot. Without an override both
   settings name the shared backup bucket and its credential, which the Job
   copies the same way. The mirror exists
   because Velero's file-system backup only captures volumes mounted by
   *running* pods —
   nothing mounts this PVC outside the CronJob's brief run, so Velero alone
   would never carry the snapshots off-cluster.
2. **`openbao-unseal` Secret** — unseal key + root token. The **Lock OpenBao
   Unseal Key** workflow (`scripts/lock-openbao-unseal-key.sh`) keeps a locked
   copy of both beside the snapshots, under `openbao-unseal/` in the recovery
   bucket. Each copy is encrypted to the post-quantum recovery key that
   `openbao_recovery_recipient` names ([Replace the recovery
   key](#replace-the-recovery-key)). The GitHub `prod` environment holds the
   post-quantum identity and can hold two during rotation. The operator keeps an
   independent identity in the operator vault ([runbook.md](runbook.md)) for
   recovery without Actions. Copies are never replaced, and
   a new one is stored whenever the keys change, under a name that sorts after
   the newest copy (a second lock in the same second waits for the next
   second). It runs every night at 00:50
   UTC, before the 03:30 snapshot, and the rebuild workflow runs the same lock
   when it finishes. After anything else that changes the keys (a manual
   re-initialisation or rekey), run it by hand before the next snapshot: a
   copy is named by when it was locked, so a snapshot taken before the new
   keys are locked pairs with the older copy and will not unseal. It refuses a
   Secret marked `platform.devantler.tech/openbao-unseal-key: unconfirmed`
   (see [Change the unseal key and root token](#change-the-unseal-key-and-root-token)).
   A snapshot is only usable together with the keys that were current when it
   was taken: the newest copy stored at or before the snapshot's time.
   `scripts/open-openbao-unseal-copy.sh` opens that copy. The locked copies
   are the only backup of the keys: the `vault-config` Job and the rebuild
   label the Secret `velero.io/exclude-from-backup=true`, so new Velero
   backups leave it out. Backups taken before the label was added still hold
   the Secret until their 14-day retention ends.
3. **The `vault-config` Job** — auto-initializes OpenBao on fresh clusters,
   auto-unseals on restarts, and **auto-restores**: when no pod reports an
   initialized barrier but `openbao-unseal` still holds keys AND a snapshot
   is fetched from the off-cluster mirror into its scratch volume, it
   temp-initializes, runs
   `bao operator raft snapshot restore -force` with the newest snapshot, and
   unseals with the stored key — no operator action. Only when no snapshot is
   available does it abort and demand explicit data-loss acknowledgement
   (the #1982 guard, unchanged).

The snapshot fetcher uses a pinned MinIO client and pinned static shell tools
installed before it starts. It selects the newest `.snap` object by name and
downloads only that object. Missing projected credentials or an empty or
unreachable mirror listing leave the scratch volume empty. When recovery needs
a snapshot and none is available, the restore guard refuses re-initialization.

## What stays in the `vault-config` Job

The `infrastructure` stage mints the shared Crossplane credentials.
`infrastructure-tenants` configures access for its tenant registrations through
its own ProviderConfig. `infrastructure-services` applies the platform
ProviderConfig and Stalwart's access policies after the provider API is ready.
The `apps` stage supplies the remaining configuration from
`k8s/providers/hetzner/apps/openbao/`. The bootstrap Job configures what the
cluster needs before Crossplane can take over (monorepo#5328):

| What the Job writes | Why it cannot wait for Crossplane |
| --- | --- |
| Initialisation, unseal and snapshot restore | Nothing in OpenBao can be read or written before them. |
| The `secret` KV v2 mount, and the Kubernetes sign-in method with its config | Every store reads through them, and Crossplane signs in through one. |
| Policies `openbao-crossplane` and `crossplane-token-minter`, Kubernetes role `crossplane-token-minter`, token role `crossplane` | Crossplane's own sign-in: it cannot create the credentials it signs in with. |
| Role `external-secrets` and policy `vault-seed-write` | The `openbao` ClusterSecretStore and the seed PushSecrets in `infrastructure` use them. |
| Policies `infra-backup-readonly`, `infra-dns-readonly` and `infra-oidc-readonly` | Readers in `infrastructure-controllers` and `infrastructure` (backups, certificates and DNS, Dex) need them. |
| Policies `vault-snapshot-readonly` and `recovery-credential-readonly`, roles `vault-snapshot` and `recovery-credential-reader` | `infrastructure` waits for the first snapshot Job, which needs both. |
| Policy `velero-recovery-readonly` and role `velero-recovery-reader` | Velero's `recovery` SecretStore, which its `default` backup location reads, is in `infrastructure`. |
| Policy `infra-arc-app-readonly` and role `arc-secret-reader` | The Actions runners' SecretStore is in `infrastructure`. |
| Policy and role `fleetdm-mysql-client-seed` | Fleet starts in `infrastructure`. Its seed authenticates there with a projected token and can create the application credential record once. |

The Job also writes seed data, which is data rather than configuration: the
placeholders it writes only where a key is missing, the recovery credential
copy above, and the deletion of retired roles and policies. A managed resource
would overwrite the real values with the placeholders.

The replacement preflight uses the `openbao-replacement-observer` policy and
role from `infrastructure-operations`. The stage applies them after
`infrastructure-services` supplies the OpenBao ProviderConfig. A fresh rebuild
can run the preflight once those resources reconcile, even if `apps` is still
pending. If the access is unavailable, the preflight stops with
`OPENBAO_REPLACEMENT_EVIDENCE=UNVERIFIED`. A snapshot restore keeps the role.

Four policies that nothing read were removed rather than moved
(monorepo#5328): `infra-monitoring-readonly`, `infra-tls-readonly`,
`infra-hcloud-readonly` and `infra-ghcr-readonly`. The Job deletes them, and
`vault-seed-write` excludes monitoring, TLS and Hetzner token paths. Hetzner
provisioning and recovery use the encrypted bootstrap and protected workflow
credentials.

## Snapshot storage and verification

Production's initial and scheduled snapshot jobs use the retained Longhorn V2
claim `vault-snapshots-recovery-v2`. Local deployments use `vault-snapshots`.
Active claims must bind before the snapshot jobs can run.

The snapshot container completes before the mirror starts. The mirror copies
without remote removal, then downloads each nonempty snapshot and compares its
SHA-256 with the local bytes. A failed or partial GET fails the run, including a
GET that delivers a complete body and then returns an error. Production requires
the projected backup credentials; an empty source also fails. Fresh local
bootstrap can report `VAULT_SNAPSHOT_REMOTE=UNSEEDED` until credentials arrive.

The fixed `VAULT_SNAPSHOT_REMOTE=VERIFIED count=N` verdict requires matching
downloaded bytes for every snapshot and successful age-based retention. Retention
starts after upload and readback; the mirror never uses `--remove`. Credentials,
client configuration and copied static tools use bounded memory-backed volumes.
The existing concurrency exclusion, execution deadlines and snapshot resources
remain in place.

Only the snapshot init container receives the explicitly projected Kubernetes
token used for its existing OpenBao login. Automatic token mounting is disabled;
the static-tool installer and remote mirror receive no Kubernetes identity.

Complete recovery acceptance with an isolated restore of the new off-cluster
snapshot and verification of its credential records using the matching recovery
keys. Verify that isolated restore before retiring any retained snapshot source.

## Recovery Scenarios

### Scenario 1: Single pod restart

**Symptom**: OpenBao pod was evicted or restarted; vault shows `sealed: true`.

**Resolution**: The `postStart` hook auto-unseals using the `openbao-unseal`
Secret (created by the `vault-config` Job on first init, with a locked copy in
the recovery bucket).
No manual action needed. Verify:

```bash
kubectl exec -n openbao openbao-0 -- bao status
```

### Scenario 2: Raft data corruption or loss (Secret + snapshots intact)

**Symptom**: OpenBao fails to start with storage errors, or all pods report
`initialized: false` while `openbao-unseal` still exists (the 2026-06-10
incident shape).

**Resolution** — automated. Reset the data volumes and let the `vault-config`
Job restore the newest snapshot:

1. Scale down the StatefulSet:
   ```bash
   kubectl scale statefulset -n openbao openbao --replicas=0
   ```
2. Keep the snapshot archive and the `openbao-unseal` Secret. Delete only the
   corrupted data PVCs.
   ```bash
   kubectl delete pvc -n openbao data-openbao-0 data-openbao-1 data-openbao-2
   ```
3. Scale the StatefulSet back up to its three servers, which start with empty
   volumes:
   ```bash
   kubectl scale statefulset -n openbao openbao --replicas=3
   ```
   Flux does not restore the count: its drift detection ignores StatefulSet
   replica counts, so a reconcile leaves the vault at zero servers.
4. Trigger Flux reconciliation (`ksail workload reconcile`) — the
   `vault-config` Job detects uninitialized-pods + surviving-keys +
   available-snapshot and restores automatically (worst-case RPO: 24 h, the
   snapshot cadence).
5. ExternalSecrets resume syncing; PushSecrets that replace their record top up
   anything newer than the snapshot on their next refresh.
6. If `dex_client_secret` was rotated after the snapshot was taken, the
   restored `oidc` sign-in method holds the old secret, and the provider
   cannot see that (#7359). Check that sign-in to OpenBao through Dex works.
   If it does not, write the method's config once with an admin token. Use
   the values in `providers/hetzner/apps/openbao/auth-backend-oidc.yaml`,
   with the cluster's domain in place of `${domain}` in the discovery URL.
   Read the client secret from a file (`oidc_client_secret=@<file>`) that
   holds the `dex-client-secret` key of the `vault-config-oidc` Secret and no
   trailing newline, which is what `base64 -d` of the key's data writes. The
   provider then reads a method that matches Git and leaves it.
7. If the SES relay credential was rolled over after the snapshot was taken, or
   there was no snapshot, OpenBao holds an earlier pair, and no PushSecret
   replaces it. The mail server loads the pair only when it starts, so mail that
   still flows says nothing about the pair in OpenBao. Check that pair, and free
   the other key slot, with [Check the relay key](#check-the-relay-key).

Only if **no snapshot exists** (PVC also lost and the R2 mirror is empty) does
the Job abort with the data-loss guard; acknowledge the loss explicitly with
`kubectl delete secret openbao-unseal -n openbao` and the next run
re-initializes from scratch (Scenario 4 then re-seeds the KV).

### Scenario 3: Full cluster rebuild (backups available)

**Symptom**: Entire cluster is lost (DR scenario); the R2 snapshot mirror and
the locked key copies in the recovery bucket are available.

**Sequencing caveat**: on a rebuilt cluster Flux stands OpenBao up *before*
any restore can run, so the `vault-config` Job auto-initializes a **fresh**
vault first (no `openbao-unseal` exists yet → the guard does not trigger).
Recovering the old data means deliberately resetting that fresh vault into
the Scenario 2 shape:

1. `ksail cluster create` + `workload push`/`reconcile` — the platform
   converges with a fresh, empty vault (PushSecrets re-seed SOPS-sourced
   values, so the cluster is functional but generated secrets are new).
2. Verify that the newest recovery snapshot is readable from the
   `openbao-snapshots/` mirror in the recovery bucket. The `vault-config` Job
   reads it from there. The fresh vault does not hold the recovery bucket's
   credential, so write it to `recovery/r2-credential` first
   (the rebuild workflow does this from the `prod` environment's secrets).
   Then replace the fresh `openbao-unseal` Secret with the keys that pair with
   that snapshot: run
   `scripts/open-openbao-unseal-copy.sh <private dir> <snapshot time>` with
   `RECOVERY_R2_ACCESS_KEY_ID`, `RECOVERY_R2_SECRET_ACCESS_KEY` and
   `OPENBAO_RECOVERY_AGE_KEY` set, where the snapshot time is the
   `YYYYMMDD-HHMMSS` in the snapshot's name. It writes `unseal-key` and
   `root-token` into the directory; create the Secret from those two files
   with `kubectl create secret generic openbao-unseal --from-file=…`. The
   rebuild workflow does all of this and checks the stored values against the
   opened files.
3. Scale OpenBao to 0, delete the fresh `data-openbao-*` PVCs, scale it back
   to 3 and reconcile, as in Scenario 2 — the `vault-config` Job now hits the
   automated restore path and brings back the pre-incident vault.
4. ExternalSecrets resume syncing from the restored data; consumers pick up
   the old (matching) credentials. The restored `recovery/r2-credential` is
   the copy from the snapshot's time, and Velero's backup location reads it,
   so write the current credential to it again, as in step 2, before Velero
   restores anything (the rebuild workflow does this too). The bootstrap
   PushSecrets push their SOPS values again when annotated with `force-sync`;
   an ExternalSecret that syncs one of those keys before its push keeps the
   restored copy until its next hourly refresh.
5. The rebuild created a new SES access key, because Git does not name the
   earlier one. The restored record still holds the earlier pair, so mail keeps
   working, but both of the AWS user's key slots are now in use, and another
   rebuild cannot create a key. Move to the new pair and delete the earlier key
   with [Check the relay key](#check-the-relay-key). If the AccessKey never became
   Ready because two keys already existed, see the note under Scenario 4. Keep
   the key that was used last, which the snapshot most likely holds.

**Key point**: a snapshot and the `openbao-unseal` Secret must come from the
same generation — keys from one era cannot unseal a snapshot from another.
The opener therefore takes the newest copy stored at or before the snapshot's
own time, never simply the newest copy.

### Check the relay key

AWS allows the relay user two access keys, and a rollover needs a free slot. The
mail server reads the pair only when it starts. A restart with a pair whose key is
inactive stops outbound mail, so check the key in AWS first.

1. List the user's access keys in AWS, with their status and when each was last
   used. Compare their IDs with the `username` in these three places. The third
   refreshes every hour, so read it first:
   - OpenBao, at `infrastructure/email/ses-smtp`
   - the `aws/email-smtp-credentials` Secret, which holds the key that Crossplane
     manages
   - the `private-mail/private-mail-relay` Secret, which may still hold the pair
     the server runs with
2. Choose a pair whose key is active. After Scenario 3, choose the one that
   Crossplane manages. Otherwise prefer the one the server runs with. If none of
   these pairs is active, delete the inactive key that Crossplane manages, which
   also frees its slot. Crossplane then publishes a new pair in its Secret. Leave
   any other active key alone until step 6: the server may still run with it.
3. If OpenBao does not hold that pair, write it as one version-checked record.
   From the `aws/email-smtp-credentials` Secret, `username` becomes `username`, and
   `attribute.ses_smtp_password_v4` becomes `password`. Do not use that Secret's own
   `password`: it is the AWS secret key, and the mail server refuses to start with
   it.
4. Refresh the `private-mail/private-mail-relay` ExternalSecret, and check that
   its Secret has the key ID you chose.
5. Restart the mail server through the protected GitOps deployment, then verify
   that a relayed message is delivered. If it is not, delete nothing. Write another
   pair whose key is active, and repeat steps 4 and 5.
6. Delete the other key in AWS, by its ID. If an AccessKey in Git manages that key,
   Crossplane creates another, so keep the managed key instead. If it is
   inactive, delete it and wait for the pair that Crossplane then publishes. Move to
   the managed pair with steps 3 to 5, then delete the key you moved from.

### Scenario 4: Full cluster rebuild (no Velero backup)

**Symptom**: Cluster and backups are lost. Starting from scratch.

**Resolution**: SOPS-encrypted Secrets in Git remain the source of truth for
bootstrap. On a fresh cluster:

1. `ksail cluster create` -- provisions infrastructure
2. Flux deploys `bootstrap` -> SOPS-encrypted Secrets are available
3. Flux deploys `infrastructure-controllers` -> OpenBao + ESO start.
   Controllers with placeholder Secrets (Dex, OAuth2-proxy) start with
   dummy values.
4. Flux deploys `infrastructure` -> `vault-config` Job auto-initializes:
   - Detects vault is uninitialized -> runs `bao operator init`
   - Stores unseal key + root token in `openbao-unseal` K8s Secret
   - Unseals and configures policies/roles
5. ESO Password generators create random secrets (DB passwords, OIDC
   client secrets). PushSecrets seed the vault from both generators and
   SOPS variables.
6. ExternalSecrets sync secrets to consumer namespaces, overwriting
   placeholder Secrets.
7. Reloader restarts Dex, OAuth2-proxy with real secrets.
8. Flux deploys `apps` -> upbound-provider-vault creates the rest of
   OpenBao's configuration from `k8s/providers/hetzner/apps/openbao/`: the
   policies and sign-in roles of the apps, the unifi and aws tenants, the
   GitHub token broker, the mail key readers and the replacement preflight,
   the mail aliases reader, the Database secrets engine, and the
   maintainer's sign-in through Dex with its `vault-admin` policy.

No manual steps required, except in two cases.

> **If the `aws/email-smtp` AccessKey never becomes Ready** because its AWS user
> already has two keys, delete the one that no OpenBao record or snapshot you still
> need holds. The new key then seeds an empty relay record. If you cannot tell
> which key to keep, see [Check the relay key](#check-the-relay-key).
>
> **If the `oidc` AuthBackend never becomes Ready** and its error says the
> path is already in use: the provider enabled the sign-in method but could
> not write its config, usually because Dex's discovery URL was not reachable
> yet. The provider reads a method without config as missing, so it keeps
> trying to enable it again, and the `apps` layer's health check fails. Once
> `https://dex.<domain>` answers, disable the empty method once with an admin
> token (`bao auth disable oidc`). The provider then creates it again with its
> config, and the `admin` role after it. #7359 tracks a fix that needs no
> manual step.
>
> **Note**: The Docker provider's platform CA key pair is not stored in
> OpenBao. cert-manager auto-generates it via a self-signed CA Certificate
> resource, so PushSecrets are not involved for that secret.

### Scenario 5: Lost unseal key (Secret deleted, no locked copy)

**Symptom**: The `openbao-unseal` Secret was deleted and no locked copy of it
can be opened. The vault is sealed and cannot be unsealed.

**Resolution**: The vault data is unrecoverable without the unseal key.
Re-initialize from scratch by removing every server's Raft data, the same
reset Scenario 2 uses:

1. Scale down the StatefulSet:
   ```bash
   kubectl scale statefulset -n openbao openbao --replicas=0
   ```
2. Keep the snapshot archive and delete the data PVC of **every** server.
   ```bash
   kubectl delete pvc -n openbao data-openbao-0 data-openbao-1 data-openbao-2
   ```
   All three are needed. A server that keeps its data still reports
   `initialized: true`, and the `vault-config` Job then stops with
   `vault is initialized but no unseal key is available` instead of
   initializing a fresh vault.
3. Scale the StatefulSet back up to its three servers, which start with empty
   volumes:
   ```bash
   kubectl scale statefulset -n openbao openbao --replicas=3
   ```
   Flux does not restore the count: its drift detection ignores StatefulSet
   replica counts, so a reconcile leaves the vault at zero servers.
4. Trigger Flux reconciliation (`ksail workload reconcile`). The `vault-config`
   Job finds no initialized server and no `openbao-unseal` Secret, so it runs
   `bao operator init` on `openbao-0`, stores the new unseal key and root
   token in a new `openbao-unseal` Secret, and unseals every server.
5. ESO Password generators create new random secrets. PushSecrets re-seed
   all secrets (both generated and SOPS-sourced). The Docker provider's
   platform CA key pair is auto-generated by cert-manager and does not
   depend on OpenBao.

Deleting the claims is what removes the old data. Scaling to zero only
stops the servers, and the StatefulSet keeps their claims by default; it
comes first so the claims can be deleted and then recreated empty. A
`kubectl rollout restart` cannot stand in for these steps: the production
StatefulSet uses the `OnDelete` update strategy, so a restart changes the
pod template but recreates no pod.

## Change the unseal key and root token

Dispatch **Change OpenBao Keys** from current `main` with the confirmation
`change-openbao-keys` to replace both, for example when a copy may exist
outside the Secret and the recovery bucket. It starts only outside 01:00–05:45
UTC and checks the time again before its first change, so it ends before the
nightly backups and snapshot begin at 01:30. It shares its lock with **Lock
OpenBao Unseal Key** and with every deploy, and refuses to start unless every
server is ready, unsealed and on one revision, exactly one is active, no Job in
`openbao` is running and no key rotation is open.

It prints one line and never a key, token or nonce. Every call to OpenBao
carries the current root token, and keys, tokens and nonces reach the server
pod on standard input, never as arguments. Every write to `openbao-unseal`
replaces the version it read and changes the Secret, so once a write has
succeeded, an earlier one still in flight can no longer land:

1. It locks the current pair into the recovery bucket. When an earlier run left
   its old root token in the Secret to revoke, it revokes that token, requires
   OpenBao to refuse it and removes it from the Secret.
2. It starts a rotation of the root key with verification (one new share,
   threshold one) and submits the current unseal key. OpenBao returns the new
   key without using it yet.
3. It stores the new unseal key in `openbao-unseal`, reads it back and locks the
   new pair as pending, under `openbao-unseal/pending-<time>.age`. A rebuild
   never pairs a pending copy with a snapshot. Only then does it verify the new
   key, which makes OpenBao use it, and it locks the new pair at once as the
   current one. A failure or a stop before the verification cancels the
   rotation and puts the old pair back in the Secret.
4. If the verification gives no clear answer, it cancels whatever is open and
   asks OpenBao which key is current, by starting a rotation with each key and
   cancelling it. It goes on when the new key is in use and undoes the rotation
   when the old one still is.
5. It rotates the keyring so new writes use a new term.
6. It creates a new orphan root token with an id it chose and checks that it
   has the root policy and no expiry. It stores the token with the old one
   beside it, as `previous-root-token`, the token to revoke, and reads the
   Secret back.
7. It locks the new pair, revokes the old token without the tokens it created,
   requires OpenBao to refuse it and removes it from the Secret.
8. It waits until every server is unsealed and its mounted Secret holds the new
   key, so a restarted server unseals itself.

`OPENBAO_KEYS=CHANGED term=<n>` is the only success. On failure the line names
the stage and what had changed by then:

- `none`

  This run recorded no change to the current unseal key or root token. That alone does not show that OpenBao,
  the Secret and the newest locked copy agree. At stage `previous-token` the Secret still keeps an earlier run's
  old token: rerun the workflow, and if it stops there again, revoke that token as for `…stray-token`.

- `rotation-open`

  A rotation could not be cancelled. OpenBao still uses the old key. Cancel it before a rerun.

- `secret-unconfirmed`

  The run could not confirm that the Secret holds the old pair again. OpenBao still uses the old key, which the
  newest locked copy holds; the Secret may hold the new key, which OpenBao does not use. The Secret is marked
  `platform.devantler.tech/openbao-unseal-key: unconfirmed`, so no lock stores what it holds. Put the pair from
  the newest locked copy back in the Secret, remove the mark and run **Lock OpenBao Unseal Key**. With
  `,unmarked` the mark could not be written either: add it before anything else, as for
  `unseal-key-unconfirmed`.

- `unseal-key`

  The new key is in use and stored, and the old token still works. The newest locked copy may still hold the old
  key: run **Lock OpenBao Unseal Key** at once, then rerun the workflow.

- `unseal-key,keyring-unconfirmed`, `unseal-key,keyring`

  The new key is in use, stored and locked, and the old token still works. The keyring may have started a new
  term, or has. Rerun the workflow.

- `unseal-key-unconfirmed`

  OpenBao answered for neither key. The Secret and the newest pending copy hold the new key, and the newest
  locked copy holds the old one: one of them unseals OpenBao. The Secret is marked
  `platform.devantler.tech/openbao-unseal-key: unconfirmed`, which **Lock OpenBao Unseal Key** and this workflow
  refuse, so no snapshot is paired with a key nobody confirmed. Once you know which key OpenBao uses, put that
  pair in the Secret, remove the mark and run **Lock OpenBao Unseal Key**. With `,unmarked` the mark could not
  be written: add it before anything else (`kubectl -n openbao annotate secret openbao-unseal
  platform.devantler.tech/openbao-unseal-key=unconfirmed`).

- `…root-token`

  Both are new and stored. Before stage `pods` the Secret still keeps the old token to revoke: rerun the
  workflow, which revokes it first. At stage `pods` the old token is revoked, and a server was sealed or did not
  see the new key in time.

- `…root-token-unconfirmed`

  The run could not settle whether the Secret holds the new token, so it kept that token. Compare the Secret
  with the newest locked copies before anything else, and revoke a root token the Secret does not hold by its
  accessor (`bao list auth/token/accessors`).

- `…stray-token`

  A root token this run created could not be revoked. Revoke it by its accessor (`bao list
  auth/token/accessors`).

Earlier locked copies stay in the bucket: a snapshot taken before the change
still needs the key that was current then. Pending copies stay as well; only
the `unseal-key-unconfirmed` case above needs one. Values already stored in
OpenBao are unchanged.

## Replace the recovery key

The lock and open scripts require a 1959-character post-quantum `age1pq1…`
recipient in `openbao_recovery_recipient`.
`devantler-tech/cloudflare` declares its recovery recipient in its own
repository. When that recipient is this key, its recovery files have to move to
the new key too, before step 5 retires the previous identity.

1. Generate the key on your own machine with age 1.3 or later and keep the
   whole file in your password manager.

   ```bash
   umask 077
   age-keygen -pq -o ~/openbao-recovery.agekey
   ```

2. Set `OPENBAO_RECOVERY_AGE_KEY_PQ` in the protected `prod` environment to
   both post-quantum identities, with the current one first. The lock and
   recovery jobs still need the current identity until the recipient in step 3
   deploys. After it deploys, the current identity can still open older copies.
   Keep both identities in this secret until step 5.

   ```bash
   (
     current=$(awk '/^AGE-SECRET-KEY-PQ-1/ { print }' ~/openbao-recovery-current.agekey) || exit 1
     replacement=$(awk '/^AGE-SECRET-KEY-PQ-1/ { print }' ~/openbao-recovery.agekey) || exit 1
     [[ $current =~ ^AGE-SECRET-KEY-PQ-1[0-9A-Z]+$ && $replacement =~ ^AGE-SECRET-KEY-PQ-1[0-9A-Z]+$ &&
        $current != "$replacement" ]] || exit 1
     printf '%s\n' "$current" "$replacement" |
       gh secret set OPENBAO_RECOVERY_AGE_KEY_PQ --env prod --repo devantler-tech/platform
   )
   ```

3. In one PR, set `openbao_recovery_recipient` in
   `k8s/clusters/prod/bootstrap/config-map.yaml` to the new public key
   (`age-keygen -y ~/openbao-recovery.agekey`). The protected workflows read
   the identity from `OPENBAO_RECOVERY_AGE_KEY_PQ`.

4. Dispatch **Lock OpenBao Unseal Key** outside 01:30–05:45 UTC. Only the key
   the recipient names judges the newest copy. That copy is locked to the
   previous key, so the run stores a new copy locked to the new key and reports
   `state=stored`.
5. A snapshot pairs with the newest locked copy created at or before it.
   Run the protected verification after a completed snapshot pairs with the
   new locked copy. Prove an independent restore with the replacement identity
   alone. If `devantler-tech/cloudflare`'s `.github/dns-recovery-recipient.txt`
   names the previous key, first move its recovery files to the new key, as its
   runbook's *Repository recovery custody* section describes. When you are ready
   to give up access to snapshots that still depend on the previous identity,
   set the secret to the replacement identity alone.

   ```bash
   gh secret set OPENBAO_RECOVERY_AGE_KEY_PQ --env prod --repo devantler-tech/platform < ~/openbao-recovery.agekey
   ```

## Prove recovery before moving Email credentials

After the snapshot repair has deployed and its replacement-storage job has
completed, dispatch **Verify OpenBao Backup Recovery** from current `main`.
The confirmation input must be exactly `verify-openbao-backup-recovery`.
It uses the protected production environment and the shared deployment lock.

The workflow first opens the root token and unseal key from the newest locked
copy in the recovery bucket, with the same `prod` secrets the rebuild uses. It
then downloads a fresh, complete snapshot from the existing independent
backup store and binds that download to the listed object. It reads the three Email
credential records (`infrastructure/email/…`), then ends its production connection before
restoring in a disposable, non-root, network-disabled server. It verifies all
record fields and a fresh unseal with the retained recovery key. Production
storage, credentials and backup objects are never changed by this verification.
Private inputs and diagnostic logs stay in temporary RAM storage; the workflow
publishes only a fixed verdict and removes its owned runtime resources.

Only `OPENBAO_BACKUP_RESTORE=PASS records=3 version=2.7.3` establishes this
three-record proof. A missing, stale, truncated, changed or mismatched backup
refuses success. This proof must be expanded before retiring additional records;
it does not by itself authorize credential migration or legacy-copy removal.

## References

- [OpenBao Seal/Unseal](https://openbao.org/docs/concepts/seal/)
- [Velero Backup and Restore](https://velero.io/docs/)
