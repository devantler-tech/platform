# Independent recovery generation tooling

This opt-in operator path prepares and authenticates a complete recovery
generation. The existing [DR runbook](runbook.md) owns the restore commands,
incident approval and public cutover.

## Agent request

The recovery runner accepts one nonsecret value from an agent, the SHA-256
digest of a recovery generation. The runner owns the trust directory,
generation directory, bootstrap media, incident cutoff and execution
directory. Each call checks the signed generation against the independent
checkpoint and reads the durable target state before selecting one stage.
The response contains a fixed status and generation digest or a fixed
refusal reason. Repeat the same request after the independent approver
publishes the next permit.

Install the scripts from the pinned recovery source. Run the fixed command
below from the independent runner's existing authenticated execution
boundary. Its administrator supplies the arguments and trusted environment.
The caller supplies only the standard input shown. The installed transport
must give the caller access to this command only.

```sh
printf '%s\n' "$GENERATION_SHA256" |
  bash scripts/recovery-request.sh "$TRUST" "$CANDIDATE" "$CUTOFF_UTC" "$BOOTSTRAP_MEDIA" "$RUNNER" --run
```

`BOOTSTRAP_MEDIA` is an owner-only directory with `platform-source.tar` and
`blobs/sha256/<digest>` entries matching the signed inventory. The producer
verifies that the inventory covers the complete artifact graph. The isolated
rebuild tests whether the mirror can actually serve that graph.

| Status                      | Runner state                                                                                                                                                                                                                                                                   |
|-----------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `bootstrap_verified`        | Offline admission passed. For a generation with a registry archive, the runner also populated and verified the approved local registry. With a signed bootstrap permit, provider approval and the private credential handoff, the next request can create the isolated target. |
| `target_staged`             | Native bootstrap finished and its target descriptor matches the durable journal. Publish the approved image permit for a managed image handoff. Targets with externally prepared images can proceed with the restore permit and AWS approval.                                  |
| `images_staged`             | The exact restore images are recorded on the admitted worker and the short-lived Talos credential has been removed. With managed storage, the same receipt binds both verified encrypted claims. Publish the restore permit and AWS approval to proceed.                       |
| `restored_held`             | OpenBao and mail readbacks passed. The root is suspended. A separate activation permit is required to start a private batch.                                                                                                                                                   |
| `private_workloads_ready`   | The approved private batch is ready. A separate rollback permit can stop the batch.                                                                                                                                                                                            |
| `private_workloads_stopped` | The approved batch is stopped. Matching requests return the recorded result.                                                                                                                                                                                                   |
| `in_progress`               | A request holds the target lock. Repeat the digest request to observe the result.                                                                                                                                                                                              |
| `operator_review_required`  | An interrupted or inconsistent journal needs inspection. An admitted rollback can resume against its recorded Deployment UIDs.                                                                                                                                                 |

If the transport reports `runner_unavailable` or
`runner_receipt_unavailable`, check the runner and repeat the same digest
when the socket is reachable. These statuses convey a missing receipt.
The durable journal still decides whether work is running, complete, or held
for review.

The first held response from Flux can include `flux_operator_rollout` when
the operator Deployment fails its rollout check, or `flux_controller_readiness`
when the FluxInstance or its controller resources fail admission or readback.
Inspect the matching resources through the approved operator session. A repeat
digest request keeps the target held and repeats the reason recorded in the
journal. If only the running marker survives an interruption, the response
indicates that operator review is required.

The runner accepts only the digest, so an agent cannot choose a stage or
set the provider approval flags. It uses the target lock for worker
execution and a separate lock to serialize requests. Workers verify their own
signed permits, expiry and target binding. Publish a permit's canonical
JSON and then atomically install its detached signature before the next
request. Publish rollback only after an activation journal exists. Public
cutover stays with the separate incident procedure.

The [OpenSSH example](examples/independent-recovery/agent-sshd.conf) and
[forced command](examples/independent-recovery/agent-session.sh) relay the
digest to an independent Linux worker supervised by systemd. Bind SSH to
the approved private interface and pin its host key on the caller. Trust the
dedicated independent issuer's public key and install the single
`platform-recovery-trigger` principal in `/etc/platform-recovery/agent.principals`.
The caller host keeps its machine key outside the agent. SSH disables forwarding and
terminal access and clears the command environment. [OpenSSH server options](https://man.openbsd.org/sshd_config)

Install the kit's [client profile](examples/independent-recovery/agent-ssh.conf)
on the authorized caller host as `/etc/platform-recovery-agent/ssh_config`.
Set the approved private address and install the independently verified
runner host public key under the `platform-recovery` alias in its dedicated
`known_hosts` file. Install the enrolled public key as `trigger.pub`. The caller host's
machine credential service exposes the dedicated signing socket to the execution
identity. Scope that machine identity to this runner and principal. Install
[`request-recovery.sh`](examples/independent-recovery/request-recovery.sh) on
the authorized Linux caller as `/opt/platform-recovery-agent/request-recovery.sh`.
Install [recovery-protocol.shlib](examples/independent-recovery/recovery-protocol.shlib)
beside it from the same verified kit. Keep both files and their directory under
administrator ownership and read-only to the caller. The runner host layout
installs the same library alongside the SSH forced command.
Give that identity a mode-`0700` tmpfs directory at `/run/platform-recovery-agent`.
Under `/etc/platform-recovery-agent`, the caller administrator installs the exact
private HTTPS certificate URL in `issuer-url` and its transport CA in
`issuer-ca.pem`. The agent has one command with the digest as its input.

```sh
printf '%s\n' "$GENERATION_SHA256" |
  bash /opt/platform-recovery-agent/request-recovery.sh
```

The caller checks for one lowercase generation digest and a final newline before
contacting the issuer. Both the caller and the relay require one bounded receipt.
They reject unknown reasons, unexpected fields and results for a different digest.
The caller also checks that the SSH exit status matches the receipt. Treat a
missing or refused receipt as an unknown outcome and retry the same digest
after checking the transport.

The caller fetches only the current public certificate into a per-request
directory on tmpfs and removes it when the SSH request ends. The pinned HTTPS
route supplies the certificate. The runner independently checks its signing CA,
principal, validity and source address. The client uses its own signing socket
and requires the runner's pinned host key. It disables interactive prompts, agent
forwarding and connection reuse. Repeat the same digest after restoring the route
or issuer if certificate retrieval or the SSH connection fails.
[OpenSSH client options](https://man.openbsd.org/ssh_config)

### Issue the caller's short-lived certificate

Approve the caller public key fingerprint, its WireGuard address and the
dedicated issuer key fingerprint together. Keep the approved enrollment and
the issuer's signing socket under independent operator custody. The caller
controls its own signing socket. The issuer verifies the enrolled public
keys before signing, and the runner checks the signed source address against
the caller's tunnel address.

Use the [native OpenSSH issuance helper](examples/independent-recovery/issue-trigger-certificate.sh)
from the approved offline kit on the issuer host. Set `SSH_AUTH_SOCK` to the
dedicated, authorized issuer socket. Use a mode-`0700` directory on tmpfs for
the issued certificate. The enrollment JSON uses these fields.

```json
{
  "issuer_fingerprint": "<approved SSH SHA256 fingerprint>",
  "caller_fingerprint": "<approved SSH SHA256 fingerprint>",
  "caller_ipv4": "<approved WireGuard IPv4 address>"
}
```

```sh
bash docs/dr/examples/independent-recovery/issue-trigger-certificate.sh \
  "$ISSUER_PUBLIC_KEY" "$CALLER_PUBLIC_KEY" "$APPROVED_ENROLLMENT" "$VOLATILE_CERTIFICATE_PATH"
```

The helper asks the issuer socket to sign a certificate for the trigger
principal and the enrolled IPv4 `/32`. The certificate expires five minutes
after issuance and allows 30 seconds of clock skew at the start. Use the paired
[service](examples/independent-recovery/platform-recovery-issuer.service) and
[timer](examples/independent-recovery/platform-recovery-issuer.timer) on the
approved independent issuer host to refresh it every minute. Install the service
under a dedicated `platform-recovery-issuer` account with only that account's
custody socket at the configured path. Install the exact approved enrollment and
both pinned public keys under `/etc/platform-recovery-issuer`. The service
publishes one public file by atomic replacement and does its signing over the
local Unix socket. Configure the approved private HTTPS service to serve only
`/run/platform-recovery-issuer/trigger-cert.pub` at the caller's enrolled URL with
`Cache-Control: no-store`. Grant it read access to that file and keep the signing
socket outside its account. The caller needs connectivity to that endpoint and to
the runner. Place the issuer and its private route where they survive the outages
for which agent initiation is required. Renewal grants no recovery-stage approval.
[systemd timer options](https://www.freedesktop.org/software/systemd/man/latest/systemd.timer.html)
[OpenSSH certificate options](https://man.openbsd.org/ssh-keygen#CERTIFICATES)

If the private publication endpoint is unavailable, the approved issuer can use
the manual issuance command above and deliver the public certificate through the
existing approved channel. The caller uses the same SSH profile and supplies its
tmpfs copy with `-o CertificateFile=/run/platform-recovery-agent/trigger-cert.pub`.

### Prepare the offline runner kit

Before an outage, build the runner kit from the exact reviewed Platform
commit. It packages the recovery runtime files, host templates and
operator runbooks. The independent generation signer signs the exact
tar bytes with the same detached RSA-PSS settings used for the manifest.
Store the signed kit separately from the service that publishes the
recovery generation. Keep the approved Linux image and bootstrap
packages available there as well.
[CISA guidance on retaining recovery software offline](https://www.cisa.gov/sites/default/files/2025-03/StopRansomware-Guide%20508.pdf#page=5)

```sh
bash scripts/recovery-runner-kit.sh build "$REVIEWED_COMMIT" "$NEW_KIT_TAR"
```

On the clean host, obtain the staging command through the approved host
image or separately authenticated recovery media. Use the independently
pinned SHA-256 of the signer PEM to stage into an owner-only directory.
The host can verify and stage the kit without Git, GitHub or provider
access. It checks the signature and the expected file inventory before
extracting. Repeating the command verifies an existing identical stage.

```sh
bash recovery-runner-kit.sh stage "$KIT_TAR" "$KIT_SIG" "$SIGNER_PEM" \
  "$PINNED_SIGNER_SHA256" "$NEW_STAGE_DIR"
```

For a clean runner image, generate the host file layout directly from the
authenticated kit. Use a new destination under an owner-only directory.
Repeating the command verifies an identical layout and refuses to replace
different files.

```sh
bash recovery-runner-kit.sh host-files "$KIT_TAR" "$KIT_SIG" "$SIGNER_PEM" \
  "$PINNED_SIGNER_SHA256" "$NEW_HOST_LAYOUT"
```

On the approved Linux image, install the verified files as `root:root`.
OpenSSH checks the ownership and modes of the directories containing its
authorization files. The worker and trigger accounts need read and traverse
access to the installed commands.

```sh
install -d -o root -g root -m 0755 -- \
  /etc/platform-recovery /opt/platform-recovery /opt/platform-recovery/scripts
mkdir -p -m 0755 -- /etc/systemd/system /etc/sysusers.d /etc/tmpfiles.d
install -o root -g root -m 0644 -- \
  "$NEW_HOST_LAYOUT/etc/platform-recovery/"* /etc/platform-recovery/
install -o root -g root -m 0644 -- \
  "$NEW_HOST_LAYOUT/opt/platform-recovery/scripts/"* /opt/platform-recovery/scripts/
install -o root -g root -m 0644 -- \
  "$NEW_HOST_LAYOUT/etc/systemd/system/platform-recovery.socket" \
  "$NEW_HOST_LAYOUT/etc/systemd/system/platform-recovery@.service" /etc/systemd/system/
install -o root -g root -m 0644 -- \
  "$NEW_HOST_LAYOUT/etc/systemd/system/platform-recovery-freshness.service" \
  "$NEW_HOST_LAYOUT/etc/systemd/system/platform-recovery-freshness.timer" /etc/systemd/system/
install -o root -g root -m 0644 -- \
  "$NEW_HOST_LAYOUT/etc/sysusers.d/platform-recovery.conf" /etc/sysusers.d/platform-recovery.conf
install -o root -g root -m 0644 -- \
  "$NEW_HOST_LAYOUT/etc/tmpfiles.d/platform-recovery.conf" /etc/tmpfiles.d/platform-recovery.conf
```

Apply the installed account and directory definitions with systemd's host tooling.

```sh
systemd-sysusers /etc/sysusers.d/platform-recovery.conf
systemd-tmpfiles --create /etc/tmpfiles.d/platform-recovery.conf
```

`platform-recovery-agent` connects to the private socket through its own
group and has no access to the worker's state or credential handoff.
`platform-recovery-runner` owns the private runtime state and executes the
operator-approved work. Use `/run/platform-recovery/work` for the
`volatile_parent` and confirm that it is backed by tmpfs. systemd gives each
socket request its own mode-`0700` directory on that filesystem and removes
it when the request unit stops, including after a forced stop. The approved
handoffs for later requests live beside those request directories. For
managed archive acquisition, keep the fixed candidate and media paths absent.
The host layout leaves services inactive. Install Bash, GNU core utilities,
jq, OpenSSL, util-linux, AWS CLI v2, OpenSSH, OpenBSD netcat, nftables and systemd
in the approved image. Install the approved `age` and `age-keygen`
binaries from the same release into `/opt/platform-recovery/bin` before
admitting requests. Keep that release on the independent bootstrap media.
Use at least Age v1.3.0 for the capsule's post-quantum SOPS identity.
The [Platform operations workflow](../../.github/workflows/prod-operation.yaml)
records the reviewed Linux AMD64 archive and checksum. On the prepared
host, verify the archive checksum and both reported versions, then prove
decryption with synthetic classic and post-quantum identities. The capsule
refuses an older or mismatched installation before requesting KMS.
Use Linux AMD64 for the current Hetzner recovery profile. The runner and
the mail restore Pod use binaries from the same generation. Configure
the runner's trusted caller, pinned provider inputs,
independent approval files and incident cutoff through their authorized paths.
[systemd system accounts](https://www.freedesktop.org/software/systemd/man/latest/sysusers.d.html) · [systemd managed directories](https://www.freedesktop.org/software/systemd/man/latest/tmpfiles.d.html)

On admission, the managed runner copies the recognized native recovery tools
from the generation's signed media into its private `runner/tools/<digest>`
directory. The runner administrator installs a root-owned mode-`0644`
`/etc/platform-recovery/tool-pins.json` containing a JSON map from approved
tool names to their reviewed SHA-256 digests. Approve the map from reviewed
builds and release artifacts when the toolchain changes. Reuse it for
generations built with the same tools.

The runner checks each archived executable against both the authenticated
catalogue and the administrator's pins before adding the directory to the
worker's search path. The shell, AWS CLI and other host dependencies come
from the approved Linux image. A retry reuses the verified directory. A
changed or unexpected cached file returns
`runner_tools_unavailable_or_unverified`. An operator can quarantine that
directory under the request lock and replay from the same approved media.
Keep the generation's tool blobs with each complete copy of the media.
For a direct operator command, install the exact approved tools on its
private search path.

After rollout approval, install
[`platform-recovery.socket`](examples/independent-recovery/platform-recovery.socket)
and [`platform-recovery@.service`](examples/independent-recovery/platform-recovery%40.service)
as system units. Verify them with `systemd-analyze verify`. Enable the socket
after mounting the approved persistent filesystem at
`/var/lib/platform-recovery` and applying the runner's directory definitions
to that filesystem. The worker requires that mount and refuses to start
without it. The AWS host plan verifies that EC2 will retain the encrypted
journal volume when a runner terminates. During replacement, stop the old
request listener, settle its active workers and verify that the old runner
has released the volume. Reattach and mount it on the approved
replacement, then inspect the journal and verify the new host's identity
before admitting the SSH principal.
[systemd mount dependencies](https://www.freedesktop.org/software/systemd/man/latest/systemd.unit.html#RequiresMountsFor=) · [AWS runner host plan](https://github.com/devantler-tech/aws/pull/136)

Confirm the socket is owned by root,
restricted to the trigger group, and served by the distinct runner UID.
The worker receives one complete request and runs outside the SSH login
session. If the caller disconnects during a stage, reconnect and submit the
same digest to observe the running stage or read its recorded result.
The worker time limit and the existing signed permit windows still apply.
[systemd socket activation](https://www.freedesktop.org/software/systemd/man/latest/systemd.socket.html)

The [worker launcher](examples/independent-recovery/runner-session.sh)
receives optional bootstrap descriptor 4 from the approved credential broker.
The example expects a framed token on private tmpfs
owned by the execution account, in a root-owned credential directory with
mode `0710` and the runner group. Open the descriptor only under the
administrator's provider approval. The bootstrap worker reads the token
after it verifies the permit. Keep the token out of SSH, the caller's
environment and the shell arguments. Restore uses its separately approved
AWS machine identity. The same digest returns the recorded state even
when the bootstrap credential is absent after staging.

The Hetzner provider token is scoped to its project. Keep the
rehearsal token in the approved broker for the isolated project. The
permit limits when the runner can use its handoff. Provider token
revocation has its own readback after the rehearsal.
[Hetzner project scope for API tokens](https://docs.hetzner.com/cloud/api/getting-started/using-api/)

The existing offline admission and explicit stage commands remain
available to the incident operator for inspection and break-glass.

## Rebuild the recovery registry from the generation

The generation can carry a standard OCI image-layout tar archive. Use the
same signed mirror host and repository paths in the schema 2 Flux package
and in the catalogue's `image` entries. The root manifest, Flux operator,
four Flux controllers, and every digest-qualified image recorded for
that registry must be in the archive. Include the root's key-signed
Cosign bundle as an OCI referrer.

Before assembling a fresh generation, take the applied Platform OCI
digest and the serving Stalwart image digest from the approved deployment
readback. From the independent Linux publisher, use ORAS 1.5 and Cosign
3.1.6 to capture both images by digest. Public packages can be read
anonymously. For a private package, configure an approved read-only GHCR
credential helper or RAM-backed login before running the capture.

```sh
bash scripts/capture-recovery-source-images.sh \
  "$APPLIED_PLATFORM_DIGEST" "$SERVING_MAIL_DIGEST" "$NEW_CAPTURE_DIRECTORY"
```

Supply a new absolute destination under an owner-only directory. The
capture verifies each publisher, checks the captured Platform manifest and
its single compressed layer, then uses tar, yq v4 and jq to read the Stalwart
image declaration from that layer. The declared repository and digest must
match the serving mail image before capture copies the mail layout. It checks
OCI referrers against the registry and publishes both layouts and their
receipt together. A failed check leaves the destination available for a retry.

If capture stops at `mail_source_binding`, recheck the applied Platform digest
and serving Pod together. A rollout can temporarily separate them even when
the Stalwart version is unchanged. Keep the last approved generation until
the readbacks agree. If the Platform archive layout or image declaration has
changed, review the capture check before preparing a new generation.

Use the captured layouts as inputs to the independent signing and mirror
assembly steps below.
The incident runner uses the assembled offline archive.
[GHCR access for private packages](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry#authenticating-to-the-container-registry)

While the source is available, verify the deployed root digest against the
approved deployment receipt and its upstream signature. Copy that exact
digest to the publisher's dedicated staging repository and attach the
recovery signature there. Use Cosign v3.1.6 for this procedure. The recovery
publisher uses its approved signing key through the custody service and
supplies the matching public key when packaging the schema 2 Flux
bootstrap. Use an empty service configuration for this key-based
signature so it can be produced and verified without Sigstore services.

```sh
root_digest=${ROOT_REFERENCE##*@}
staged_root="$STAGING_REPOSITORY@$root_digest"
oras cp "$ROOT_REFERENCE" "$staged_root"
cosign signing-config create --out "$SIGNING_CONFIG"
COSIGN_EXPERIMENTAL=1 cosign sign --yes --signing-config "$SIGNING_CONFIG" \
  --registry-referrers-mode=oci-1-1 --key "$RECOVERY_SIGNER" "$staged_root"
cosign verify --insecure-ignore-tlog --key "$RECOVERY_PUBLIC_KEY" "$staged_root"
oras cp --recursive --to-oci-layout "$staged_root" "$LAYOUT:root"
```

In the owner-only layout, add each digest-qualified image from the reviewed
catalogue using its digest hex as the layout tag.

```sh
oras cp --recursive --to-oci-layout "$IMAGE_REFERENCE" "$LAYOUT:${IMAGE_REFERENCE##*:}"
tar -cf "$ARCHIVE" -C "$LAYOUT" oci-layout index.json blobs
```

Store the archive as `blobs/sha256/<sha256>` and catalogue it as
`{kind:"oci",name:"mirror-oci-layout.tar",sha256:"…"}`. Also pin the exact
runner binaries as `tool` entries named `oras` and `cosign`. Exercise
the archive against an empty registry before signing and promoting the
generation. Keep a complete copy of the media off-platform under the same
retention procedure as the generation. [ORAS OCI layout copy](https://oras.land/docs/commands/oras_cp/)

On the approved independent runner, use a dedicated OCI Distribution
registry with its own filesystem-backed storage, deletion and garbage
collection disabled during the incident, and a write listener bound
only to `127.0.0.1` on a dedicated unprivileged port. The listener is
private to the recovery host. Serve the same storage to the isolated
target over private TLS at the signed mirror name. Restrict that
listener to `GET` and `HEAD`, and verify that the target can resolve
the name and trust its certificate through infrastructure available
during the outage. Keep the registry and its files independent of the
failed cluster. [Distribution registry configuration](https://distribution.github.io/distribution/about/configuration/)

Use the [loopback writer](examples/independent-recovery/registry-writer.yaml)
and [private TLS reader](examples/independent-recovery/registry-reader.yaml)
as the service configurations. Use the same dedicated filesystem for both
listeners and give the reader a read-only mount of it.

To authorize writes to this local registry, the runner admin installs
`/etc/platform-recovery/approve-mirror-loopback` as a root-owned
`0644` file with one newline-terminated address such as
`127.0.0.1:5000`. The usual digest request then verifies the archive
and tools, copies by digest, reads back each manifest and checks the
root's Cosign signature with the archived public key before target
bootstrap. The runner repeats these content-addressed operations safely
before a retry. The agent supplies no registry address, registry
password, or signing key. A missing approval or failed verification
stops that generation before provider operations. Generations without
the archive keep the prepared-mirror path.

### Serve the first-boot images

For private Talos bootstrap, include a canonical JSON trust artifact named
`talos-boot-mirror.json` in the same generation. It has `schema: 1`,
the mirror's public root certificate in `ca_pem`, independent private IPv4
addresses in `dns` and `ntp`, and `images` entries of `{ref,sha256}` sorted
by their fully qualified source reference. Each reference includes the
original tag, digest, or both. Preserve references exactly as rendered.
The runner stages references with a digest under that digest. References
with only a tag retain the tag binding. Set the schema 2 Flux mirror to
the approved private `10.x.x.x` address, with its TLS port if needed.
The mirror certificate must identify that IP address. Keep its private
signing and serving keys in the independently managed registry service.

Run the pinned `talosctl image k8s-bundle --k8s-version` for the
generation's Kubernetes version to list the baseline. Add the source images
from the pinned Cilium and Hetzner cloud controller charts as rendered for
the recovery settings. Record each manifest digest and add its image to
the same OCI layout tar using the digest-qualified source. Include any
additional first-boot images used by the exact Talos and KSail build.
Catalogue the exact `talosctl` binary as a tool and include the three
KSail bootstrap assets.

The runner seeds these images under a namespace derived from the signed
boot plan and refuses to replace a different tag binding. It probes the
private HTTPS endpoint with the signed CA and reads back the manifest
digests before reading the bootstrap credential. It uses native Talos
registry mirror documents for both node roles and disables public registry
fallback. It also supplies independent DNS and time synchronization and
disables external Talos discovery. Flux receives the same CA through
its OCI repository certificate reference. [Talos registry mirrors](https://docs.siderolabs.com/talos/v1.13/reference/configuration/cri/registrymirrorconfig) · [Flux OCI repository TLS](https://fluxcd.io/flux/components/source/ocirepositories/#tls)

The pre-staged Talos disk snapshot, the private route to the registry,
and scoped access to the Hetzner API remain prerequisites. Exercise
the network and first-boot image pulls on the approved isolated target
with public registries blocked before enabling the generation.

## Authorize one isolated restore

The execution directory belongs to a dedicated service identity on the
independent Linux runner. Give the agent access to the fixed request command
through its authenticated transport. Keep the executable, configuration,
filesystems, process environment, shell and instance metadata private to the
service identity. The runtime must provide a trusted clock, a trusted tool
path, private tmpfs for secrets and a durable journal for the target. Disable
swap, hibernation and piped core-dump collectors on the dedicated host. The
command checks swap and the kernel core pattern before opening the capsule.
Have the service supervisor stop the entire recovery process group on abort.
[Linux tmpfs behavior](https://docs.kernel.org/filesystems/tmpfs.html) · [Linux core dump behavior](https://man7.org/linux/man-pages/man5/core.5.html)

The operator fixes the following files and directory.

| File                           | Purpose                                                                                                                                                                                                                        |
|--------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `settings.json`                | Canonical schema 1 with `schema`, `target_id`, `volatile_parent` and `aws_profile`. Use a separate `dr-…` target ID and a private tmpfs parent.                                                                                |
| `state/`                       | Durable, owner-only directory used by this target alone. Preserve the journal across runner restarts and replacements.                                                                                                         |
| `approver.pem`                 | Independently distributed incident approval public key. Use a distinct key from the backup-generation signer.                                                                                                                  |
| `permit.json` and `permit.sig` | Owner-approved canonical JSON and detached RSA-PSS SHA-256 signature with MGF1 SHA-256 and a 32-byte salt.                                                                                                                     |
| `aws.config`                   | Approved, nonsecret named AWS profile with a recovery role ARN and `credential_source = Ec2InstanceMetadata`. The current executor requires this machine identity.                                                             |
| `target.json`                  | Canonical schema 1 with `schema`, `target_id`, `endpoint`, `kube_system_uid`, and `ca_pem`. Encode the target's single Kubernetes CA PEM as base64. Use the private API IP and explicit HTTPS port.                            |
| `openbao-storage.json`         | Canonical schema 1 with `schema`, `target_id`, `claim_uid`, `volume`, `volume_uid`, `storage_class` and the mirrored OpenBao `image` digest reference. It binds the approved private Raft volume to the restore permit.        |
| `mail-storage.json`            | Canonical schema 2 with the storage fields above plus `architecture` (`amd64` or `arm64`). It binds the encrypted `mail-recovery/mail-data` claim, its retained volume and the mirrored Stalwart image to this restore permit. |

Bindings produced by the [Talos local storage procedure](#prepare-encrypted-restore-storage)
also include `node`. The two restore stages verify the exact local mount
path and node affinity before handing over the recovery material.

`permit.json` has exactly `schema: 3`, `operation: "restore_isolated"`,
`generation_sha256`, `target_id`, `target_config_sha256`,
`aws_config_sha256`, `openbao_storage_sha256`, `mail_storage_sha256`,
`not_before` and `expires_at`. Use
UTC timestamps and a window no longer than four hours. Canonicalize JSON
with `jq -cjS .`. The incident approver reads the private endpoint, fresh
cluster CA and `kube-system` UID through the trusted provisioning boundary
before signing the exact permit bytes. The approval also checks provider
ownership, ingress and egress isolation, and the approved mirror.
Keep GitOps disabled during native cluster preparation. Enable
`RECOVERY_AWS_CALLS_APPROVED=yes` in the fixed service environment after
authorizing provider access and charges.
The earlier of the restore permit and worker credential expiries bounds
capsule opening. The capsule rechecks that deadline before calling KMS.
If the deadline elapses during verification, the runner refuses the request
and removes the volatile workspace before any target write.

The approved bootstrap requests two three-hour certificates through
Kubernetes's client signer. It verifies the returned identities and each
role's effective access. The reader can `get` the namespaces named
`kube-system` and `flux-system`. The separate worker has cluster-admin on the
isolated target for installing controllers, CRDs and restored resources.
Neither identity supplies cloud or cutover credentials. Their PEM files
live under `bootstrap-<target_id>/target-api/` and
`bootstrap-<target_id>/restore-api/` on the configured private tmpfs.
The executor can use only the credential set whose target descriptor
matches the restore permit. It starts aborting the worker at the earlier
of the permit deadline and the worker certificate's expiry.
[Kubernetes client certificates](https://kubernetes.io/docs/tasks/tls/certificate-issue-client-csr/) · [Namespace API](https://kubernetes.io/docs/reference/kubernetes-api/core/namespace-v1/)

The executor verifies the signed permit, bootstrap media and exact
target, storage and AWS configuration. Before contacting AWS, it runs
the installed `verify-recovery-target` pinned by the signed artifact
inventory. The verifier connects to the private API using the approved
CA and each short-lived client certificate with its exact distinct subject.
It requires the exact active
`kube-system` UID and a Kubernetes `NotFound` for `flux-system`. A
different cluster, a preexisting Flux namespace, a redirect or an
ambiguous API reply stops execution before decryption. This proves
target identity and the absence of the normal Flux bootstrap namespace.
Provider network isolation and a restricted GitOps install are separate
readbacks.

Include the
`verify-recovery-sops` and native `sops` binaries as tools in the signed
generation. The verifier checks the SHA-256 of `platform-source.tar` and
requires age-only SOPS metadata in the production encrypted manifests
before the executor opens the capsule with the named role.
Native SOPS verifies full decryption and the message authentication code
for each manifest with the recovered Age identity. Output goes to
`/dev/null` and the executor removes its copy of the identity before any
cluster write. The rehearsal therefore proves the source is decryptable
while leaving the reusable SOPS identity outside the cluster.
[Native SOPS decryption](https://getsops.io/docs/usage/identities/age/)

The built-in OpenBao stage uses the recovered token and unseal material
from tmpfs. The executor removes them and the OpenBao Age identity after
the vault readback. The target mail stage receives the Kopia password
from the restored vault through stdin and the executor removes its copy
after readback. A final check requires a ready Kubernetes API, the exact
signed Flux source revision, only the suspended root Kustomization, the
workload reconcilers held at zero, and an API denial of a dry-run resume.
The same short-lived kubeconfig pins the CA and endpoint throughout.
[Kubernetes API readiness](https://kubernetes.io/docs/reference/using-api/health-checks/)

The executor records `running` before its first cluster write. After the
final readback and volatile cleanup, it records a schema 2 receipt with
`status: "restored_held"`, `platform: "workloads_held"`,
`sops: "source_verified"`, `openbao: "restored"`, `mail: "restored"`
and `cutover: "held"`. The agent receives the status and generation
digest. Platform workload activation and its readiness evidence require
their own isolated recovery step.

The private `state/restore-progress.json` journal binds ordered timestamps
to the generation, target and signed restore permit. It records confirmed
SOPS verification, the initial Flux hold, OpenBao restore, mailbox
readback, the final Flux hold and volatile cleanup. The worker syncs each
checkpoint before the next stage. During an interruption, treat the last
checkpoint as the last completed readback and inspect the target for any
later partial writes. Keep the existing restore receipt as the authority
for completion and subsequent activation.

The executor discards its temporary reader copy before decryption. It
preserves the original short-lived certificates for a safe retry until
it records `running`, then removes both staged credential pairs.
Repeating the same successful request returns its
stored receipt without decrypting again. Concurrent execution, a stale
`running` receipt, an uncertain result or a different permit for a used
target stops automatic mutation. A capsule failure before mutation leaves the
target available for retry. Following a worker interruption, inspect the
target and its admitted resources before authorizing a clean replacement
or a recovery under the existing break-glass runbook.

Run `go test -race ./scripts/verify-recovery-target` for the local
mutual-TLS API fixture. `bash scripts/tests/test-recovery-capsule.sh`
on the Linux test runner verifies that a changed signed target file, a
changed verifier, an unsafe key file or a refused API readback holds
execution before KMS. The same fixture verifies that a completed request
can return its prior receipt without another target read or decrypt.
It also checks the durable progress after a failed mailbox stage, an
initial Flux failure and a failed final hold. Replays preserve that
evidence. The fixture exercises the worker's certificate deadline.
A failed decrypt before mutation preserves the delegated keys for retry.
A staged restore attempt removes them from the staging directory. The
fixture also refuses a source SOPS proof before mutation and a broken
Flux hold after both data restores.

## Recovery runner design

Use one dedicated execution boundary outside Platform. Reuse an approved
runner's existing short-lived machine authentication when available. Scope
the agent's permission to the fixed recovery command. Give the restore
process a different identity with temporary access to the approved archive
and KMS. Keep the trigger identity out of that role's trust policy. The
[runner firewall rule](examples/independent-recovery/runner-imds.nft) allows
local access to either EC2 metadata address only for the recovery worker UID
and rejects forwarded traffic to those addresses. The managed executor
requires an approved EC2 runner with IMDSv2 and a signed profile that assumes
the restore role. The recovery socket loads the rule before listening. Load
the signed host layout during preparation and start the socket after any
temporary Session Manager access has closed and the recovery profile is
active. Before admitting the trigger, verify the rule after reboot with the
worker, trigger and one unrelated host identity. Check the rule again after
changes to the host firewall. Reuse an approved runner with those properties.
An independent operator can use the existing direct break-glass path
from outside AWS. Automated federation from a runner outside AWS
requires separate implementation and proof.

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

[AWS guidance on automated recovery](https://docs.aws.amazon.com/wellarchitected/latest/framework/rel13-bp05.html) · [Temporary AWS credentials](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_credentials_temp_use-resources.html) · [Limit access to instance metadata](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/instance-metadata-limiting-access.html)

## Prepare the isolated Talos target

The runner's provisioning service uses the same generation digest and
native KSail lifecycle as Platform. Catalogue the exact `ksail`, `hcloud`,
`kubectl`, `yq` and `verify-recovery-target` binaries as tools, and include
their bytes in the media. Create `platform-source.tar` using
`git archive --format=tar` at the selected commit. The recovered
configuration uses the committed Kubernetes and Talos versions, node
counts, server sizes, OS hardening and Longhorn disk layout. It uses
a new recovery name and disables public addresses, the floating IP,
load balancers, GitOps, autoscaling and the production workload source.
[KSail Hetzner provider](https://ksail.devantler.tech/providers/hetzner/)

For an offline bootstrap generation, archive the Cilium and Hetzner cloud
controller Helm charts and the experimental Gateway API bundle at the versions
expected by its pinned KSail binary. Store the files by digest in recovery
media and add these entries to the signed catalogue.

| Kind    | Catalogue name                     |
|---------|------------------------------------|
| `chart` | `ksail-bootstrap-cilium.tgz`       |
| `chart` | `ksail-bootstrap-hcloud-ccm.tgz`   |
| `trust` | `ksail-bootstrap-gateway-api.yaml` |

The runner requires all three files if any entry is present. It copies and hashes
them in its private workspace before reading the provider token. It generates
`hetzner-bootstrap.json` from the signed bootstrap permit and passes the
directory and a separate `--bootstrap-asset-sha256` for each file to KSail.
The three archived asset pins come from the signed catalogue. The binding
pin comes from the rendered permit. Use a reviewed KSail release that
verifies those pins before provisioning. KSail reads the network and
protected snapshot by exact ID and stops on a missing or mismatched resource
before its first provider write. The server request uses those same IDs and
the cloud controller uses the network ID for node initialization. Cilium
handles pod routing and the cloud controller leaves the provider routes in
operator control. The online generation path remains available as break-glass.

These release files cover the chart and CRD fetches. The
[first-boot mirror](#serve-the-first-boot-images) supplies the container
images. Verify both together on a fresh isolated target.

The incident approver provides `bootstrap.json` and `bootstrap.sig` using
the same canonical JSON and RSA-PSS signature format as the restore
permit. Set `schema: 1`, `operation: "bootstrap_isolated"`, `target_id`,
`generation_sha256`, `not_before`, `expires_at`, `network_id`,
`network_cidr`, `gateway`, `image_id` and `max_nodes`. Use a window of
up to four hours. Use a preapproved network in a dedicated recovery
project, named after the target with the suffix `-network`, and a private
`10.x.y.0/24` outside the production range. The runner needs a private
route to that network and the target needs controlled egress through
the approved gateway. Pre-stage one protected, available x86 Talos
snapshot labeled for the exact target, release and schematic.
[Hetzner Cloud networks and project credentials](https://docs.hetzner.cloud/reference/cloud)

### Prepare a missing Talos snapshot

Reuse a protected snapshot when the private preparation receipt and fresh
provider readback agree on the image ID, project, target, Talos release and
schematic. For a target that can receive recovery secrets, require a prior
authenticated measurement of that exact snapshot. Measure an existing
protected snapshot when its receipt is missing. Prepare a new snapshot
when no suitable protected image is available. The provider operator
completes this work before scheduling a cold run.
It requires approval for the temporary server, snapshot storage and scoped
project access.

For media intended to prepare a snapshot, the release publisher acquires
`hcloud-amd64.raw.xz` for the committed Talos release and exact Image Factory
schematic. Review the acquisition and record its URL and digest. Include the
compressed bytes under their digest in the media and add an inventory entry
of kind `image` named `talos-hetzner-amd64.raw.xz` before signing the
generation. This binds the publisher's approved disk bytes to recovery media.
Detached signatures for raw disk assets require Enterprise Image Factory.
[Image Factory artifact verification](https://github.com/siderolabs/image-factory/blob/main/docs/api.md#signatures)

On the isolated operator host, preflight the exact signed generation. Use
the target, release and schematic from its validated private render and
an approved x86 seed type and location. The v1.4.0 uploader accepts CPX22
when CX23 is unavailable. Verify the approved `hcloud-upload-image` binary
digest and inject the project credential only into the operator process.
Run the preparation in the private operator session with tracing disabled.

```bash
set -euo pipefail
set +x
bash "$RUNNER_KIT/scripts/recovery-capsule.sh" preflight \
  "$TRUST" "$CANDIDATE" "$CUTOFF_UTC" "$GENERATION_SHA256" "$MEDIA"
seed_sha=$(jq -er '
  [.artifacts[] | select(.kind=="image" and .name=="talos-hetzner-amd64.raw.xz") | .sha256] |
  select(length==1) | .[0] | select(test("^[a-f0-9]{64}$"))
' "$CANDIDATE/platform-artifacts.json")
seed="$MEDIA/blobs/sha256/$seed_sha"
test "$(sha256sum <"$seed" | cut -d ' ' -f 1)" = "$seed_sha"
hcloud-upload-image upload --image-path "$seed" --format raw --compression xz \
  --server-type "$SEED_SERVER_TYPE" --location "$SEED_LOCATION" \
  --labels "ksail.io/cluster=$TARGET,ksail.io/talos-version=$TALOS_VERSION,ksail.io/talos-schematic=${SCHEMATIC:0:63},devantler.tech/dr-seed=${GENERATION_SHA256:0:32}"
```

Read back the uploaded image in the approved project. Enable delete
protection with `hcloud image enable-protection "$IMAGE_ID" delete` and
verify the resulting x86 snapshot, availability, protection and labels with
`hcloud image describe "$IMAGE_ID" --output json`. Check the approved
project for the exact run's snapshot, temporary server and SSH key with
the seed and target labels. After an interruption, confirm that the upload
and pending provider actions have stopped. Reconcile those resources and
the Primary IP inventory before retrying. The uploader's general cleanup
selects resources across the project with its shared creator label. Use
the exact resource IDs from the approved run for any cleanup.
[Pinned uploader options](https://raw.githubusercontent.com/apricote/hcloud-upload-image/v1.4.0/docs/reference/cli/hcloud-upload-image_upload.md)

The pinned uploader skips SSH host authentication during its Rescue
session. Use it only to transfer the public Talos seed. Before admitting
the snapshot for recovery secrets, measure a disposable clone of the
exact protected image. Approve the verification target and its costs
before provisioning it. Start the clone in Hetzner Rescue before its
Talos disk boots. Obtain the Rescue host's public key from the authenticated
Hetzner console for that clone. Pin the key in OpenSSH, require strict
host-key checking and disable forwarding. Keep the provider console and
Rescue authentication in the operator session.
[Uploader Rescue SSH setup](https://raw.githubusercontent.com/apricote/hcloud-upload-image/v1.4.0/hcloudimages/client.go#L278-L313) ·
[Hetzner VNC console](https://docs.hetzner.com/cloud/servers/getting-started/vnc-console/)

On the operator host, derive the expected uncompressed byte count and
SHA-256 from the authenticated compressed image verified above. In the
authenticated Rescue session, identify the clone's unmounted boot disk
and run the verifier from the signed kit against it.

```bash
# Operator host
set -euo pipefail
EXPECTED_RAW_BYTES=$(xz --robot --list -- "$seed" | awk '$1 == "totals" {print $5}')
EXPECTED_RAW_SHA256=$(xz -dc -- "$seed" | sha256sum)
EXPECTED_RAW_SHA256=${EXPECTED_RAW_SHA256%% *}

# Authenticated Rescue session with the expected values supplied by the operator
bash verify-recovery-seed-disk.sh "$CLONE_BOOT_DISK" "$EXPECTED_RAW_BYTES" "$EXPECTED_RAW_SHA256"
```

Require `HETZNER_SEED_BYTES=VERIFIED source=block_device`. The verifier
measures the image prefix and checks that every remaining disk byte is
zero. The private preparation receipt binds the approved project, snapshot
and clone IDs, Rescue host-key fingerprint, raw digest and measurement time.
The incident approver checks that receipt before issuing the existing
bootstrap permit for the measured snapshot ID. Reuse that protected ID on
subsequent runs while the signed generation and provider readback agree.
The measurement trusts the Hetzner control plane and Rescue image. Hetzner
Cloud lacks Secure Boot and TPM support.
[Hetzner Cloud server FAQ](https://docs.hetzner.com/cloud/servers/faq/)

### Authorize the image handoff

For the managed image handoff, set bootstrap `schema: 2` and add
`image_handoff: true`. The signed inventory must pin the image importer.
After binding the private target, the runner requests a fresh 45-minute
client certificate from that Talos control plane. Talos 1.13.12 requires
`os:admin` for image import. The runner verifies the new certificate's CA,
role, lifetime and key against the bootstrap session. It keeps the
certificate and key in private tmpfs for image staging and discards the
original bootstrap credentials before returning.
[Talos certificate management](https://docs.siderolabs.com/talos/v1.13/security/cert-management#using-control-plane-node) · [Talos 1.13.12 image role policy](https://raw.githubusercontent.com/siderolabs/talos/v1.13.12/internal/app/machined/pkg/system/services/machined.go)

### Connect a clean runner to the recovery network

Use the approved standalone WireGuard gateway in the isolated Hetzner
project. Give the runner and the authorized caller host distinct WireGuard
peers and tunnel addresses outside the node, pod, service and production
ranges. On the gateway, bind each peer's public key to its own tunnel `/32`.
On the caller, route only the runner's tunnel `/32` to the gateway peer.
Set that runner address in the pinned SSH client profile. On the runner,
route the approved recovery subnet and the caller's tunnel `/32` to the
gateway peer. Bind the SSH listener to the runner's tunnel address. The
gateway forwards TCP 2222 from the caller to the runner and preserves the
caller's tunnel source address. The pinned SSH host key and the short-lived
machine certificate still authenticate the trigger end to end.

Keep the WireGuard keys with their hosts in approved custody that delivers
them through root-only volatile credentials. Keep the caller's tunnel and
SSH signer under the caller host administrator's control. Pin the peer
public keys and gateway endpoint independently of Platform, OpenBao and
production WireGuard. Set `PersistentKeepalive = 25` on the runner's gateway
peer when the runner is behind the AWS NAT gateway. Establish that session
before admitting trigger traffic so the gateway can forward the first caller
request through the runner's outbound UDP mapping.
[WireGuard routing and peer configuration](https://www.wireguard.com/quickstart/)

Use the [dedicated gateway firewall example](examples/independent-recovery/recovery-gateway.nft)
with the approved addresses and interface names. Reserve and read back
the gateway server's private address as the provider default-route next
hop. Permit the runner's tunnel address to probe that private gateway
address with ICMP. Allow the worker group to open unprivileged ping
sockets on the runner. Enable IPv4 forwarding and permit runner-to-node TCP
50000 and 6443 through the tunnel. Translate those initiating connections
to the gateway's private address so Talos maintenance mode can reply
before its machine configuration adds a default route.

Serve DNS, NTP and the signed read-only registry on the runner's private
tunnel address. The example allows node-initiated access to those ports
and HTTPS egress only to the independently approved Hetzner API
addresses for the cloud controller. Resolve and verify that allowlist
again before the rehearsal. The gateway rules restrict its WireGuard port
to the approved runner and caller public egress addresses. Set both sources
in the gateway's provider firewall, and limit gateway administration to
its separately approved sources. Keep public ingress to the runner closed.
Keep public registries, inbound workload traffic, SMTP, and access to
AWS instance metadata unavailable from the target. The pinned `hcloud`
image reads Hetzner metadata over its own link-local network before the
machine configuration is applied. Include this node-local dependency in
the first-boot provider check, with no forwarding through the recovery
gateway.
[Hetzner virtual-network routing](https://docs.hetzner.com/networking/networks/technical-concepts/architecture/) · [Talos 1.13.12 Hetzner metadata client](https://github.com/siderolabs/talos/blob/v1.13.12/internal/app/machined/pkg/runtime/v1alpha1/platform/hcloud/metadata.go)

For this deployment, use bootstrap `schema: 3` with `image_handoff: true`
and sign three additional nonsecret fields. Set `runner_ip` to the tunnel
address, `runner_link` to its Linux WireGuard interface, and `talos_link`
to the private link name observed on the pinned image and target shape.
The runner checks the signed device, subnet route and gateway reachability
before it reads the provider credential. It adds the private node CIDR
and a default route via the provider subnet router, the first usable
address, to both Talos roles. It explicitly enables DHCPv4 on the signed
private interface so Talos keeps or renews its private lease after leaving
maintenance. The configured default route takes precedence over any DHCP
default route. The subnet router uses the approved
provider route to forward through the gateway server. Before issuing
Kubernetes credentials, the runner rechecks the route to every created
node and requires the API endpoint to be one of the returned control-plane
addresses. An unavailable link before creation returns
`bootstrap_link_unavailable` and can be retried with the same digest
after the link recovers. [Talos link routes](https://docs.siderolabs.com/talos/v1.13/reference/configuration/network/linkconfig) · [Talos DHCPv4](https://docs.siderolabs.com/talos/v1.13/reference/configuration/network/dhcpv4config)

When the provider cannot allocate the committed worker plan, the incident
approver can choose a replacement in the signed schema 3 permit after
approving stock and costs. For an authenticated source with CPX42 control
planes and CX43 workers, `server_profile: "cpx42-cpx42"` retains the CPX42
control planes and uses CPX42 workers. For a historical source with CX33
control planes and CX43 workers, `server_profile: "cpx32-cpx42"` selects
CPX32 control planes and CPX42 workers. Both substitutions retain the source
node's vCPU and RAM. Check storage layout on the larger CPX disks during the
rehearsal.
The runner reads back each server type before issuing restore credentials.
Omit the field to use the exact types from the authenticated source. An
unavailable type stops creation and requires provider inventory review
before another attempt. [Hetzner regular-performance plans](https://www.hetzner.com/cloud/regular-performance/)

Run the [gateway fixture](../../scripts/tests/test-recovery-gateway.sh)
on an isolated Linux test host with WireGuard, nftables, iproute2,
iputils, jq, curl, OpenSSH, OpenBSD netcat and systemd-socket-activate.
Run it with `sudo` from an unprivileged account with a login shell. The
fixture creates private namespaces and keeps the synthetic keys in private
memory-backed storage. It verifies the caller's pinned runner key and
short-lived signer, rejects an expired certificate, an unapproved principal,
a certificate for a different tunnel source and SSH forwarding, and checks
that the target cannot reach the trigger port. It disconnects and
replays the digest over SSH and checks that only one simulated provider
write occurred. CI repeats this test when the transport inputs change.
For provider acceptance, use the actual authorized caller runtime, machine
certificate and pinned runner host key. Send the first request after a
quiet period, then reconnect and send the same digest without installing a
new permit. Record the safe status and show that replay never starts a
second worker for the same stage.

```sh
sudo bash scripts/tests/test-recovery-gateway.sh
```

Enable `RECOVERY_HETZNER_CALLS_APPROVED=yes` in the fixed operator service
after approving the target, scope and spend. The supervised digest
request gives the native bootstrap worker only the operator's descriptor
4 as its token stream. The service checks
the exact network, route and snapshot before invoking native
`ksail cluster create`. It keeps the token in the service and its
provider subprocesses. KSail's Hetzner integration can also store the
project token in the target cluster for CCM. The dedicated project and
credential must be scoped and approved before running this stage.

`RECOVERY_BOOTSTRAP=STAGED` means the provider reported the expected
running private nodes and the runner read back the Kubernetes identity.
For a private routed target, the runner also compares the authenticated
Kubernetes Node list with the Hetzner inventory. Every expected server ID
must appear once with its matching private IP and a Ready condition. Nodes
that are being deleted or report an external IP stop the handoff before
credential issuance. Verify pod DNS and cross-node service traffic in the
live rehearsal as separate checks.
[Hetzner private Node addresses](https://github.com/hetznercloud/hcloud-cloud-controller-manager/blob/v1.37.0/docs/explanation/private-networks.md) · [Kubernetes Node status](https://kubernetes.io/docs/reference/node/node-status/)

The runner publishes only the status. Bootstrap issues the two short-lived
identities and deletes the native admin kubeconfig and Talos client
configuration before publishing the owner-only tmpfs handoff. Its
`target.json` supplies the endpoint, fresh CA and UID for the restore
permit. The worker persists the binding before publishing the handoff so
the dispatcher can recover a lost completion acknowledgement from the
matching handoff and journal. An interruption before publication still
requires operator review. Worker stages enforce credential expiry. On an
operator abort, preserve the durable journal and clear the associated
volatile handoff after the worker exits. A repeat with the same signed plan
and intact binding returns the recorded status without another provider call.

If bootstrap itself is interrupted or cannot verify the result, stop
automatic retries at `operator_review_required`. The worker records
`state/bootstrap/provider-servers.json` in the private durable journal when
Hetzner returns a bound server inventory during the signed window. Bootstrap
reserves time to stop the create process and query the server list before
the permit expires. The receipt includes the generation and permit digests,
approved network and snapshot IDs, native
result, observation time and sorted server IDs and roles. A partial create can
produce this receipt. Loss of the runner or provider access may leave only the
intent journal. A receipt with zero observed servers is a point-in-time read.

From the approved operator session, compare the journal digests with the
exact signed attempt. Read the network and protected snapshot by their
approved IDs. Re-list the target in its approved isolated project and read
each recorded server ID directly. Match the current ownership labels, source
image and network attachment before proposing any deletion. Also inspect the
target's firewall and placement group and identify which resources were
created for this attempt. Record any mismatch or missing receipt for operator
review and retain the evidence in the private operator record.

Preserve the journal and keep the approved network and snapshot available.
If the target cannot be independently verified, the incident approver can
authorize a fresh isolated target under a fresh permit. An operator must
separately authorize cleanup by exact resource ID. Use targeted provider
operations for the approved resources and verify their absence by ID. Keep
the pre-staged network and protected snapshot available for another run.
The native KSail cluster deletion path also selects supporting resources
and snapshots by cluster labels, so use the reviewed per-ID cleanup plan.
The runner performs no automatic teardown. Gateway probing checks the runner's
private route. Rehearse traffic in both directions and verify the gateway
filtering with the actual provider network.

The local bootstrap fixture exercises the signed plan and native invocation
boundary with synthetic provider commands. It uses real synthetic key pairs
and signed short-lived certificates, checks the two role bindings, and
holds an attempt when the returned CSR UID changes. The first approved rehearsal
must prove the native KSail release uses the pre-staged snapshot, reaches
the private APIs, keeps the nodes private, and retrieves bootstrap images
through the approved egress path. It must also read both identities back
from the real Kubernetes API server on Talos after it issues the certificates.
A GitHub-independent image and chart readback remains required before
enabling restore.

## Prepare encrypted restore storage

The cold target starts without the production storage controllers. For the
isolated restore, one approved worker can use a dedicated empty non-system
disk with two Talos LUKS2 user volumes. Talos derives the keys from the node
and binds them to its STATE partition. The two Kubernetes local volumes
retain their data and schedule the restore Pods on that exact worker. The
data follows that worker. Promotion to redundant serving storage requires
its own rehearsal and approval. [Talos encrypted user volumes](https://docs.siderolabs.com/talos/v1.13/configure-your-talos-cluster/storage-and-disk-management/disk-management/user) · [Kubernetes local volumes](https://kubernetes.io/docs/concepts/storage/volumes/#local)

Provide a canonical JSON storage plan with `schema: 1`, `target_id`,
`node_name`, `node_uid`, its private `node_ip`, the worker's stable
`disk_by_id`, whole-GiB `openbao_gib` and `mail_gib`, and the approved
digest references `openbao_image` and `mail_image`. The worker and disk
need separate provisioning or use approval. Measure the capacity for the
expanded Raft snapshot, restored database and audit log to coexist on the
encrypted OpenBao volume. The restore Pod keeps its root filesystem read-only
and mounts an audit subdirectory at the file-audit path used by the restored
database. Size the mail volume for the encrypted Kopia archive, working
repository and recovered store to coexist. Allow filesystem overhead. Use the
private bootstrap's target descriptor and an approved worker on its private
subnet.
[OpenBao Raft snapshot temporary files](https://github.com/openbao/openbao/blob/v2.7.3/internal/physical/raft/snapshot/snapshot.go#L300).

For the managed handoff, install the plan as `storage-plan.json` in the
runner directory. Use `schema: 2` in the signed image permit and add
`storage_plan_sha256` with the hash of the exact canonical plan bytes.
Authorize only the selected isolated disk and its two volumes. The same
approval permits loading both signed images. Include the exact
`kubectl`, `talosctl` and `yq` tool digests and both image digests in the
authenticated generation inventory.

On the next digest request, the runner verifies that the target claims
and partition configuration are unused and that Talos reports the
approved disk as distinct from the system disk, free of partitions and
filesystem signatures, and large enough for both volumes.
The runner records its intent before it applies the two volume documents
to the active Talos configuration without rebooting. It checks both
encrypted mounts before creating the Kubernetes storage class, namespaces
and prebound claims. The agent receives only the stage result.
[Talos user volume configuration](https://docs.siderolabs.com/talos/v1.13/configure-your-talos-cluster/storage-and-disk-management/disk-management/user#create-user-volumes)

The runner keeps the two readbacks in `state/storage/bindings.json` and
binds that file's digest in the image receipt. The incident approver reads
the exact binding digests from the runner before signing the restore
permit.

```sh
jq -cjS '.openbao' "$RUNNER/state/storage/bindings.json" | sha256sum
jq -cjS '.mail' "$RUNNER/state/storage/bindings.json" | sha256sum
```

An interrupted preparation with a recorded intent can repeat the
readback. If either mount or claim is missing or differs, the runner
reports `operator_review_required` and leaves the target as it found it.
Use the isolated operator route to inspect and finish the exact approved
resources, then repeat the digest request to verify and record them.
Keep the intent receipt with the target for the entire incident.

### Prepare or inspect storage from the operator session

```sh
bash scripts/recovery-local-storage.sh render "$STORAGE_PLAN" > "$WORKSPACE/storage.json"
jq -c '.talos[]' "$WORKSPACE/storage.json" |
  awk '{ print "---"; print }' > "$WORKSPACE/restore-volumes.yaml"
jq -c '.kubernetes' "$WORKSPACE/storage.json" > "$WORKSPACE/restore-claims.json"
```

The authorized Talos operator reviews the two bounded partition requests
and applies them only to the selected empty disk on the isolated worker.
Managed preparation checks that Talos reports a hardware UUID suitable for
its node-derived encryption key before it journals or modifies the disk.
After Talos mounts both filesystems, the authorized Kubernetes operator
creates the two namespaces, dedicated storage class, and prebound PV and
PVC pairs from the rendered List. Keep the existing route for admitting
approved encrypted claims from another source.

Include the exact `kubectl`, `talosctl` and `yq` tool digests and both image
digests in the authenticated generation inventory. Use approved direct
read-only Talos and Kubernetes certificate credentials on private,
owner-only Linux tmpfs. The kubeconfig must contain the admitted API
endpoint and embedded certificate, key and CA. Use the target ID as the
Talos context name. The readback requests Talos directly on the selected
worker. Run it from the independent operator session.

```sh
bash scripts/recovery-local-storage.sh inspect "$STORAGE_PLAN" "$TARGET_JSON" \
  "$TRUST" "$CANDIDATE" "$GENERATION_SHA256" "$KUBECONFIG" "$TALOSCONFIG" > "$WORKSPACE/claim-bindings.json"
jq -cjS '.openbao' "$WORKSPACE/claim-bindings.json" > "$WORKSPACE/openbao-storage.json"
jq -cjS '.mail' "$WORKSPACE/claim-bindings.json" > "$WORKSPACE/mail-storage.json"
```

The inspector compares the Kubernetes CA and cluster UID, worker identity
and OS architecture. It requires two distinct mounted LUKS2 partitions
on the selected disk, excludes the system disk, and checks that both
restore directories are empty and both namespaces have no Pods or
Services. It verifies both PV and
PVC UIDs, storage capacity, affinity and retention policy before emitting
the bindings. The incident approver signs the existing restore permit
over the two exact descriptor digests. The production Flux root stays
suspended throughout this preparation.

The production Flux graph runs from `bootstrap` through controllers,
infrastructure, infrastructure tenants and services to apps. The controller
and infrastructure layers include production storage and credentialed
provider reconcilers. The services layer includes the serving mail release.
Application tests and operations also follow those layers. Rehearse the
normal controller and application reconciliation on the isolated target
under its own provider and traffic approvals before using the production
graph for promotion. [Flux Kustomization dependencies](https://fluxcd.io/flux/components/kustomize/kustomizations/#dependencies)

## Stage the signed restore images

For the local Talos storage profile, put the exact OpenBao and Stalwart
OCI image indexes and every referenced manifest, config and layer in the
approved recovery media. The signed artifact catalogue must bind each
repository name to its root digest and include every referenced blob digest.
It must also pin the Linux `recovery-image-import` binary built from
`./scripts/recovery-image-import`. The importer constructs an OCI archive from
those bytes, verifies the complete graph, and asks Talos to import and unpack
the images into its Kubernetes containerd runtime. The runtime must report the
exact `repository@sha256:…` names and digests before setup can continue.
[OCI image layout](https://github.com/opencontainers/image-spec/blob/main/image-layout.md) · [Talos image service](https://raw.githubusercontent.com/siderolabs/talos/v1.13.12/internal/app/images/images.go)

The incident approver signs canonical `images.json` as `images.sig` using
the same RSA-PSS parameters as the restore permit. Use `schema` 1 for
externally prepared storage or `schema` 2 with `storage_plan_sha256` for
managed storage. Both use `operation` `import_recovery_images`, the selected `target_id`,
`target_config_sha256`, `generation_sha256`, `node_name`, `node_uid`,
`node_ip`, and `architecture`. Also bind `talos_ca_sha256` to the SHA-256
of the decoded Talos CA PEM, provide the sorted distinct digest-qualified
`image_refs`, and set the UTC `not_before` and `expires_at` window to at
most four hours. Keep the plan, signature and pinned independent
approver public key, `approver.pem`, in the runner directory.

For managed staging, read the private target descriptor and the public
CA digest and expiry from the runner's bootstrap handoff, in
`target.json` and `image-api/lease.json`. Approve the exact worker and
images. Publish the signed image permit before the 45-minute credential
expires and install the administrator-owned `approve-images` marker.
On the next digest request, the runner reuses its short-lived
Kubernetes worker identity to verify the target and invokes native
Talos import. It durably records the receipt and deletes the Talos
credential before returning. Repeating the request verifies the receipt
and live worker without another import. If the restore permit and AWS
approval are already present, the same request can proceed to restore.

If the lease expires or imagery needs restaging, the independent operator
can use the explicit stage command with the approved target descriptor at
`$RUNNER/target.json`, a Kubernetes credential that can read the target
namespace and Node, and an approved short-lived Talos client configuration.
Keep both credentials in private runner tmpfs on the independent host.

```sh
RECOVERY_IMAGE_IMPORT_APPROVED=yes bash scripts/stage-recovery-images.sh \
  "$TRUST" "$CANDIDATE" "$GENERATION_SHA256" "$BOOTSTRAP_MEDIA" \
  "$RUNNER" "$KUBECONFIG" "$TALOSCONFIG"
```

The command can repeat the exact approved import if staging was interrupted.
It fails on a conflicting reference and records the worker UID, admitted
target, generation and cached digest references. Before decrypting the
capsule, the recovery worker checks that receipt against the live Node and
both restore bindings when the signed local profile includes the importer.
The two restore Pods use `imagePullPolicy: Never` in this profile. If the
worker was replaced or the runtime cleaned its image cache, repeat
authorized image staging before restoring. Talos installation, Kubernetes
components and Flux still require their separately prepared bootstrap media
and independently reachable mirror.

## Generation preparation

Use a Linux recovery host with Bash, GNU coreutils, jq and OpenSSL. The cloud
steps also need AWS CLI v2 and age. Keep trust and candidate files in separate
owner-only directories. The independent approver distributes the settings,
signer public key and accepted manifest digest outside the backup store.

### Check the published generation's age

From the independent runner, use the signed generation and its small source
records to assess the age of the older of the OpenBao snapshot and the mail
volume backup. The check uses the runner's UTC clock and the approved
`max_age_seconds` in the recovery settings.

```sh
bash scripts/recovery-capsule.sh assess-freshness "$TRUST" "$CANDIDATE" "$GENERATION_SHA256"
```

The output includes the verified generation digest, oldest backup time,
observed age and limit. `backup_stale` exits with an error so the publisher or
operator can detect that the next generation is overdue. A bad signature,
changed record or future backup time refuses assessment. The check reads no
backup payloads and makes no provider calls. Use the full preflight and
provider rehearsal to verify that the stored bytes are recoverable.

On the independent runner, the kit's optional `platform-recovery-freshness.timer`
runs the same check every 15 minutes, in UTC. Give the worker access to a
local mode-`0700` directory that it owns. This can be the retained candidate or
a directory containing only `generation.json`, `generation.sig`,
`platform-artifacts.json`, `openbao-lock-list.json`, `mail-backup.json` and
`mail-volume.json` from that exact generation. The check uses the existing
approved `/var/lib/platform-recovery/incident/trust` directory. Put only the
candidate path and accepted checkpoint digest in the root-owned
`/etc/platform-recovery/freshness.env` file.

```ini
RECOVERY_FRESHNESS_CANDIDATE=/var/lib/platform-recovery/freshness/generation
RECOVERY_FRESHNESS_SHA256=<accepted-manifest-sha256>
```

Install the file for the approved generation, then start the service once and
inspect its journal before enabling the timer. Refresh the metadata and the
pinned digest when the checkpoint approver advances the generation. The
service has a private network namespace, a read-only filesystem view, and no
access to the runner's credential directory. A missing, stale or
unauthenticated generation fails the service. Check the service result and
the age of its last successful run from monitoring that survives Platform
loss. The timer writes to the host journal. Wire alert delivery through the
approved independent monitoring path before relying on it.

```sh
systemctl daemon-reload
systemctl start platform-recovery-freshness.service
journalctl -u platform-recovery-freshness.service -n 10 --no-pager
systemctl enable --now platform-recovery-freshness.timer
```

### Collect the native backups

Run collection before an outage while the approved backup inputs are
available. Use a dedicated publisher account on the recovery host.
Prepare the ciphertext capsule and the reviewed artifact inventory in the
private inputs directory. Preserve the matching boot media and the
exact Velero-compatible Kopia binary recorded as the `kopia` tool in
that inventory.

The approved source plan uses `schema: 1` and the following fields.

| Field                                               | Value                                                                                                  |
|-----------------------------------------------------|--------------------------------------------------------------------------------------------------------|
| `endpoint`, `bucket`, `velero_prefix`               | Approved R2 endpoint, recovery bucket and Velero storage prefix ending in `/`                          |
| `openbao_snapshot`, `mail_backup`, `mail_claim_uid` | Exact original snapshot object, completed native Velero backup name and expected serving claim UID     |
| `cutoff_utc`, `approval_expires_utc`                | Nonsecret backup selection cutoff and collection approval expiration, in UTC YYYY-MM-DDTHH:MM:SSZ form |
| `package_id`, `openbao_version`, `stalwart_version` | Existing capsule context identifier and compatible restore versions                                    |
| `max_snapshot_bytes`, `max_repository_bytes`        | Approved maximum Raft snapshot size and local Kopia copy/archive size                                  |

After provider and cost approval, let the approved credential broker deliver
a temporary R2 read delegation and the existing Kopia password over descriptor
4. The private JSON handoff has `access_key_id`, `secret_access_key`,
`session_token`, `expires_utc` and `kopia_password`. Keep it on owner-only
tmpfs and remove it after the collector exits. Scope the delegation to the
selected snapshot, the lock inventory and copies, the two Velero receipt
objects for the selected backup, and the one mail Kopia repository prefix.
The collection needs a complete encrypted repository read and enough
local scratch space for the repository copy and archive.
[Cloudflare R2 temporary read delegations](https://developers.cloudflare.com/r2/api/s3/temporary-credentials/)

```sh
RECOVERY_SOURCE_READ_APPROVED=yes bash scripts/collect-recovery-source.sh \
  "$TRUST" "$PRIVATE_INPUTS" "$SOURCE_PLAN" "$BOOTSTRAP_MEDIA" "$VOLATILE_PARENT" \
  "$NEW_CANDIDATE" 4<"$PRIVATE_SOURCE_LEASE"
```

The collector conditions each individual backup-object read on the
metadata it observed. It checks the complete lock inventory again
before accepting the selected pair. It projects the native Velero
backup and volume receipts to the fields needed by recovery, and
requires one completed volume backup for the approved serving claim.
Kopia copies the encrypted repository from a read-only connection.
The collector opens the local copy read-only and verifies all files of
the exact manifest ID named in the receipt. It then uses the existing
assembler to publish a complete unsigned candidate at the new path.
`RECOVERY_SOURCE=AWAITING_GENERATION_SIGNATURE` is the handoff to the
independent signer and checkpoint approver.
[Velero backup object layout](https://github.com/velero-io/velero/blob/v1.18.4/pkg/persistence/object_store_layout.go) · [Kopia snapshot verification](https://kopia.io/docs/reference/command-line/common/snapshot-verify/)

### Assemble previously collected inputs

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

### Publish the independently held archive

Publish the closed generation and its media outside Cloudflare under
`generations/<generation-sha256>/candidate/` and
`generations/<generation-sha256>/media/` in the approved versioned S3
archive. Keep the existing R2 copy and recovery bucket available. Use a
separately administered archive with COMPLIANCE retention on every
approved version. The AWS rehearsal archive uses a customer-managed S3
storage key and a dedicated access-log destination. The storage key and
the recovery capsule key have separate grants. Retain the independent
encrypted copy outside AWS for a KMS or S3 outage.
[S3 Object Lock and versioning](https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-lock.html) · [S3 KMS encryption](https://docs.aws.amazon.com/AmazonS3/latest/userguide/UsingKMSEncryption.html)

Use the approved independent publisher host and temporary AWS role.
Its administrator supplies an owner-only publication plan. The
nonsecret plan uses `schema: 1` and the following fields.

| Field                                   | Value                                                             |
|-----------------------------------------|-------------------------------------------------------------------|
| `generation_sha256`                     | Exact signed checkpoint digest to publish                         |
| `bucket`, `bucket_owner`, `region`      | Approved dedicated archive location                               |
| `publisher_role_arn`, `reader_role_arn` | Separate publication and recovery read roles                      |
| `storage_key_arn`                       | Exact regional storage key ARN for an approved SSE-KMS archive    |
| `approval_expires_utc`                  | Publication cutoff in UTC YYYY-MM-DDTHH:MM:SSZ form               |
| `minimum_retention_utc`                 | Earliest acceptable expiration of every version, in the same form |
| `max_total_bytes`                       | Approved bound on the generation's ciphertext and media bytes     |

After provider and cost approval, run the publisher with the already
signed candidate, independently trusted checkpoint and complete media.
The publisher assumes its dedicated role from the approved EC2 instance
profile through IMDSv2 and sets the exact digest as its STS source
identity. The archive policy binds the session to that generation's
prefix, so one reviewed policy works for later signed generations. The
trusted host verifies the independently signed digest before requesting
its session. AWS enforces the prefix for the digest the host presents.
The short-lived credentials stay on private tmpfs and renew for the
same scope during a long transfer. The owner-only receipt
directory needs enough disk space for the largest artifact and one
multipart chunk. The publisher checks the inventory and the archive
bucket's default COMPLIANCE retention before writing.
[AWS STS source identity](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_credentials_temp_control-access_monitor.html)

For the AWS rehearsal archive, include `storage_key_arn`. The publisher
requests that key for single and multipart uploads, disables S3 Bucket
Keys, and checks the exact key ID and encryption mode on the pinned version
before returning its receipt. An already authorized SSE-S3 archive uses the
same publication plan without the storage key.

```sh
RECOVERY_ARCHIVE_PUBLISH_APPROVED=yes bash scripts/publish-recovery-archive.sh \
  "$TRUST" "$CANDIDATE" "$CUTOFF_UTC" "$BOOTSTRAP_MEDIA" "$PUBLISH_PLAN" \
  "$VOLATILE_PARENT" "$ARCHIVE_RECEIPT_DIR"
```

The publisher uses a conditional write for each new object, including
completion of multipart uploads. If the connection drops, repeat the
same command. It verifies already present versions before using them.
It refuses a conflicting or unretained version. The next request can
retry an aborted multipart upload. The approved bucket lifecycle
handles abandoned parts after a host failure.

The publisher reads each exact version back and checks its length,
SHA-256, server-side encryption and remaining COMPLIANCE retention.
`RECOVERY_ARCHIVE_PUBLISH=AWAITING_SIGNATURE` means these checks passed
and the canonical `archive.json` is ready for independent review.
The archive custodian verifies the evidence before approval. The
independent signer signs `archive.json` as `archive.sig` using the
same signature format and key as the generation. Deliver both files
with the independently distributed trust directory.
[Conditional writes including multipart transfers](https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes.html)

### Acquire the independently held archive

The signed index uses `schema: 1` and these fields.

| Field                              | Value                                                                                       |
|------------------------------------|---------------------------------------------------------------------------------------------|
| `generation_sha256`                | Exact digest in the independently distributed checkpoint                                    |
| `bucket`, `bucket_owner`, `region` | Approved S3 bucket, its expected owner account and region                                   |
| `reader_role_arn`                  | Role that reads specific versions in the prefix tied to its STS source identity             |
| `objects`                          | Map from each runner-relative file path to its `bytes`, `sha256` and opaque S3 `version_id` |

Include every candidate file, `media/platform-source.tar` and exactly
the catalogued `media/blobs/sha256/<sha256>` objects. Publish no local
credential cache or unwrapped secret in either copy. The archive role
needs `s3:GetObjectVersion` for the one generation prefix. Keep
publication, retention administration, archive read and KMS decryption
authority distinct. [AWS archive and KMS policy draft](https://github.com/devantler-tech/aws/pull/136)

For managed retrieval, leave the fixed local candidate and media paths
absent on the runner. Allocate persistent disk space for the approved
archive bytes. After approving the reads and their cost, install
`/etc/platform-recovery/approve-archive` as a root-owned empty file with
mode `0644`. The usual digest request fetches only exact versions from
the expected bucket owner using a temporary archive role session.
The runner matches the independent checkpoint and verifies the archive
signature before assuming the role with the requested digest as its
source identity. It verifies the signed
generation and catalog before fetching the payloads, and atomically
publishes the fully verified cache under `runner/archive/<digest>`.
After a transport failure the runner reuses verified files and resumes
large objects at the last complete 64 MiB range of the pinned version.
Allow for those range requests and one additional range of disk space in
the read approval. Before assuming the archive reader role, the runner
checks the minimum disk space required by the signed archive index,
accounting for space already occupied by its partial cache. It also checks
space before each range read. If a request returns
`archive_storage_unavailable`, free or expand the archive filesystem and
retry the same digest with the partial cache in place. Size the runner
separately for the private registry, staged tools and restored data.
The runner checks the signed digest of the complete
object before using it. It discards the partial object if the digest
differs so the next request can start that object again. A complete cache
can serve subsequent requests while S3 is unavailable. The archive read
marker confers no restore or decryption approval.

An operator can still place the verified candidate and media at the fixed
local paths from the approved R2 copy or independent media. The
dispatcher uses that staged candidate when present. During an AWS outage
without a cached copy, use that direct route and the existing independent
Age custody procedure.

## Stage Flux with workload reconciliation suspended

Render the Platform-pinned Flux Operator chart for `flux-system` with
CRDs included, test hooks skipped, and `web.enabled=false`. Use the
reviewed chart already preserved with the generation. The private
read-only mirror must serve the approved root OCI artifact, its Cosign
signature, and the five controller and operator images by digest. Keep
the mirror address, private name resolution and TLS trust usable from a
cold target during the provider outages in scope. Create
`images.json` with keys `flux-operator`, `source-controller`,
`kustomize-controller`, `helm-controller` and `notification-controller`.
Each value is the exact mirrored `repository@sha256:…` reference.

For the independent path, publish the signature on the exact mirror digest
while the approved signing service is available. Use a Cosign-compatible
signer in approved custody and export only its public key. An empty Cosign
signing configuration uses the selected key without contacting the public
Sigstore services. Set `PLATFORM_MANIFEST_DIGEST` to the exact
`sha256:…` deployed and admitted into the generation. Read back the
signature on the mirror reference before signing the new generation.
[Cosign signing configuration](https://docs.sigstore.dev/cosign/system_config/custom_components/)

```sh
REF="${APPROVED_OCI_MIRROR#oci://}@$PLATFORM_MANIFEST_DIGEST"
cosign signing-config create --out recovery-signing.json
cosign public-key --key "$APPROVED_RECOVERY_SIGNER" > recovery-source.pub
cosign sign --key "$APPROVED_RECOVERY_SIGNER" --signing-config recovery-signing.json "$REF"
cosign verify --key recovery-source.pub --insecure-ignore-tlog "$REF" >/dev/null
```

```sh
helm template flux-operator "$REVIEWED_OPERATOR_CHART" --namespace flux-system \
  --include-crds --skip-tests --set web.enabled=false > recovery-operator.yaml
bash scripts/package-recovery-flux.sh recovery-operator.yaml "$APPROVED_OCI_MIRROR" \
  images.json recovery-source.pub > flux-bootstrap.json
```

Add `flux-bootstrap.json` to the immutable artifact inventory with kind
`trust` and that exact name. Record each approved image under kind
`image`, with the full mirrored repository, without its `@digest`, as
the name. Record the pinned `kubectl` binary as a `tool`. The backup
generation's independent signature binds these inputs, the public key
and the root digest. The runner reads the operator resources from the
archived package and uses the Flux distribution embedded in the pinned
operator image. The schema 1 package with the production OIDC policy
remains available for generations prepared under that policy.

The executor checks this media before calling KMS. Once it records the
restore attempt, it rechecks the cluster UID and installs an admission
policy that permits only the explicitly suspended root Kustomization.
It installs the native Flux Operator and creates a controller-only
FluxInstance with the signed source and suspension patches. It waits for the
CRDs and verifies that the workload controllers have zero replicas. After
server dry runs prove the admission hold, the runner adds the source sync
only if the FluxInstance UID and spec still match the checked instance.
The root references the approved digest.
For key-based verification, the runner installs the archived public key
as an immutable object in the recovery namespace. It checks the live key
and the exact source reference on readback. The stage requires
`Ready` and `SourceVerified` for the current source generation, checks
that the root is suspended and has no applied revision, and proves that
the live root still rejects an unsuspend dry run. The executor begins
OpenBao and mail recovery after those checks pass. An unexpected API or
digest result holds the attempt for inspection.

This stage grants no workload activation. A separate approval and
validated isolation controls are required before lifting the hold.
The first live rehearsal must exercise the independent mirror, private
resolver, TLS trust and provider network policy with public signing and
registry endpoints unavailable.

[Flux digest references](https://fluxcd.io/flux/components/source/ocirepositories/#digest-example) · [FluxInstance customization](https://fluxoperator.dev/docs/instance/customization/) · [Kubernetes admission policy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/)

## Bring up an approved private workload batch

After `restored_held`, the same digest-only request can start a separately
approved batch of native, stateless Deployments. Fix the activation mode in
the independent runner's authenticated service configuration.

```sh
printf '%s\n' "$GENERATION_SHA256" |
  bash scripts/recovery-request.sh "$TRUST" "$CANDIDATE" "$CUTOFF_UTC" "$BOOTSTRAP_MEDIA" "$RUNNER" --activate-private
```

For the first canary, use the [Platform Whoami HelmRelease](../../k8s/bases/apps/whoami/helm-release.yaml)
and the exact chart preserved in the generation. Render it with native Helm
and review the Deployment projection. Give it a matching Kubernetes selector
and Pod label keyed by `app.kubernetes.io/name`, a fixed replica count, its
declared app port and an HTTP readiness probe. Pin the approved mirrored OCI
repository and digest. Set `imagePullPolicy: Never` and stage the image in the
target runtime before activation. Use an unprivileged user, `RuntimeDefault`,
a read-only root filesystem and no service-account token, service links,
environment entries or mounts. Put only the Deployment in a Kubernetes
`v1/List` in the `platform-recovery-workloads` namespace. Archive the
batch as `trust:private-workloads.json` and [the reviewed private boundary](../../scripts/private-recovery-boundary.json)
as `trust:private-recovery-boundary.json` in the signed inventory. Include
an `image` entry for each referenced image. Keep Service, route and
provider resources outside the batch. A generation with both trust
artifacts enables certificate staging during authorized restore. The
executor refuses an incomplete profile before decryption.

After both data restores and the suspended Flux readback, the isolated
worker creates the private boundary and renders two scoped grants with
`scripts/render-private-recovery-rbac.sh`. The native CSR signer issues
separate three-hour client certificates with CNs `<target_id>-activator`
and `<target_id>-rollback`, each without an organization claim. The worker
verifies each returned CSR UID and certificate identity and reads back the
fresh private namespace using both identities. The runner stages the
verified pairs on private tmpfs and removes its restore-worker credential
before reporting `restored_held`. The activator can create and observe
Deployments. The rollback identity can read the Deployment and Pod state
and update the scale subresource for the exact signed Deployment names.
[Kubernetes client certificates](https://kubernetes.io/docs/tasks/tls/certificate-issue-client-csr/)

The independent approver reads the nonsecret `handoff.json` under
`bootstrap-<target_id>/private-api/activator/` for the expected namespace
UID and certificate expiry. The rollback handoff is in `private-api/rollback/`
on the same private tmpfs. The supervisor expires and removes each private
handoff on schedule or on abort. The runner rechecks the UID and actual
certificate expiry before either operation.

The incident approver reads back the private namespace UID, the gateway and
network fence, and the admission and role grants. The runtime checks the
declared fence. Before authorizing the first real attempt, independently
probe denied ingress and egress and prohibited Pod admission from the same
enforcement domain. Capture that evidence with the approval. A Kubernetes
NetworkPolicy depends on CNI enforcement and permits traffic allowed by
other applicable policies. [Kubernetes NetworkPolicies](https://kubernetes.io/docs/concepts/services-networking/network-policies/) · [Pod Security Standards](https://kubernetes.io/docs/concepts/security/pod-security-standards/)

Sign canonical `activation.json` as `activation.sig` using the restore
permit format and incident approver. Include exactly `schema: 1`,
`operation: "activate_private"`, `target_id`, `target_config_sha256`,
`generation_sha256`, `restored_receipt_sha256`, `namespace_uid`,
`boundary_sha256`, `workloads_sha256`, `not_before` and `expires_at`.
Use UTC and a window up to four hours. Hash the exact checked-in boundary
file, stored schema 2 restore receipt and signed workload bytes. The
certificate expiry may shorten this window.

The runner checks that the original Flux root is still suspended and has
never applied a revision. It checks the fence and empty namespace, runs
server admission dry-run, checks the fence again, and journals the attempt
before consuming the credential and creating the approved Deployment
objects. It annotates each Deployment with the exact activation permit
digest for later ownership proof. It waits for the rollout and checks the approved image digests,
replica counts and private fence again. `private_workloads_ready` records
only readiness of this batch. The runner preserves the Flux hold and public
cutover hold. An exact completed retry returns the prior receipt without a
new activation or KMS call.

The local fixture covers scoped CSR creation and replacement rejection,
permit binding, stale handoff and fence rejection, workload shape, rollout
readback and replay. Real Talos certificate issuance, live admission and
CNI enforcement and the rest of the Platform workloads require separate
proof.

## Stop a private workload batch

The incident approver can authorize rollback of a completed or interrupted
private rollout. Use the same digest-only request from the independent runner.

```sh
printf '%s\n' "$GENERATION_SHA256" |
  bash scripts/recovery-request.sh "$TRUST" "$CANDIDATE" "$CUTOFF_UTC" "$BOOTSTRAP_MEDIA" "$RUNNER" --rollback-private
```

Sign canonical `rollback.json` as `rollback.sig` using the restore permit
format. Include exactly `schema: 1`, `operation: "rollback_private"`,
`generation_sha256`, `target_id`, `target_config_sha256`,
`activation_receipt_sha256`, `namespace_uid`, `not_before` and
`expires_at`. Hash the exact activation journal, whether its status is
`running` or `private_workloads_ready`. Use the intended target UID and
the current rollback handoff. Use UTC and a window up to four hours.
The certificate's earlier expiration takes precedence.

The runner verifies that the Flux root is still suspended. It verifies
the signed workload names against the live activation annotation and
journals the Deployment UIDs before the first scale operation. It scales
only that set to zero with resource-version and replica-count preconditions.
The readiness check confirms that every Deployment controller observed
its zero target and that the private namespace has no Pods. The independent
rollback works if the workload network policy has drifted and the API
identity, workload ownership and Flux hold are still provable. The
runner uses the signed generation metadata and cached workload batch
directly. The Kopia archive, OpenBao snapshot and full mirror can be
unavailable during this step. The
receipt `private_workloads_stopped` keeps the recovery data and root hold
in place. [Kubernetes scale preconditions](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_scale/)

On an interrupted rollback, repeat the same signed request while it and
its certificate are valid. The runner compares the journaled UIDs and
skips already stopped Deployments. A replaced Deployment requires operator
review. After a successful rollback, requests for that activation remain
held. A matching retry removes any leftover rollback handoff before returning
the prior receipt, even after the operator withdraws the rollback permit. If the
credential expires or the original target cannot be proven, use the
independently authorized [break-glass runbook](runbook.md). Preserve the
restore and activation journals for that decision.

Before rollout, rehearse rollback on the authorized isolated target.
Capture both journals, the zero-Pod readback and fresh OpenBao and
mailbox readbacks. Exercise early rollout interruption and a lost scale
response. Show that an expired runner credential still leaves an operable
independent break-glass path.

## Candidate inputs

| Source input                               | Required content                                                                                                                                                                                                                                                    |
|--------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `capsule.kms`                              | KMS-encrypted package of the two existing Age identities                                                                                                                                                                                                            |
| `openbao-snapshots/` and `openbao-unseal/` | The selected original snapshot and the lock identified in the complete listing, kept under their original relative names                                                                                                                                            |
| `openbao-lock-list.json`                   | Complete S3 listing with `Contents[].Key` and no outstanding continuation token                                                                                                                                                                                     |
| `mail-backup.json`, `mail-volume.json`     | Native completed Velero Backup and matching PodVolumeBackup for the serving mail claim                                                                                                                                                                              |
| `kopia-repository.tar`                     | Stable, complete copy of the encrypted Kopia repository containing the selected snapshot                                                                                                                                                                            |
| `platform-artifacts.json`                  | Reviewed artifact inventory with `schema`, `git_commit`, `root_manifest_digest`, `source_bundle_sha256`, and `artifacts` entries of `{kind,name,sha256}`. Include the root OCI as an `oci` entry. Supported kinds are `oci`, `image`, `chart`, `tool`, and `trust`. |

Use the [settings example](examples/independent-recovery/settings.example.json)
and canonicalize real settings using `jq -cjS .`. The
[generation example](examples/independent-recovery/generation.example.json)
documents the generated schema. The source copy must already be stable and
complete. Kopia repository consistency and a source-to-mirror artifact
readback are producer acceptance checks.

Use distinct SOPS and OpenBao recipients. New OpenBao locks use the current
post-quantum recipient. For a generation made before the key rotation,
retain its approved settings and the corresponding older OpenBao identity
for as long as that generation must remain recoverable. The capsule uses the
exact key pinned for the selected generation. Use a reviewed version of
`age` and `age-keygen` that supports post-quantum identities.
[OpenBao recovery key rotation](openbao.md#replace-the-recovery-key)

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

The executor checks the approved storage binding before calling KMS. The
bootstrap operator supplies an empty, already bound encrypted filesystem
claim named `openbao-data` in the isolated `openbao-recovery` namespace.
The approver verifies the underlying encryption, retention and target
ownership before signing the storage descriptor. The worker checks the
exact claim and volume UIDs, storage class, and `Retain` policy. This
check does not provision storage or infer encryption from its class name.

After Flux staging passes, the executor starts a single pinned OpenBao Raft
process on that claim. It creates a deny-all NetworkPolicy and binds the
listener to loopback inside the pod. It verifies the target and pod UIDs
before forwarding requests over an authenticated Kubernetes stream. The
runner uses the existing native snapshot restore and seal/unseal checks
through that stream. The restored vault must return the exact active
Kopia password record before and after the seal cycle. The stage writes
the password directly to the worker's private tmpfs handoff. The
encrypted claim retains the recovered Raft state when the pod exits.
Provider proof must still verify cold storage mounting, cluster network
policy enforcement and the recovery or promotion path for this instance.

The existing `vault-config` fallback still accepts
an immutable snapshot selection containing the admitted filename, SHA-256,
and `source: staged`. Its existing procedure mounts that exact archived
snapshot read-only under `/snapshots`. Both fetch and restore verify the
digest. It can use the complete archive already held by the runner.
[OpenBao Raft snapshot API](https://openbao.org/docs/2.6.x/api/system/storage/raft/#force-restore-raft-using-a-snapshot)

## Restore the selected mail bytes

From the approved restore worker, pass the target stage's
`kopia-password` file directly to `restore-recovery-kopia`.
The separately invocable Docker proof can also generate that handoff
from the opened capsule directory and independently staged tools.
`TOOLS` contains the executable files `openbao-backup-recovery`, `kopia`
and `restore-recovery-kopia`. Include their hashes in the generation
inventory as `kind: tool` entries with those names. The OpenBao image must
already be available by its pinned digest on the runner's local Docker daemon.

```sh
bash scripts/restore-recovery-mail.sh "$TRUST" "$CANDIDATE" "$CUTOFF_UTC" \
  "$GENERATION_SHA256" "$BOOTSTRAP_MEDIA" "$OPENED_HANDOFF" "$VOLATILE_WORKSPACE" \
  "$ENCRYPTED_STAGE" "$TOOLS"
```

The worker checks the generation and every executable, then restores the
admitted Raft snapshot in a fresh network-disabled sandbox. The sandbox
checks the exact snapshot checksum and reads the repository credential
across a real seal and unseal cycle to verify the retained key. It reads
`password` from the fixed OpenBao KV v2 record at
`infrastructure/velero/repository`. Velero projects this value into its
Kubernetes Secret as `repository-password`. The sandbox places the value
in a private tmpfs handoff for Kopia. The worker deletes that handoff
before reporting `RECOVERY_MAIL=STAGED_BYTES`.
[OpenBao Raft snapshot API](https://openbao.org/docs/2.6.x/api/system/storage/raft/#force-restore-raft-using-a-snapshot) · [OpenBao KV v2](https://openbao.org/docs/secrets/kv/kv-v2/)

Build and pin the `restore-recovery-kopia` helper and the Kopia release used by
the Velero data mover. The worker passes the already-admitted candidate and
generation digest to the helper. It supplies the recovered Kopia password
through a private tmpfs file and selects a separate, owner-only encrypted
staging mount on the isolated runner.

```sh
restore-recovery-kopia "$PINNED_KOPIA" "$CANDIDATE" "$GENERATION_SHA256" \
  "$PRIVATE_KOPIA_PASSWORD_FILE" "$VOLATILE_WORKSPACE" "$ENCRYPTED_STAGE"
```

The helper rechecks the signed generation digest and archive checksum,
extracts only regular files and directories into its private repository
directory, and opens it read-only. Velero's receipt identifies a Kopia
manifest. The helper resolves the exact complete manifest to its root
object and restores that object into a fresh `mail/` directory. Put the
repository configuration and logs on the runner's tmpfs. The helper
refuses an existing destination and preserves the archive.

After `RESTORED_BYTES`, use the same staged directory for the mailbox
readback. Include the Linux `verify-email-data-recovery` binary as a
`tool` and the selected Stalwart image's Docker config document as a
`trust` artifact named `stalwart-recovery-image-config` in the generation
closure. Load that image from the verified offline mirror during runner
preparation. Keep the image, the tools, and the dedicated local Docker
socket under runner control.

```sh
bash scripts/verify-staged-recovery-mail.sh "$CANDIDATE" "$GENERATION_SHA256" \
  "$ENCRYPTED_STAGE" "$VOLATILE_WORKSPACE" "$PINNED_MAIL_VERIFIER"
```

The verifier checks the image and binary digests and the store generation
marker. It starts Stalwart in recovery mode with a disposable password
from tmpfs and an unconnected network namespace. The native JMAP client
signs in as the recovered mailbox and downloads one existing message,
checking its byte length against the message metadata. The verifier
reports `RECOVERY_MAIL=MAILBOX_READ` after the reader shuts down cleanly
and it removes the container and its password. Keep the staging volume
attached only to the recovery runner. This rehearsal receipt covers
readback from the admitted snapshot on that staging volume.

For the agent-triggered target-volume path, pre-admit the retained,
encrypted claim and preload the exact signed Stalwart image from the
verified offline mirror. Keep the namespace empty before execution.
Include the original image index or manifest, the selected Linux platform
manifest and its image config in the signed generation closure. The
declaration may use the mirror name with the original content digest.
[OCI image index](https://specs.opencontainers.org/image-spec/image-index/) · [OCI image manifest](https://specs.opencontainers.org/image-spec/manifest/)
Use Linux mail tools built for the target node's architecture. Size the
volume for the transferred encrypted archive, Kopia's working repository
and the recovered store to coexist during the restore.
The executor verifies the claim and PV UIDs and both bindings before the
KMS call. It resolves and checks the signed image bytes for the approved
architecture. After OpenBao restore, it creates one short-lived Pod under
a deny-all NetworkPolicy. It verifies the Pod UID, the runtime image ID
against the signed image graph, the node architecture, the mount and
security settings. The namespace holds only the Pod and deny policy.
The workload has no service or service-account token.

The worker transfers the unchanged encrypted Kopia archive and its two
generation files into a private directory on the admitted volume. It
stages the exact signed binaries in memory and checks all six hashes
inside the Pod before opening stdin to the restored Kopia password.
The exec session uses the approved short-lived Kubernetes certificate.
Each remote command checks the Pod's downward-API UID before it runs.
The password is sent only after the native restore process claims the
volume, checks its volatile workspace and acknowledges readiness on that
same exec stream. The API confirms the approved Pod and volume again
before the runner writes the password.

The command rechecks the signed-generation digest, closure and tools, then
restores the selected Kopia snapshot directly to the target volume. It
starts Stalwart briefly with a throwaway administrator held in process
memory and confirms the management listener is on loopback before sending
the first authenticated request. After a successful JMAP download and
clean shutdown, it commits `recovered-mail/mail/` and a nonsecret receipt
on the same volume. A leftover staging directory or published receipt
holds the volume against another write. The target transport must use an
authenticated, short-lived session. The executor verifies the committed
receipt, removes only the transferred ciphertext and metadata, deletes
the Pod with its UID precondition, and repeats the retained volume check
as part of the target readback. An interrupted or uncertain attempt
leaves the journal held and cannot publish success. A first failure may
include a fixed phase label, such as `mail_restore`, in the status.
This command admits the declared production Stalwart 1.2.1 format.
Historical 0.16 archives retain the existing recovery path. Version
0.16.27 binds its recovery listener to all interfaces, so the legacy
store needs a verified isolated readback before the agent path admits it.
[Stalwart 0.16.27 listener source](https://raw.githubusercontent.com/stalwartlabs/stalwart/v0.16.27/crates/common/src/config/server/listener.rs)

After an interrupted mail attempt, keep the claim and archive. Use a newly
authorized operator session to compare the namespace, Pod and volume UIDs
with the permit and the isolated cluster record. If the Pod is still
running, ask the API to stop only that UID and wait for termination.
Inspect the retained volume for the committed receipt and the incoming
directory before authorizing a clean replacement target. Keep the
original journal as evidence and use the existing break-glass path if
direct access to the isolated recovery runner or storage is unavailable.

[Velero snapshot restore implementation](https://github.com/velero-io/velero/blob/v1.18.4/pkg/uploader/kopia/snapshot.go) · [Kopia read-only filesystem connections](https://kopia.io/docs/reference/command-line/common/repository-connect-filesystem/) · [Stalwart recovery mode](https://stalw.art/docs/configuration/recovery-mode/)

On an isolated Linux test host with the pinned image and tools in place,
`bash scripts/tests/test-restore-recovery-mail.sh "$TOOLS" "$TEST_STORAGE"`
rehearses the handoff with synthetic data. It verifies the older admitted
snapshot despite a newer Kopia snapshot in the archive and checks for
removal of the handoff workspace. To include native mailbox readback, set
`RECOVERY_SYNTHETIC_STALWART_IMAGE` to the approved cached image digest
with the `sha256:` prefix, and include the Linux mail verifier in
`$TOOLS`. If Docker omits the original image index from its selected
platform export, supply the exact index bytes from the local cache or
verified mirror as `RECOVERY_SYNTHETIC_STALWART_ROOT_BLOB`. The test
checks the descriptor and config hashes and launches the local image with
network access disabled. The test writes a synthetic message before
closing the older snapshot and omits the usable store from the newer one.
It also restores the same archive directly on a second disposable volume,
refuses an incorrect Kopia password, verifies the message on that volume,
and proves that a repeat leaves the committed volume in place.

## External service outages

Keep the following available outside Platform, GitHub and company mail before an outage.

- Retain the independently distributed checkpoint with the accepted generation digest
  and signer fingerprint, the signed runner kit and its signer pin, and the signed archive
  index if the runner will fetch pinned S3 versions. Keep the matching signed generation,
  encrypted backups, verified source bundle, complete OCI mirror and bootstrap and restore
  tools available together. Retain a complete encrypted copy outside AWS and Cloudflare
  for a simultaneous outage.
- Keep the authorized caller enrollment and machine signing service, issuer and HTTPS
  trust pins, pinned runner host key, and private addresses independently available.
  The caller also needs the independent issuance and transport routes. Keep the manual
  public-certificate handoff available if automatic publication is interrupted.
- Keep the approved recovery-compute access, separate archive-read and decryption authority,
  and independent restore and cutover approvers reachable without company mail. For the
  direct fallback, retain separately authorized access to both existing Age identities from
  custody that survives the affected providers. Deliver them only to the recovery process
  on the operator's approved host.

Exercise the retained copy and the independent access paths before relying on them.
[AWS backup cyber-resilience guidance](https://docs.aws.amazon.com/wellarchitected/latest/framework/rel09-bp05.html) · [CISA #StopRansomware guide](https://www.ic3.gov/CSA/2023/231019.pdf#page=5)

| Outage | Route and dependencies |
| --- | --- |
| GitHub Actions | Submit the accepted digest through the independent agent route if its caller, issuer and runner paths are reachable. Use the retained kit and deployment artifact. The direct operator route remains available. |
| GitHub or GHCR | Serve the retained source and complete OCI catalogue from the private mirror. The schema 2 Flux package uses the archived key and signature. New publication and GitHub-backed sign-in depend on GitHub. |
| Cloudflare R2 | Use the retained AWS archive and its signed version index, or the complete verified runner cache. AWS archive reads and managed decryption still need their own roles and keys. |
| AWS, including EC2, S3 or KMS | Use an approved runner outside the affected service, a complete copy readable without AWS, and [direct recovery](#open-a-retained-generation-directly) with existing Age custody. A full rebuild still needs an approved target and its infrastructure access. |
| AWS and Cloudflare together | Use the independently retained encrypted copy, its trust material and the direct route. Confirm the full media catalogue and both identities can be reached outside both providers before approving the route. |
| Hetzner Cloud | Use the independent runner for offline admission, backup verification and mirror preparation. The approved Talos rebuild also needs the Hetzner API, prepared network and snapshot. An alternate compute provider requires separate approval and proof. |

Restore into a held target. Public DNS and company-mail cutover require a separate
incident decision and the corresponding public control plane.

### Open a retained generation directly

An independently authorized operator can open the retained signed generation
with the two existing Age identities when the managed provider path is
unavailable. Stage the kit, trust checkpoint, candidate and complete verified
media from the independent copy. Deliver the identity files directly from
approved custody into an owner-only tmpfs directory with mode `0600` files.
Keep the paths and files outside the agent's execution identity. This command
uses the local identities and calls no provider API.

```sh
bash scripts/recovery-capsule.sh preflight "$TRUST" "$CANDIDATE" \
  "$INCIDENT_CUTOFF_UTC" "$GENERATION_SHA256" "$BOOTSTRAP_MEDIA"
bash scripts/recovery-capsule.sh open-direct "$TRUST" "$CANDIDATE" \
  "$INCIDENT_CUTOFF_UTC" "$VOLATILE_PARENT" direct-recovery \
  "$GENERATION_SHA256" "$SOPS_ID_FILE" "$OPENBAO_ID_FILE"
bash scripts/restore-recovery-mail.sh "$TRUST" "$CANDIDATE" \
  "$INCIDENT_CUTOFF_UTC" "$GENERATION_SHA256" "$BOOTSTRAP_MEDIA" \
  "$VOLATILE_PARENT/direct-recovery" "$VOLATILE_PARENT" \
  "$ISOLATED_MAIL_STAGE" "$PINNED_RECOVERY_TOOLS"
bash scripts/verify-staged-recovery-mail.sh "$CANDIDATE" \
  "$GENERATION_SHA256" "$ISOLATED_MAIL_STAGE" "$VOLATILE_PARENT" \
  "$PINNED_RECOVERY_TOOLS/verify-email-data-recovery" "$BOOTSTRAP_MEDIA"
```

The first command validates the retained media. The direct opener rechecks the
signed candidate, both recipients and the snapshot's selected unseal copy. It
publishes the SOPS identity, OpenBao pair and snapshot digest atomically on
tmpfs. Point the mail stage at an empty private encrypted volume. The mail
helper restores the selected snapshot in an isolated OpenBao container,
passes its recovered Kopia password through RAM and removes the intermediate
credential. The pinned mailbox reader selects the platform from the signed
image configuration. A multi-platform image index requires Docker API 1.49
or later for platform-specific inspection. Use the existing isolated cluster
restore and cutover approvals. Remove the RAM workspaces through the operator's
handoff procedure after use. [Docker image inspection](https://docs.docker.com/reference/cli/docker/image/inspect/)

## Authorize and record the live rehearsal

Use synthetic backup data in a separately approved isolated target.
The incident owner approves the rehearsal scope and provider costs
before enabling the provider markers. Record the approved project and
account references in the private operator record, the run window and
cost limit, and who can stop the run and clean up its resources. Record
only the generation digest, approved target identifier, stage results
and timestamps in the sanitized receipt.

Build the [synthetic R2 source](../../scripts/tests/prepare-recovery-source-rehearsal.sh)
on the independent Linux publisher. Use the reviewed OpenBao fixture
binary, the pinned Kopia binary and a digest-pinned Stalwart 1.2.1 image
already available locally. The fixture checks the server version before
creating the 1.x store marker or writing mailbox data. For an image index it
selects the `linux/amd64` target. Run as the approved unprivileged user with
private directories for the volatile handoff and the staged source.

```sh
bash scripts/tests/prepare-recovery-source-rehearsal.sh \
  "$OPENBAO_FIXTURE_BINARY" "$PINNED_KOPIA" "$STALWART_IMAGE_ID" \
  "$VOLATILE_PARENT" "$NEW_SOURCE_FIXTURE"
```

The fixture contains a native OpenBao snapshot and its encrypted unseal copy,
two native Kopia snapshots of synthetic mail and Velero receipts that select
the earlier snapshot. The source uses Kopia's logical S3 blob names.
`fixture.json` records the bindings for the rehearsal plan. Use its
`stalwart_version` in the source plan. Keep the
synthetic Age identities and Kopia password in the volatile handoff and use
the normal custody paths to deliver the approved descriptors.

Render the inventory plan from the independent publisher. Bind its digest to
the approved account and the dedicated rehearsal bucket. Record the remaining
request allowance after reserving the collector and negative-test operations.
The writer credential comes directly from approved custody on descriptor 4 as
`access_key_id`, `secret_access_key`, `session_token` (empty for a static
fixture writer) and `expires_utc`. Use a bucket-scoped writer from one
publisher. The read-only collector receives its separate lease.

```sh
bash scripts/tests/manage-recovery-source-rehearsal.sh plan "$NEW_SOURCE_FIXTURE" "$R2_ACCOUNT"
bash scripts/tests/manage-recovery-source-rehearsal.sh seed "$NEW_SOURCE_FIXTURE" "$R2_ACCOUNT" \
  "$APPROVED_FIXTURE_SHA256" "$VOLATILE_PARENT" "$CLASS_A_REMAINING" "$CLASS_B_REMAINING" 4<&"$FIXTURE_WRITER_FD"
```

The writer claims the outside-scope marker with a create-only upload. It
matches existing object bytes and run ownership before retrying and verifies
all seeded bytes before returning. Save its request counts in the receipt.

Use the approved source scope with a short lease of up to two minutes for
the provider checks. Pass the lease on descriptor 4 and the fixture writer
on descriptor 5 through approved custody. Supply only the S3 fields and
expiry to the probe. Reserve one Class A and five Class B attempts.

```sh
bash scripts/tests/manage-recovery-source-rehearsal.sh probe "$NEW_SOURCE_FIXTURE" "$R2_ACCOUNT" \
  "$APPROVED_FIXTURE_SHA256" "$VOLATILE_PARENT" "$CLASS_A_REMAINING" "$CLASS_B_REMAINING" \
  4<&"$SOURCE_LEASE_FD" 5<&"$FIXTURE_WRITER_FD"
```

The probe verifies the marker with the writer before asking the source lease
to read it. It also checks a create-only write to the existing control object,
verifies that object's digest, and confirms that R2 rejects the same read
after expiry. Use a separate lease for the collector and record the probe's
request counts and verdict in the rehearsal receipt.

Stop seed activity and settle uncertain writes before cleanup. Use the same
inventory and digest with `clean` in place of `seed` and the updated request
allowance. Cleanup verifies all remaining objects before deleting them, uses
the exclusive fixture writer, removes the claim last, and checks that the
bucket is empty. The fixture writer protects the read-and-delete sequence
because R2 documents conditional writes for creation and replacement.
Retain the empty-bucket receipt, remove the volatile handoff, and verify
expiry or revocation of the test credentials.
[Cloudflare R2 conditional operations](https://developers.cloudflare.com/r2/api/s3/conditional-operations/)

Size both cold runs from the committed Platform topology. The recovery
render retains all six static nodes and disables autoscaling. Approve two
serial targets and their run windows, plus the independent runner, isolated
gateway and provider storage they require. Confirm existing resource access,
retention charges and scope before scheduling the window.
Read the recovery account's available server capacity in the Hetzner Console
Limits view. Account limits apply across projects. Confirm room for the six
nodes together with any additional gateway or staging servers and recheck
before the second attempt. [Hetzner resource limits](https://docs.hetzner.com/cloud/general/faq/#are-there-limits-to-the-number-of-resources-i-can-get)
Use the AWS runner host plan to verify the approved EC2 instance and its
retained journal volume. If the rehearsal needs a new instance or volume,
record the required launch or attachment plan and the cleanup owner in
the approval record.
[AWS runner host plan](https://github.com/devantler-tech/aws/blob/ac923d23bc2235abf5b57255d74ffa8e8eed7f4d/docs/recovery/runner-host.md)

| Phase                    | Approval and evidence                                                                                                                                                                                                                                                                                                                                            |
|--------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Clean runner and source  | The operator verifies the offline kit, independent issuer, fresh machine principal and private provider access. Record the kit and generation digests, the authenticated digest-only request, and the scoped source and archive readbacks.                                                                                                                       |
| Cold rebuild and restore | The incident owner approves the exact isolated target and restore permit. Record the native cluster and Flux readbacks, OpenBao snapshot and seal-cycle proof, and retrieval of the selected synthetic mail data under private routing. Capture the ordered restore checkpoints and final held receipt from the worker.                                          |
| Repeat and rollback      | Disconnect the caller or interrupt a transfer. Resume with the same digest and verify that completed work is reused. Repeat admission and restore on a fresh isolated target under matching approvals. Record private rollback. Exercise direct break-glass with synthetic custody and data, and confirm the existing copy and custody by readback.              |
| Cleanup                  | The cleanup owner reconciles each run's private journal with fresh provider readback, approves exact resource IDs for removal, verifies absence and revokes that run's provider token. Retain approved shared prerequisites. Record test versions and their expiry so cleanup can resume after the lock expires. Public mail cutover requires separate approval. |

## Evidence required before rollout

The local digest-request fixture exercised native bootstrap and the later
restore, private rollout and rollback stages with synthetic provider and
Kubernetes responses. It verified that a pending approval or held lock stops
the next stage and that completed requests cause no duplicate provider writes.
The bootstrap fixture checks the private provider inventory receipt after a
completed, partial or timed-out creation. It checks that an interrupted
attempt repeats neither creation nor inventory calls, and refuses duplicate
server IDs and unexpected ownership labels.
An isolated Linux OpenSSH listener accepted a valid synthetic machine
certificate, rejected raw keys, expired certificates and unapproved
principals or issuers, forced the digest command and denied forwarding.
The installed client profile used a dedicated signing socket after removal
of the synthetic private key file. It returned the forced command's digest
receipt and refused a host-key mismatch, an expired or missing certificate,
and a certificate for another principal.
The Linux socket activation fixture disconnected the caller while a mock
provider write was in progress. A competing request saw `in_progress`.
The original worker finished, and a fresh relay returned the staged receipt
with a single provider write in the fixture. The relay also rejected an
unsafe response and an invalid digest.
A second local exercise used the actual OpenSSH and systemd services with
separate Linux UIDs. It checked the socket ownership and mode, denied the
trigger UID access to the synthetic handoff, and confirmed one write and
the same receipt after an authenticated SSH caller disconnected.

The offline kit fixture builds the same archive twice from the reviewed
commit. It refuses a mismatched signer, altered bytes, unexpected members
and a conflicting existing stage. It also reproduces the Linux host file
layout and checks its contents, modes and refusal to overwrite local
configuration. The Linux transport and recovery tests
use a newly staged kit for the real entry point, archive acquisition and
the synthetic restore, rollback and bootstrap boundaries. Staging and
socket replay also passed in a Linux namespace with only loopback and no
routes.
A private Linux mount namespace verified the worker's mount assertion
before and after mounting a disposable filesystem. Its synthetic journal
remained available after unmounting and reattaching it at the replacement
path. AWS attachment and replacement still require the provider rehearsal.
An isolated Linux network namespace applied the metadata firewall rule.
The trigger UID lost access to both addresses while the worker UID
could still reach the synthetic endpoints.

A loopback-only Linux rehearsal used Distribution 3, ORAS 1.4.0 and
Cosign 3.1.6. It verified a previously deployed Platform root against
its upstream signature, signed the same bytes with a synthetic recovery
key, and exported the signature as an OCI referrer. With the source
registry stopped, the runner restored the root and five synthetic OCI
fixtures to an empty registry, verified all manifest digests, and
replayed successfully. An archive missing the signature referrer was
refused. The Flux 2.9.6 source-controller verifier also authenticated
that root through the private TLS reader from an isolated caller.
The reader refused uploads, and verification refused an untrusted CA
or a mismatched recovery signing key. The deployed runner still needs
to demonstrate the full workload mirror and pulls from the isolated
Talos target.

The archive acquisition fixture started with no local candidate or media.
It staged the approved native tools from the acquired generation on a runner
with only its synthetic AWS client on the fixture tool path. It reused the
same tool files on repeat and refused a missing administrative pin, a changed
executable and an unexpected command in the tool cache without another
provider read.
It refused an unapproved read and a changed archive signature before
provider contact. It checked the requested S3 version and owner, rejected
wrong versions and changed bytes, and replayed the same digest after
interruption. Verified files were reused, a damaged partial file was
retrieved again, and the complete cache admitted the generation without
provider access. The fixture used a synthetic S3 command boundary.

The publication fixture uses the same signed generation as the
acquisition fixture. It refuses missing approval, an insufficient byte
budget, unexpected retention and changed readback bytes. The simulated
STS boundary checks the exact digest and role on both paths. It refuses
an expired or mismatched session and checks that renewal preserves
scope. The fixture repeats publication after a lost write response and
checks that every key was written once. A larger fixture aborts an interrupted multipart
upload, publishes on retry and checks the emitted version index.

The source collection fixture rejects an expired delegation, an
incomplete lock inventory, an object that changes between HEAD and GET,
an ambiguous volume receipt, and an unavailable or failed Kopia
snapshot verification. It checks the same-second unseal selection and
reproducible candidate assembly from the same synthetic source. With the
Velero-pinned Kopia binary, the local fixture copies a two-snapshot
encrypted repository, verifies the receipt-selected snapshot and
restores its original synthetic message. It uses a local filesystem
for Kopia's source and simulates R2 object reads.
[Kopia revision pinned by Velero v1.18.4](https://github.com/velero-io/velero/blob/v1.18.4/go.mod)

The offline fixtures check reproducible assembly, independent signature and
checkpoint verification, and refusal of altered or incomplete inputs. A
synthetic round trip used native Age 1.4 and a stub KMS to open both an older
OpenBao lock and a new post-quantum lock. It refused a different pinned
recipient. On a local Linux runner, synthetic OpenBao and Kopia restored the admitted older
snapshot. The exact Stalwart 1.2.1 image pinned in the production
administration declaration
(`sha256:3cfae226421cbd54d150c2aa4a04ebfddd590d9b8592dbe1798049bdda00654c`)
served a synthetic message from the direct target-volume restore on
`linux/amd64`, with no network. The executor fixture also checks the
platform-specific manifest digest and refuses image or node admission drift
before handing over the Kopia password.
A disposable Linux containerd imported and unpacked a synthetic OCI archive
into its native snapshotter. A CRI image inspection resolved the exact
digest-qualified index reference without pulling.
A local gRPC fixture checked the Talos import and readback boundary. The
Linux dispatcher fixture exercised issuance, CA mismatch refusal, removal
after a successful import and a duplicate request without a second import.
A clean two-node Docker rehearsal used Talos v1.13.12 and Kubernetes v1.36.4.
The native Talos API issued the short-lived image credential. The recovery
importer sent a synthetic OCI image to the worker using a permit signed by a
separate fixture approver. The original request and replay verified the
same digest-qualified cache entry. A Kubernetes Pod started from that entry
with image pulls disabled and returned the expected synthetic readback.
A second clean cluster repeated the cache proof and checked the native
Kubernetes exec handoff. A restricted Pod confirmed its own UID and tmpfs
mount before reading synthetic bytes from stdin. It refused a wrong UID and
its container logs stayed empty. Local cleanup removed both clusters and
their networks.
The Hetzner rehearsal still covers AMD64 restore images, encrypted storage
and cache retention through reboot.
[Talos in Docker](https://docs.siderolabs.com/talos/v1.13/platform-specific-installations/local-platforms/docker)
Pinned Talos 1.13.12 accepted both rendered volume documents on a synthetic
worker configuration in strict cloud-mode validation. The storage fixture
exercised the no-reboot Talos invocation and
claim creation, refused a disk with an existing partition and an occupied
claim set, and recovered readback after an interrupted create without
repeating either write. The restore fixture refused an image receipt
whose storage digest differed from the signed restore bindings before KMS.
Pinned Flux source-controller 1.9.6 verified both a Cosign 3 bundle and a
legacy Cosign signature on synthetic OCI artifacts in a disposable local
registry with external verification traffic blocked. It refused an
unsigned digest and a wrong key. The Linux executor fixture also refused
a replaced verification key before starting OpenBao.
The mirror worker ran on Linux with ORAS 1.4.0 and Cosign 3.1.6 to rebuild a signed
synthetic Flux root and five synthetic bootstrap artifacts in disposable
Distribution 3 registries. It read back the exact digests, could repeat the
copy and refused a changed archive, an invalid write destination and a
wrong verification key. The pinned Flux verifier accepted the key-signed
bundle from the rebuilt registry with external verification traffic
blocked. The rehearsal covered registry transfer and signature verification.
The first-boot profile served synthetic tagged and digest-qualified boot
manifests through the read-only TLS listener of a disposable registry.
The Linux probe checked the signed CA and both expected digests. It refused
a changed tag, and mirror staging held the conflicting binding without
replacing it. Talos 1.13.12 rendered the same mirror, resolver and time
documents for both node roles and accepted them in strict cloud-mode
validation. An isolated containerd client fetched the tagged manifest
through the mirror and refused an unlisted source registry.
An isolated QEMU rehearsal booted the digest-verified Hetzner AMD64 seed
under UEFI with no external route. The control boot retried when link-local
metadata was unreachable. With a synthetic Hetzner metadata service and no
public IPv4 or user data, Talos 1.13.12 answered on its maintenance API,
reported the `eth0` link and boot disk, and accepted a dry run of the recovery
route configuration. Applying the route-only patch removed the boot-time
DHCP address before the configured API could come up. A fresh run with DHCP
enabled on the signed link recovered the address, preferred the configured
default route, and exposed the authenticated Talos API. Talos reported the
private resolver, synchronized with the private time server, and pulled the
expected synthetic OCI digest from the read-only mirror across the private
subnet boundary. Verify the provider network, snapshot and interface on the
approved Hetzner target before authorizing a live restore.
The native KSail creation fixture sent the exact permitted boot image and
network IDs to the fake Hetzner API. It refused an unprotected snapshot or
changed default route before any provider write. The pinned cloud-controller
chart rendered route management disabled and read the network from the
shared Kubernetes secret.
The Linux WireGuard fixture reached a synthetic Talos maintenance API
before the node had a default route. After adding the route it reached
the registry and the approved provider endpoint. It refused another
private port, an unapproved HTTPS destination and SMTP. A separate caller
peer authenticated to the pinned OpenSSH listener on TCP 2222 after the
runner initiated the tunnel. It sent the digest to the socket-activated
worker and replayed the same receipt after disconnect, with a single
simulated provider write. The caller could reach neither the registry nor
the target API. The target and the public path could not reach the trigger,
and the gateway dropped a packet to WireGuard from an unapproved public
source. The signed bootstrap fixture refused a wrong tunnel route and an
unreachable gateway before provider contact. It held a mismatched Kubernetes
endpoint before credential issuance. Talos 1.13.12 accepted the rendered
network profile for both roles in strict cloud-mode validation.
Keep the existing paths available while the owners review and approve these
remaining checks.

- From the independent runner, show that the operator can obtain temporary
  provider access and retrieve the pinned tooling without relying on Platform,
  OpenBao, GitHub Actions, or company mail. Prove the writer,
  emergency operator, signer and key administrator have distinct authority.
- From the authorized publisher host, exercise a temporary read delegation
  against the approved R2 source. Capture the selected native backup and
  completed Kopia verification. On isolated objects, verify that an expired
  lease, a read outside the approved paths and an attempted write are denied.
  Bind the resulting archive to the separately approved generation digest.
- From the authorized agent host, verify the pinned runner host key and
  machine certificate, then execute the digest-only request, including the
  first request after a quiet period. Confirm rejection
  of an expired certificate, an unapproved principal and a forwarding
  request. Exercise competing requests against one target. Inspect the
  runner's durable journal and its behavior after the caller disconnects.
  Confirm the trigger account cannot read the credential handoff or obtain
  EC2 credentials from instance metadata, and the worker can assume only
  the authorized restore role.
- Prove that the archive preserves approved versions after a newer version
  is written and refuses premature deletion of a retained version. Use a
  separately approved test prefix and retention window for this check.
  Read back every approved version and independently verify the second
  complete copy outside Cloudflare.
  From a clean runner, prove it reads the signed S3 versions using only the
  archive role and that reading the current object version or decrypting a
  capsule with that role is denied. Verify that the session cannot read an
  approved test object in a different generation's prefix and that the
  role refuses an assumption without a source identity. Record the digest
  in the STS evidence and the retained versions without credential values.
- Use the prepared offline media to start the real isolated Talos target
  with public registries unavailable. Verify image and chart closure,
  private name resolution and TLS, read-only client access, cache
  persistence, registry replacement, and the complete native Flux startup.
  Confirm cross-node pod connectivity and that the approved Hetzner default
  route survives cloud-controller startup and retry.
  Verify the pinned image exposes the admitted private Talos link during
  maintenance mode, and both directions can stream over WireGuard without
  access to public registries, instance metadata, or mail endpoints.
- In an isolated restore, open the exact approved capsule and its bound
  OpenBao lock. Restore the Raft snapshot, open Kopia read-only, and verify
  the catalog-bound mail backup before any cutover. Prove the same readback
  for the serving store version and verify the imported volume from the final
  isolated cluster endpoint through the agent-triggered worker.
- For the Talos local storage profile, approve the isolated worker, empty
  disk and native administration route. Verify actual TLS access to that
  worker, verify exact-digest cache readback and repeat import with registry
  access disabled, and start both restore Pods from that cache. Check the
  mounted LUKS2 partitions and write access for the configured OpenBao and
  Stalwart restore identities before using live backup bytes.
- Obtain separate approval for provisioning, custody changes, and production
  activation. During an incident an agent can start admission and, with
  authorized provider access, produce a volatile handoff. The incident owner
  authorizes restoring the cluster and enabling mail traffic.

[AWS backup protection](https://docs.aws.amazon.com/wellarchitected/latest/framework/rel09-bp02.html) · [CISA StopRansomware Guide](https://www.cisa.gov/stopransomware/ransomware-guide)
