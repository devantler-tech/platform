# Independent recovery generation tooling

This opt-in operator path prepares and authenticates a complete recovery
generation. The existing [DR runbook](runbook.md) owns the restore commands,
incident approval and public cutover.

## Agent request

The recovery runner accepts one nonsecret value from an agent, the SHA-256
digest of a recovery generation. The runner owns the trust directory,
generation directory, bootstrap media and incident cutoff. The request returns a fixed JSON
receipt after comparing the digest with the independent checkpoint and
verifying the signed generation, source bundle, and each listed artifact.
Repeating the request against the same
staged bytes returns the same receipt. An invalid or refused request exposes
only a fixed reason code.

Install the scripts from the pinned recovery source. Run the fixed command
below from the independent runner's existing authenticated execution
boundary. Its administrator supplies the four arguments and a trusted
environment. The caller supplies only the standard input shown. Keep the
installation, trust, and staged generation read-only to the caller.

```sh
printf '%s\n' "$GENERATION_SHA256" |
  bash scripts/recovery-request.sh "$TRUST" "$CANDIDATE" "$CUTOFF_UTC" "$BOOTSTRAP_MEDIA"
```

`BOOTSTRAP_MEDIA` is an owner-only directory with `platform-source.tar` and
`blobs/sha256/<digest>` entries matching the signed inventory. The producer
verifies that the inventory covers the complete artifact graph. The isolated
rebuild tests whether the mirror can actually serve that graph.

`bootstrap_verified` is an admission receipt for that exact generation.
The incident owner authorizes a restore request through the runner's
separate execution boundary. The current agent command implements admission.

## Recovery runner design

Use one dedicated execution boundary outside Platform. Reuse an approved
runner's existing short-lived machine authentication when available. Scope
the agent's permission to the fixed recovery command. Give the restore
process a different identity with temporary access to the approved archive
and KMS. Keep the trigger identity out of that role's trust policy. A
dedicated EC2 runner can use its instance role. A runner outside AWS needs
an existing approved federation path, such as IAM Roles Anywhere. Prefer the
existing runner and identity boundary before asking to provision either.

Stage a pinned source bundle and verified artifact mirror with the closed
generation. The restore process receives secrets directly from approved
storage and hands them to native tools through private memory-backed files
or pipes. Set its tool home, Talos and Kubernetes configuration paths, and
temporary directories on private memory-backed storage. Emit only typed
status and sanitized evidence across the runner boundary. Keep an explicit
abort control and inspect any existing target before resuming.

Clear production ingress, DNS, publishing and mail-write access from the
isolated restore identity before running the native rebuild stages. First
verify the target and approved generation, then rebuild from the pinned
artifact, restore OpenBao, and verify the selected Kopia snapshot with the
restored repository credential. A separate incident decision can authorize
cutover after those stages pass.

[AWS guidance on automated recovery](https://docs.aws.amazon.com/wellarchitected/latest/framework/rel13-bp05.html) · [Temporary AWS credentials](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_credentials_temp_use-resources.html) · [AWS identity for external workloads](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles_common-scenarios_non-aws.html)

## Generation preparation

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

The runner's operator can invoke these generation preparation commands
without GitHub Actions. Recovery authorization applies before `open` uses
AWS KMS. The incident owner authorizes cluster restore and mail activation.

## Render the pinned Flux bootstrap

The recovery runner can render a FluxInstance from the existing production
overlay with the approved mirror and the signed generation's OCI digest.
Use pinned `kubectl`, `yq` and `jq` from the recovery bundle. The renderer
performs offline admission and writes only the declarative FluxInstance.
It preserves the production Cosign policy and suspends the root
Kustomization from its first reconciliation.

```sh
bash scripts/render-recovery-flux.sh "$TRUST" "$CANDIDATE" "$CUTOFF_UTC" \
  "$GENERATION_SHA256" "$BOOTSTRAP_MEDIA" "$APPROVED_OCI_MIRROR" > recovery-flux.json
```

The runner uses this with the reviewed isolated target, booted with GitOps
disabled until this FluxInstance is installed. It keeps Flux's root suspended
until the target and its external traffic controls pass readback. The first
reconcile must read the signed digest from the approved mirror. Mirror
availability, Flux's offline signature trust inputs, and the isolated target
with its rendered controls are acceptance checks for the rebuild executor.

[Flux digest references](https://fluxcd.io/flux/components/source/ocirepositories/#digest-example) · [FluxInstance customization](https://fluxoperator.dev/docs/instance/customization/)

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

On an approved EC2 runner, a named role profile with
`credential_source = Ec2InstanceMetadata` uses IMDSv2 and stores its temporary
session cache in the private tmpfs workspace. The administrator supplies the
profile through the runner's trusted AWS configuration.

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

The isolated OpenBao restore can run the existing `vault-config` Job with
an immutable snapshot selection containing the admitted filename, SHA-256,
and `source: staged`. The executor mounts that exact archived snapshot
read-only under `/snapshots` in the isolated Job. Both fetch and restore
verify its digest. The staged path can restore from a complete archive
already held by the runner, without giving the Job a credential for the
live Cloudflare snapshot source.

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
