package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
)

const rustFSStageOperation = "stage-rustfs-v2"

type rustFSStageInput struct {
	Source, DispatchSource, AppliedDigest, Confirmation string
}

func authorizeRustFSStage(getenv func(string) string) (rustFSStageInput, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	confirmation, ok := strings.CutPrefix(raw, rustFSStageOperation+":")
	run, dispatch := getenv("GITHUB_RUN_ID"), getenv("GITHUB_SHA")
	source, digest := getenv("LONGHORN_RUSTFS_STAGE_SOURCE"), getenv("LONGHORN_RUSTFS_STAGE_DIGEST")
	if !ok || !retentionDigest.MatchString(confirmation) || getenv("LONGHORN_V2_OPERATION") != rustFSStageOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		!validBenchmarkOwner(run, source) || !validBenchmarkOwner(run, dispatch) || !validFleetDMAppliedDigest(digest) {
		return rustFSStageInput{}, fmt.Errorf("RustFS staging inputs: %w", errRustFSStage)
	}
	input := rustFSStageInput{Source: source, AppliedDigest: digest, Confirmation: confirmation}
	if dispatch != source {
		input.DispatchSource = dispatch
	}
	return input, authorizeWorkflow(getenv, raw)
}

func runRustFSStage(ctx context.Context, c client, run string, input rustFSStageInput) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, input.Source) || !retentionDigest.MatchString(input.Confirmation) {
		return errRustFSStage
	}
	ctx, cancel := context.WithTimeout(ctx, 16*time.Minute)
	defer cancel()
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return err
	}
	current, digest, err := observeRustFS(ctx, c, input.Source)
	if err != nil {
		return fmt.Errorf("RustFS staging source observation: %w", errors.Join(err, errRustFSStage))
	}
	if digest != input.Confirmation {
		return fmt.Errorf("RustFS staging source observation differs from the confirmation: %w", errRustFSStage)
	}
	if err := c.verifyStorageMigrationRelease(ctx, input.AppliedDigest); err != nil {
		return err
	}
	initial := rustFSStageRecord{
		Run: run, Source: input.Source, AttemptRun: run, AttemptSource: input.Source,
		AttemptDispatchSource: input.DispatchSource, Confirmation: input.Confirmation,
		Original: current.Claim, OriginalPV: current.PV, OriginalVolume: current.Volume,
	}
	if err := c.openRustFSStage(ctx, initial, current.Node); err != nil {
		return fmt.Errorf("RustFS staging reservation: %w", err)
	}
	for range 6 {
		cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSStageRecordName, false)
		if err != nil {
			return err
		}
		record, err := readRustFSStageRecord(cm)
		if err != nil || record.AttemptRun != run || record.AttemptSource != input.Source ||
			record.AttemptDispatchSource != input.DispatchSource || record.Confirmation != input.Confirmation {
			return errors.Join(err, errRustFSStage)
		}
		if record.Detached {
			if err := c.verifyRustFSStageDetached(ctx, record); err != nil {
				return err
			}
			after, observed, err := observeRustFS(ctx, c, input.Source)
			if err != nil || after != current || observed != input.Confirmation {
				return errors.Join(err, errRustFSStage)
			}
			return nil
		}
		if err := c.advanceRustFSStage(ctx, cm, record); err != nil {
			return err
		}
	}
	return errRustFSStage
}

func (c client) openRustFSStage(ctx context.Context, initial rustFSStageRecord, currentNode string) error {
	cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSStageRecordName, true)
	if err != nil {
		return err
	}
	replaced, err := c.prepareRustFSStageReplacement(ctx, cm, initial)
	if err != nil {
		return err
	}
	if replaced {
		cm = nil
	}
	if cm == nil {
		claim, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, true)
		if err != nil || claim != nil {
			return fmt.Errorf("the staging claim is not proven absent: %w", errors.Join(err, errRustFSStage))
		}
		size := rustFSSize
		activation := temporaryV2Activation{c: c, source: initial.Source, owner: initial.Run, pools: c.inventoryPools}
		capacity, err := activation.observeRecoveryStorage(ctx, &size)
		if err != nil || len(capacity.Targets) != len(temporaryV2Selections) {
			return fmt.Errorf("the three staging workers are unverified: %w", errors.Join(err, errRustFSStage))
		}
		initial.Node = capacity.Disks[0].Node
		if slices.ContainsFunc(capacity.Disks, func(d cnpgRecoveryDiskBinding) bool { return d.Node == currentNode }) {
			initial.Node = currentNode
		}
		if err := verifyKeeperCopyHostname(ctx, c, initial.Node); err != nil {
			return err
		}
		if err := c.verifyRustFSStageAdmission(ctx, initial); err != nil {
			return err
		}
		desired, err := initial.object()
		if err != nil {
			return fmt.Errorf("the staging journal input is unverified: %w", err)
		}
		_, writeErr := c.create(ctx, initial.Source, desired)
		seen, err := c.get(ctx, "configmap", "longhorn-system", rustFSStageRecordName, false)
		stored, decodeErr := readRustFSStageRecord(seen)
		if err != nil || decodeErr != nil || stored != initial {
			return fmt.Errorf("the staging journal was not read back exactly: %w", errors.Join(err, decodeErr, writeErr, errRustFSStage))
		}
		return nil
	}
	record, err := readRustFSStageRecord(cm)
	if err != nil || record.Original != initial.Original || record.OriginalPV != initial.OriginalPV ||
		record.OriginalVolume != initial.OriginalVolume || record.AttemptRun == initial.Run {
		return errors.Join(err, errRustFSStage)
	}
	previous, err := previousMigrationRun(ctx, c, record.AttemptRun, record.workflowSource())
	if err != nil || text(previous, "path") != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errors.Join(err, errRustFSStage)
	}
	switch text(previous, "conclusion") {
	case "failure", "cancelled", "timed_out":
	case "success":
		if !record.Detached {
			return errRustFSStage
		}
	default:
		return errRustFSStage
	}
	next := record
	if record.Claim != (benchmarkResource{}) && record.Probe == (benchmarkResource{}) {
		probe, err := c.readRustFSStageProbe(ctx, record)
		if err != nil {
			return err
		}
		if probe != nil {
			if !fleetDMStageProbeCreatedDuring(probe, previous) {
				return errRustFSStage
			}
			next.Probe, next.ProbeRun = benchmarkIdentity(probe), record.AttemptRun
		}
	}
	next.AttemptRun, next.AttemptSource = initial.Run, initial.Source
	next.AttemptDispatchSource = initial.AttemptDispatchSource
	next.Confirmation = initial.Confirmation
	return c.writeRustFSStage(ctx, cm, record, next)
}

func (c client) writeRustFSStage(ctx context.Context, cm object, prior, next rustFSStageRecord) error {
	if !prior.accepts(next) {
		return errRustFSStage
	}
	if err := sourceCurrent(ctx, c.run, next.AttemptSource); err != nil {
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	writeErr := c.patch(ctx, "configmap", "longhorn-system", cm,
		object{"op": "test", "path": "/data/record", "value": text(cm, "data", "record")},
		object{"op": "replace", "path": "/data/record", "value": string(raw)})
	seen, err := c.get(ctx, "configmap", "longhorn-system", rustFSStageRecordName, false)
	stored, decodeErr := readRustFSStageRecord(seen)
	if err != nil || decodeErr != nil || benchmarkIdentity(seen) != benchmarkIdentity(cm) || stored != next {
		return errors.Join(err, decodeErr, writeErr, errRustFSStage)
	}
	return nil
}

func (c client) advanceRustFSStage(ctx context.Context, cm object, record rustFSStageRecord) error {
	claim, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, true)
	var zero benchmarkResource
	if err != nil || claim != nil && !matchesRustFSStageClaim(claim, record) ||
		record.Claim != zero && benchmarkIdentity(claim) != record.Claim {
		return errors.Join(err, errRustFSStage)
	}
	size := rustFSSize
	var reservation *string
	if claim == nil || text(claim, "spec", "volumeName") == "" {
		reservation = &size
	}
	activation := temporaryV2Activation{c: c, source: record.AttemptSource, owner: record.AttemptRun, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, reservation)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(capacity.Disks, func(d cnpgRecoveryDiskBinding) bool { return d.Node == record.Node }) {
		return fmt.Errorf("the recorded staging worker is no longer enrolled: %w", errRustFSStage)
	}
	if err := verifyKeeperCopyHostname(ctx, c, record.Node); err != nil {
		return err
	}
	next := record
	switch {
	case record.Claim == zero:
		if claim == nil {
			_, writeErr := c.create(ctx, record.AttemptSource, rustFSStageClaim(record))
			claim, err = c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, false)
			if err != nil || !matchesRustFSStageClaim(claim, record) {
				return errors.Join(err, writeErr, errRustFSStage)
			}
		}
		next.Claim = benchmarkIdentity(claim)
	case record.Probe == zero:
		if err := c.verifyRustFSStageConsumers(ctx, zero); err != nil {
			return err
		}
		probe, err := c.readRustFSStageProbe(ctx, record)
		if err != nil {
			return err
		}
		if probe == nil {
			if err := c.verifyRustFSStageAdmission(ctx, record); err != nil {
				return err
			}
			_, writeErr := c.create(ctx, record.AttemptSource, rustFSStageProbe(record))
			probe, err = c.readRustFSStageProbe(ctx, record)
			if err != nil || probe == nil {
				return errors.Join(err, writeErr, errRustFSStage)
			}
		}
		next.Probe, next.ProbeRun = benchmarkIdentity(probe), record.AttemptRun
	case record.PV == zero:
		probe, err := c.readRustFSStageProbe(ctx, record)
		if err != nil {
			return err
		}
		if probe == nil || text(probe, "status", "phase") == "Failed" || text(probe, "status", "phase") == "Succeeded" ||
			value(probe, "metadata", "deletionTimestamp") != nil {
			if record.ProbeRun == record.AttemptRun {
				return errRustFSStage
			}
			if err := c.removeRustFSStageProbe(ctx, record); err != nil {
				return err
			}
			next.Probe, next.ProbeRun = zero, ""
		} else {
			next.PV, next.Volume, err = c.proveRustFSStageProbe(ctx, record, capacity.Disks)
			if err != nil {
				if record.ProbeRun == record.AttemptRun || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
					return err
				}
				if resetErr := c.resetRustFSUnscheduledProbe(ctx, record); resetErr != nil {
					return errors.Join(err, resetErr)
				}
				next.Probe, next.ProbeRun = zero, ""
				next.PV, next.Volume = zero, zero
			}
		}
	default:
		if err := c.removeRustFSStageProbe(ctx, record); err != nil {
			return err
		}
		if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
			return c.verifyRustFSStageDetached(ctx, record)
		}); err != nil {
			return err
		}
		next.Detached = true
	}
	return c.writeRustFSStage(ctx, cm, record, next)
}

func (c client) verifyRustFSStageAdmission(ctx context.Context, record rustFSStageRecord) error {
	return c.verifyRustFSWorkloadAdmission(ctx, rustFSStageProbe(record), rustFSStageOwner, errRustFSStage)
}

func (c client) verifyRustFSWorkloadAdmission(ctx context.Context, desired object, ownerAnnotation string, refused error) error {
	body, err := json.Marshal(desired)
	if err != nil {
		return err
	}
	raw, err := c.kubectl(ctx, body, "create", "--filename=/dev/stdin", "--dry-run=server", "--output=json")
	if err != nil {
		return fmt.Errorf("RustFS Pod admission request: %w", errors.Join(err, refused))
	}
	var admitted object
	if len(raw) > 65536 || json.Unmarshal(raw, &admitted) != nil {
		return fmt.Errorf("RustFS Pod admission returned invalid JSON: %w", refused)
	}
	if value(admitted, "spec", "nodeName") != nil ||
		!reflect.DeepEqual(value(admitted, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) {
		return fmt.Errorf("RustFS Pod admission changed the node placement: %w", refused)
	}
	if field := storageCopyVolumePodShapeMismatch(admitted, desired, rustFSNamespace, ownerAnnotation); field != "" {
		return fmt.Errorf("RustFS Pod admission changed %s: %w", field, refused)
	}
	return nil
}

func (c client) readRustFSStageProbe(ctx context.Context, record rustFSStageRecord) (object, error) {
	pod, err := c.get(ctx, "pod", rustFSNamespace, record.probeName(), true)
	if err != nil || pod == nil {
		return pod, err
	}
	if record.Probe != (benchmarkResource{}) && benchmarkIdentity(pod) != record.Probe {
		return nil, errRustFSStage
	}
	if value(pod, "metadata", "deletionTimestamp") != nil {
		if record.Probe == (benchmarkResource{}) {
			return nil, errRustFSStage
		}
		return pod, nil
	}
	desired := rustFSStageProbe(record)
	expected, err := c.expectedCopyPodTopology(ctx, pod, desired, record.Node)
	if errors.Is(err, errCopyPodTopology) {
		return nil, errors.Join(err, errRustFSStage)
	}
	if err != nil {
		return nil, err
	}
	if !matchStorageCopyVolumePod(pod, pod, expected, rustFSNamespace, rustFSStageOwner) ||
		!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) {
		return nil, errRustFSStage
	}
	return pod, nil
}

func (c client) removeRustFSStageProbe(ctx context.Context, record rustFSStageRecord) error {
	pod, err := c.readRustFSStageProbe(ctx, record)
	if err != nil || pod == nil {
		return err
	}
	if value(pod, "metadata", "deletionTimestamp") != nil {
		return c.waitRustFSStageProbeGone(ctx, record)
	}
	path := "/api/v1/namespaces/" + rustFSNamespace + "/pods/" + record.Probe.Name
	return removeScratch(ctx, c, record.AttemptSource, "pod", rustFSNamespace, path, pod)
}

// Never use the general scratch-delete retry after a scheduling timeout. A
// fresh resource version can belong to a Pod the scheduler has just bound.
func (c client) resetRustFSUnscheduledProbe(ctx context.Context, record rustFSStageRecord) error {
	if record.Probe == (benchmarkResource{}) || record.ProbeRun == record.AttemptRun {
		return errRustFSStage
	}
	pod, err := c.readRustFSStageProbe(ctx, record)
	if err != nil || pod == nil {
		return err
	}
	if value(pod, "metadata", "deletionTimestamp") != nil {
		return c.waitRustFSStageProbeGone(ctx, record)
	}
	if text(pod, "status", "phase") != "Pending" || text(pod, "spec", "nodeName") != "" ||
		value(pod, "status", "startTime") != nil {
		return errRustFSStage
	}
	path := "/api/v1/namespaces/" + rustFSNamespace + "/pods/" + record.Probe.Name
	if err := c.deleteObserved(ctx, record.AttemptSource, path, pod); err != nil {
		return err
	}
	return c.waitRustFSStageProbeGone(ctx, record)
}

func (c client) waitRustFSStageProbeGone(ctx context.Context, record rustFSStageRecord) error {
	return waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		current, err := c.readRustFSStageProbe(ctx, record)
		if errors.Is(err, errRustFSStage) {
			return errors.Join(errReadinessTerminal, err)
		}
		if current == nil || err != nil {
			return err
		}
		return errRustFSStage
	})
}

func (c client) verifyRustFSStageConsumers(ctx context.Context, expected benchmarkResource) error {
	return c.verifyV2StageConsumers(ctx, rustFSNamespace, rustFSTarget, expected, errRustFSStage)
}
