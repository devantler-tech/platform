package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const observeKeeperStageOperation = "observe-coroot-keeper-stage-retirement"

var errKeeperStageRetirement = errors.New("retained Keeper pre-copy staging ownership or detachment is unverified")

type keeperStageRetirementInput struct {
	Ordinal                        int
	Run, Source, ArchiveCommitment string
}

func authorizeKeeperStageObservation(getenv func(string) string) (keeperStageRetirementInput, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	if len(fields) != 5 || getenv("LONGHORN_V2_OPERATION") != observeKeeperStageOperation ||
		fields[0] != observeKeeperStageOperation || !validBenchmarkOwner(fields[2], fields[3]) ||
		!retentionDigest.MatchString(fields[4]) || getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return keeperStageRetirementInput{}, errKeeperStageRetirement
	}
	ordinal, err := strconv.Atoi(fields[1])
	if err != nil || ordinal < 0 || ordinal > 2 || strconv.Itoa(ordinal) != fields[1] {
		return keeperStageRetirementInput{}, errKeeperStageRetirement
	}
	return keeperStageRetirementInput{ordinal, fields[2], fields[3], fields[4]}, authorizeWorkflow(getenv, raw)
}

func (input keeperStageRetirementInput) archiveName() string {
	return corootKeeperJournalName(input.Ordinal) + "-preserved-" + input.Run
}

func bindUnwrittenKeeperStage(archive object, input keeperStageRetirementInput) (corootKeeperCutoverRecord, error) {
	var record corootKeeperCutoverRecord
	raw := text(archive, "data", "record")
	uid := text(archive, "metadata", "uid")
	emptyAsset := benchmarkResource{}
	if !recoveredNativeObject(archive, "v1", "ConfigMap", "longhorn-system") ||
		text(archive, "metadata", "name") != input.archiveName() || !isolationUID.MatchString(uid) ||
		historicalCommitment(observeKeeperStageOperation, uid) != input.ArchiveCommitment ||
		value(archive, "metadata", "ownerReferences") != nil || value(archive, "immutable") != true ||
		!isolationUID.MatchString(text(archive, "data", "originalJournalUID")) || len(raw) > 256<<10 ||
		strictjson.Validate([]byte(raw), nil) != nil ||
		json.Unmarshal([]byte(raw), &record) != nil || record.Version != 1 || record.Run != input.Run ||
		record.Source != input.Source || record.Input.Ordinal != input.Ordinal ||
		input.Ordinal < 0 || input.Ordinal >= len(record.Before.Disks) || record.Phase != keeperOriginalPreserved ||
		record.ResumeRun != "" || record.ResumeSource != "" || record.Creating != "" ||
		record.CopyPod != emptyAsset || record.CopyGate != emptyAsset || record.CopyIsolation != emptyAsset || record.NewClaim != emptyAsset {
		return corootKeeperCutoverRecord{}, errKeeperStageRetirement
	}
	claim, pod := record.StagedClaim, record.StagePod
	target := record.RollbackStaging
	if claim.Name != corootKeeperStagingPrefix+input.Run || claim.Namespace != corootKeeperNamespace ||
		pod.Name != corootKeeperStagePodPrefix+input.Run || pod.Namespace != corootKeeperNamespace ||
		!isolationUID.MatchString(claim.UID) || !isolationUID.MatchString(pod.UID) ||
		target.PV.Name != "pvc-"+claim.UID || target.PV.Namespace != "" || target.Volume.Name != target.PV.Name ||
		target.Volume.Namespace != "longhorn-system" || !isolationUID.MatchString(target.PV.UID) ||
		!isolationUID.MatchString(target.Volume.UID) {
		return corootKeeperCutoverRecord{}, errKeeperStageRetirement
	}
	ids := []string{uid, claim.UID, pod.UID, target.PV.UID, target.Volume.UID}
	slices.Sort(ids)
	if len(slices.Compact(ids)) != 5 || !matchesUnwrittenKeeperStage(record) {
		return corootKeeperCutoverRecord{}, errKeeperStageRetirement
	}
	return record, nil
}

// Staging verification records the binding before any copy asset is created.
func matchesUnwrittenKeeperStage(record corootKeeperCutoverRecord) bool {
	if record.StagedFreeBytes == 0 {
		return record.Rebind == (corootKeeperRebind{})
	}
	original := record.Before.Disks[record.Input.Ordinal]
	return validKeeperStageFreeBytes(record.StagedFreeBytes) &&
		original.Claim.Name != record.StagedClaim.Name && original.Claim.UID != record.StagedClaim.UID &&
		original.PV.Name != record.RollbackStaging.PV.Name && original.PV.UID != record.RollbackStaging.PV.UID &&
		record.Rebind == (corootKeeperRebind{
			Coroot: record.Coroot, Original: original,
			StagedClaim: record.StagedClaim, StagedPV: record.RollbackStaging.PV, StagedVolume: record.RollbackStaging.Volume,
		})
}

func keeperStageReadCommand(input keeperStageRetirementInput) command {
	return func(ctx context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if data != nil || !commandContextActive(ctx) {
			return nil, errKeeperStageRetirement
		}
		switch program {
		case "git":
			if inventoryReadAllowed(program, args...) {
				return inventoryExecuteCommand(ctx, program, args...)
			}
		case "gh":
			attempt := "repos/devantler-tech/platform/actions/runs/" + input.Run + "/attempts/1"
			if slices.Equal(args, []string{"api", attempt}) {
				return inventoryExecuteCommand(ctx, program, args...)
			}
		case "kubectl":
			if keeperStageKubeReadAllowed(input, args) {
				return inventoryExecuteCommand(ctx, program, args...)
			}
		}
		return nil, errKeeperStageRetirement
	}
}

func keeperStageKubeReadAllowed(input keeperStageRetirementInput, args []string) bool {
	if len(args) < 5 || !slices.Equal(args[:3], []string{"--context=admin@prod", "--request-timeout=20s", "get"}) {
		return false
	}
	tail := args[4:]
	switch args[3] {
	case "configmap":
		return slices.Equal(tail, []string{input.archiveName(), "--output=json", "--namespace=longhorn-system"})
	case "persistentvolumeclaim":
		return slices.Equal(tail, []string{corootKeeperStagingPrefix + input.Run, "--output=json", "--namespace=" + corootKeeperNamespace})
	case "pods":
		return slices.Equal(tail, []string{"--output=json", "--namespace=" + corootKeeperNamespace})
	case "persistentvolumes", "volumeattachments.storage.k8s.io":
		return slices.Equal(tail, []string{"--output=json"})
	case "persistentvolumeclaims":
		return slices.Equal(tail, []string{"--output=json", "--all-namespaces"})
	case "volumeattachments.longhorn.io", "engines.longhorn.io", "enginefrontends.longhorn.io":
		return slices.Equal(tail, []string{"--output=json", "--namespace=longhorn-system"})
	case "persistentvolume", "volumes.longhorn.io":
		if !strings.HasPrefix(tail[0], "pvc-") || !isolationUID.MatchString(strings.TrimPrefix(tail[0], "pvc-")) {
			return false
		}
		if args[3] == "persistentvolume" {
			return slices.Equal(tail[1:], []string{"--output=json"})
		}
		return slices.Equal(tail[1:], []string{"--output=json", "--namespace=longhorn-system"})
	}
	return false
}

func verifyKeeperStageSourceAttempt(ctx context.Context, c client, input keeperStageRetirementInput) error {
	original, err := readFinishedMigrationRunAttempt(ctx, c, input.Run, input.Source, true)
	if err != nil || original.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errKeeperStageRetirement
	}
	switch original.Conclusion {
	case "failure", "cancelled", "timed_out":
		return nil
	default:
		return errKeeperStageRetirement
	}
}

// This receipt joins the preserved attempt to its detached staging allocation.
// Retirement still needs current serving evidence and an owned deletion fence.
func observeUnwrittenKeeperStage(ctx context.Context, c client, input keeperStageRetirementInput, source string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if c.context != "admin@prod" || sourceCurrent(ctx, c.run, source) != nil {
		return "", errKeeperStageRetirement
	}
	if err := verifyKeeperStageSourceAttempt(ctx, c, input); err != nil {
		return "", err
	}
	archive, err := c.get(ctx, "configmap", "longhorn-system", input.archiveName(), false)
	if err != nil {
		return "", err
	}
	record, err := bindUnwrittenKeeperStage(archive, input)
	if err != nil {
		return "", err
	}
	journal := corootKeeperJournal{c: c, record: record}
	for range 2 {
		target, err := journal.observeRetainedKeeperStaging(ctx, record)
		if err != nil || target != record.RollbackStaging {
			return "", errKeeperStageRetirement
		}
		if err := verifyKeeperStageExclusiveBinding(ctx, c, record.StagedClaim, target); err != nil {
			return "", err
		}
		if err := verifyCorootKeeperDetach(ctx, c, corootKeeperRebind{StagedPV: target.PV, StagedVolume: target.Volume}, false); err != nil {
			return "", err
		}
		volume, volumeErr := c.get(ctx, "volumes.longhorn.io", "longhorn-system", target.Volume.Name, false)
		tickets, ticketErr := c.list(ctx, "volumeattachments.longhorn.io", "longhorn-system")
		engines, engineErr := c.list(ctx, "engines.longhorn.io", "longhorn-system")
		frontends, frontendErr := c.list(ctx, "enginefrontends.longhorn.io", "longhorn-system")
		if err := errors.Join(volumeErr, ticketErr, engineErr, frontendErr); err != nil {
			return "", err
		}
		if benchmarkIdentity(volume) != target.Volume || verifyRecoveredBenchmarkDetached(volume, tickets, engines, frontends) != nil {
			return "", errKeeperStageRetirement
		}
	}
	current, err := c.get(ctx, "configmap", "longhorn-system", input.archiveName(), false)
	if err != nil || !sameElasticResourceVersion(archive, current) || sourceCurrent(ctx, c.run, source) != nil {
		return "", errKeeperStageRetirement
	}
	return keeperTemplateSHA(struct {
		Archive benchmarkResource
		Claim   benchmarkResource
		Stage   corootKeeperRetainedStage
		Source  string
	}{benchmarkIdentity(archive), record.StagedClaim, record.RollbackStaging, source})
}

func verifyKeeperStageExclusiveBinding(ctx context.Context, c client, claim benchmarkResource, target corootKeeperRetainedStage) error {
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil {
		return err
	}
	claims, err := c.list(ctx, "persistentvolumeclaims", "*")
	if err != nil {
		return err
	}
	if onlyRetainedCSIClaim(claim, target.PV, target.Volume, pvs, claims) == nil {
		return errKeeperStageRetirement
	}
	return nil
}
