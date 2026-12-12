package main

import (
	"context"
	"encoding/json"
	"errors"
)

func (c client) openFleetDMTemplateAdoption(ctx context.Context, cutover fleetDMCutoverRecord, run, source string,
	disks []cnpgRecoveryDiskBinding,
) error {
	if c.context != "admin@prod" {
		return errFleetDMTemplateAdoption
	}
	current, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMTemplateAdoptionJournalName, true)
	if err != nil || current != nil {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	plan, err := qualifyFleetDMTemplatePlan(ctx, c, cutover, run, source, disks)
	if err != nil {
		return err
	}
	desired, err := plan.object()
	if err != nil {
		return err
	}
	_, writeErr := c.create(ctx, source, desired)
	return c.confirmFleetDMTemplateCheckpoint(ctx, plan, benchmarkResource{}, writeErr)
}

func qualifyFleetDMTemplatePlan(ctx context.Context, c client, cutover fleetDMCutoverRecord, run, source string,
	disks []cnpgRecoveryDiskBinding,
) (fleetDMTemplateAdoptionRecord, error) {
	var record fleetDMTemplateAdoptionRecord
	if c.context != "admin@prod" || c.readProviderVolume == nil || !validBenchmarkOwner(run, source) ||
		!cutover.valid() || cutover.Phase != "cutover-completed" || cutover.Recovery != "" {
		return record, errFleetDMTemplateAdoption
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return record, err
	}
	finished, err := readFinishedMigrationRun(ctx, c, cutover.AttemptRun, cutover.workflowSource())
	if err != nil || finished.Attempt != 1 || finished.Conclusion != "success" {
		return record, errors.Join(err, errFleetDMTemplateAdoption)
	}
	claim, stage := cutover.Rebind.Claim, cutover.Witness.Stage
	serving, err := readFleetDMServingV2(ctx, c, cutover, claim, disks, true)
	if err != nil {
		return record, err
	}
	observed, err := readFleetDMTemplateObjects(ctx, c, serving.Revision)
	if err != nil {
		return record, err
	}
	if err := qualifyFleetDMTemplateOrphan(observed.controller, observed.pod, observed.claim, serving,
		claim, stage.PV.Name, run, source); err != nil {
		return record, err
	}
	release := cutover.Witness.Original.HelmRelease
	if _, err := fleetDMPauseReleaseChanges(observed.release, release, run, source); err != nil {
		return record, err
	}
	if !serving.matchesReleaseImage(observed.release) ||
		text(observed.release, "spec", "values", "mysql", "primary", "persistence", "storageClass") != "hcloud" {
		return record, errFleetDMTemplateAdoption
	}
	if !recoveredNativeObject(observed.revision, "apps/v1", "ControllerRevision", fleetDMNamespace) ||
		text(observed.revision, "metadata", "name") != serving.Revision ||
		!fleetDMMySQLPodOwnedBy(observed.revision, serving.Controller) {
		return record, errFleetDMTemplateAdoption
	}
	_, _, version := serving.mysqlArtifact()
	identity, err := readFleetDMMySQLIdentityAtVersion(ctx, c, version)
	if err != nil || fleetDMMySQLIdentityDigest(identity) != cutover.Witness.MySQLIdentity {
		return record, errors.Join(err, errFleetDMServingV2)
	}
	old, _ := fleetDMRetainedClaims(cutover)
	disk, err := c.readProviderVolume(ctx, old.handle)
	if err != nil || !old.matchesDetachedProvider(disk) {
		return record, errors.Join(err, errFleetDMServingV2)
	}
	if err := probeFleetDMApplication(ctx); err != nil {
		return record, err
	}
	recheck, err := readFleetDMServingV2(ctx, c, cutover, claim, disks, true)
	if err != nil || recheck != serving {
		return record, errors.Join(err, errFleetDMServingV2)
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return record, err
	}
	desired, err := fleetDMV2ControllerReplacement(observed.controller, serving.Controller, run, source)
	if err != nil {
		return record, err
	}
	controllerJSON, err := json.Marshal(desired)
	strategyJSON, strategyErr := json.Marshal(value(observed.controller, "spec", "updateStrategy"))
	if err != nil || strategyErr != nil {
		return record, errors.Join(err, strategyErr)
	}
	record = fleetDMTemplateAdoptionRecord{Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		CutoverRun: cutover.AttemptRun, CutoverSource: cutover.AttemptSource, Phase: "prepared", Serving: serving,
		MySQLIdentity: cutover.Witness.MySQLIdentity,
		Release:       release, Claim: claim, PV: stage.PV, Volume: stage.Volume, Revision: benchmarkIdentity(observed.revision),
		ControllerJSON: string(controllerJSON), StrategyJSON: string(strategyJSON),
		ExplicitHelmSuspend: value(observed.release, "spec", "suspend") != nil}
	if !record.valid() {
		return fleetDMTemplateAdoptionRecord{}, errFleetDMTemplateAdoption
	}
	return record, nil
}

type fleetDMTemplateObjects struct {
	controller, pod, claim, release, revision object
}

func readFleetDMTemplateObjects(ctx context.Context, c client, revisionName string) (fleetDMTemplateObjects, error) {
	var objects fleetDMTemplateObjects
	for _, read := range []struct {
		kind, name string
		optional   bool
		out        *object
	}{
		{"statefulset", fleetDMMySQLController, true, &objects.controller},
		{"pod", fleetDMMySQLPod, false, &objects.pod},
		{"persistentvolumeclaim", fleetDMMySQLClaim, false, &objects.claim},
		{"helmrelease", fleetDMNamespace, false, &objects.release},
		{"controllerrevision", revisionName, false, &objects.revision},
	} {
		current, err := c.get(ctx, read.kind, fleetDMNamespace, read.name, read.optional)
		if err != nil {
			return fleetDMTemplateObjects{}, err
		}
		*read.out = current
	}
	return objects, nil
}
