package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"time"
)

const (
	fleetDMStageOperation = "stage-fleetdm-mysql-v2"
	fleetDMStageBytes     = "21474836480"
)

var errFleetDMStage = errors.New("the isolated Fleet MySQL V2 staging reservation is unverified")

func authorizeFleetDMStage(getenv func(string) string) (string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	digest, ok := strings.CutPrefix(raw, fleetDMStageOperation+":")
	if !ok || !retentionDigest.MatchString(digest) || getenv("LONGHORN_V2_OPERATION") != fleetDMStageOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return "", errFleetDMStage
	}
	return digest, authorizeWorkflow(getenv, raw)
}

func runFleetDMStage(ctx context.Context, c client, run, source, confirmation string) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !retentionDigest.MatchString(confirmation) {
		return errFleetDMStage
	}
	ctx, cancel := context.WithTimeout(ctx, 16*time.Minute)
	defer cancel()
	current, digest, err := bindFleetDMMySQLObservation(ctx, c, source)
	if err != nil || digest != confirmation {
		return errors.Join(err, errFleetDMStage)
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return err
	}
	if err := verifyKeeperCopyHostname(ctx, c, current.Node); err != nil {
		return err
	}
	initial := fleetDMStageRecord{Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		Confirmation: confirmation, Node: current.Node, Phase: "claim-requested"}
	if err := c.openFleetDMStage(ctx, initial); err != nil {
		return err
	}
	for range 6 {
		cm, err := c.get(ctx, "configmap", "longhorn-system", fleetDMStageRecordName, false)
		if err != nil {
			return err
		}
		r, err := readFleetDMStageRecord(cm)
		if err != nil || r.AttemptRun != run || r.AttemptSource != source || r.Confirmation != confirmation || r.Node != current.Node {
			return errors.Join(err, errFleetDMStage)
		}
		if r.Phase == "staged-detached" {
			return c.proveFleetDMStaged(ctx, r)
		}
		if err := c.continueFleetDMStage(ctx, cm, r); err != nil {
			return err
		}
	}
	return errFleetDMStage
}

func (c client) openFleetDMStage(ctx context.Context, initial fleetDMStageRecord) error {
	cm, err := c.get(ctx, "configmap", "longhorn-system", fleetDMStageRecordName, true)
	if err != nil {
		return err
	}
	if cm == nil {
		claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, fleetDMStageClaimStem+initial.Run, true)
		if err != nil || claim != nil {
			return errors.Join(err, errFleetDMStage)
		}
		desired, err := initial.object()
		if err != nil {
			return err
		}
		_, writeErr := c.create(ctx, initial.Source, desired)
		seen, err := c.get(ctx, "configmap", "longhorn-system", fleetDMStageRecordName, false)
		actual, decodeErr := readFleetDMStageRecord(seen)
		if err != nil || decodeErr != nil || actual != initial {
			return errors.Join(err, decodeErr, writeErr, errFleetDMStage)
		}
		return nil
	}
	r, err := readFleetDMStageRecord(cm)
	if err != nil || r.Confirmation != initial.Confirmation || r.Node != initial.Node || r.AttemptRun == initial.Run {
		return errors.Join(err, errFleetDMStage)
	}
	previous, err := previousMigrationRun(ctx, c, r.AttemptRun, r.AttemptSource)
	if err != nil {
		return err
	}
	switch text(previous, "conclusion") {
	case "failure", "cancelled", "timed_out":
	case "success":
		if r.Phase != "staged-detached" {
			return errFleetDMStage
		}
	default:
		return errFleetDMStage
	}
	if r.Phase == "probe-requested" {
		pod, err := c.findFleetDMStageProbe(ctx, r)
		if err != nil {
			return err
		}
		if pod != nil {
			if !fleetDMStageProbeCreatedDuring(pod, previous) {
				return errFleetDMStage
			}
			// The prior attempt may have created its probe before the
			// journal advanced. Retain its identity and original attempt.
			r.Probe, r.ProbeRun, r.Phase = benchmarkIdentity(pod), r.AttemptRun, "probe-started"
		}
	}
	r.AttemptRun, r.AttemptSource = initial.Run, initial.Source
	return c.advanceFleetDMStage(ctx, initial.Source, cm, r)
}

func fleetDMStageProbeCreatedDuring(pod, attempt object) bool {
	created, err := time.Parse(time.RFC3339, text(pod, "metadata", "creationTimestamp"))
	started, startErr := time.Parse(time.RFC3339, text(attempt, "run_started_at"))
	finished, finishErr := time.Parse(time.RFC3339, text(attempt, "updated_at"))
	return err == nil && startErr == nil && finishErr == nil && started.Before(finished) &&
		!created.Before(started) && !created.After(finished)
}

func (c client) continueFleetDMStage(ctx context.Context, cm object, r fleetDMStageRecord) error {
	claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, fleetDMStageClaimStem+r.Run, true)
	if err != nil || claim != nil && !matchesFleetDMStageClaim(claim, r.Run, r.Source) ||
		r.Claim != (benchmarkResource{}) && benchmarkIdentity(claim) != r.Claim {
		return errors.Join(err, errFleetDMStage)
	}
	allocation := fleetDMMySQLSize
	var pending *string
	if claim == nil || text(claim, "spec", "volumeName") == "" {
		pending = &allocation
	}
	activation := temporaryV2Activation{c: c, source: r.AttemptSource, owner: r.AttemptRun, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, pending)
	if err != nil {
		return err
	}
	switch r.Phase {
	case "claim-requested":
		if claim == nil {
			_, writeErr := c.create(ctx, r.AttemptSource, fleetDMStageClaim(r.Run, r.Source))
			claim, err = c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, fleetDMStageClaimStem+r.Run, false)
			if err != nil || !matchesFleetDMStageClaim(claim, r.Run, r.Source) {
				return errors.Join(err, writeErr, errFleetDMStage)
			}
		}
		r.Claim, r.Phase = benchmarkIdentity(claim), "probe-requested"
	case "probe-requested":
		pod, err := c.ensureFleetDMStageProbe(ctx, r)
		if err != nil {
			return err
		}
		r.Probe, r.ProbeRun, r.Phase = benchmarkIdentity(pod), r.AttemptRun, "probe-started"
	case "probe-started":
		restarted, err := c.restartFleetDMStageProbe(ctx, r)
		if err != nil {
			return err
		}
		if restarted {
			r.Probe, r.ProbeRun, r.Phase = benchmarkResource{}, "", "probe-requested"
		} else {
			r.PV, r.Volume, err = c.proveFleetDMStageProbe(ctx, r, capacity.Disks)
			if err != nil {
				return err
			}
			r.Phase = "reservation-verified"
		}
	case "reservation-verified":
		if err := c.removeFleetDMStageProbe(ctx, r); err != nil {
			return err
		}
		if err := c.proveFleetDMStaged(ctx, r); err != nil {
			return err
		}
		r.Phase = "staged-detached"
	default:
		return errFleetDMStage
	}
	return c.advanceFleetDMStage(ctx, r.AttemptSource, cm, r)
}

func (c client) findFleetDMStageProbe(ctx context.Context, r fleetDMStageRecord) (object, error) {
	pod, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMStageProbeStem+r.Run, true)
	if err != nil || pod == nil {
		return pod, err
	}
	if r.Probe != (benchmarkResource{}) && benchmarkIdentity(pod) != r.Probe {
		return nil, errFleetDMStage
	}
	desired := fleetDMStageProbe(r.Run, r.Source, r.Node, r.Claim.Name)
	if text(pod, "metadata", "deletionTimestamp") != "" {
		if r.Probe == (benchmarkResource{}) {
			return nil, errFleetDMStage
		}
		return pod, nil
	}
	expected, err := c.expectedCopyPodTopology(ctx, pod, desired, r.Node)
	if err != nil || !matchStorageCopyVolumePod(pod, pod, expected, fleetDMNamespace, fleetDMStageOwner) ||
		!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) {
		return nil, errors.Join(err, errFleetDMStage)
	}
	return pod, nil
}

func (c client) ensureFleetDMStageProbe(ctx context.Context, r fleetDMStageRecord) (object, error) {
	pod, err := c.findFleetDMStageProbe(ctx, r)
	if err != nil {
		return nil, err
	}
	if pod == nil {
		_, writeErr := c.create(ctx, r.AttemptSource, fleetDMStageProbe(r.Run, r.Source, r.Node, r.Claim.Name))
		pod, err = c.findFleetDMStageProbe(ctx, r)
		if err != nil || pod == nil {
			return nil, errors.Join(err, writeErr, errFleetDMStage)
		}
	}
	if !recoveredNativeObject(pod, "v1", "Pod", fleetDMNamespace) {
		return nil, errFleetDMStage
	}
	return pod, nil
}

func (c client) restartFleetDMStageProbe(ctx context.Context, r fleetDMStageRecord) (bool, error) {
	pod, err := c.findFleetDMStageProbe(ctx, r)
	if err != nil {
		return false, err
	}
	if pod != nil && text(pod, "status", "phase") != "Failed" &&
		text(pod, "status", "phase") != "Succeeded" && text(pod, "metadata", "deletionTimestamp") == "" {
		return false, nil
	}
	if r.ProbeRun == r.AttemptRun {
		return false, errFleetDMStage
	}
	if err := c.removeFleetDMStageProbe(ctx, r); err != nil {
		return false, err
	}
	return true, nil
}

func (c client) removeFleetDMStageProbe(ctx context.Context, r fleetDMStageRecord) error {
	pod, err := c.findFleetDMStageProbe(ctx, r)
	if err != nil || pod == nil {
		return err
	}
	if text(pod, "metadata", "deletionTimestamp") != "" {
		return waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
			current, err := c.findFleetDMStageProbe(ctx, r)
			if err != nil || current == nil {
				return err
			}
			return errFleetDMStage
		})
	}
	path := "/api/v1/namespaces/" + fleetDMNamespace + "/pods/" + r.Probe.Name
	return removeScratch(ctx, c, r.AttemptSource, "pod", fleetDMNamespace, path, pod)
}
