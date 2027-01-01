# gVisor for applications from external repositories

Status is proposed. [Design issue](https://github.com/devantler-tech/platform/issues/6460) · [First implementation](https://github.com/devantler-tech/platform/issues/9153)

## Decision

Require gVisor for every newly enrolled application built from a repository outside `devantler-tech`.
An assessment can decline an incompatible application. An application waits if no eligible worker
is available. Existing tenant applications belong to the later isolation work, and platform
components that require real host access need their own assessment.

Use the official Talos `siderolabs/gvisor` extension and containerd's `runsc` handler on **a dedicated
worker pool**. Start with Systrap, which runs in a VM without nested KVM. Keep the existing worker
image and control-plane image. Use the Talos version declared by KSail and the target architecture
when resolving the extension with Image Factory. The platform configuration already supplies the
required user namespace setting. Confirm the installer digest, running extension and handler on
an isolated worker booted with the trial image before enabling scheduling.
[Platform Talos version](../../ksail.prod.yaml) ·
[Talos boot assets](https://docs.siderolabs.com/talos/v1.13/platform-specific-installations/boot-assets) ·
[Talos extension instructions](https://github.com/siderolabs/extensions/blob/main/container-runtime/gvisor/README.md) ·
[Systrap](https://gvisor.dev/docs/user_guide/platforms/) · [Platform user namespace setting](../../talos/cluster/enable-user-namespaces.yaml)

Give sandbox workers a separately managed image or snapshot and a taint. The current KSail
production extension list defines a common image. The delivery must first show that worker
provisioning and upgrades can use the separate image reliably. Apply the scheduling label after
a worker passes its runtime check. The `gvisor` RuntimeClass must select that pool with a
platform-owned node label protected by NodeRestriction. Verify NodeRestriction and node
authorization in the trial. Admission must reject tenant requests to set `nodeName`, use alternate
schedulers or tolerations beyond their allocation, or override runtime options. A worker with a
broken handler fails Pod startup. A missing RuntimeClass or an empty eligible pool can never send
the application to runc. [RuntimeClass](https://kubernetes.io/docs/concepts/containers/runtime-class/) ·
[Node isolation labels](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#node-isolation-restriction)

This keeps gVisor patching and capacity management scoped to the pool. A cluster-wide extension
would couple its upkeep to general worker and control-plane upgrades. KVM would add a nested
virtualization requirement on cloud VMs. The trial should establish whether the dedicated pool has
enough spare capacity for a worker loss within the hosting budget. [gVisor production guide](https://gvisor.dev/docs/user_guide/production/)

## Source identity and admission

Keep the existing release signature checks. Register the source repository and its immutable
repository ID in the reviewed tenant enrollment. A verified OCI signature authenticates the signer
and the signed digest. For a build from external source, require a signed build provenance statement
for the same digest, using an approved workflow that attests the actual repository and revision it
built. Copying an external image to a first-party registry retains the external source classification.
Resolve tags to digests before verification and accept only the verified digest. Missing or
conflicting evidence keeps that release out. [Existing tenant release signing](../TENANTS.md#4-how-publishing--trust-fit-together) ·
[GitHub artifact provenance](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations) ·
[Offline repository identity verification](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/verify-attestations-offline)

Use that reviewed binding to enforce the runtime in the application's namespace. Reserve writes to
the binding, the namespace classification and the RuntimeClass for the platform. Keep tenant
metadata outside the decision. The delivery must test effective admission on Pod creation and
updates, including controller-created Pods and the `pods/ephemeralcontainers` subresource. Verify
regular, init and sidecar containers and any approved debug image. Deny missing or other runtime
classes in scope. Retain the tenant's least-privilege RBAC, default-deny network controls and resource
limits. Keep service-account token mounts disabled for application Pods. Reject requests for host
namespaces, host paths, privileged containers or host devices. An external workload has no
standard-runtime exception. [Tenant isolation controls](../tenant-abstraction.md) ·
[Runtime controls](../runtime-security.md) · [gVisor networking](https://gvisor.dev/docs/user_guide/networking/)

## Evidence and rollout

Use the [disposable CI trial](../gvisor-tenant-trial.md) to compare a synthetic web app, PostgreSQL
and a dynamically provisioned volume under runc and gVisor. Observe actual sandbox execution,
application and storage recovery, admission refusals, permitted network paths and workload-level
security visibility. Host-side eBPF sees gVisor's calls to the host. Require attributed workload
events and telemetry from Tetragon, Kubescape and Coroot. Address and test any coverage gap before
rollout. [gVisor security model](https://gvisor.dev/docs/architecture_guide/security/) ·
[Runtime trace points](https://gvisor.dev/docs/user_guide/runtimemonitor/)

The production server change waits for the [Longhorn V2 migration](https://github.com/devantler-tech/platform/issues/5582).
Once the trial passes, enable one synthetic enrollment first and confirm a replacement worker can
take over. Enable external onboarding only through the reviewed rollout. If the pool or the
controls fail, stop new enrollment, hold affected releases and recover the sandbox capacity. Keep
the runtime requirement enforced. An incompatible workload can wait for an adaptation that works
in gVisor.
