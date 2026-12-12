package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"
)

const recoverOpenBaoAuditReplayOperation = "recover-openbao-audit-replay"

type openBaoAuditReplayRecovery struct {
	Run, Source, Confirmation string
}

func authorizeOpenBaoAuditReplayRecovery(getenv func(string) string) (openBaoAuditReplayRecovery, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	p := strings.Split(raw, ":")
	if len(p) != 4 || p[0] != recoverOpenBaoAuditReplayOperation || !validBenchmarkOwner(p[1], p[2]) ||
		p[1] == getenv("GITHUB_RUN_ID") || !retentionDigest.MatchString(p[3]) || getenv("LONGHORN_V2_OPERATION") != recoverOpenBaoAuditReplayOperation ||
		getenv("LONGHORN_V2_DATABASE") != "" || getenv("LONGHORN_V2_NODE") != "" {
		return openBaoAuditReplayRecovery{}, errOpenBaoAuditArchive
	}
	if err := authorizeWorkflow(getenv, raw); err != nil {
		return openBaoAuditReplayRecovery{}, err
	}
	return openBaoAuditReplayRecovery{Run: p[1], Source: p[2], Confirmation: p[3]}, nil
}

func readInterruptedOpenBaoAuditReplay(ctx context.Context, c client, request openBaoAuditReplayRecovery) (openBaoAuditReplayJournal, error) {
	var zero openBaoAuditReplayJournal
	if c.context != "admin@prod" {
		return zero, errOpenBaoAuditArchive
	}
	prior, err := previousMigrationRun(ctx, c, request.Run, request.Source)
	if err != nil || value(prior, "workflow_id") != float64(401122310) {
		return zero, errOpenBaoAuditArchive
	}
	switch text(prior, "conclusion") {
	case "failure", "cancelled", "timed_out":
	default:
		return zero, errOpenBaoAuditArchive
	}
	name := openBaoAuditReplayJournalPrefix + request.Run
	cm, err := c.get(ctx, "configmap", openBaoAuditReplayJournalNS, name, false)
	if err != nil {
		return zero, errOpenBaoAuditArchive
	}
	identity := benchmarkIdentity(cm)
	record, err := readOpenBaoAuditReplayRecord(cm, identity)
	if err != nil || record.Run != request.Run || record.Source != request.Source || record.Confirmation != request.Confirmation || record.Finalized {
		return zero, errOpenBaoAuditArchive
	}
	journal := openBaoAuditReplayJournal{identity: identity, record: record}
	current, err := journal.readback(ctx, c)
	if err != nil || text(current, "metadata", "resourceVersion") != text(cm, "metadata", "resourceVersion") {
		return zero, errOpenBaoAuditArchive
	}
	return journal, nil
}

func recoverOpenBaoAuditReplayOriginal(ctx context.Context, c client) error {
	request, err := authorizeOpenBaoAuditReplayRecovery(os.Getenv)
	if err != nil {
		return err
	}
	journal, err := readInterruptedOpenBaoAuditReplay(ctx, c, request)
	if err != nil {
		return err
	}
	source := os.Getenv("GITHUB_SHA")
	if err := journal.recoverPendingAsset(ctx, c, source); err != nil {
		return err
	}
	if err := returnOpenBaoAuditOriginal(ctx, c, journal.record, source); err != nil {
		return err
	}
	if journal.record.Assets["restore"].UID != "" && journal.record.Assets["restored-volume"].UID == "" {
		helper := "docker.io/velero/velero@sha256:" + journal.record.HelperDigest
		assets, err := openBaoAuditRestoreAssets(journal.record.Run, journal.record.Evidence.Snapshot, helper)
		if err != nil || verifyInterruptedOpenBaoAuditTransferFinished(ctx, c, journal.record, assets) != nil {
			return errOpenBaoAuditArchive
		}
		if _, err := journal.observeRestoreAllocation(ctx, c, assets, source); err != nil {
			return err
		}
	}
	if journal.record.Assets["restored-pv"].UID != "" && journal.record.Assets["restored-volume"].UID != "" {
		if err := retireInterruptedOpenBaoAuditKnownScratch(ctx, c, journal.record, source); err != nil {
			return err
		}
	}
	return retireInterruptedOpenBaoAuditEmptyScope(ctx, c, journal.record, source)
}

// Classify the original independently of the temporary restore. An
// interrupted journal is never proof a provider disk actually moved.
func openBaoAuditRecoveryNeedsHandback(record openBaoAuditReplayRecord, pv object) (bool, error) {
	original := record.Evidence.Original
	disk := original.Disk
	if openBaoRetainedReleasedPV(pv, disk.PV, disk.PVC, "hcloud", hetznerCSIDriver, disk.ProviderHandle, disk.Bytes) &&
		text(pv, "spec", "csi", "fsType") == "ext4" && value(pv, "spec", "mountOptions") == nil {
		ref, err := json.Marshal(valueObject(pv, "spec", "claimRef"))
		if err == nil && string(ref) == original.ClaimReference {
			return false, nil
		}
	}
	claim := record.Assets["original-claim"]
	phase := text(pv, "status", "phase")
	if record.OriginalRebind && !record.OriginalReturned &&
		stageResourceMatches(claim, openBaoAuditOriginalClaim, openBaoAuditRestoreNamespacePrefix+record.Run) &&
		openBaoAuditOriginalComparisonPV(pv, disk, claim) && (phase == "Bound" || phase == "Released") {
		return true, nil
	}
	return false, errOpenBaoAuditArchive
}

func returnOpenBaoAuditOriginal(ctx context.Context, c client, record openBaoAuditReplayRecord, currentSource string) error {
	if c.context != "admin@prod" || !record.valid() || sourceCurrent(ctx, c.run, currentSource) != nil {
		return errOpenBaoAuditArchive
	}
	snapshot := record.Evidence.Snapshot
	original := record.Evidence.Original
	disk := original.Disk
	pv, err := c.get(ctx, "persistentvolume", "", disk.PV.Name, false)
	if err != nil {
		return err
	}
	needed, err := openBaoAuditRecoveryNeedsHandback(record, pv)
	if err != nil {
		return err
	}
	ns := openBaoAuditRestoreNamespacePrefix + record.Run
	compare, err := c.get(ctx, "pod", ns, openBaoAuditCompareName, true)
	if err != nil {
		return err
	}
	if compare != nil {
		id := record.Assets["comparator"]
		if !needed || benchmarkIdentity(compare) != id || !recoveredNativeObject(compare, "v1", "Pod", ns) {
			return errOpenBaoAuditArchive
		}
		if err := c.deleteObserved(ctx, currentSource, "/api/v1/namespaces/"+ns+"/pods/"+id.Name, compare); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		pod, err := c.get(ctx, "pod", ns, openBaoAuditCompareName, true)
		if err != nil || pod != nil {
			return errOpenBaoAuditArchive
		}
		return c.verifyOpenBaoAuditOriginalDetached(ctx, disk)
	}); err != nil {
		return err
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", ns, openBaoAuditOriginalClaim, true)
	if err != nil {
		return err
	}
	claimID := record.Assets["original-claim"]
	if claim != nil {
		desired, err := openBaoAuditOriginalClaimAsset(record.Run, original)
		if err != nil || !openBaoAuditOriginalClaimMatches(claim, desired, claimID) {
			return errOpenBaoAuditArchive
		}
		if err := c.deleteObserved(ctx, currentSource, "/api/v1/namespaces/"+ns+"/persistentvolumeclaims/"+claimID.Name, claim); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		currentClaim, err := c.get(ctx, "persistentvolumeclaim", ns, openBaoAuditOriginalClaim, true)
		if err != nil || currentClaim != nil {
			return errOpenBaoAuditArchive
		}
		pv, err = c.get(ctx, "persistentvolume", "", disk.PV.Name, false)
		if err != nil {
			return errOpenBaoAuditArchive
		}
		stillNeeded, err := openBaoAuditRecoveryNeedsHandback(record, pv)
		if err != nil || stillNeeded != needed {
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		}
		if text(pv, "status", "phase") != "Released" {
			return errOpenBaoAuditArchive
		}
		return c.verifyOpenBaoAuditOriginalDetached(ctx, disk)
	}); err != nil {
		return err
	}
	if needed {
		changes, err := openBaoAuditOriginalHandbackChanges(original, pv, claimID)
		if err != nil || sourceCurrent(ctx, c.run, currentSource) != nil {
			return errOpenBaoAuditArchive
		}
		if err := c.patch(ctx, "persistentvolume", "", pv, changes...); err != nil {
			return err
		}
	}
	observed, err := c.readOpenBaoAuditOriginal(ctx, snapshot.Pod.Name)
	if err != nil || observed != original {
		return errOpenBaoAuditArchive
	}
	return nil
}
