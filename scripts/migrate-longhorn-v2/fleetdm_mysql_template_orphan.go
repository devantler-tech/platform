package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

func (r fleetDMTemplateAdoptionRecord) matchesOriginalTemplate(objects fleetDMTemplateObjects) bool {
	if qualifyFleetDMTemplateOrphan(objects.controller, objects.pod, objects.claim, r.Serving,
		r.Claim, r.PV.Name, r.Run, r.Source) != nil ||
		!recoveredNativeObject(objects.revision, "apps/v1", "ControllerRevision", fleetDMNamespace) ||
		benchmarkIdentity(objects.revision) != r.Revision ||
		!fleetDMMySQLPodOwnedBy(objects.revision, r.Serving.Controller) {
		return false
	}
	expected, strategy, err := r.objects()
	if err != nil {
		return false
	}
	replacement, err := fleetDMV2ControllerReplacement(objects.controller, r.Serving.Controller, r.Run, r.Source)
	return err == nil && reflect.DeepEqual(replacement, expected) &&
		reflect.DeepEqual(value(objects.controller, "spec", "updateStrategy"), strategy)
}

func (r fleetDMTemplateAdoptionRecord) ownedTemplatePause(release object) bool {
	return r.Serving.matchesReleaseImage(release) && fleetDMOwnedPause(release, r.Release, r.Run, r.Source) &&
		text(release, "spec", "values", "mysql", "primary", "persistence", "storageClass") == "hcloud"
}

func (c client) pauseFleetDMTemplateAdoption(ctx context.Context, cm object) error {
	record, err := readFleetDMTemplateAdoptionRecord(cm)
	if err != nil || c.context != "admin@prod" || record.Phase != "pause-requested" {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	objects, err := readFleetDMTemplateObjects(ctx, c, record.Revision.Name)
	if err != nil || !record.Serving.matchesReleaseImage(objects.release) || !record.matchesOriginalTemplate(objects) {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	var writeErr error
	if !record.ownedTemplatePause(objects.release) {
		if text(objects.release, "spec", "values", "mysql", "primary", "persistence", "storageClass") != "hcloud" ||
			(value(objects.release, "spec", "suspend") != nil) != record.ExplicitHelmSuspend {
			return errFleetDMTemplateAdoption
		}
		changes, err := fleetDMPauseReleaseChanges(objects.release, record.Release, record.Run, record.Source)
		if err != nil {
			return err
		}
		if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
			return err
		}
		writeErr = c.patch(ctx, "helmrelease", fleetDMNamespace, objects.release, changes...)
	}
	current, err := readFleetDMTemplateObjects(ctx, c, record.Revision.Name)
	if err != nil || !record.ownedTemplatePause(current.release) || !record.matchesOriginalTemplate(current) {
		return errors.Join(err, writeErr, errFleetDMTemplateAdoption)
	}
	record.Phase = "orphan-requested"
	return c.advanceFleetDMTemplateAdoption(ctx, cm, record)
}

func (c client) orphanFleetDMTemplateController(ctx context.Context, cm object, disks []cnpgRecoveryDiskBinding) error {
	record, err := readFleetDMTemplateAdoptionRecord(cm)
	if err != nil || c.context != "admin@prod" || record.Phase != "orphan-requested" {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	objects, err := readFleetDMTemplateObjects(ctx, c, record.Revision.Name)
	if err != nil || !record.ownedTemplatePause(objects.release) {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, objects.claim, record.Serving.Node, fleetDMNamespace,
		fleetDMMySQLSize, fleetDMStageBytes, disks, errFleetDMTemplateAdoption)
	if err != nil || pv != record.PV || volume != record.Volume {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	var writeErr error
	if objects.controller != nil {
		if benchmarkIdentity(objects.controller) != record.Serving.Controller {
			return errFleetDMTemplateAdoption
		}
		if value(objects.controller, "metadata", "deletionTimestamp") == nil {
			if !record.matchesOriginalTemplate(objects) {
				return errFleetDMTemplateAdoption
			}
			path := "/apis/apps/v1/namespaces/" + fleetDMNamespace + "/statefulsets/" + fleetDMMySQLController
			writeErr = c.deleteObservedWithPropagation(ctx, record.AttemptSource, path, objects.controller, "Orphan")
		}
	}
	err = waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
		current, err := readFleetDMTemplateObjects(ctx, c, record.Revision.Name)
		if err != nil || !record.ownedTemplatePause(current.release) ||
			!fleetDMOrphanedTemplateMatches(current.controller, current.pod, current.claim, current.revision,
				record.Serving, record.Claim, record.Revision, record.PV.Name) {
			return errors.Join(err, errFleetDMTemplateAdoption)
		}
		return nil
	})
	if err != nil {
		return errors.Join(err, writeErr, errFleetDMTemplateAdoption)
	}
	record.Phase = "recreate-requested"
	return c.advanceFleetDMTemplateAdoption(ctx, cm, record)
}
