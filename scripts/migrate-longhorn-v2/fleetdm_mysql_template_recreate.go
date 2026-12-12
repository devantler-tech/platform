package main

import (
	"context"
	"encoding/json"
	"errors"
)

func (c client) recreateFleetDMTemplateController(ctx context.Context, cm object, disks []cnpgRecoveryDiskBinding) error {
	record, err := readFleetDMTemplateAdoptionRecord(cm)
	if err != nil || c.context != "admin@prod" || record.Phase != "recreate-requested" {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	desired, _, err := record.objects()
	if err != nil {
		return err
	}
	objects, err := readFleetDMTemplateObjects(ctx, c, record.Revision.Name)
	if err != nil || !record.ownedTemplatePause(objects.release) ||
		!fleetDMTemplateClaimMatches(objects.claim, record.Claim, record.PV.Name) {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, objects.claim, record.Serving.Node, fleetDMNamespace,
		fleetDMMySQLSize, fleetDMStageBytes, disks, errFleetDMTemplateAdoption)
	if err != nil || pv != record.PV || volume != record.Volume {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	var writeErr error
	if objects.controller == nil {
		if !fleetDMOrphanedTemplateMatches(objects.controller, objects.pod, objects.claim, objects.revision,
			record.Serving, record.Claim, record.Revision, record.PV.Name) {
			return errFleetDMTemplateAdoption
		}
		if err := c.dryRunFleetDMTemplateController(ctx, desired); err != nil {
			return err
		}
		_, writeErr = c.create(ctx, record.AttemptSource, desired)
	}
	current, err := readFleetDMTemplateObjects(ctx, c, record.Revision.Name)
	if err != nil || !fleetDMAdoptedControllerMatches(current.controller, desired, record.Serving.Controller) ||
		!record.ownedTemplatePause(current.release) || !record.matchesTemplateDependents(current) {
		return errors.Join(err, writeErr, errFleetDMTemplateAdoption)
	}
	record.Phase, record.Replacement = "controller-created", benchmarkIdentity(current.controller)
	return c.advanceFleetDMTemplateAdoption(ctx, cm, record)
}

func (c client) dryRunFleetDMTemplateController(ctx context.Context, desired object) error {
	body, err := json.Marshal(desired)
	if err != nil {
		return err
	}
	raw, err := c.kubectl(ctx, body, "create", "--dry-run=server", "--filename=/dev/stdin", "--output=json")
	var server object
	if err != nil || decodeIsolationJSON(raw, &server) != nil || !fleetDMControllerHasShape(server, desired) {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	return nil
}

func (r fleetDMTemplateAdoptionRecord) matchesTemplateDependents(objects fleetDMTemplateObjects) bool {
	replacement := benchmarkIdentity(objects.controller)
	return fleetDMTemplatePodUnchanged(objects.pod, r.Serving) &&
		(absentOrEmptyArray(value(objects.pod, "metadata", "ownerReferences")) || fleetDMMySQLPodOwnedBy(objects.pod, replacement)) &&
		recoveredNativeObject(objects.revision, "apps/v1", "ControllerRevision", fleetDMNamespace) &&
		benchmarkIdentity(objects.revision) == r.Revision &&
		(absentOrEmptyArray(value(objects.revision, "metadata", "ownerReferences")) ||
			fleetDMMySQLPodOwnedBy(objects.revision, replacement)) &&
		fleetDMTemplateClaimMatches(objects.claim, r.Claim, r.PV.Name)
}
