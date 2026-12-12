package main

import (
	"context"
	"errors"
	"time"
)

func (j *corootApplicationCutoverJournal) stopOriginal(ctx context.Context, verifyEvictable, verifyServingPeer func(context.Context) error) error {
	r := j.record
	if j.client.context != "admin@prod" || !r.valid() || verifyEvictable == nil || verifyServingPeer == nil ||
		(r.Phase != "fences-ready" && r.Phase != "eviction-requested" && r.Phase != "original-stopped") {
		return errCorootApplicationShutdown
	}
	if _, err := j.read(ctx, r); err != nil {
		return err
	}
	if r.Phase == "fences-ready" {
		if err := verifyEvictable(ctx); err != nil {
			return err
		}
		r.Phase, r.StopRequestedAt = "eviction-requested", time.Now().UTC().Format(time.RFC3339Nano)
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	requested, err := time.Parse(time.RFC3339Nano, r.StopRequestedAt)
	if err != nil || requested.After(time.Now()) {
		return errors.Join(err, errCorootApplicationShutdown)
	}
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	if r.Phase == "eviction-requested" {
		pod, err := j.client.get(ctx, "pod", corootApplicationNamespace, member.Pod.Name, false)
		if err != nil || !corootApplicationShutdownPod(pod, member) {
			return errors.Join(err, errCorootApplicationShutdown)
		}
		if value(pod, "metadata", "deletionTimestamp") == nil {
			if time.Since(requested) > 2*time.Minute {
				if r.AttemptRun == r.Run {
					return errCorootApplicationShutdown
				}
				if err := verifyEvictable(ctx); err != nil {
					return err
				}
				requested = time.Now().UTC()
				r.StopRequestedAt = requested.Format(time.RFC3339Nano)
				if err := j.write(ctx, r); err != nil {
					return err
				}
			}
			if err := verifyEvictable(ctx); err != nil {
				return err
			}
			if err := armCorootApplicationShutdown(ctx, j.client, r.AttemptSource, member, r.Process); err != nil {
				return err
			}
			if err := requestCorootApplicationEviction(ctx, j.client, r.AttemptSource, member, r.Process, true); err != nil {
				return err
			}
			if err := verifyEvictable(ctx); err != nil {
				return err
			}
			if err := requestCorootApplicationEviction(ctx, j.client, r.AttemptSource, member, r.Process, false); err != nil {
				return err
			}
		}
		if err := j.observeOriginalStopped(ctx, member, requested, verifyServingPeer); err != nil {
			return err
		}
		r.Phase = "original-stopped"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	return j.releaseOriginalShutdownReceipt(ctx, member, requested, verifyServingPeer)
}

func (j corootApplicationCutoverJournal) observeOriginalStopped(ctx context.Context, member corootApplicationMember, requested time.Time,
	verifyServingPeer func(context.Context) error) error {
	return waitReadyWithin(ctx, time.Duration(corootApplicationShutdownGrace+30)*time.Second, func(ctx context.Context) error {
		if err := verifyServingPeer(ctx); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		pod, err := j.client.get(ctx, "pod", corootApplicationNamespace, member.Pod.Name, true)
		if err != nil {
			return err
		}
		if !corootApplicationShutdownPod(pod, member) || !corootApplicationShutdownProtected(pod) {
			return errors.Join(errReadinessTerminal, errCorootApplicationShutdown)
		}
		return proveCorootApplicationShutdown(pod, member, j.record.Process, requested, time.Now())
	})
}

func (j corootApplicationCutoverJournal) releaseOriginalShutdownReceipt(ctx context.Context, member corootApplicationMember, requested time.Time,
	verifyServingPeer func(context.Context) error) error {
	if j.record.Phase != "original-stopped" {
		return errCorootApplicationShutdown
	}
	if err := verifyServingPeer(ctx); err != nil {
		return err
	}
	pod, err := j.client.get(ctx, "pod", corootApplicationNamespace, member.Pod.Name, true)
	if err != nil || pod == nil {
		return err
	}
	if !corootApplicationShutdownPod(pod, member) || value(pod, "metadata", "deletionTimestamp") == nil {
		return errCorootApplicationShutdown
	}
	if value(pod, "metadata", "finalizers") != nil {
		if err := proveCorootApplicationShutdown(pod, member, j.record.Process, requested, time.Now()); err != nil {
			return err
		}
		if err := sourceCurrent(ctx, j.client.run, j.record.AttemptSource); err != nil {
			return err
		}
		if err := j.client.patch(ctx, "pod", corootApplicationNamespace, pod,
			object{"op": "test", "path": "/metadata/finalizers", "value": []any{corootApplicationShutdownFinalizer}},
			object{"op": "remove", "path": "/metadata/finalizers"}); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		if err := verifyServingPeer(ctx); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		observed, err := j.client.get(ctx, "pod", corootApplicationNamespace, member.Pod.Name, true)
		if err != nil || observed == nil {
			return err
		}
		if benchmarkIdentity(observed) != member.Pod {
			return errors.Join(errReadinessTerminal, errCorootApplicationShutdown)
		}
		return errCorootApplicationShutdown
	})
}
