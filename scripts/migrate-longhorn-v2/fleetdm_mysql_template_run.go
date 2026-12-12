package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	fleetDMTemplateAdoptOperation  = "adopt-fleetdm-mysql-v2-template"
	fleetDMTemplateResumeOperation = "resume-fleetdm-mysql-v2-template"
)

func authorizeFleetDMTemplateAdoption(getenv func(string) string, operation string) (string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	prefix, previous, ok := strings.Cut(raw, ":")
	if (operation != fleetDMTemplateAdoptOperation && operation != fleetDMTemplateResumeOperation) ||
		getenv("LONGHORN_V2_OPERATION") != operation || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_DATABASE") != "" || !ok || prefix != operation || !validCanonicalRunID(previous) {
		return "", errFleetDMTemplateAdoption
	}
	return previous, authorizeWorkflow(getenv, raw)
}

func runFleetDMTemplateAdoption(ctx context.Context, c client, run, source, cutoverRun, previous string) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) ||
		(previous == "") == (cutoverRun == "") || previous == run ||
		previous != "" && !validCanonicalRunID(previous) || cutoverRun != "" && !validCanonicalRunID(cutoverRun) {
		return errFleetDMTemplateAdoption
	}
	ctx, cancel := context.WithTimeout(ctx, 22*time.Minute)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return err
	}
	cutoverCM, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMCutoverJournalName, false)
	if err != nil {
		return err
	}
	cutover, err := readFleetDMCutoverRecord(cutoverCM)
	if err != nil || cutover.Phase != "cutover-completed" || cutover.Recovery != "" {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	if previous == "" {
		if cutover.AttemptRun != cutoverRun {
			return errFleetDMTemplateAdoption
		}
		if err := c.openFleetDMTemplateAdoption(ctx, cutover, run, source, storage.Disks); err != nil {
			return err
		}
	} else {
		verifyActive := func(ctx context.Context, record fleetDMTemplateAdoptionRecord) error {
			release, err := verifyFleetDMActiveTemplate(ctx, c, record, storage.Disks)
			if err != nil || !record.ownsActiveV2HelmRelease(release) ||
				value(release, "metadata", "labels", fleetDMFluxReconcile) != nil {
				return errors.Join(err, errFleetDMTemplateAdoption)
			}
			return nil
		}
		if err := c.resumeFleetDMTemplateAdoption(ctx, cutover, run, source, previous, verifyActive); err != nil {
			return err
		}
	}
	for range 12 {
		cm, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMTemplateAdoptionJournalName, false)
		if err != nil {
			return err
		}
		record, err := readFleetDMTemplateAdoptionRecord(cm)
		if err != nil || record.AttemptRun != run || record.AttemptSource != source || !record.matchesCutover(cutover) {
			return errors.Join(err, errFleetDMTemplateAdoption)
		}
		if record.Phase == "template-active" {
			return nil
		}
		if err := c.continueFleetDMTemplateAdoption(ctx, cm, record, storage.Disks); err != nil {
			return fmt.Errorf("FleetDM template adoption stopped in phase %s: %w", record.Phase, err)
		}
	}
	return errFleetDMTemplateAdoption
}

func (r fleetDMTemplateAdoptionRecord) matchesCutover(cutover fleetDMCutoverRecord) bool {
	return r.CutoverRun == cutover.AttemptRun && r.CutoverSource == cutover.AttemptSource &&
		r.MySQLIdentity == cutover.Witness.MySQLIdentity && r.Release == cutover.Witness.Original.HelmRelease &&
		r.Serving.Controller == cutover.Witness.Original.Controller && r.Claim == cutover.Rebind.Claim &&
		r.PV == cutover.Witness.Stage.PV && r.Volume == cutover.Witness.Stage.Volume
}

func (c client) resumeFleetDMTemplateAdoption(ctx context.Context, cutover fleetDMCutoverRecord, run, source, previous string,
	verifyActive func(context.Context, fleetDMTemplateAdoptionRecord) error,
) error {
	cm, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMTemplateAdoptionJournalName, false)
	if err != nil {
		return err
	}
	record, err := readFleetDMTemplateAdoptionRecord(cm)
	if err != nil || record.AttemptRun != previous || !record.matchesCutover(cutover) {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	finished, err := readFinishedMigrationRun(ctx, c, previous, record.AttemptSource)
	if err != nil || finished.Attempt != 1 || finished.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	switch finished.Conclusion {
	case "failure", "cancelled", "timed_out":
	default:
		return errFleetDMTemplateAdoption
	}
	if record.Phase == "template-active" {
		// The prior run can write the final checkpoint and lose its readback.
		// Prove the live template and owned hold before recording a new attempt.
		if verifyActive == nil {
			return errFleetDMTemplateAdoption
		}
		if err := verifyActive(ctx, record); err != nil {
			return err
		}
	}
	record.AttemptRun, record.AttemptSource = run, source
	return c.advanceFleetDMTemplateAdoption(ctx, cm, record)
}

func (c client) continueFleetDMTemplateAdoption(ctx context.Context, cm object, record fleetDMTemplateAdoptionRecord,
	disks []cnpgRecoveryDiskBinding,
) error {
	switch record.Phase {
	case "prepared":
		record.Phase = "pause-requested"
		return c.advanceFleetDMTemplateAdoption(ctx, cm, record)
	case "pause-requested":
		return c.pauseFleetDMTemplateAdoption(ctx, cm)
	case "orphan-requested":
		return c.orphanFleetDMTemplateController(ctx, cm, disks)
	case "recreate-requested":
		return c.recreateFleetDMTemplateController(ctx, cm, disks)
	case "controller-created":
		record.Phase = "rollout-resume-requested"
		return c.advanceFleetDMTemplateAdoption(ctx, cm, record)
	case "rollout-resume-requested":
		return c.restoreFleetDMTemplateRollout(ctx, cm)
	case "rolling-restored":
		record.Phase = "helm-resume-requested"
		return c.advanceFleetDMTemplateAdoption(ctx, cm, record)
	case "helm-resume-requested":
		return c.activateFleetDMTemplateRelease(ctx, cm, disks)
	default:
		return errFleetDMTemplateAdoption
	}
}
