# Disposable gVisor tenant trial

This procedure supports the [external tenant runtime decision](adr/external-tenant-gvisor.md).
The trial is planned and measurements are pending.

## Set up the paired run

1. Use isolated CI infrastructure with disposable Talos workers, a trial registry, a trial CSI
   driver and short-lived fixture credentials. Set a job deadline and resource expiry before
   provisioning. Use synthetic data, private fixture routes and two isolated tenant namespaces.
2. Pin the fixture revision, image and manifest digests, Kubernetes and Talos versions, storage
   class, policies and sensor versions. Use the same signed HTTP application, PostgreSQL fixture,
   dynamically provisioned PVC settings, resource requests and limits in both arms. Use equivalent
   worker capacity, architecture, disk and network settings. The baseline uses the current `runc`
   configuration. The candidate uses the official Talos gVisor extension with `runsc` in `systrap`
   mode and a dedicated RuntimeClass for both application and database Pods.
3. Before collecting results, record the audited offering budget and its revision, the intended
   tenant density, capacity reserved for the platform and the required headroom. Derive CPU and
   memory ceilings for the workload and workers from that budget. Record the approved startup,
   recovery and HTTP latency limits at the planned load. Use at least three paired runs with fresh
   claims and data, alternating which arm goes first. Fix the request mix and rate, image-cache
   state, warm-up, sampling interval and measurement window in the trial plan.

## Collect evidence in each arm

1. **Serve and persist.** Verify readiness and the expected response from the signed app through
   its fixture HTTP route. Write a run-specific record through the app and read it back from
   PostgreSQL. Record the CSI provisioning event, PVC and PV binding, and storage class. Replace
   the application and database Pods. Verify the same claim and volume, read the original record
   through the application and write and read a second record. Require a second eligible worker
   for the database when the storage profile supports reattachment there. For topology-bound
   storage, record where reattachment was exercised and apply the offering's required placement
   scope. Time recovery to the first successful read.
2. **Verify the runtime.** Check the approved fixture from inside the Pod for the gVisor boot
   banner documented by the upstream quick start. Confirm that the same probe lacks that banner
   under `runc`. Keep the fixture's workload permissions unchanged. Associate the result with
   each Pod UID and match it to worker-side sandbox metadata showing the actual runtime handler.
   Retain the candidate worker's extension identity, `runsc` version and effective `systrap`
   configuration. Verify `runc` in the baseline.
   [Containerd quick start](https://gvisor.dev/docs/user_guide/containerd/quick_start/)
3. **Check admission.** Omit the candidate workload's runtime selection and request another
   RuntimeClass in separate submissions. Repeat with tenant metadata claiming first-party
   origin. Test a valid candidate with no eligible worker, an unavailable RuntimeClass and an
   eligible worker with no runtime handler. Check the expected policy, scheduler or sandbox
   failure for each case and verify that the application never starts. Submit unsigned manifest
   and image fixtures, then use an approved synthetic external-source fixture to test unsigned
   build provenance and signed
   statements with a mismatched repository identity or image digest. Record the rejecting verifier
   and reason and confirm that no rejected fixture starts. Confirm the matching signed control
   passes before and after the refusal cases.
   [Tenant publishing and trust](TENANTS.md#4-how-publishing--trust-fit-together)
4. **Check network policy.** Confirm fixture DNS resolution, HTTP from the approved client to the
   app and database traffic from the app to PostgreSQL. From a tenant workload, check that access
   to the other tenant's fixture service and to the Kubernetes API is blocked. Confirm the target
   services are reachable from their approved source and capture the policy verdict for the denied
   flows. [Cilium default-deny proof](cilium-default-deny-proof.md)
5. **Check observability.** Match Coroot workload metrics and HTTP and database telemetry to the
   fixture workload and run. Use the reviewed benign policy canary to check Tetragon's expected
   policy action and its attributed event. Check Kubescape posture results, image coverage and
   runtime profile state for both workloads. Verify delivery of the expected alert from the
   approved harmless runtime canary. Record which evidence arrived and any gaps by arm and workload.
   [Runtime security](runtime-security.md) · [Coroot evidence](coroot-security-progress.md) ·
   [Kubescape result coverage](kubescape-result-coverage.md)

## Compare and decide

Record CPU use at the workload and worker levels, peak and steady memory at both levels, time
from workload admission to the first successful HTTP response, time to recover the persisted
record and p50 and p95 HTTP latency at the recorded request rate. Include errors and restarts.
Retain the per-run values and candidate deltas. Account for runtime and sensor overhead when
converting measurements into worker capacity and cost at the planned density. Check each arm
against the declared limits. Check that the audited budget covers candidate capacity, including
enough eligible headroom to absorb the loss of one worker.
[Platform cost categories](costs.md#add-storage-and-usage)

**Pass** when every measured pair meets the declared limits, the candidate fits the audited
offering budget and required headroom, and all persistence, runtime, provenance, network and
observability checks supply the expected evidence. Require a complete cleanup receipt. A pass
supports the tested fixture, worker and storage profiles.

**Hold** when the audited limits, a baseline result or any required evidence is missing, a
control returns an unexpected outcome, a measured limit or budget is exceeded, or cleanup is
unverified. Record the affected profile and check so the next run can reproduce it.

## Close the trial

Run cleanup after success, failure and cancellation, with expiry backing up interrupted cleanup.
Verify that trial workloads, routes, claims, volumes and backing storage, workers and cluster
resources are gone. Revoke fixture credentials and remove temporary access files. Retain a
sanitized receipt with the fixture revision, digests, paired outcomes, measured values and
cleanup verdicts for the owned resource inventory.
