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
	assets, err := actualBudgetOffsiteReplayAssets(a.Run, a.Observation.Archived, a.Observation.Backup, helper)
	if err != nil {
		return "", err
	}
	if err := j.verifyActualBudgetOffsiteRecoverySource(ctx, c, source, release); err != nil {
		return "", err
	}
	if !a.Retired && (a.Recovery == nil || !a.Recovery.Complete) {
		if err := j.bindActualBudgetOffsiteRetirement(ctx, c, source, helper, assets); err != nil {
			return "", err
		}
		if err := j.retireInterruptedActualBudgetStorage(ctx, c, source, helper, assets); err != nil {
			return "", err
		}
		if err := j.retireInterruptedActualBudgetControls(ctx, c, source, helper, assets); err != nil {
			return "", err
		}
	}
	if err := j.verifyActualBudgetOffsiteRecoverySource(ctx, c, source, release); err != nil {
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

func (j actualBudgetOffsiteJournal) verifyActualBudgetOffsiteRecoverySource(ctx context.Context, c client, source, release string) error {
	_, current, err := c.readActualBudgetOffsiteStorage(ctx)
	a := j.Attempt.Observation
	if err != nil || current.Claim != a.Claim || current.PV != a.PV || current.Volume != a.Volume ||
		sourceCurrent(ctx, c.run, source) != nil {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	transfer, err := c.get(ctx, "podvolumebackups.velero.io", "velero", a.Backup.Transfer.Name, false)
	if err != nil || benchmarkIdentity(transfer) != a.Backup.Transfer || cleanVeleroResult(transfer) != nil ||
		text(transfer, "status", "snapshotID") != a.Backup.Snapshot {
		return errors.Join(err, errActualBudgetOffsiteSource)
	}
	return c.verifyStorageMigrationRelease(ctx, release)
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
	if _, err := candidate.readStoppedActualBudgetOffsiteRestore(ctx, c, assets.restore); err != nil {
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

func (j actualBudgetOffsiteJournal) readStoppedActualBudgetOffsiteRestore(ctx context.Context, c client, desired object) (object, error) {
	restore, err := c.get(ctx, "restores.velero.io", "velero", actualBudgetReplayNamespacePrefix+j.Attempt.Run, true)
	if err != nil {
		return nil, err
	}
	transfers, err := c.list(ctx, "podvolumerestores.velero.io", "velero")
	if err != nil || !actualBudgetOffsiteTransfersStopped(j.Attempt, desired, restore, transfers) {
		return nil, errors.Join(err, errActualBudgetOffsiteSource)
	}
	return restore, nil
}

func actualBudgetOffsiteTransfersStopped(a actualBudgetOffsiteAttempt, desired, restore object, transfers []object) bool {
	namespace, claim, id := actualBudgetReplayNamespacePrefix+a.Run, a.asset("claim"), a.asset("restore")
	if !recoveredStorageInventory(transfers, "velero.io/v1", "PodVolumeRestore", "velero") ||
		restore == nil && id.UID != "" && a.Proof == nil && a.Recovery == nil ||
		restore != nil && (!filesystemReplayRestoreMatches(restore, desired, id, actualBudgetReplayOwner, a.Run) ||
			!oldOpenBaoAuditRestoreFinished(text(restore, "status", "phase"))) {
		return false
	}
	related := 0
	for _, transfer := range transfers {
		labels, spec := valueObject(transfer, "metadata", "labels"), valueObject(transfer, "spec")
		if !controlledBy(transfer, restore) && text(spec, "pod", "namespace") != namespace && text(labels, "velero.io/restore-name") != namespace &&
			(id.UID == "" || text(labels, "velero.io/restore-uid") != id.UID) &&
			(claim.UID == "" || text(labels, "velero.io/pvc-uid") != claim.UID) {
			continue
		}
		related++
		phase := text(transfer, "status", "phase")
		if related != 1 || restore == nil || !controlledBy(transfer, restore) || phase != "Completed" && phase != "Failed" && phase != "Canceled" ||
			claim.UID == "" || text(labels, "velero.io/restore-name") != namespace || text(labels, "velero.io/restore-uid") != id.UID ||
			text(labels, "velero.io/pvc-uid") != claim.UID || text(spec, "pod", "namespace") != namespace ||
			text(spec, "pod", "name") != a.Observation.Archived.Pod.Name || text(spec, "volume") != "data" ||
			text(spec, "sourceNamespace") != actualBudgetNamespace || text(spec, "uploaderType") != "kopia" ||
			text(spec, "snapshotID") != a.Observation.Backup.Snapshot || text(spec, "backupStorageLocation") != a.Observation.Backup.Location.Name {
			return false
		}
	}
	return true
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
