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
		next.Marker, err = c.createRustFSCopyWorkload(ctx, r, desired)
		if err != nil {
			return err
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
	pod, err := c.get(ctx, "pod", rustFSNamespace, r.Marker.Name, true)
	if err != nil {
		return err
	}
	if pod != nil {
		if benchmarkIdentity(pod) != r.Marker || text(pod, "status", "phase") != "Succeeded" ||
			text(pod, "metadata", "annotations", rustFSCopyOwner) != r.Run+":"+r.Source {
			return errRustFSCopy
		}
		if err := removeScratch(ctx, c, r.AttemptSource, "pod", rustFSNamespace,
			"/api/v1/namespaces/"+rustFSNamespace+"/pods/"+r.Marker.Name, pod); err != nil {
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
	desired, err := rustFSCopyPod(r.Stage, r.Run, r.Source)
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
	if _, err := observeBenchmarkReferenceFence(ctx, c, policies[1], r.ConsumerFence); err != nil {
		return err
	}
	next := r
	if r.Copy == (benchmarkResource{}) {
		if err := proveReferenceFenceOnServingAPIs(ctx, c, r.AttemptSource, r.Stage.AttemptRun, policies[1],
			r.ConsumerFence, func(ctx context.Context, peer *http.Client, address *url.URL) error {
				return probeRustFSConsumerAdmission(ctx, peer, address, r, policies[1])
			}); err != nil {
			return err
		}
		if err := c.verifyRustFSOriginalDetached(ctx, r.Stage); err != nil {
			return err
		}
		if err := c.verifyRustFSStageDetached(ctx, r.Stage); err != nil {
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
		for _, claim := range []string{r.Original.Claim.Name, r.Stage.Claim.Name} {
			if err := c.verifyV2StageConsumers(ctx, rustFSNamespace, claim, r.Copy, errRustFSCopy); err != nil {
				return err
			}
		}
		next.Phase = "copy-verified"
	}
	return c.advanceRustFSCopy(ctx, cm, r, next)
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
