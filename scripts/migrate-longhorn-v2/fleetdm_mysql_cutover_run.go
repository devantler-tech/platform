package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	fleetDMCutoverOperation = "migrate-fleetdm-mysql-v2"
	fleetDMResumeOperation  = "resume-fleetdm-mysql-v2"
	fleetDMRestoreOperation = "restore-fleetdm-mysql-original"
)

type fleetDMCutoverInput struct {
	StageRun, StageSource, Confirmation, PreviousRun string
	RestoreOriginal                                  bool
	RuntimeSource, DispatchSource, AppliedDigest     string
}

func authorizeFleetDMCutover(getenv func(string) string, operation string) (fleetDMCutoverInput, error) {
	var input fleetDMCutoverInput
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	if getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		getenv("LONGHORN_V2_OPERATION") != operation || fields[0] != operation {
		return input, errFleetDMCutoverJournal
	}
	switch operation {
	case fleetDMCutoverOperation:
		if len(fields) != 4 || !validBenchmarkOwner(fields[1], fields[2]) || !retentionDigest.MatchString(fields[3]) {
			return input, errFleetDMCutoverJournal
		}
		input.StageRun, input.StageSource, input.Confirmation = fields[1], fields[2], fields[3]
	case fleetDMResumeOperation, fleetDMRestoreOperation:
		if len(fields) != 2 || !validCanonicalRunID(fields[1]) {
			return input, errFleetDMCutoverJournal
		}
		input.PreviousRun = fields[1]
		input.RestoreOriginal = operation == fleetDMRestoreOperation
		if !input.RestoreOriginal {
			input.RuntimeSource = getenv("LONGHORN_FLEETDM_RESUME_SOURCE")
			input.AppliedDigest = getenv("LONGHORN_FLEETDM_RESUME_DIGEST")
			if !validBenchmarkOwner(getenv("GITHUB_RUN_ID"), input.RuntimeSource) || !validFleetDMAppliedDigest(input.AppliedDigest) {
				return fleetDMCutoverInput{}, errFleetDMCutoverJournal
			}
			if input.RuntimeSource != getenv("GITHUB_SHA") {
				input.DispatchSource = getenv("GITHUB_SHA")
			}
		}
	default:
		return input, errFleetDMCutoverJournal
	}
	return input, authorizeWorkflow(getenv, raw)
}

func runFleetDMCutover(ctx context.Context, c client, run, source string, input fleetDMCutoverInput) error {
	if c.context != "admin@prod" || c.readProviderVolume == nil || !validBenchmarkOwner(run, source) {
		return errFleetDMCutoverJournal
	}
	ctx, cancel := context.WithTimeout(ctx, 42*time.Minute)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	if input.RuntimeSource != "" {
		if input.RuntimeSource != source {
			return errFleetDMCutoverJournal
		}
		if err := c.verifyFleetDMResumeRelease(ctx, input.AppliedDigest); err != nil {
			return err
		}
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return err
	}
	if err := c.openFleetDMCutover(ctx, run, source, input); err != nil {
		return err
	}
	for range 36 {
		cm, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
		if err != nil {
			return err
		}
		record, err := readFleetDMCutoverRecord(cm)
		if err != nil || record.AttemptRun != run || record.AttemptSource != source || record.AttemptDispatchSource != input.DispatchSource {
			return errors.Join(err, errFleetDMCutoverJournal)
		}
		if input.RestoreOriginal {
			if record.Recovery == fleetDMOriginalRecoveryComplete {
				return nil
			}
			if err := c.continueFleetDMOriginalRestore(ctx, cm, record); err != nil {
				return fmt.Errorf("the Fleet MySQL original recovery stopped in phase %s: %w", record.Phase, err)
			}
			continue
		}
		if record.Recovery != "" {
			return errFleetDMCutoverJournal
		}
		if record.Phase == "cutover-completed" {
			return nil
		}
		if err := c.continueFleetDMCutover(ctx, cm, record); err != nil {
			return fmt.Errorf("the Fleet MySQL migration stopped in phase %s: %w", record.Phase, err)
		}
	}
	return errFleetDMCutoverJournal
}

func (c client) openFleetDMCutover(ctx context.Context, run, source string, input fleetDMCutoverInput) error {
	cm, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, true)
	if err != nil {
		return err
	}
	if input.PreviousRun != "" {
		return c.resumeFleetDMCutover(ctx, cm, run, source, input.DispatchSource, input.PreviousRun, input.RestoreOriginal)
	}
	if cm != nil {
		return errFleetDMCutoverJournal
	}
	witness, err := bindFleetDMMySQLCutoverSource(ctx, c, run, source, input.StageRun, input.StageSource)
	if err != nil || witness.Stage.Confirmation != input.Confirmation {
		return errors.Join(err, errFleetDMMySQLCutoverSource)
	}
	if err := probeFleetDMApplication(ctx); err != nil {
		return err
	}
	helm, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil {
		return err
	}
	if _, err := fleetDMPauseReleaseChanges(helm, witness.Original.HelmRelease, run, source); err != nil {
		return err
	}
	initial := fleetDMCutoverRecord{Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		Phase: "qualified", Witness: witness, ExplicitHelmSuspend: value(helm, "spec", "suspend") != nil}
	if err := c.verifyFleetDMOriginalProviderSource(ctx, initial); err != nil {
		return err
	}
	if err := c.verifyFleetDMLogChannel(ctx, witness.Original); err != nil {
		return err
	}
	desired, err := initial.object()
	if err != nil {
		return err
	}
	_, writeErr := c.create(ctx, source, desired)
	seen, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
	actual, decodeErr := readFleetDMCutoverRecord(seen)
	if err != nil || decodeErr != nil || actual != initial {
		return errors.Join(err, decodeErr, writeErr, errFleetDMCutoverJournal)
	}
	return nil
}

func (c client) resumeFleetDMCutover(ctx context.Context, cm object, run, source, dispatchSource, previous string, restoreOriginal bool) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.AttemptRun != previous || run == previous || record.Phase == "cutover-completed" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	if !restoreOriginal && record.Recovery == fleetDMOriginalRecoveryComplete {
		finished, err := readFinishedMigrationRun(ctx, c, previous, record.workflowSource())
		if err != nil || finished.Attempt != 1 || finished.Conclusion != "success" ||
			finished.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
			return errors.Join(err, errFleetDMCutoverJournal)
		}
		return c.rearmFleetDMCutover(ctx, cm, record, run, source, dispatchSource)
	}
	if restoreOriginal {
		proposed := record
		if proposed.Recovery == "" {
			proposed.Recovery = fleetDMOriginalRecoveryRequested
			proposed.Copy.Pending, proposed.Rebind.Pending = "", ""
		}
		if !proposed.valid() || proposed.Recovery == fleetDMOriginalRecoveryComplete {
			return errFleetDMCutoverJournal
		}
	} else if record.Recovery != "" {
		return errFleetDMCutoverJournal
	}
	finished, err := readFinishedMigrationRun(ctx, c, previous, record.workflowSource())
	if err != nil || finished.Attempt != 1 || finished.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	switch finished.Conclusion {
	case "failure", "cancelled", "timed_out":
	default:
		return errFleetDMCutoverJournal
	}
	if record.Copy.Executor != "" {
		executor, err := corootKeeperFenceUser(ctx, c)
		if err != nil || executor != record.Copy.Executor {
			return errors.Join(err, errFleetDMCutoverJournal)
		}
	}
	recovered, err := c.reconcileFleetDMPendingAsset(ctx, record, restoreOriginal)
	if err != nil {
		return err
	}
	record.AttemptRun, record.AttemptSource = run, source
	record.AttemptDispatchSource = dispatchSource
	if err := c.advanceFleetDMCutover(ctx, cm, record); err != nil {
		return err
	}
	recovered.AttemptRun, recovered.AttemptSource = run, source
	recovered.AttemptDispatchSource = dispatchSource
	if recovered == record {
		return nil
	}
	current, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
	if err != nil || benchmarkIdentity(current) != benchmarkIdentity(cm) {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	bound, err := readFleetDMCutoverRecord(current)
	if err != nil || bound != record {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	return c.advanceFleetDMCutover(ctx, current, recovered)
}

func (c client) continueFleetDMCutover(ctx context.Context, cm object, record fleetDMCutoverRecord) error {
	switch record.Phase {
	case "qualified":
		record.Phase = "pause-requested"
		return c.advanceFleetDMCutover(ctx, cm, record)
	case "pause-requested":
		if err := c.verifyFleetDMCopyAdmission(ctx, record); err != nil {
			return err
		}
		if err := c.verifyFleetDMCopyPeerAdmission(ctx, record); err != nil {
			return err
		}
		return c.pauseFleetDMCutover(ctx, cm)
	case "paused":
		record.Phase = "pod-hold-requested"
		return c.advanceFleetDMCutover(ctx, cm, record)
	case "pod-hold-requested":
		return c.holdFleetDMCutoverPod(ctx, cm, time.Now)
	case "stop-requested":
		return c.stopFleetDMCutover(ctx, cm, record)
	case "stop-verified":
		if err := c.verifyFleetDMCutoverStop(ctx, cm, time.Now, nil); err != nil {
			return err
		}
		return c.requestFleetDMCopy(ctx, cm)
	case "copy-requested":
		if record.Copy.Pending != "" || record.Copy.nextAsset() != "" {
			return c.createNextFleetDMCopyAsset(ctx, cm)
		}
		return c.openFleetDMCopyGate(ctx, cm)
	case "copy-release-requested":
		if err := c.openFleetDMCopyGate(ctx, cm); err != nil {
			return err
		}
		return c.verifyFleetDMCopy(ctx, cm)
	case "copy-verified":
		return c.detachFleetDMCopiedVolumes(ctx, cm)
	case "copy-detached":
		return c.requestFleetDMRebind(ctx, cm)
	case "rebind-requested":
		if record.Rebind.Binding == (benchmarkResource{}) {
			return c.createNextFleetDMRebindFenceAsset(ctx, cm)
		}
		return c.requestFleetDMClaimRelease(ctx, cm)
	case "release-claims-requested":
		return c.releaseFleetDMRetainedClaims(ctx, cm)
	case "claims-released", "replacement-requested":
		return c.createFleetDMReplacementClaim(ctx, cm)
	case "replacement-created", "replacement-bind-requested":
		return c.bindFleetDMReplacementClaim(ctx, cm)
	case "replacement-bound":
		return c.requestFleetDMWriterStart(ctx, cm)
	case "writer-start-requested":
		return c.startFleetDMWriter(ctx, cm)
	case "writer-started":
		return c.acceptFleetDMServingV2(ctx, cm, probeFleetDMApplication)
	case "serving-v2", "helm-resume-requested":
		return c.finishFleetDMCutover(ctx, cm, probeFleetDMApplication)
	default:
		return errFleetDMCutoverJournal
	}
}
