# Independent recovery generation tooling

This opt-in operator path prepares and authenticates a complete recovery
generation. The existing [DR runbook](runbook.md) owns the restore commands,
incident approval and public cutover.

## Agent entry points

Use a Linux recovery host with Bash, GNU coreutils, jq and OpenSSL. The cloud
steps also need AWS CLI v2 and age. Keep trust and candidate files in separate
owner-only directories. The independent approver distributes the settings,
signer public key and accepted manifest digest outside the backup store.

An agent can run `assemble` with a read-only staged source directory, an exact
source snapshot name, a trusted UTC incident cutoff, an approved package ID and
the compatible server versions. It selects the confirmed lock at the snapshot
time, calculates every digest, binds the native mail backup and publishes a
local unsigned candidate atomically. Identical source bytes and arguments
produce identical canonical manifest bytes. It refuses to overwrite an
existing candidate. Provider data collection remains under approved read
credentials and the existing owner procedures.

```sh
bash scripts/recovery-capsule.sh assemble "$TRUST" "$SOURCE" "$CANDIDATE" \
  "$CUTOFF_UTC" "$SNAPSHOT_OBJECT" "$PACKAGE_ID" "$OPENBAO_VERSION" "$STALWART_VERSION"
```

The exact output `RECOVERY_GENERATION=ASSEMBLED_UNSIGNED` permits handing a
candidate to the independent signer. The signer issues the detached RSA-PSS
SHA-256 signature with MGF1 SHA-256 and a 32-byte salt. The independent
checkpoint approver pins the manifest and signer PEM digests in canonical
`checkpoint.json` with fields `manifest_sha256` and `signer_sha256`.
After those steps, `verify` reports `RECOVERY_GENERATION=VERIFIED_OFFLINE`
only after binding the signed manifest, artifact bytes, lock selection and
native mail receipts to the accepted generation.

```sh
bash scripts/recovery-capsule.sh verify "$TRUST" "$CANDIDATE" "$CUTOFF_UTC"
```

Agents can invoke these commands on an approved external runner without
GitHub Actions. Recovery authorization applies before `open` uses AWS KMS.
The existing incident owner authorizes cluster restore and mail activation.

## Candidate inputs

| Source input | Required content |
| --- | --- |
| `capsule.kms` | KMS-encrypted package of the two existing Age identities |
| `openbao-snapshots/` and `openbao-unseal/` | The selected original snapshot and the lock identified in the complete listing, kept under their original relative names |
| `openbao-lock-list.json` | Complete S3 listing with `Contents[].Key` and no outstanding continuation token |
| `mail-backup.json`, `mail-volume.json` | Native completed Velero Backup and matching PodVolumeBackup for the serving mail claim |
| `kopia-repository.tar` | Stable, complete copy of the encrypted Kopia repository containing the selected snapshot |
| `platform-artifacts.json` | Reviewed artifact inventory with `schema`, `git_commit`, `root_manifest_digest`, `source_bundle_sha256`, and `artifacts` entries of `{kind,name,sha256}`. Include the root OCI as an `oci` entry. Supported kinds are `oci`, `image`, `chart`, `tool`, and `trust`. |

Use the [settings example](examples/independent-recovery/settings.example.json)
and canonicalize real settings using `jq -cjS .`. The
[generation example](examples/independent-recovery/generation.example.json)
documents the generated schema. The source copy must already be stable and
complete. Kopia repository consistency and a source-to-mirror artifact
readback are producer acceptance checks.

## Open an approved generation

With approved direct AWS access and cost authority, set `RECOVERY_AWS_PROFILE`
and `RECOVERY_AWS_CALLS_APPROVED=yes`. The `wrap` command uses only the
authorized encrypt profile and requires input identities on owner-only tmpfs.
The `open` command repeats admission before using the decrypt profile. It
checks both recipients before opening the existing snapshot lock.

```sh
bash scripts/recovery-capsule.sh open "$TRUST" "$CANDIDATE" "$CUTOFF_UTC" \
  "$VOLATILE_PARENT" recovery-handoff
```

An authorized caller can pass the private tmpfs handoff to the existing restore
procedure after `RECOVERY_CAPSULE=OPENED_VOLATILE`. Use the admitted Raft
snapshot and the same opened lock. Use the repository password recovered from
OpenBao to open the archived Kopia repository read-only and restore the
catalog-bound snapshot. Keep these steps inside the current restore and
network-isolation procedures.

## External service outages

- **GitHub Actions** · Use the direct operator route and the last evidenced
  deployment artifact.
- **GitHub or GHCR** · Rebuild requires the independently held source bundle
  and complete verified artifact mirror. New GitHub publication and
  GitHub-backed mail sign-in wait for that service.
- **AWS KMS** · Use the existing approved independent Age custody. A secondary
  decryption route needs its own review and recovery evidence.
- **Cloudflare R2** · Use a complete encrypted copy held outside Cloudflare
  under separate administration. Public DNS and mail cutover require their
  own incident authority.

## Evidence required before rollout

The offline fixture checks reproducible assembly, independent signature and
checkpoint verification, and refusal of altered or incomplete inputs. It uses
synthetic backup bytes. Keep the existing paths available while the owners
review and approve these remaining checks.

- From the independent runner, show that the operator can obtain temporary
  provider access and retrieve the pinned tooling without relying on Platform,
  OpenBao, GitHub Actions, or company mail. Prove the writer,
  emergency operator, signer and key administrator have distinct authority.
- Verify the approved archive rejects overwrite and premature removal. Read
  back every artifact from the archive and independently verify the second
  complete copy outside Cloudflare.
- In an isolated restore, open the exact approved capsule and its bound
  OpenBao lock. Restore the Raft snapshot, open Kopia read-only, and verify
  the catalog-bound mail backup before any cutover.
- Obtain separate approval for provisioning, custody changes, and production
  activation. During an incident an agent can start admission and, with
  authorized provider access, produce a volatile handoff. The incident owner
  authorizes restoring the cluster and enabling mail traffic.

[AWS backup protection](https://docs.aws.amazon.com/wellarchitected/latest/framework/rel09-bp02.html) · [CISA StopRansomware Guide](https://www.cisa.gov/stopransomware/ransomware-guide)
