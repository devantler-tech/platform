package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"reflect"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

const (
	rustFSAdoptionOperation = "adopt-rustfs-v2"
	rustFSReleaseManifest   = "k8s/bases/infrastructure/substrate/helm-release-control-plane.yaml"
	rustFSBackupExclude     = "velero.io/exclude-from-backup"
)

func authorizeRustFSAdoption(getenv func(string) string) (string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	run, ok := strings.CutPrefix(raw, rustFSAdoptionOperation+":")
	if !ok || !validCanonicalRunID(run) || run == getenv("GITHUB_RUN_ID") ||
		getenv("LONGHORN_V2_OPERATION") != rustFSAdoptionOperation || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_DATABASE") != "" {
		return "", errRustFSCopy
	}
	return run, authorizeWorkflow(getenv, raw)
}

func (c client) adoptRustFSRelease(ctx context.Context, run, source, copyRun, digest string) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || run == copyRun ||
		sourceCurrent(ctx, c.run, source) != nil || c.verifyStorageMigrationRelease(ctx, digest) != nil {
		return errRustFSCopy
	}
	raw, err := os.ReadFile(rustFSReleaseManifest)
	var desired object
	if err != nil || yaml.UnmarshalStrict(raw, &desired) != nil {
		return errRustFSCopy
	}
	renderers, original, err := rustFSAdoptionRenderers(desired)
	if err != nil {
		return err
	}
	cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
	r, decodeErr := readRustFSCopyRecord(cm)
	if err != nil || decodeErr != nil || r.AttemptRun != copyRun || r.Phase != "serving-v2" || r.Restore.Requested {
		return errRustFSCopy
	}
	prior, err := readFirstFinishedRustFSRun(ctx, c, copyRun, r.AttemptSource)
	if err != nil || prior.Conclusion != "success" {
		return errRustFSCopy
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	retained := rustFSRetainedClaimFence(r)
	if err := c.proveRustFSRetainedClaimFence(ctx, r, retained, source); err != nil {
		return err
	}
	live, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil {
		return err
	}
	var patchErr error
	if rustFSOwnsRecordedPause(live, r) {
		changes, err := rustFSReleaseAdoptionChanges(live, desired, r)
		if err != nil {
			return err
		}
		if err := c.verifyRustFSExposedV2(ctx, r, storage, rustFSAdoptedClaim); err != nil {
			return err
		}
		if sourceCurrent(ctx, c.run, source) != nil || c.verifyStorageMigrationRelease(ctx, digest) != nil {
			return errRustFSCopy
		}
		patchErr = c.patch(ctx, "helmrelease", rustFSNamespace, live, changes...)
	}
	if err := waitReadyWithin(ctx, 10*time.Minute, func(ctx context.Context) error {
		live, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
		if err != nil || !rustFSAdoptedRelease(live, r, renderers, original) {
			return errRustFSCopy
		}
		return c.verifyRustFSAdoptedWriter(ctx, r, storage.Disks)
	}); err != nil {
		return errors.Join(err, patchErr)
	}
	if err := c.enrollRustFSAdoptedBackup(ctx, r, source, digest); err != nil {
		return err
	}
	after, err := c.get(ctx, "configmap", "longhorn-system", rustFSCopyJournalName, false)
	final, decodeErr := readRustFSCopyRecord(after)
	if err != nil || decodeErr != nil || benchmarkIdentity(after) != benchmarkIdentity(cm) || final != r ||
		sourceCurrent(ctx, c.run, source) != nil || c.verifyStorageMigrationRelease(ctx, digest) != nil {
		return errRustFSCopy
	}
	return c.verifyRustFSAdoptedWriter(ctx, r, storage.Disks)
}

func rustFSAdoptedRelease(live object, r rustFSCopyRecord, renderers, original []any) bool {
	suspend := value(live, "spec", "suspend")
	if !rustFSReleaseReady(live) || conditionsTrue(valueObject(live, "status"), "Reconciling") ||
		text(live, "metadata", "labels", "kustomize.toolkit.fluxcd.io/name") != "infrastructure" ||
		text(live, "metadata", "labels", "kustomize.toolkit.fluxcd.io/namespace") != "flux-system" ||
		value(live, "metadata", "annotations", rustFSCopyOwner) != nil ||
		(r.ExplicitHelmSuspend && suspend != false || !r.ExplicitHelmSuspend && suspend != nil) ||
		!reflect.DeepEqual(renderers, value(live, "spec", "postRenderers")) {
		return false
	}
	prior := maps.Clone(live)
	spec := maps.Clone(valueObject(live, "spec"))
	spec["postRenderers"] = original
	prior["spec"] = spec
	return rustFSRecordedRelease(prior, r)
}

func rustFSAdoptedClaim(claim object, stage rustFSStageRecord) bool {
	return rustFSAdoptedClaimAtCapacity(claim, stage, rustFSSize)
}

func rustFSAdoptedClaimAtCapacity(claim object, stage rustFSStageRecord, size string) bool {
	labels := valueObject(claim, "metadata", "labels")
	if !matchesRustFSClaimShape(claim, size) || benchmarkIdentity(claim) != stage.Claim ||
		text(claim, "spec", "volumeName") != stage.PV.Name || text(claim, "status", "phase") != "Bound" ||
		text(labels, "kustomize.toolkit.fluxcd.io/name") != "infrastructure" ||
		text(labels, "kustomize.toolkit.fluxcd.io/namespace") != "flux-system" {
		return false
	}
	run := labels[rustFSStageLabel]
	owner := value(claim, "metadata", "annotations", rustFSStageOwner)
	excluded := labels[rustFSBackupExclude]
	// Flux can remove all three temporary fields when it adopts the same
	// retained claim. A partially replaced or foreign staging stamp is unsafe.
	if run == nil && owner == nil {
		return excluded == nil
	}
	return run == stage.Run && owner == stage.Run+":"+stage.Source && (excluded == nil || excluded == "true")
}

func (c client) enrollRustFSAdoptedBackup(ctx context.Context, r rustFSCopyRecord, source, digest string) error {
	claim, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, false)
	if err != nil || !rustFSAdoptedClaim(claim, r.Stage) {
		return errRustFSCopy
	}
	if value(claim, "metadata", "labels", rustFSBackupExclude) != nil {
		if sourceCurrent(ctx, c.run, source) != nil || c.verifyStorageMigrationRelease(ctx, digest) != nil {
			return errRustFSCopy
		}
		const path = "/metadata/labels/velero.io~1exclude-from-backup"
		patchErr := c.patch(ctx, "persistentvolumeclaim", rustFSNamespace, claim,
			object{"op": "test", "path": path, "value": "true"}, object{"op": "remove", "path": path})
		current, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, false)
		if err != nil || !rustFSAdoptedClaim(current, r.Stage) || value(current, "metadata", "labels", rustFSBackupExclude) != nil {
			return errors.Join(err, patchErr, errRustFSCopy)
		}
	}
	return nil
}

func (c client) verifyRustFSAdoptedWriter(ctx context.Context, r rustFSCopyRecord, disks []cnpgRecoveryDiskBinding) error {
	deployment, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil || benchmarkIdentity(deployment) != r.Original.Deployment ||
		!rustFSDeploymentReadyFor(deployment, rustFSTarget) ||
		text(deployment, "spec", "strategy", "type") != "Recreate" || value(deployment, "spec", "strategy", "rollingUpdate") != nil {
		return errRustFSCopy
	}
	pods, err := c.list(ctx, "pods", rustFSNamespace)
	pod, podErr := rustFSServingPodFor(pods, rustFSTarget)
	owners, _ := value(pod, "metadata", "ownerReferences").([]any)
	if err != nil || podErr != nil || len(owners) != 1 || benchmarkIdentity(pod) == r.Original.Pod {
		return errRustFSCopy
	}
	owner, _ := owners[0].(object)
	replicaSet, err := c.get(ctx, "replicaset", rustFSNamespace, text(owner, "name"), false)
	if err != nil || !cnpgOperatorOwner(pod, "ReplicaSet", replicaSet) ||
		!cnpgOperatorOwner(replicaSet, "Deployment", deployment) {
		return errRustFSCopy
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, false)
	if err != nil || !rustFSAdoptedClaim(claim, r.Stage) {
		return errRustFSCopy
	}
	node := text(pod, "spec", "nodeName")
	pv, vol, err := readQualifiedV2Attachment(ctx, c, claim, node, rustFSNamespace, rustFSSize, rustFSBytes, disks, errRustFSCopy)
	if err != nil || pv != r.Stage.PV || vol != r.Stage.Volume {
		return errRustFSCopy
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return err
	}
	if _, err := rustFSExactAttachment(attachments, pv.Name, node); err != nil {
		return err
	}
	if err := c.verifyRustFSOriginalDetached(ctx, r.Stage); err != nil {
		return err
	}
	if err := c.verifyRustFSClientRoutes(ctx, pod, true); err != nil {
		return err
	}
	slices, err := c.list(ctx, "endpointslices.discovery.k8s.io", rustFSNamespace)
	if err != nil {
		return err
	}
	if _, _, err := rustFSAPIEndpoint(slices, pod); err != nil {
		return err
	}
	return c.verifyRustFSObjectRead(ctx, benchmarkIdentity(pod))
}
