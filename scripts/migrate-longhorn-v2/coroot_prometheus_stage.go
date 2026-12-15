package main

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const corootPrometheusStageOperation = "stage-coroot-prometheus-v2"

var errCorootPrometheusStage = errors.New("the isolated Coroot Prometheus V2 destination is unverified")

func authorizeCorootPrometheusStage(getenv func(string) string) (int64, string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	args, scoped := strings.CutPrefix(raw, corootPrometheusStageOperation+":")
	timestamp, digest, separated := strings.Cut(args, ":")
	at, err := strconv.ParseInt(timestamp, 10, 64)
	if !scoped || !separated || err != nil || !validCorootPrometheusHistoryTime(at) ||
		strconv.FormatInt(at, 10) != timestamp || !retentionDigest.MatchString(digest) ||
		getenv("LONGHORN_V2_OPERATION") != corootPrometheusStageOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return 0, "", errCorootPrometheusStage
	}
	return at, digest, authorizeWorkflow(getenv, raw)
}

func runCorootPrometheusStage(ctx context.Context, c client, run, source string, at int64, confirmation string) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !retentionDigest.MatchString(confirmation) {
		return errCorootPrometheusStage
	}
	ctx, cancel := context.WithTimeout(ctx, 16*time.Minute)
	defer cancel()
	current, _, digest, err := bindCorootPrometheusObservation(ctx, c, source, at)
	if err != nil || digest != confirmation {
		return errors.Join(err, errCorootPrometheusStage)
	}
	if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
		return err
	}
	if err := verifyKeeperCopyHostname(ctx, c, current.Node); err != nil {
		return err
	}
	initial := corootPrometheusStageRecord{
		Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		At: at, Node: current.Node, Confirmation: confirmation,
	}
	if err := c.openCorootPrometheusStage(ctx, initial); err != nil {
		return err
	}
	for range 7 {
		cm, err := c.get(ctx, "configmap", "longhorn-system", corootPrometheusStageRecordName, false)
		if err != nil {
			return err
		}
		r, err := readCorootPrometheusStageRecord(cm)
		if err != nil || r.AttemptRun != run || r.AttemptSource != source || r.At != at || r.Confirmation != confirmation || r.Node != current.Node {
			return errors.Join(err, errCorootPrometheusStage)
		}
		if r.Detached {
			if err := c.verifyCorootPrometheusStageDetached(ctx, r); err != nil {
				return err
			}
			after, _, digest, err := bindCorootPrometheusObservation(ctx, c, source, at)
			if err != nil || after != current || digest != confirmation {
				return errors.Join(err, errCorootPrometheusStage)
			}
			return nil
		}
		if err := c.continueCorootPrometheusStage(ctx, cm, r); err != nil {
			return err
		}
	}
	return errCorootPrometheusStage
}

func (c client) openCorootPrometheusStage(ctx context.Context, initial corootPrometheusStageRecord) error {
	cm, err := c.get(ctx, "configmap", "longhorn-system", corootPrometheusStageRecordName, true)
	if err != nil {
		return err
	}
	if cm == nil {
		claim, err := c.get(ctx, "persistentvolumeclaim", corootPrometheusNamespace, corootPrometheusStageClaimStem+initial.Run, true)
		if err != nil || claim != nil {
			return errors.Join(err, errCorootPrometheusStage)
		}
		probe, err := c.get(ctx, "pod", corootPrometheusNamespace, corootPrometheusStageProbeStem+initial.Run, true)
		if err != nil || probe != nil {
			return errors.Join(err, errCorootPrometheusStage)
		}
		desired, err := initial.object()
		if err != nil {
			return err
		}
		_, writeErr := c.create(ctx, initial.Source, desired)
		seen, err := c.get(ctx, "configmap", "longhorn-system", corootPrometheusStageRecordName, false)
		r, decodeErr := readCorootPrometheusStageRecord(seen)
		if err != nil || decodeErr != nil || r != initial {
			return errors.Join(err, decodeErr, writeErr, errCorootPrometheusStage)
		}
		return nil
	}
	r, err := readCorootPrometheusStageRecord(cm)
	if err != nil || r.At != initial.At || r.Node != initial.Node || r.Confirmation != initial.Confirmation || r.AttemptRun == initial.Run {
		return errors.Join(err, errCorootPrometheusStage)
	}
	previous, err := previousMigrationRun(ctx, c, r.AttemptRun, r.AttemptSource)
	if err != nil {
		return err
	}
	switch text(previous, "conclusion") {
	case "failure", "cancelled", "timed_out":
	case "success":
		if !r.Detached {
			return errCorootPrometheusStage
		}
	default:
		return errCorootPrometheusStage
	}
	r.AttemptRun, r.AttemptSource = initial.Run, initial.Source
	return c.advanceCorootPrometheusStage(ctx, cm, r)
}

func (c client) continueCorootPrometheusStage(ctx context.Context, cm object, r corootPrometheusStageRecord) error {
	claimName := corootPrometheusStageClaimStem + r.Run
	claim, err := c.get(ctx, "persistentvolumeclaim", corootPrometheusNamespace, claimName, true)
	if err != nil || claim != nil && !matchesCorootPrometheusStageClaim(claim, r.Run, r.Source) ||
		r.Claim.UID != "" && benchmarkIdentity(claim) != r.Claim {
		return errors.Join(err, errCorootPrometheusStage)
	}
	allocation := corootPrometheusStageSize
	var pending *string
	if claim == nil || text(claim, "spec", "volumeName") == "" {
		pending = &allocation
	}
	activation := temporaryV2Activation{c: c, source: r.AttemptSource, owner: r.AttemptRun, pools: c.inventoryPools}
	capacity, err := activation.observeRecoveryStorage(ctx, pending)
	if err != nil {
		return err
	}
	switch {
	case r.Claim.UID == "":
		if claim == nil {
			_, writeErr := c.create(ctx, r.AttemptSource, corootPrometheusStageClaim(r.Run, r.Source))
			claim, err = c.get(ctx, "persistentvolumeclaim", corootPrometheusNamespace, claimName, false)
			if err != nil || !matchesCorootPrometheusStageClaim(claim, r.Run, r.Source) {
				return errors.Join(err, writeErr, errCorootPrometheusStage)
			}
		}
		r.Claim = benchmarkIdentity(claim)
	case r.ProbeAttempt == "":
		r.ProbeAttempt = r.AttemptRun
	case r.Probe.UID == "":
		probe, err := c.findCorootPrometheusStageProbe(ctx, r)
		if err != nil {
			return err
		}
		if probe != nil {
			r.Probe = benchmarkIdentity(probe)
		} else if r.ProbeAttempt != r.AttemptRun {
			r.ProbeAttempt = r.AttemptRun
		} else {
			probe, err := c.ensureCorootPrometheusStageProbe(ctx, r)
			if err != nil {
				return err
			}
			r.Probe = benchmarkIdentity(probe)
		}
	case r.PV.UID == "":
		probe, err := c.findCorootPrometheusStageProbe(ctx, r)
		if err != nil {
			return err
		}
		if probe == nil || text(probe, "metadata", "deletionTimestamp") != "" ||
			text(probe, "status", "phase") == "Failed" || text(probe, "status", "phase") == "Succeeded" {
			if r.ProbeAttempt == r.AttemptRun {
				return errCorootPrometheusStage
			}
			if err := c.removeCorootPrometheusStageProbe(ctx, r, probe); err != nil {
				return err
			}
			r.Probe, r.ProbeAttempt = benchmarkResource{}, ""
		} else {
			r.PV, r.Volume, err = c.verifyCorootPrometheusStageAttachment(ctx, r, capacity.Disks)
			if err != nil {
				return err
			}
		}
	default:
		probe, err := c.findCorootPrometheusStageProbe(ctx, r)
		if err != nil {
			return err
		}
		if err := c.removeCorootPrometheusStageProbe(ctx, r, probe); err != nil {
			return err
		}
		if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
			return c.verifyCorootPrometheusStageDetached(ctx, r)
		}); err != nil {
			return err
		}
		r.Detached = true
	}
	return c.advanceCorootPrometheusStage(ctx, cm, r)
}

func (c client) findCorootPrometheusStageProbe(ctx context.Context, r corootPrometheusStageRecord) (object, error) {
	pod, err := c.get(ctx, "pod", corootPrometheusNamespace, corootPrometheusStageProbeStem+r.Run, true)
	if err != nil || pod == nil {
		return pod, err
	}
	if r.Probe.UID != "" && benchmarkIdentity(pod) != r.Probe {
		return nil, errCorootPrometheusStage
	}
	if text(pod, "metadata", "deletionTimestamp") != "" {
		if r.Probe.UID == "" {
			return nil, errCorootPrometheusStage
		}
		return pod, nil
	}
	desired := corootPrometheusStageProbe(r.Run, r.Source, r.Node)
	expected, err := c.expectedCopyPodTopology(ctx, pod, desired, r.Node)
	if err != nil || !matchStorageCopyVolumePod(pod, pod, expected, corootPrometheusNamespace, corootPrometheusStageOwner) ||
		!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) {
		return nil, errors.Join(err, errCorootPrometheusStage)
	}
	return pod, nil
}

func (c client) ensureCorootPrometheusStageProbe(ctx context.Context, r corootPrometheusStageRecord) (object, error) {
	pod, err := c.findCorootPrometheusStageProbe(ctx, r)
	if err != nil || pod != nil {
		return pod, err
	}
	if err := c.verifyCorootPrometheusStageConsumers(ctx, r, benchmarkResource{}); err != nil {
		return nil, err
	}
	_, writeErr := c.create(ctx, r.AttemptSource, corootPrometheusStageProbe(r.Run, r.Source, r.Node))
	pod, err = c.findCorootPrometheusStageProbe(ctx, r)
	if err != nil || pod == nil {
		return nil, errors.Join(err, writeErr, errCorootPrometheusStage)
	}
	return pod, nil
}

func (c client) removeCorootPrometheusStageProbe(ctx context.Context, r corootPrometheusStageRecord, pod object) error {
	if pod == nil {
		return nil
	}
	if text(pod, "metadata", "deletionTimestamp") != "" {
		return waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
			current, err := c.findCorootPrometheusStageProbe(ctx, r)
			if err != nil || current == nil {
				return err
			}
			return errCorootPrometheusStage
		})
	}
	path := "/api/v1/namespaces/" + corootPrometheusNamespace + "/pods/" + r.Probe.Name
	return removeScratch(ctx, c, r.AttemptSource, "pod", corootPrometheusNamespace, path, pod)
}
