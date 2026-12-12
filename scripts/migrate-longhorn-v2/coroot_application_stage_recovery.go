package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"
)

func corootApplicationProbeRecovery(cm object, prior corootApplicationStageRecord, current corootApplicationSources) (corootApplicationStageRecord, string, error) {
	var empty corootApplicationStageRecord
	record, err := readCorootApplicationStageRecord(cm, prior.name())
	if err != nil || record != prior || prior.matchesSourceLineage(current) ||
		prior.Phase != "probe-create-requested" && prior.Phase != "probe-started" {
		return empty, "", errCorootApplicationStage
	}
	digest, err := corootApplicationScope(current)
	if err != nil {
		return empty, "", err
	}
	proof := fmt.Sprintf("coroot-application-probe-recovery-v1\n%s\n%s\n%s", benchmarkIdentity(cm).UID, text(cm, "data", "record"), digest)
	confirmation := fmt.Sprintf("%x", sha256.Sum256([]byte(proof)))
	next := prior
	next.Before, next.Confirmation = current, digest
	next.Pod, next.Phase = benchmarkResource{}, "probe-create-requested"
	next.RecoveredFrom = confirmation
	if !next.validate() {
		return empty, "", errCorootApplicationStage
	}
	return next, confirmation, nil
}

// Only the interrupted destination probe can be deleted. Both original serving
// members and the same retained destination must survive before the journal
// can take a new source lineage. Normal staging still requires an empty probe.
func (s *corootApplicationStage) recoverProbe(ctx context.Context, confirmation string, current corootApplicationSources, wanted object) error {
	prior := s.record
	next, proof, err := corootApplicationProbeRecovery(s.cm, prior, current)
	if err != nil || proof != confirmation {
		return errCorootApplicationStage
	}
	if err := s.verifyRecoveryClaim(ctx, wanted, true); err != nil {
		return err
	}
	if err := s.retireProbe(ctx, prior.Before.Members[prior.Ordinal].Node.Name); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return s.verifyRecoveryClaim(ctx, wanted, false)
	}); err != nil {
		return err
	}
	after, err := readCorootApplicationSources(ctx, s.c)
	if err != nil || after != current {
		return errors.Join(err, errCorootApplicationStage)
	}
	return s.writeRecord(ctx, next)
}

func (s *corootApplicationStage) verifyRecoveryClaim(ctx context.Context, wanted object, allowOldProbe bool) error {
	r := s.record
	claim, err := s.c.get(ctx, "persistentvolumeclaim", corootApplicationNamespace, r.Claim.Name, false)
	if err != nil || benchmarkIdentity(claim) != r.Claim || !matchesCorootApplicationStageClaim(claim, wanted) {
		return errors.Join(err, errCorootApplicationStage)
	}
	pods, err := s.c.list(ctx, "pods", corootApplicationNamespace)
	if err != nil {
		return err
	}
	probe := s.probe()
	for _, pod := range pods {
		if !podReferencesClaim(pod, r.Claim.Name) {
			continue
		}
		if !allowOldProbe || text(pod, "metadata", "name") != text(probe, "metadata", "name") ||
			(r.Pod.UID != "" && benchmarkIdentity(pod) != r.Pod) ||
			!s.matchesProbe(ctx, pod, r.Before.Members[r.Ordinal].Node.Name) {
			return errCorootApplicationStage
		}
	}
	name := "pvc-" + r.Claim.UID
	if text(claim, "status", "phase") == "Pending" && text(claim, "spec", "volumeName") == "" {
		if allowOldProbe {
			return nil
		}
		return s.verifyNoCSIAttachments(ctx, name, name)
	}
	if text(claim, "status", "phase") != "Bound" || text(claim, "spec", "volumeName") != name {
		return errCorootApplicationStage
	}
	pv, err := s.c.get(ctx, "persistentvolume", "", name, false)
	if err != nil || !keeperRetainedPVBinding(pv, benchmarkIdentity(pv), r.Claim, "longhorn-v2", "driver.longhorn.io", name) ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "capacity", "storage") != corootApplicationVolumeSize {
		return errors.Join(err, errCorootApplicationStage)
	}
	if allowOldProbe {
		return nil
	}
	backend, err := s.c.get(ctx, "volumes.longhorn.io", "longhorn-system", name, false)
	if err != nil || !recoveredNativeObject(backend, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(backend, "spec", "dataEngine") != "v2" || verifyBenchmarkDetachedBackendState(backend) != nil {
		return errors.Join(err, errCorootApplicationStage)
	}
	if err := s.verifyNoLonghornTickets(ctx, backend); err != nil {
		return err
	}
	return s.verifyNoCSIAttachments(ctx, name, name)
}
