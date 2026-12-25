package main

import (
	"context"
	"errors"
	"time"
)

const (
	fleetDMOriginalRecoveryRequested = "original-restart-requested"
	fleetDMOriginalRecoveryStarted   = "original-restart-verified"
	fleetDMOriginalRecoveryComplete  = "original-serving"
)

func (c client) continueFleetDMOriginalRestore(ctx context.Context, cm object, r fleetDMCutoverRecord) error {
	switch r.Recovery {
	case "":
		return c.beginFleetDMOriginalRecovery(ctx, cm, r)
	case fleetDMOriginalRecoveryRequested:
		return c.restoreFleetDMOriginalWriter(ctx, cm, r)
	case fleetDMOriginalRecoveryStarted:
		return c.finishFleetDMOriginalRecovery(ctx, cm, r)
	default:
		return errFleetDMCutoverJournal
	}
}

func validFleetDMOriginalRecovery(r fleetDMCutoverRecord) bool {
	if r.Recovery == "" {
		return true
	}
	switch r.Recovery {
	case fleetDMOriginalRecoveryRequested, fleetDMOriginalRecoveryStarted, fleetDMOriginalRecoveryComplete:
	default:
		return false
	}
	switch r.Phase {
	case "stop-requested":
		return r.Copy == (fleetDMCopyCheckpoint{}) && r.Rebind == (fleetDMRebindCheckpoint{})
	case "stop-verified", "copy-requested", "copy-release-requested", "copy-verified", "copy-detached", "rebind-requested":
		return r.Copy.Pending == "" && r.Rebind.Pending == ""
	default:
		// Once either claim can have been released, resume forward with the
		// retained V2 destination. A V2 writer may already have accepted data.
		return false
	}
}

func (r fleetDMCutoverRecord) acceptsOriginalRecovery(next fleetDMCutoverRecord) bool {
	switch r.Recovery {
	case "":
		r.Recovery = fleetDMOriginalRecoveryRequested
		// A terminal retry may close an unfulfilled request after reading back
		// the named asset as absent. Already-recorded asset identities stay put.
		r.Copy.Pending, r.Rebind.Pending = "", ""
	case fleetDMOriginalRecoveryRequested:
		r.Recovery = fleetDMOriginalRecoveryStarted
	case fleetDMOriginalRecoveryStarted:
		r.Recovery = fleetDMOriginalRecoveryComplete
	default:
		return false
	}
	return r == next
}

func (c client) beginFleetDMOriginalRecovery(ctx context.Context, cm object, r fleetDMCutoverRecord) error {
	if c.context != "admin@prod" || r.Recovery != "" {
		return errFleetDMCutoverJournal
	}
	r.Recovery = fleetDMOriginalRecoveryRequested
	if !r.valid() {
		return errFleetDMCutoverJournal
	}
	return c.advanceFleetDMCutover(ctx, cm, r)
}

func (c client) restoreFleetDMOriginalWriter(ctx context.Context, cm object, r fleetDMCutoverRecord) error {
	if c.context != "admin@prod" || r.Recovery != fleetDMOriginalRecoveryRequested || !r.valid() {
		return errFleetDMCutoverJournal
	}
	original := r.Witness.Original
	helm, err := c.get(ctx, "helmrelease", fleetDMNamespace, fleetDMNamespace, false)
	if err != nil || !fleetDMOwnedPause(helm, original.HelmRelease, r.Run, r.Source) {
		return errors.Join(err, errFleetDMMySQLPause)
	}
	sts, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil {
		return err
	}
	if !fleetDMWriterStartObserved(sts, original) {
		if err := c.restartFleetDMOriginalStoppedWriter(ctx, cm, r, helm, sts); err != nil {
			return err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		return c.verifyFleetDMOriginalServing(ctx, r, false)
	}); err != nil {
		return err
	}
	r.Recovery = fleetDMOriginalRecoveryStarted
	return c.advanceFleetDMCutover(ctx, cm, r)
}

func (c client) restartFleetDMOriginalStoppedWriter(ctx context.Context, cm object, r fleetDMCutoverRecord, helm, sts object) error {
	plan := fleetDMClaimRebind{Source: r.Witness.Original, Stage: r.Witness.Stage}
	if !fleetDMOriginalRestartControllerReady(r, plan, helm, sts) {
		return errFleetDMClaimRebind
	}
	if r.Phase == "stop-verified" {
		if err := c.verifyFleetDMCutoverStop(ctx, cm, time.Now, nil); err != nil {
			return err
		}
	}
	if r.Phase == "stop-requested" {
		if err := c.releaseFleetDMEarlyOriginalHold(ctx, r); err != nil {
			return err
		}
	}
	if err := c.detachFleetDMRecoveryCopy(ctx, r); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return c.verifyFleetDMRecoverySources(ctx, r)
	}); err != nil {
		return err
	}
	if err := c.releaseFleetDMRecoveryFences(ctx, r); err != nil {
		return err
	}
	if err := c.verifyFleetDMRecoverySources(ctx, r); err != nil {
		return err
	}
	if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
		return err
	}
	sts, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil || !plan.controllerStopped(helm, sts) {
		return errors.Join(err, errFleetDMClaimRebind)
	}
	writeErr := c.patch(ctx, "statefulset", fleetDMNamespace, sts,
		object{"op": "test", "path": "/spec/replicas", "value": 0},
		object{"op": "replace", "path": "/spec/replicas", "value": 1})
	current, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil || !fleetDMWriterStartObserved(current, r.Witness.Original) {
		return errors.Join(err, writeErr, errFleetDMMySQLSource)
	}
	return nil
}

func fleetDMOriginalRestartControllerReady(r fleetDMCutoverRecord, plan fleetDMClaimRebind, helm, sts object) bool {
	if r.Phase != "stop-requested" {
		return plan.controllerStopped(helm, sts)
	}
	replicas := value(sts, "status", "replicas")
	return plan.controllerScaledToZero(helm, sts) && (replicas == float64(1) || absentOrZero(replicas))
}

func (c client) releaseFleetDMEarlyOriginalHold(ctx context.Context, r fleetDMCutoverRecord) error {
	if c.context != "admin@prod" || r.Phase != "stop-requested" || r.Recovery != fleetDMOriginalRecoveryRequested || !r.valid() {
		return errFleetDMCutoverJournal
	}
	if err := c.releaseFleetDMRecoveryFences(ctx, r); err != nil {
		return err
	}
	original, stage := fleetDMRetainedClaims(r)
	for _, expected := range []fleetDMRetainedClaim{original, stage} {
		pv, err := c.get(ctx, "persistentvolume", "", expected.pv.Name, false)
		if err != nil {
			return err
		}
		claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, expected.identity.Name, false)
		if err != nil || !expected.matchesBoundClaim(claim, pv) {
			return errors.Join(err, errFleetDMClaimRebind)
		}
	}
	if _, err := c.readFleetDMStageIdleBackend(ctx, r.Witness.Stage); err != nil {
		return err
	}
	pods, err := c.list(ctx, "pods", fleetDMNamespace)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if benchmarkIdentity(pod) != r.Witness.Original.Pod &&
			(podReferencesClaim(pod, original.identity.Name) || podReferencesClaim(pod, stage.identity.Name)) {
			return errFleetDMClaimRebind
		}
	}
	requested, err := time.Parse(time.RFC3339Nano, r.ShutdownRequested)
	if err != nil {
		return errFleetDMMySQLShutdown
	}
	if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
		return err
	}
	pod, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, true)
	if err != nil || pod == nil {
		return err
	}
	originalPod := r.Witness.Original
	if fleetDMOriginalHoldReleased(pod, r) {
		return nil
	}
	changes, err := fleetDMExitedOriginalHoldChanges(pod, originalPod, r.Run, r.Source, requested, time.Now().UTC())
	if err != nil {
		return err
	}
	writeErr := c.patch(ctx, "pod", fleetDMNamespace, pod, changes...)
	current, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, true)
	if err != nil || !fleetDMOriginalHoldReleased(current, r) {
		return errors.Join(err, writeErr, errFleetDMMySQLShutdown)
	}
	return nil
}

func fleetDMOriginalHoldReleased(pod object, r fleetDMCutoverRecord) bool {
	if pod == nil {
		return true
	}
	raw := value(pod, "metadata", "finalizers")
	finalizers, known := raw.([]any)
	if !known && raw != nil {
		return false
	}
	index, err := fleetDMOwnedFinalizer(finalizers)
	return err == nil && index < 0 && benchmarkIdentity(pod) == r.Witness.Original.Pod &&
		value(pod, "metadata", "deletionTimestamp") != nil && value(pod, "metadata", "annotations", fleetDMPauseOwner) == nil
}

func (c client) verifyFleetDMRecoverySources(ctx context.Context, r fleetDMCutoverRecord) error {
	storage, err := c.readFleetDMRebindStorage(ctx, r)
	if err != nil {
		return err
	}
	original, stage := fleetDMRetainedClaims(r)
	for _, volume := range []struct {
		witness fleetDMRetainedClaim
		pv      object
	}{{original, storage.original}, {stage, storage.staged}} {
		claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, volume.witness.identity.Name, false)
		if err != nil || !volume.witness.matchesBoundClaim(claim, volume.pv) {
			return errors.Join(err, errFleetDMClaimRebind)
		}
	}
	return nil
}

func (c client) detachFleetDMRecoveryCopy(ctx context.Context, r fleetDMCutoverRecord) error {
	name := fleetDMCopyPodStem + r.Run
	pod, err := c.get(ctx, "pod", fleetDMNamespace, name, true)
	if err != nil || pod != nil && (benchmarkIdentity(pod) != r.Copy.Pod ||
		text(pod, "metadata", "annotations", fleetDMCopyOwner) != r.Run+":"+r.Source) {
		return errors.Join(err, errFleetDMCopyQuiescence)
	}
	if pod == nil || value(pod, "metadata", "deletionTimestamp") != nil {
		return nil
	}
	return c.deleteObserved(ctx, r.AttemptSource, "/api/v1/namespaces/"+fleetDMNamespace+"/pods/"+name, pod)
}

func (c client) releaseFleetDMRecoveryFences(ctx context.Context, r fleetDMCutoverRecord) error {
	for _, asset := range []struct {
		prefix          string
		policy, binding benchmarkResource
		desired         func() (object, error)
	}{
		{"lh-fleetdm-copy-", r.Copy.Policy, r.Copy.Binding, func() (object, error) {
			return fleetDMMySQLCopyFence(r, r.Copy.Executor)
		}},
		{"lh-fleetdm-claim-", r.Rebind.Policy, r.Rebind.Binding, func() (object, error) {
			return fleetDMMySQLClaimFence(r.Run, r.Source, r.Witness.Stage.PV.Name)
		}},
	} {
		if asset.policy == (benchmarkResource{}) {
			for _, kind := range []string{keeperPolicyKind, keeperBindingKind} {
				current, err := c.get(ctx, kind, "", asset.prefix+r.Run, true)
				if err != nil || current != nil {
					return errors.Join(err, errFleetDMCutoverJournal)
				}
			}
			continue
		}
		desired, err := asset.desired()
		if err != nil {
			return err
		}
		receipt := benchmarkFenceReceipt{PolicyUID: asset.policy.UID, BindingUID: asset.binding.UID}
		if err := removeOwnedStorageFence(ctx, c, r.AttemptSource, desired, receipt, fleetDMCopyOwner); err != nil {
			return err
		}
	}
	return nil
}

func (c client) verifyFleetDMOriginalServing(ctx context.Context, r fleetDMCutoverRecord, reconciled bool) error {
	var pause *fleetDMCutoverRecord
	if !reconciled {
		pause = &r
	}
	current, err := readFleetDMMySQLSourceWithPause(ctx, c, pause)
	original := r.Witness.Original
	got := current.Volume
	got.ClaimVersion, got.PVVersion = original.Volume.ClaimVersion, original.Volume.PVVersion
	if err != nil || current.HelmRelease != original.HelmRelease || current.Controller != original.Controller ||
		current.Revision != original.Revision || current.Generation != original.Generation+2 || current.Pod == original.Pod ||
		got != original.Volume {
		return errors.Join(err, errFleetDMMySQLSource)
	}
	server, err := readFleetDMMySQLIdentity(ctx, c)
	if err != nil || fleetDMMySQLIdentityDigest(server) != r.Witness.MySQLIdentity {
		return errors.Join(err, errFleetDMMySQLSource)
	}
	if err := probeFleetDMApplication(ctx); err != nil {
		return err
	}
	source, _ := fleetDMRetainedClaims(r)
	if err := c.verifyFleetDMProviderAssignment(ctx, source, current.Node); err != nil {
		return err
	}
	latest, err := readFleetDMMySQLSourceWithPause(ctx, c, pause)
	if err != nil || latest != current {
		return errors.Join(err, errFleetDMMySQLSource)
	}
	return sourceCurrent(ctx, c.run, r.AttemptSource)
}

func (c client) finishFleetDMOriginalRecovery(ctx context.Context, cm object, r fleetDMCutoverRecord) error {
	if c.context != "admin@prod" || r.Recovery != fleetDMOriginalRecoveryStarted || !r.valid() {
		return errFleetDMCutoverJournal
	}
	if err := c.restoreFleetDMReconciliation(ctx, r); err != nil {
		return err
	}
	if err := c.verifyFleetDMOriginalServing(ctx, r, true); err != nil {
		return err
	}
	if err := c.removeFleetDMCopyWorkspace(ctx, r); err != nil {
		return err
	}
	r.Recovery = fleetDMOriginalRecoveryComplete
	return c.advanceFleetDMCutover(ctx, cm, r)
}
