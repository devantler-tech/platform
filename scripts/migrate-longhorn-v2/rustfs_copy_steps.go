package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"
)

func (c client) rustFSCopyMarkerStep(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if r.Phase != "marker-requested" {
		return errRustFSCopy
	}
	desired, err := rustFSMutationMarkerPod(r.Stage, r.Original, r.Run, r.Source)
	if err != nil {
		return err
	}
	next := r
	if r.Marker == (benchmarkResource{}) {
		current, err := readRustFSSource(ctx, c)
		if err != nil || current != r.Original {
			return errors.Join(err, errRustFSCopy)
		}
		pod, err := c.readRustFSCopyMarker(ctx, r, desired)
		if err != nil {
			return err
		}
		if pod == nil {
			next.Marker, err = c.createRustFSCopyWorkload(ctx, r, desired)
			if err != nil {
				return err
			}
		} else {
			if value(pod, "metadata", "deletionTimestamp") != nil {
				return errRustFSCopy
			}
			next.Marker = benchmarkIdentity(pod)
		}
	} else {
		_, log, err := c.awaitRustFSCopyWorkload(ctx, desired, r.Marker, "marker", 3*time.Minute)
		if err != nil {
			return err
		}
		next.MarkerTime, err = rustFSCurrentShutdownMarker(log, r.Original.StartedAt, time.Now())
		if err != nil {
			return err
		}
		next.Phase = "marker-observed"
	}
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) closeRustFSMarkerWitness(ctx context.Context, r rustFSCopyRecord) error {
	if r.Phase != "marker-observed" || r.MarkerTime == 0 {
		return errRustFSCopy
	}
	desired, err := rustFSMutationMarkerPod(r.Stage, r.Original, r.Run, r.Source)
	if err != nil {
		return err
	}
	pod, err := c.readRustFSCopyMarker(ctx, r, desired)
	if err != nil {
		return err
	}
	if pod != nil {
		if text(pod, "status", "phase") != "Succeeded" {
			return errRustFSCopy
		}
		if err := c.removeRustFSObservedWorkload(ctx, r.AttemptSource, pod); err != nil {
			return err
		}
	}
	current, err := readRustFSSource(ctx, c)
	if err != nil || current != r.Original {
		return errors.Join(err, errRustFSCopy)
	}
	return nil
}

func (c client) rustFSCopyDataStep(ctx context.Context, cm object, r rustFSCopyRecord) error {
	if r.Phase != "copy-requested" {
		return errRustFSCopy
	}
	desired, err := rustFSDataCopyPod(r)
	if err != nil {
		return err
	}
	if err := c.verifyRustFSCopyPaused(ctx, r); err != nil {
		return err
	}
	policies, err := rustFSCopyPolicies(r)
	if err != nil {
		return err
	}
	if _, err := observeBenchmarkReferenceFence(ctx, c, policies[rustFSConsumerPolicy], r.ConsumerFence); err != nil {
		return err
	}
	if _, err := observeBenchmarkReferenceFence(ctx, c, policies[rustFSVolumePolicy], r.PVFence); err != nil {
		return err
	}
	next := r
	if r.AttemptRun != r.Run && r.CopyRetryRun != r.AttemptRun {
		restarted, err := c.scheduleRustFSDataCopyRetry(ctx, cm, r, desired)
		if err != nil || restarted {
			return err
		}
	}
	if r.Copy == (benchmarkResource{}) {
		pod, err := c.readRustFSDataCopy(ctx, r, desired)
		if err != nil {
			return err
		}
		if pod != nil {
			if value(pod, "metadata", "deletionTimestamp") != nil {
				return errRustFSCopy
			}
			next.Copy = benchmarkIdentity(pod)
			if err := c.verifyRustFSCopyConsumers(ctx, r, next.Copy); err != nil {
				return err
			}
			return c.advanceRustFSCopy(ctx, cm, r, next)
		}
		if err := proveReferenceFenceOnServingAPIs(ctx, c, r.AttemptSource, r.Stage.AttemptRun, policies[rustFSConsumerPolicy],
			r.ConsumerFence, func(ctx context.Context, peer *http.Client, address *url.URL) error {
				return probeRustFSConsumerAdmission(ctx, peer, address, r, policies[rustFSConsumerPolicy])
			}); err != nil {
			return err
		}
		if err := proveReferenceFenceOnServingAPIs(ctx, c, r.AttemptSource, r.Stage.AttemptRun, policies[rustFSVolumePolicy],
			r.PVFence, func(ctx context.Context, peer *http.Client, address *url.URL) error {
				return probeRustFSVolumeFence(ctx, peer, address, r, policies[rustFSVolumePolicy])
			}); err != nil {
			return err
		}
		if err := c.verifyRustFSOriginalDetached(ctx, r.Stage); err != nil {
			return err
		}
		if err := c.verifyRustFSStageDetached(ctx, r.Stage); err != nil {
			return err
		}
		if err := c.verifyRustFSServicePaused(ctx, r); err != nil {
			return err
		}
		next.Copy, err = c.createRustFSCopyWorkload(ctx, r, desired)
		if err != nil {
			return err
		}
	} else {
		_, log, err := c.awaitRustFSCopyWorkload(ctx, desired, r.Copy, "copy", 20*time.Minute)
		if err != nil {
			return err
		}
		next.Digest, err = rustFSCopyDigest(log)
		if err != nil {
			return err
		}
		if err := c.verifyRustFSCopyPaused(ctx, r); err != nil {
			return err
		}
		if err := c.verifyRustFSCopyConsumers(ctx, r, r.Copy); err != nil {
			return err
		}
		next.Phase = "copy-verified"
	}
	return c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) scheduleRustFSDataCopyRetry(ctx context.Context, cm object, r rustFSCopyRecord, desired object) (bool, error) {
	if r.Phase != "copy-requested" || r.Restore.Requested || r.Digest != "" ||
		r.AttemptRun == r.Run || r.CopyRetryRun == r.AttemptRun {
		return false, errRustFSCopy
	}
	pod, err := c.readRustFSDataCopy(ctx, r, desired)
	if err != nil {
		return false, err
	}
	if pod != nil {
		if text(pod, "status", "phase") != "Failed" && value(pod, "metadata", "deletionTimestamp") == nil {
			return false, nil
		}
		if err := c.verifyRustFSCopyConsumers(ctx, r, benchmarkIdentity(pod)); err != nil {
			return false, err
		}
		if err := c.verifyRustFSServicePaused(ctx, r); err != nil {
			return false, err
		}
		if err := c.removeRustFSObservedWorkload(ctx, r.AttemptSource, pod); err != nil {
			return false, err
		}
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		return c.verifyRustFSActivationStorageDetached(ctx, r)
	}); err != nil {
		return false, err
	}
	next := r
	next.Copy, next.CopyRetryRun = benchmarkResource{}, r.AttemptRun
	return true, c.advanceRustFSCopy(ctx, cm, r, next)
}

func (c client) verifyRustFSCopyConsumers(ctx context.Context, r rustFSCopyRecord, copyID benchmarkResource) error {
	for _, claim := range []string{r.Original.Claim.Name, r.Stage.Claim.Name} {
		if err := c.verifyV2StageConsumers(ctx, rustFSNamespace, claim, copyID, errRustFSCopy); err != nil {
			return err
		}
	}
	return nil
}

func (c client) verifyRustFSCopyPaused(ctx context.Context, r rustFSCopyRecord) error {
	if err := c.verifyRustFSCopyCustody(ctx, r); err != nil {
		return err
	}
	deployment, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil || !rustFSQuietDeployment(deployment, r.Original, r.Run, r.Source) {
		return errors.Join(err, errRustFSCopy)
	}
	return nil
}

func (c client) verifyRustFSCopyCustody(ctx context.Context, r rustFSCopyRecord) error {
	release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil || !rustFSOwnsRecordedPause(release, r) {
		return errors.Join(err, errRustFSCopy)
	}
	cm, err := c.get(ctx, "configmap", "longhorn-system", rustFSStageRecordName, false)
	stage, decodeErr := readRustFSStageRecord(cm)
	if err != nil || decodeErr != nil || benchmarkIdentity(cm) != r.StageID || stage != r.Stage {
		return errRustFSCopy
	}
	return sourceCurrent(ctx, c.run, r.AttemptSource)
}
