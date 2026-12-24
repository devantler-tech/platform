package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

const recoverActualBudgetOffsiteOperation = "recover-actual-budget-offsite"

type actualBudgetOffsiteRecoveryRequest struct {
	Run, Source, Confirmation string
}

func authorizeActualBudgetOffsiteRecovery(getenv func(string) string) (actualBudgetOffsiteRecoveryRequest, error) {
	var zero actualBudgetOffsiteRecoveryRequest
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(confirmation, ":")
	if len(fields) != 4 || fields[0] != recoverActualBudgetOffsiteOperation ||
		getenv("LONGHORN_V2_OPERATION") != recoverActualBudgetOffsiteOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		!validBenchmarkOwner(fields[1], fields[2]) || fields[1] == getenv("GITHUB_RUN_ID") ||
		!retentionDigest.MatchString(fields[3]) {
		return zero, errActualBudgetOffsiteSource
	}
	return actualBudgetOffsiteRecoveryRequest{Run: fields[1], Source: fields[2], Confirmation: fields[3]},
		authorizeWorkflow(getenv, confirmation)
}

func readInterruptedActualBudgetOffsite(ctx context.Context, c client, request actualBudgetOffsiteRecoveryRequest) (
	actualBudgetOffsiteJournal, error,
) {
	var zero actualBudgetOffsiteJournal
	if c.context != "admin@prod" || !retentionDigest.MatchString(request.Confirmation) {
		return zero, errActualBudgetOffsiteSource
	}
	previous, err := readFinishedMigrationRunAttempt(ctx, c, request.Run, request.Source, true)
	if err != nil || previous.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	switch previous.Conclusion {
	case "failure", "cancelled", "timed_out":
	default:
		return zero, errActualBudgetOffsiteSource
	}
	current, err := c.get(ctx, "configmap", "longhorn-system", actualBudgetOffsiteAttemptPrefix+request.Run, false)
	if err != nil {
		return zero, err
	}
	j, err := parseActualBudgetOffsiteJournal(current, request.Run)
	if err != nil || j.Attempt.Source != request.Source || j.Attempt.Confirmation != request.Confirmation {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	return j, nil
}

func recoverActualBudgetOffsite(ctx context.Context, c client, release string) (string, error) {
	request, err := authorizeActualBudgetOffsiteRecovery(os.Getenv)
	if err != nil {
		return "", err
	}
	source := os.Getenv("GITHUB_SHA")
	j, err := readInterruptedActualBudgetOffsite(ctx, c, request)
	if err != nil {
		return "", err
	}
	a := j.Attempt
	helper := "docker.io/velero/velero@sha256:" + a.HelperDigest
	assets, err := a.Observation.replayAssets(a.Run, helper)
	if err != nil {
		return "", err
	}
	if _, err := j.verifyActualBudgetOffsiteRecoverySource(ctx, c, source, release); err != nil {
		return "", err
	}
	if !a.Retired && (a.Recovery == nil || !a.Recovery.Complete) {
		if err := j.bindActualBudgetOffsiteRetirement(ctx, c, source, helper, assets); err != nil {
			return "", err
		}
		if _, err := j.verifyActualBudgetOffsiteRecoverySource(ctx, c, source, release); err != nil {
			return "", err
		}
		if err := j.retireInterruptedActualBudgetStorage(ctx, c, source, helper, assets); err != nil {
			return "", err
		}
		if err := j.retireInterruptedActualBudgetControls(ctx, c, source, helper, assets); err != nil {
			return "", err
		}
	}
	if _, err := j.verifyActualBudgetOffsiteRecoverySource(ctx, c, source, release); err != nil {
		return "", err
	}
	if err := j.verifyActualBudgetOffsiteBackendAbsent(ctx, c); err != nil {
		return "", err
	}
	if err := c.verifyActualBudgetOffsiteReplayScopeClear(ctx); err != nil {
		return "", err
	}
	if !j.Attempt.Retired && !j.Attempt.Recovery.Complete {
		next := j.Attempt
		receipt := *next.Recovery
		receipt.Complete = true
		next.Recovery = &receipt
		if err := j.replace(ctx, c, source, next); err != nil {
			return "", err
		}
	}
	return keeperTemplateSHA(j.Attempt)
}

func (j actualBudgetOffsiteJournal) verifyActualBudgetOffsiteRecoverySource(ctx context.Context, c client, source, release string) (bool, error) {
	_, current, err := c.readActualBudgetOffsiteStorage(ctx)
	a := j.Attempt.Observation
	if err != nil || current.Claim != a.Claim || current.PV != a.PV || current.Volume != a.Volume ||
		sourceCurrent(ctx, c.run, source) != nil {
		return false, errors.Join(err, errActualBudgetOffsiteSource)
	}
	_, expired, err := j.readActualBudgetOffsiteRecoveryArchive(ctx, c)
	if err != nil {
		return false, err
	}
	return expired, c.verifyStorageMigrationRelease(ctx, release)
}

func (j actualBudgetOffsiteJournal) readActualBudgetOffsiteRecoveryArchive(ctx context.Context, c client) (time.Time, bool, error) {
	a := j.Attempt.Observation
	transfer, err := c.get(ctx, "podvolumebackups.velero.io", "velero", a.Backup.Transfer.Name, true)
	if err != nil {
		return time.Time{}, false, err
	}
	parent, err := c.get(ctx, "backups.velero.io", "velero", a.Backup.Parent.Name, true)
	if err != nil {
		return time.Time{}, false, err
	}
	expired, err := actualBudgetOffsiteArchiveExpired(a, parent, transfer, time.Now())
	if expired || err != nil {
		return time.Time{}, expired, err
	}
	expiry, err := time.Parse(time.RFC3339, text(parent, "status", "expiration"))
	if err != nil {
		return time.Time{}, false, err
	}
	// Backup and transfer metadata can survive a repointed storage location.
	// Verify the recorded archive custody before treating the archive as live.
	backup := a.Backup
	repo, err := c.readActualBudgetOffsiteRepository(ctx)
	if err != nil || benchmarkIdentity(repo) != backup.Repository || !seedVeleroIdentity(repo) {
		return time.Time{}, false, errors.Join(err, errActualBudgetOffsiteSource)
	}
	repoSpec, err := seedSpecDigest(repo)
	if err != nil || repoSpec != backup.RepositorySpec {
		return time.Time{}, false, errors.Join(err, errActualBudgetOffsiteSource)
	}
	location, locationSpec, err := c.readRustFSBackupLocation(ctx, time.Now())
	if err != nil || location != backup.Location || locationSpec != backup.LocationSpec || !time.Now().Before(expiry) {
		return time.Time{}, false, errors.Join(err, errActualBudgetOffsiteSource)
	}
	return expiry, false, nil
}

func actualBudgetOffsiteArchiveExpired(a actualBudgetOffsiteObservation, parent, transfer object, now time.Time) (bool, error) {
	if transfer != nil && (benchmarkIdentity(transfer) != a.Backup.Transfer || cleanVeleroResult(transfer) != nil ||
		text(transfer, "status", "snapshotID") != a.Backup.Snapshot) {
		return false, errActualBudgetOffsiteSource
	}
	recorded, recordedErr := time.Parse(time.RFC3339, a.BackupExpiresAt)
	if parent != nil {
		expires, err := time.Parse(time.RFC3339, text(parent, "status", "expiration"))
		if benchmarkIdentity(parent) != a.Backup.Parent || err != nil || recordedErr == nil && expires.Before(recorded) ||
			text(parent, "metadata", "labels", "velero.io/schedule-name") != a.BackupSchedule {
			return false, errActualBudgetOffsiteSource
		}
		phase := text(parent, "status", "phase")
		if now.Before(expires) && transfer != nil && value(parent, "metadata", "deletionTimestamp") == nil &&
			(phase == "Completed" || phase == "PartiallyFailed") {
			return false, nil
		}
		if recordedErr == nil && !now.Before(expires) {
			return true, nil
		}
		return false, errActualBudgetOffsiteSource
	}
	if recordedErr == nil && !now.Before(recorded) {
		return true, nil
	}
	return false, errActualBudgetOffsiteSource
}

func (j *actualBudgetOffsiteJournal) bindActualBudgetOffsiteRetirement(ctx context.Context, c client, source, helper string,
	assets filesystemReplayManifests,
) error {
	if j.Attempt.Recovery != nil {
		_, err := j.readback(ctx, c)
		return err
	}
	next := j.Attempt
	if next.Pending != "" {
		expected, err := next.expectedAssets()
		if err != nil || len(next.Assets) >= len(expected) {
			return errors.Join(err, errActualBudgetOffsiteSource)
		}
		pending := expected[len(next.Assets)]
		item, err := c.get(ctx, pending.resource, text(pending.desired, "metadata", "namespace"), text(pending.desired, "metadata", "name"), true)
		if err != nil {
			return err
		}
		if item != nil {
			id := benchmarkIdentity(item)
			if id.UID == j.ID.UID || !actualBudgetOffsiteAssetMatches(item, pending.desired, id, next.Run) {
				return errActualBudgetOffsiteSource
			}
			next.Assets = append(slices.Clone(next.Assets), id)
		}
		next.Pending = ""
	}
	candidate := actualBudgetOffsiteJournal{ID: j.ID, Attempt: next}
	if err := candidate.cancelActualBudgetOffsiteTransfer(ctx, c, source, assets.restore); err != nil {
		return err
	}
	var retirement actualBudgetOffsiteRetirement
	if proof := next.Proof; proof != nil {
		retirement = actualBudgetOffsiteRetirement{Pod: proof.Target.Pod, PV: proof.PV, Volume: proof.Volume}
	} else {
		bound, err := candidate.readActualBudgetOffsiteRetirement(ctx, c, helper, assets)
		if err != nil {
			return err
		}
		retirement = bound
	}
	next.Recovery = &retirement
	return j.replace(ctx, c, source, next)
}

func (j actualBudgetOffsiteJournal) readActualBudgetOffsiteTransfer(ctx context.Context, c client, desired object) (object, object, error) {
	restore, err := c.get(ctx, "restores.velero.io", "velero", actualBudgetReplayNamespacePrefix+j.Attempt.Run, true)
	if err != nil {
		return nil, nil, err
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil {
		return nil, nil, err
	}
	expired := false
	if restore == nil {
		// Velero deletes a Restore together with its expired backup.
		if _, expired, err = j.readActualBudgetOffsiteRecoveryArchive(ctx, c); err != nil {
			return nil, nil, err
		}
	}
	transfer, ok := selectActualBudgetOffsiteTransfer(j.Attempt, desired, restore, transfers, expired)
	if !ok {
		return nil, nil, errActualBudgetOffsiteSource
	}
	return restore, transfer, nil
}

func (j actualBudgetOffsiteJournal) readStoppedActualBudgetOffsiteRestore(ctx context.Context, c client, desired object) (object, error) {
	restore, transfer, err := j.readActualBudgetOffsiteTransfer(ctx, c, desired)
	if err != nil || !actualBudgetOffsiteTransferStopped(transfer) {
		return nil, errors.Join(err, errActualBudgetOffsiteSource)
	}
	return restore, nil
}

func (j actualBudgetOffsiteJournal) cancelActualBudgetOffsiteTransfer(ctx context.Context, c client, source string, desired object) error {
	_, transfer, err := j.readActualBudgetOffsiteTransfer(ctx, c, desired)
	if err != nil || actualBudgetOffsiteTransferStopped(transfer) {
		return err
	}
	identity := benchmarkIdentity(transfer)
	canceled, valid := value(transfer, "spec", "cancel").(bool)
	if !valid && value(transfer, "spec", "cancel") != nil {
		return errActualBudgetOffsiteSource
	}
	switch text(transfer, "status", "phase") {
	case "", "New", "Accepted", "Prepared", "InProgress":
	case "Canceling":
		if !canceled {
			return errActualBudgetOffsiteSource
		}
	default:
		return errActualBudgetOffsiteSource
	}
	if !canceled {
		if err := sourceCurrent(ctx, c.run, source); err != nil {
			return err
		}
		if err := c.patch(ctx, "podvolumerestores.velero.io", "velero", transfer,
			object{"op": "add", "path": "/spec/cancel", "value": true}); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		_, current, err := j.readActualBudgetOffsiteTransfer(ctx, c, desired)
		if err != nil {
			return err
		}
		if benchmarkIdentity(current) != identity {
			return errors.Join(errReadinessTerminal, errActualBudgetOffsiteSource)
		}
		if !actualBudgetOffsiteTransferStopped(current) {
			return errActualBudgetOffsiteSource
		}
		return nil
	})
}

func actualBudgetOffsiteTransferStopped(transfer object) bool {
	phase := text(transfer, "status", "phase")
	return transfer == nil || phase == "Completed" || phase == "Failed" || phase == "Canceled"
}

func selectActualBudgetOffsiteTransfer(a actualBudgetOffsiteAttempt, desired, restore object, transfers []object, expired bool) (object, bool) {
	namespace, claim, id := actualBudgetReplayNamespacePrefix+a.Run, a.asset("claim"), a.asset("restore")
	if !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") ||
		restore == nil && id.UID != "" && a.Proof == nil && a.Recovery == nil && !expired ||
		restore != nil && (!filesystemReplayRestoreMatches(restore, desired, id, actualBudgetReplayOwner, a.Run) ||
			!oldOpenBaoAuditRestoreFinished(text(restore, "status", "phase"))) {
		return nil, false
	}
	var selected object
	for _, transfer := range transfers {
		labels, spec := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec")
		if !controlledBy(transfer, restore) && text(spec, "pod", "namespace") != namespace && text(labels, "velero.io/restore-name") != namespace &&
			(id.UID == "" || text(labels, "velero.io/restore-uid") != id.UID) &&
			(claim.UID == "" || text(labels, "velero.io/pvc-uid") != claim.UID) {
			continue
		}
		podUID := text(spec, "pod", "uid")
		if selected != nil || restore == nil || !controlledBy(transfer, restore) ||
			claim.UID == "" || text(labels, "velero.io/restore-name") != namespace || text(labels, "velero.io/restore-uid") != id.UID ||
			text(labels, "velero.io/pvc-uid") != claim.UID || text(spec, "pod", "namespace") != namespace ||
			text(spec, "pod", "name") != a.Observation.Archived.Pod.Name || text(spec, "pod", "kind") != "Pod" ||
			!nativeRestoreUID(podUID) || podUID == a.Observation.Archived.Pod.UID || text(labels, "velero.io/pod-uid") != podUID ||
			a.Proof != nil && podUID != a.Proof.Target.Pod.UID ||
			a.Recovery != nil && a.Recovery.Pod.UID != "" && podUID != a.Recovery.Pod.UID ||
			text(spec, "volume") != "data" ||
			text(spec, "sourceNamespace") != actualBudgetNamespace || text(spec, "uploaderType") != "kopia" ||
			text(spec, "snapshotID") != a.Observation.Backup.Snapshot || text(spec, "backupStorageLocation") != a.Observation.Backup.Location.Name {
			return nil, false
		}
		selected = transfer
	}
	return selected, true
}

func (j actualBudgetOffsiteJournal) retireInterruptedActualBudgetControls(ctx context.Context, c client, source, helper string,
	assets filesystemReplayManifests,
) error {
	a := j.Attempt
	restore, err := j.readStoppedActualBudgetOffsiteRestore(ctx, c, assets.restore)
	if err != nil {
		return err
	}
	if restore != nil {
		if err := c.deleteObserved(ctx, source, "/apis/velero.io/v1/namespaces/velero/restores/"+a.asset("restore").Name, restore); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		item, err := j.readStoppedActualBudgetOffsiteRestore(ctx, c, assets.restore)
		if err != nil || item != nil {
			return errors.Join(err, errActualBudgetOffsiteSource)
		}
		return nil
	}); err != nil {
		return err
	}
	modifiers := a.asset("modifiers")
	name := text(assets.modifiers, "metadata", "name")
	current, err := c.get(ctx, "configmap", "velero", name, true)
	if err != nil || current != nil && !actualBudgetOffsiteAssetMatches(current, assets.modifiers, modifiers, a.Run) {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	if current != nil {
		if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/velero/configmaps/"+name, current); err != nil {
			return err
		}
	}
	if err := j.retireInterruptedActualBudgetNamespace(ctx, c, source, assets.namespace); err != nil {
		return err
	}
	policy, err := actualBudgetOffsiteReplayFence(a.Run, a.Observation.Archived, a.Observation.Backup, helper, a.Executor)
	if err != nil {
		return err
	}
	return removeReplayAdmission(ctx, c, policy, source, a.asset("policy"), a.asset("binding"), true)
}

func (j actualBudgetOffsiteJournal) retireInterruptedActualBudgetNamespace(ctx context.Context, c client, source string, desired object) error {
	a := j.Attempt
	id, name := a.asset("namespace"), text(desired, "metadata", "name")
	current, err := c.get(ctx, "namespace", "", name, true)
	if err != nil || current != nil && benchmarkIdentity(current) != id {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	if current != nil && value(current, "metadata", "deletionTimestamp") == nil {
		network := a.asset("network")
		if network.UID == "" {
			network.Namespace = name
		}
		exact, err := readEmptyFilesystemReplayNamespace(ctx, c, a.Run, a.Run, id, network, desired,
			namespaceinventory.ObserveActualBudgetOffsiteReplay, errActualBudgetOffsiteSource)
		if err != nil {
			return err
		}
		if err := c.deleteObserved(ctx, source, "/api/v1/namespaces/"+name, exact); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		item, err := c.get(ctx, "namespace", "", name, true)
		if err != nil || item != nil {
			return errors.Join(err, errActualBudgetOffsiteSource)
		}
		return nil
	})
}
