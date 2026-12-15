package main

import (
	"context"
	"errors"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const (
	kubescapeRetireControls = "retire-controls"
	kubescapeRetireFence    = "retire-fence"
	kubescapeReplayRetired  = "retired"
)

func (j *kubescapeReplayJournal) retireKubescapeReplayControls(ctx context.Context, c client) error {
	if c.context != "admin@prod" || j.Record.Result == nil && j.Record.Failure == nil {
		return errKubescapeReplayJournal
	}
	if _, err := j.readback(ctx, c); err != nil {
		return err
	}
	storage := j.Record.scratch()
	if err := verifyKubescapeScratchAbsent(ctx, c, storage); err != nil {
		return err
	}
	assets, err := j.Record.replayAssets()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(ctx, j.Record.Archive.Expires)
	defer cancel()
	if j.Record.Retirement == kubescapeScratchRetired {
		if err := j.allowKubescapeRetirementWrite(ctx, c); err != nil {
			return err
		}
		if err := j.setKubescapeRetirement(ctx, c, kubescapeRetireControls); err != nil {
			return err
		}
	}
	if j.Record.Retirement == kubescapeRetireControls {
		if err := j.removeKubescapeReplayControls(ctx, c, assets, storage); err != nil {
			return err
		}
		if err := j.setKubescapeRetirement(ctx, c, kubescapeRetireFence); err != nil {
			return err
		}
	}
	if j.Record.Retirement == kubescapeReplayRetired {
		return c.verifyKubescapeReplayScopeClear(ctx)
	}
	if j.Record.Retirement != kubescapeRetireFence {
		return errKubescapeReplayJournal
	}
	if err := j.verifyKubescapeReplayControlsAbsent(ctx, c, storage); err != nil {
		return err
	}
	if err := c.verifyKubescapeReplayArchive(ctx, j.Record.Archive); err != nil {
		return err
	}
	executor, err := j.execution()
	if err != nil {
		return err
	}
	if err := c.verifyStorageMigrationRelease(ctx, executor.PlatformDigest); err != nil {
		return err
	}
	fence := benchmarkFenceReceipt{PolicyUID: j.Record.asset("policy").UID, BindingUID: j.Record.asset("binding").UID}
	if err := c.removeCorootPrometheusFence(ctx, executor.Source, assets.Policy, fence, errKubescapeReplayJournal); err != nil {
		return err
	}
	if err := j.setKubescapeRetirement(ctx, c, kubescapeReplayRetired); err != nil {
		return err
	}
	return c.verifyKubescapeReplayScopeClear(ctx)
}

func (j kubescapeReplayJournal) removeKubescapeReplayControls(ctx context.Context, c client, assets kubescapeReplayAssets,
	storage filesystemReplayStorage,
) error {
	if err := j.allowKubescapeRetirementWrite(ctx, c); err != nil {
		return err
	}
	if err := j.removeKubescapeVeleroRestore(ctx, c, assets, storage); err != nil {
		return err
	}
	executor, err := j.execution()
	if err != nil {
		return err
	}
	for _, control := range []struct {
		id       benchmarkResource
		manifest object
	}{
		{j.Record.asset("modifiers"), assets.Restore.modifiers},
		{j.Record.asset("witness"), assets.Witness},
	} {
		id := control.id
		current, err := c.get(ctx, "configmap", id.Namespace, id.Name, true)
		if err != nil || current != nil && benchmarkIdentity(current) != id {
			return errors.Join(err, errKubescapeReplayJournal)
		}
		if current != nil && value(current, "metadata", "deletionTimestamp") == nil {
			if !openBaoAuditReplayAssetMatches(current, control.manifest, id) {
				return errKubescapeReplayJournal
			}
			path := "/api/v1/namespaces/" + id.Namespace + "/configmaps/" + id.Name
			if err := c.deleteObserved(ctx, executor.Source, path, current); err != nil {
				return err
			}
		}
		if err := waitKubescapeReplayAssetAbsent(ctx, c, "configmap", id); err != nil {
			return err
		}
	}
	ns := j.Record.asset("namespace")
	current, err := c.get(ctx, "namespace", "", ns.Name, true)
	if err != nil || current != nil && benchmarkIdentity(current) != ns {
		return errors.Join(err, errKubescapeReplayJournal)
	}
	if current != nil && value(current, "metadata", "deletionTimestamp") == nil {
		run, originalRun := j.Record.Request.Run, ""
		if j.Record.Recovery != nil {
			originalRun = run
		}
		empty, err := readEmptyFilesystemReplayNamespace(ctx, c, run, originalRun, ns, j.Record.asset("network"),
			assets.Restore.namespace, namespaceinventory.ObserveKubescapeReplay, errKubescapeReplayJournal)
		if err != nil {
			return err
		}
		if err := c.deleteObserved(ctx, executor.Source, "/api/v1/namespaces/"+ns.Name, empty); err != nil {
			return err
		}
	}
	return waitKubescapeReplayAssetAbsent(ctx, c, "namespace", ns)
}

func (j kubescapeReplayJournal) removeKubescapeVeleroRestore(ctx context.Context, c client, assets kubescapeReplayAssets,
	storage filesystemReplayStorage,
) error {
	id := storage.Restore
	restore, err := c.get(ctx, "restores.velero.io", "velero", id.Name, true)
	if err != nil || restore != nil && benchmarkIdentity(restore) != id {
		return errors.Join(err, errKubescapeReplayJournal)
	}
	if restore != nil && value(restore, "metadata", "deletionTimestamp") == nil {
		if !filesystemReplayRestoreMatches(restore, assets.Restore.restore, id, kubescapeReplayOwner, j.Record.Request.Run) {
			return errKubescapeReplayReadback
		}
		if j.Record.Failure != nil {
			if err := j.verifyKubescapeReplayFailureQuiescent(ctx, c, assets, storage, restore); err != nil {
				return err
			}
		} else {
			if cleanVeleroResult(restore) != nil {
				return errKubescapeReplayReadback
			}
			expected := *j.Record.Result
			transfers, err := readKubescapeRelatedVeleroTransfers(ctx, c, storage, expected)
			if err != nil {
				return err
			}
			payload := kubescapeRestorePayload(j.Record.Archive.Source, assets)
			if len(transfers) != 1 || benchmarkIdentity(transfers[0]) != expected ||
				!filesystemRestoredPayload(transfers[0], restore, storage.Pod, storage.Claim, payload) {
				return errKubescapeReplayReadback
			}
		}
		path := "/apis/velero.io/v1/namespaces/velero/restores/" + id.Name
		executor, err := j.execution()
		if err != nil {
			return err
		}
		if err := c.deleteObserved(ctx, executor.Source, path, restore); err != nil {
			return err
		}
	}
	if err := waitKubescapeReplayAssetAbsent(ctx, c, "restores.velero.io", id); err != nil {
		return err
	}
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		return j.verifyKubescapeReplayTransferRetired(ctx, c, storage)
	})
}

func verifyKubescapeVeleroTransferAbsent(ctx context.Context, c client, storage filesystemReplayStorage, transfer benchmarkResource) error {
	related, err := readKubescapeRelatedVeleroTransfers(ctx, c, storage, transfer)
	if err != nil {
		return err
	}
	if len(related) != 0 {
		return errKubescapeReplayJournal
	}
	return nil
}

func readKubescapeRelatedVeleroTransfers(ctx context.Context, c client, storage filesystemReplayStorage, transfer benchmarkResource) ([]object, error) {
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil || transfers == nil || !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") {
		return nil, errors.Join(err, errKubescapeReplayJournal)
	}
	var related []object
	for _, item := range transfers {
		if kubescapeReplayRelatedTransfer(item, storage, transfer) {
			related = append(related, item)
		}
	}
	return related, nil
}

func kubescapeReplayRelatedTransfer(item object, storage filesystemReplayStorage, transfer benchmarkResource) bool {
	id := benchmarkIdentity(item)
	labels, pod := valueObject(item, "metadata", "labels"), valueObject(item, "spec", "pod")
	if id.UID == transfer.UID || id.Name == transfer.Name ||
		storage.Pod.UID != "" && text(pod, "uid") == storage.Pod.UID ||
		text(pod, "namespace") == storage.Claim.Namespace || text(labels, "velero.io/pvc-uid") == storage.Claim.UID ||
		text(labels, "velero.io/restore-name") == storage.Restore.Name || text(labels, "velero.io/restore-uid") == storage.Restore.UID {
		return true
	}
	owners, _ := value(item, "metadata", "ownerReferences").([]any)
	for _, raw := range owners {
		owner, _ := raw.(object)
		if text(owner, "uid") == storage.Restore.UID ||
			text(owner, "kind") == "Restore" && text(owner, "name") == storage.Restore.Name {
			return true
		}
	}
	return false
}

func (j kubescapeReplayJournal) verifyKubescapeReplayControlsAbsent(ctx context.Context, c client, storage filesystemReplayStorage) error {
	for _, target := range []struct {
		resource string
		id       benchmarkResource
	}{
		{"restores.velero.io", storage.Restore},
		{"configmap", j.Record.asset("modifiers")},
		{"configmap", j.Record.asset("witness")},
		{"namespace", j.Record.asset("namespace")},
	} {
		current, err := c.get(ctx, target.resource, target.id.Namespace, target.id.Name, true)
		if err != nil || current != nil {
			return errors.Join(err, errKubescapeReplayJournal)
		}
	}
	return j.verifyKubescapeReplayTransferRetired(ctx, c, storage)
}

func (j kubescapeReplayJournal) verifyKubescapeReplayTransferRetired(ctx context.Context, c client, storage filesystemReplayStorage) error {
	if failure := j.Record.Failure; failure != nil {
		if err := verifyKubescapeVeleroTransferAbsent(ctx, c, storage, failure.Transfer); err != nil {
			return err
		}
		return verifyKubescapeTransferExposureAbsent(ctx, c, failure.Transfer)
	}
	return verifyKubescapeVeleroTransferAbsent(ctx, c, storage, *j.Record.Result)
}

func waitKubescapeReplayAssetAbsent(ctx context.Context, c client, resource string, id benchmarkResource) error {
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		current, err := c.get(ctx, resource, id.Namespace, id.Name, true)
		if err != nil || current == nil {
			return err
		}
		if benchmarkIdentity(current) != id {
			return errors.Join(errReadinessTerminal, errKubescapeReplayJournal)
		}
		return errKubescapeReplayJournal
	})
}
