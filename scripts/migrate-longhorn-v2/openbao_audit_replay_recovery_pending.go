package main

import (
	"context"
	"time"
)

func retireInterruptedOpenBaoAuditEmptyScope(ctx context.Context, c client, record openBaoAuditReplayRecord, currentSource string) error {
	assets, err := openBaoAuditRestoreAssets(record.Run, record.Evidence.Snapshot, "docker.io/velero/velero@sha256:"+record.HelperDigest)
	if err != nil {
		return err
	}
	ns := openBaoAuditRestoreNamespacePrefix + record.Run
	if err := verifyInterruptedOpenBaoAuditTransferFinished(ctx, c, record, assets); err != nil {
		return err
	}
	claim, err := readPendingOpenBaoAuditReplayScratch(ctx, c, record)
	if err != nil {
		return err
	}
	reader := record.Assets["restore-reader"]
	pod, err := c.get(ctx, "pod", ns, record.Evidence.Snapshot.Pod.Name, true)
	if err != nil || pod != nil && (benchmarkIdentity(pod) != reader ||
		!recoveredNativeObject(pod, "v1", "Pod", ns)) {
		return errOpenBaoAuditArchive
	}
	if pod != nil {
		if err := c.deleteObserved(ctx, currentSource, "/api/v1/namespaces/"+ns+"/pods/"+reader.Name, pod); err != nil {
			return err
		}
		if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
			pod, err := c.get(ctx, "pod", ns, reader.Name, true)
			if err != nil || pod != nil {
				return errOpenBaoAuditArchive
			}
			return nil
		}); err != nil {
			return err
		}
		claim, err = readPendingOpenBaoAuditReplayScratch(ctx, c, record)
		if err != nil {
			return err
		}
	}
	if claim != nil {
		path := "/api/v1/namespaces/" + ns + "/persistentvolumeclaims/" + openBaoAuditRestoreClaim
		if err := c.deleteObserved(ctx, currentSource, path, claim); err != nil {
			return err
		}
		if err := waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
			claim, err := readPendingOpenBaoAuditReplayScratch(ctx, c, record)
			if err != nil || claim != nil {
				return errOpenBaoAuditArchive
			}
			return nil
		}); err != nil {
			return err
		}
	}
	modifierName := text(assets.modifiers, "metadata", "name")
	modifier, err := c.get(ctx, "configmap", "velero", modifierName, true)
	if err != nil || modifier != nil && !openBaoAuditReplayAssetMatches(modifier, assets.modifiers, record.Assets["modifiers"]) {
		return errOpenBaoAuditArchive
	}
	if modifier != nil {
		if err := c.deleteObserved(ctx, currentSource, "/api/v1/namespaces/velero/configmaps/"+modifierName, modifier); err != nil {
			return err
		}
	}
	namespace, err := c.get(ctx, "namespace", "", ns, true)
	if err != nil {
		return err
	}
	if namespace != nil {
		network := record.Assets["network"]
		if network.UID == "" {
			network.Namespace = ns
		}
		observed, err := readEmptyOpenBaoAuditNamespace(ctx, c, record.Run, record.Run, record.Assets["namespace"], network, assets.namespace)
		if err != nil {
			return err
		}
		if err := c.deleteObserved(ctx, currentSource, "/api/v1/namespaces/"+ns, observed); err != nil {
			return err
		}
		if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
			observed, err := c.get(ctx, "namespace", "", ns, true)
			if err != nil || observed != nil {
				return errOpenBaoAuditArchive
			}
			return nil
		}); err != nil {
			return err
		}
	}
	helper := "docker.io/velero/velero@sha256:" + record.HelperDigest
	policy, _, err := openBaoAuditRestoreFence(record.Run, record.Evidence.Snapshot, helper, record.Executor)
	if err != nil {
		return err
	}
	if err := removeAuditReplayAdmission(ctx, c, record, policy, currentSource, true); err != nil {
		return err
	}
	return c.verifyOpenBaoAuditReplayScopeClear(ctx)
}

func verifyInterruptedOpenBaoAuditTransferFinished(ctx context.Context, c client, record openBaoAuditReplayRecord, plan openBaoAuditRecoveryAssets) error {
	ns := openBaoAuditRestoreNamespacePrefix + record.Run
	parent, err := c.get(ctx, "restores.velero.io", "velero", ns, true)
	if err != nil || parent != nil && (!openBaoAuditRestoreMatches(parent, plan.restore, record.Assets["restore"]) ||
		!oldOpenBaoAuditRestoreFinished(text(parent, "status", "phase"))) {
		return errOpenBaoAuditArchive
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") {
		return errOpenBaoAuditArchive
	}
	for _, transfer := range transfers {
		if (text(transfer, "spec", "pod", "namespace") == ns || text(transfer, "metadata", "labels", "velero.io/restore-name") == ns) &&
			!oldOpenBaoAuditRestoreFinished(text(transfer, "status", "phase")) {
			return errOpenBaoAuditArchive
		}
	}
	return nil
}

// An interrupted WFFC claimant is disposable only when neither Kubernetes
// nor Longhorn ever allocated its backend. An allocated copy follows a
// different retirement path with the exact PV and volume receipts.
func readPendingOpenBaoAuditReplayScratch(ctx context.Context, c client, record openBaoAuditReplayRecord) (object, error) {
	if !record.valid() {
		return nil, errOpenBaoAuditArchive
	}
	snapshot := record.Evidence.Snapshot
	assets, err := openBaoAuditRestoreAssets(record.Run, snapshot, "docker.io/velero/velero@sha256:"+record.HelperDigest)
	if err != nil {
		return nil, err
	}
	ns := openBaoAuditRestoreNamespacePrefix + record.Run
	claim, err := c.get(ctx, "persistentvolumeclaim", ns, openBaoAuditRestoreClaim, true)
	if err != nil || claim != nil && (record.Assets["restored-pv"].UID != "" || record.Assets["restored-volume"].UID != "" ||
		!openBaoAuditReplayAssetMatches(claim, assets.claim, record.Assets["restore-claim"]) ||
		text(claim, "status", "phase") != "Pending" || text(claim, "spec", "volumeName") != "") {
		return nil, errOpenBaoAuditArchive
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil || !recoveredStorageInventory(pvs, "v1", "PersistentVolume", "") {
		return nil, errOpenBaoAuditArchive
	}
	volumes, err := c.list(ctx, "volumes.longhorn.io", "longhorn-system")
	if err != nil || !recoveredStorageInventory(volumes, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		!openBaoAuditScratchHasNoBackend(record, pvs, volumes) {
		return nil, errOpenBaoAuditArchive
	}
	return claim, nil
}

func openBaoAuditScratchHasNoBackend(record openBaoAuditReplayRecord, pvs, volumes []object) bool {
	namespace := openBaoAuditRestoreNamespacePrefix + record.Run
	claim := record.Assets["restore-claim"]
	for _, pv := range pvs {
		ref := valueObject(pv, "spec", "claimRef")
		if text(ref, "namespace") == namespace || claim.UID != "" &&
			(text(ref, "uid") == claim.UID || text(pv, "metadata", "name") == "pvc-"+claim.UID ||
				text(pv, "spec", "csi", "volumeHandle") == "pvc-"+claim.UID) {
			return false
		}
	}
	for _, volume := range volumes {
		if text(volume, "status", "kubernetesStatus", "namespace") == namespace ||
			claim.UID != "" && text(volume, "metadata", "name") == "pvc-"+claim.UID {
			return false
		}
	}
	return true
}
