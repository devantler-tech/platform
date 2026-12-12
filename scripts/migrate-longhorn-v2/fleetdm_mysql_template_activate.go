package main

import (
	"context"
	"errors"
	"maps"
	"time"
)

func (r fleetDMTemplateAdoptionRecord) matchesRollingTemplate(objects fleetDMTemplateObjects, desired, strategy object) bool {
	spec := maps.Clone(valueObject(desired, "spec"))
	spec["updateStrategy"] = strategy
	rolling := maps.Clone(desired)
	rolling["spec"] = spec
	controller := objects.controller
	generation, ok := nativeObservationUint(value(controller, "metadata", "generation"))
	observed, observedOK := nativeObservationUint(value(controller, "status", "observedGeneration"))
	return fleetDMAdoptedControllerMatches(controller, rolling, r.Serving.Controller) &&
		benchmarkIdentity(controller) == r.Replacement && r.matchesTemplateDependents(objects) &&
		fleetDMMySQLPodOwnedBy(objects.pod, r.Replacement) && fleetDMMySQLPodOwnedBy(objects.revision, r.Replacement) &&
		ok && observedOK && generation > 0 && generation == observed &&
		value(controller, "status", "readyReplicas") == float64(1) &&
		text(controller, "status", "currentRevision") == r.Serving.Revision &&
		text(controller, "status", "updateRevision") == r.Serving.Revision
}

func (c client) restoreFleetDMTemplateRollout(ctx context.Context, cm object) error {
	record, err := readFleetDMTemplateAdoptionRecord(cm)
	if err != nil || c.context != "admin@prod" || record.Phase != "rollout-resume-requested" {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	desired, strategy, err := record.objects()
	if err != nil {
		return err
	}
	var controller object
	var changes []object
	err = waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
		current, err := readFleetDMTemplateObjects(ctx, c, record.Revision.Name)
		if err != nil || !record.ownedTemplatePause(current.release) ||
			benchmarkIdentity(current.controller) != record.Replacement || !record.matchesTemplateDependents(current) ||
			!fleetDMMySQLPodOwnedBy(current.revision, record.Replacement) {
			return errors.Join(err, errFleetDMTemplateAdoption)
		}
		if record.matchesRollingTemplate(current, desired, strategy) {
			return nil
		}
		proposed, err := fleetDMRestoreTemplateRollingUpdate(current.controller, desired, current.pod, record.Serving, strategy)
		if err != nil {
			return err
		}
		controller, changes = current.controller, proposed
		return nil
	})
	if err != nil {
		return err
	}
	var writeErr error
	if len(changes) > 0 {
		if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
			return err
		}
		writeErr = c.patch(ctx, "statefulset", fleetDMNamespace, controller, changes...)
	}
	err = waitReadyWithin(ctx, 90*time.Second, func(ctx context.Context) error {
		current, err := readFleetDMTemplateObjects(ctx, c, record.Revision.Name)
		if err != nil || !record.ownedTemplatePause(current.release) || !record.matchesRollingTemplate(current, desired, strategy) {
			return errors.Join(err, errFleetDMTemplateAdoption)
		}
		return nil
	})
	if err != nil {
		return errors.Join(err, writeErr, errFleetDMTemplateAdoption)
	}
	record.Phase = "rolling-restored"
	return c.advanceFleetDMTemplateAdoption(ctx, cm, record)
}

func (r fleetDMTemplateAdoptionRecord) ownsActiveV2HelmRelease(release object) bool {
	return r.activeV2HelmRelease(release) &&
		text(release, "metadata", "annotations", fleetDMPauseOwner) == r.Run+":"+r.Source &&
		text(release, "metadata", "annotations", fleetDMFluxReconcile) == "disabled"
}

func (r fleetDMTemplateAdoptionRecord) activeV2HelmRelease(release object) bool {
	suspend := value(release, "spec", "suspend")
	generation, ok := nativeObservationUint(value(release, "metadata", "generation"))
	observed, observedOK := nativeObservationUint(value(release, "status", "observedGeneration"))
	status := valueObject(release, "status")
	return r.Serving.matchesReleaseImage(release) && fleetDMExactHelmRelease(release, r.Release) &&
		ok && observedOK && generation > 0 && generation == observed &&
		text(release, "spec", "values", "mysql", "primary", "persistence", "storageClass") == "longhorn-v2" &&
		(!r.ExplicitHelmSuspend && suspend == nil || r.ExplicitHelmSuspend && suspend == false) &&
		conditionsTrue(status, "Ready") && !conditionsTrue(status, "Reconciling")
}

func (c client) activateFleetDMTemplateRelease(ctx context.Context, cm object, disks []cnpgRecoveryDiskBinding) error {
	record, err := readFleetDMTemplateAdoptionRecord(cm)
	if err != nil || c.context != "admin@prod" || record.Phase != "helm-resume-requested" {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	desired, strategy, err := record.objects()
	if err != nil {
		return err
	}
	objects, err := readFleetDMTemplateObjects(ctx, c, record.Revision.Name)
	if err != nil || !record.matchesRollingTemplate(objects, desired, strategy) {
		return errors.Join(err, errFleetDMTemplateAdoption)
	}
	var writeErr error
	if record.ownedTemplatePause(objects.release) {
		changes, err := fleetDMTemplateHelmActivationChanges(objects.release, record.Release, record.Run, record.Source, record.ExplicitHelmSuspend)
		if err != nil {
			return err
		}
		if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
			return err
		}
		writeErr = c.patch(ctx, "helmrelease", fleetDMNamespace, objects.release, changes...)
	}
	err = waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		current, err := readFleetDMTemplateObjects(ctx, c, record.Revision.Name)
		if err != nil || !record.ownsActiveV2HelmRelease(current.release) || !record.matchesRollingTemplate(current, desired, strategy) {
			return errors.Join(err, errFleetDMTemplateAdoption)
		}
		pv, volume, err := readQualifiedV2Attachment(ctx, c, current.claim, record.Serving.Node, fleetDMNamespace,
			fleetDMMySQLSize, fleetDMStageBytes, disks, errFleetDMTemplateAdoption)
		if err != nil || pv != record.PV || volume != record.Volume {
			return errors.Join(err, errFleetDMTemplateAdoption)
		}
		_, _, version := record.Serving.mysqlArtifact()
		identity, err := readFleetDMMySQLIdentityAtVersion(ctx, c, version)
		if err != nil || fleetDMMySQLIdentityDigest(identity) != record.MySQLIdentity {
			return errors.Join(err, errFleetDMServingV2)
		}
		return probeFleetDMApplication(ctx)
	})
	if err != nil {
		return errors.Join(err, writeErr, errFleetDMTemplateAdoption)
	}
	record.Phase = "template-active"
	return c.advanceFleetDMTemplateAdoption(ctx, cm, record)
}
