package main

import (
	"context"
	"errors"
	"time"
)

func fleetDMShutdownHoldOwned(pod object, original fleetDMMySQLSource, owner, source string) bool {
	raw, _ := value(pod, "metadata", "finalizers").([]any)
	index, err := fleetDMOwnedFinalizer(raw)
	return err == nil && index >= 0 && benchmarkIdentity(pod) == original.Pod &&
		text(pod, "metadata", "annotations", fleetDMPauseOwner) == owner+":"+source
}

func (c client) holdFleetDMCutoverPod(ctx context.Context, cm object, now func() time.Time) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "pod-hold-requested" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	original, err := readFleetDMMySQLSourceWithPause(ctx, c, &record)
	if err != nil || original != record.Witness.Original {
		return errors.Join(err, errFleetDMMySQLCutoverSource)
	}
	pod, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, false)
	if err != nil {
		return err
	}
	var writeErr error
	if !fleetDMShutdownHoldOwned(pod, original, record.Run, record.Source) {
		changes, err := fleetDMShutdownFinalizerChanges(pod, original, record.Run, record.Source, nil)
		if err != nil {
			return err
		}
		if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
			return err
		}
		writeErr = c.patch(ctx, "pod", fleetDMNamespace, pod, changes...)
	}
	held, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, false)
	if err != nil || !fleetDMShutdownHoldOwned(held, original, record.Run, record.Source) ||
		value(held, "metadata", "deletionTimestamp") != nil || !fleetDMOriginalRunningEpoch(held, original) {
		return errors.Join(err, writeErr, errFleetDMMySQLShutdown)
	}
	record.Phase, record.ShutdownRequested = "stop-requested", now().UTC().Format(time.RFC3339Nano)
	return c.advanceFleetDMCutover(ctx, cm, record)
}

func (c client) stopFleetDMCutover(ctx context.Context, cm object, record fleetDMCutoverRecord) error {
	pod, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, false)
	if err != nil || !fleetDMShutdownHoldOwned(pod, record.Witness.Original, record.Run, record.Source) {
		return errors.Join(err, errFleetDMMySQLShutdown)
	}
	var capture *fleetDMShutdownCapture
	if value(pod, "metadata", "deletionTimestamp") == nil && fleetDMOriginalRunningEpoch(pod, record.Witness.Original) {
		var stop func()
		capture, stop, err = c.followFleetDMShutdownLog(ctx, record.Witness.Original)
		if err != nil {
			return err
		}
		defer stop()
	}
	if err := c.requestFleetDMCutoverStop(ctx, cm); err != nil {
		return err
	}
	return c.verifyFleetDMCutoverStop(ctx, cm, time.Now, capture)
}

func (c client) requestFleetDMCutoverStop(ctx context.Context, cm object) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || record.Phase != "stop-requested" || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	original := record.Witness.Original
	release, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil || !fleetDMOwnedPause(release, original.HelmRelease, record.Run, record.Source) {
		return errors.Join(err, errFleetDMMySQLPause)
	}
	pod, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, false)
	if err != nil || !fleetDMShutdownHoldOwned(pod, original, record.Run, record.Source) {
		return errors.Join(err, errFleetDMMySQLShutdown)
	}
	sts, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil || !recoveredNativeObject(sts, "apps/v1", "StatefulSet", fleetDMNamespace) || benchmarkIdentity(sts) != original.Controller {
		return errors.Join(err, errFleetDMMySQLShutdown)
	}
	if value(sts, "spec", "replicas") == float64(0) && value(sts, "metadata", "generation") == original.Generation+1 {
		return nil
	}
	if !fleetDMMySQLStatefulSource(sts) || value(sts, "metadata", "generation") != original.Generation ||
		text(sts, "status", "currentRevision") != original.Revision ||
		value(pod, "metadata", "deletionTimestamp") != nil || !fleetDMOriginalRunningEpoch(pod, original) {
		return errFleetDMMySQLShutdown
	}
	if err := c.verifyFleetDMStageDetached(ctx, record.Witness.Stage); err != nil {
		return err
	}
	if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
		return err
	}
	writeErr := c.patch(ctx, "statefulset", fleetDMNamespace, sts,
		object{"op": "test", "path": "/spec/replicas", "value": 1},
		object{"op": "replace", "path": "/spec/replicas", "value": 0})
	current, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil || benchmarkIdentity(current) != original.Controller ||
		value(current, "metadata", "generation") != original.Generation+1 || value(current, "spec", "replicas") != float64(0) {
		return errors.Join(err, writeErr, errFleetDMMySQLShutdown)
	}
	return nil
}

func (c client) verifyFleetDMCutoverStop(ctx context.Context, cm object, now func() time.Time, capture *fleetDMShutdownCapture) error {
	record, err := readFleetDMCutoverRecord(cm)
	if err != nil || (record.Phase != "stop-requested" && record.Phase != "stop-verified") || c.context != "admin@prod" {
		return errors.Join(err, errFleetDMCutoverJournal)
	}
	requested, err := time.Parse(time.RFC3339Nano, record.ShutdownRequested)
	if err != nil {
		return errFleetDMMySQLShutdown
	}
	if record.Phase == "stop-verified" {
		current, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, true)
		if err != nil || current != nil && benchmarkIdentity(current) != record.Witness.Original.Pod {
			return errors.Join(err, errFleetDMMySQLShutdown)
		}
		if fleetDMOriginalHoldReleased(current, record) {
			return nil
		}
		// The guarded checkpoint was recorded only after the actual MySQL
		// shutdown marker and exit matched. Re-read the same exited process
		// before releasing the hold, even if the kubelet removed its log.
		observed, err := time.Parse(time.RFC3339Nano, record.ShutdownVerified)
		if err != nil {
			return errFleetDMMySQLShutdown
		}
		changes, err := fleetDMExitedOriginalHoldChanges(current, record.Witness.Original, record.Run, record.Source, requested, observed)
		if err != nil {
			return err
		}
		return c.releaseFleetDMShutdownHold(ctx, record, current, changes)
	}
	var checkedPod object
	var proof fleetDMShutdownReadback
	err = waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		pod, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, false)
		if err != nil || !fleetDMShutdownHoldOwned(pod, record.Witness.Original, record.Run, record.Source) {
			return errors.Join(errReadinessTerminal, err, errFleetDMMySQLShutdown)
		}
		if capture != nil {
			proof = fleetDMShutdownReadback{requested: requested, observed: now().UTC(), log: capture.snapshot()}
			if proveFleetDMMySQLShutdown(pod, record.Witness.Original, proof.requested, proof.observed, proof.log) == nil {
				checkedPod = pod
				return nil
			}
		}
		log, err := c.kubectl(ctx, nil, "logs", fleetDMMySQLPod, "--namespace="+fleetDMNamespace, "--container=mysql",
			"--timestamps=true", "--since-time="+record.ShutdownRequested, "--tail=100", "--limit-bytes=65536")
		if err != nil {
			return err
		}
		proof = fleetDMShutdownReadback{requested: requested, observed: now().UTC(), log: log}
		if err := proveFleetDMMySQLShutdown(pod, record.Witness.Original, proof.requested, proof.observed, proof.log); err != nil {
			return err
		}
		checkedPod = pod
		return nil
	})
	if err != nil {
		return err
	}
	changes, err := fleetDMShutdownFinalizerChanges(checkedPod, record.Witness.Original, record.Run, record.Source, &proof)
	if err != nil {
		return err
	}
	record.Phase, record.ShutdownVerified = "stop-verified", proof.observed.Format(time.RFC3339Nano)
	if err := c.advanceFleetDMCutover(ctx, cm, record); err != nil {
		return err
	}
	return c.releaseFleetDMShutdownHold(ctx, record, checkedPod, changes)
}

func (c client) releaseFleetDMShutdownHold(ctx context.Context, record fleetDMCutoverRecord, checkedPod object, changes []object) error {
	if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
		return err
	}
	writeErr := c.patch(ctx, "pod", fleetDMNamespace, checkedPod, changes...)
	current, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, true)
	if err != nil || !fleetDMOriginalHoldReleased(current, record) {
		return errors.Join(err, writeErr, errFleetDMMySQLShutdown)
	}
	return nil
}
