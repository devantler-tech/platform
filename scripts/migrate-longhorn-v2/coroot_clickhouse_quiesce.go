package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

func armCorootClickHouseShutdown(ctx context.Context, c client, source string, pod object, member corootClickHouseSource) error {
	process, running := corootClickHouseContainerProcess(pod)
	if c.context != "admin@prod" || !corootClickHousePodMatchesMember(pod, member) || !running || process != member.Process ||
		value(pod, "metadata", "deletionTimestamp") != nil {
		return errCorootClickHouseShutdown
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	if raw := value(pod, "metadata", "finalizers"); raw != nil {
		finalizers, _ := raw.([]any)
		if len(finalizers) == 1 && finalizers[0] == corootClickHouseCopyFinalizer {
			return nil
		}
		return errCorootClickHouseShutdown
	}
	return c.patch(ctx, "pod", corootClickHouseNamespace, pod,
		object{"op": "add", "path": "/metadata/finalizers", "value": []any{corootClickHouseCopyFinalizer}})
}

func (j *corootClickHouseCutoverJournal) stopOriginal(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	if j.client.context != "admin@prod" ||
		(r.Phase != "fences-verified" && r.Phase != "eviction-requested" && r.Phase != "clean-shutdown") {
		return errCorootClickHouseShutdown
	}
	if err := j.proveFences(ctx); err != nil {
		return err
	}
	if r.Phase == "fences-verified" {
		if err := j.verifyEvictableOriginal(ctx, disks); err != nil {
			return err
		}
		r.Phase, r.StopRequestedAt = "eviction-requested", time.Now().UTC().Format(time.RFC3339Nano)
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	member := r.Stage.Before.Members[r.Stage.Ordinal]
	requested, err := time.Parse(time.RFC3339Nano, r.StopRequestedAt)
	if err != nil || requested.After(time.Now()) {
		return errors.Join(err, errCorootClickHouseShutdown)
	}
	pod, err := j.client.get(ctx, "pod", corootClickHouseNamespace, member.Pod.Name, r.Phase == "clean-shutdown")
	if err != nil {
		return err
	}
	if r.Phase == "eviction-requested" {
		if !corootClickHousePodMatchesMember(pod, member) {
			return errCorootClickHouseShutdown
		}
		if text(pod, "metadata", "deletionTimestamp") == "" {
			if err := j.verifyEvictableOriginal(ctx, disks); err != nil {
				return err
			}
			if time.Since(requested) > 2*time.Minute {
				if r.AttemptRun == r.Run {
					return errCorootClickHouseShutdown
				}
				requested = time.Now().UTC()
				r.StopRequestedAt = requested.Format(time.RFC3339Nano)
				if err := j.write(ctx, r); err != nil {
					return err
				}
			}
			if err := armCorootClickHouseShutdown(ctx, j.client, r.AttemptSource, pod, member); err != nil {
				return err
			}
			if err := requestCorootClickHouseEviction(ctx, j.client, r.AttemptSource, member, true); err != nil {
				return err
			}
			if err := j.verifyEvictableOriginal(ctx, disks); err != nil {
				return err
			}
			if err := requestCorootClickHouseEviction(ctx, j.client, r.AttemptSource, member, false); err != nil {
				return err
			}
		}
		if err := waitCorootClickHouseCleanShutdown(ctx, j.client, member, requested, j.verifyServingPeer); err != nil {
			return err
		}
		r.Phase = "clean-shutdown"
		if err := j.advance(ctx, r); err != nil {
			return err
		}
	}
	if pod != nil {
		if err := releaseCleanCorootClickHouseShutdown(ctx, j.client, r.AttemptSource, member, requested); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		if err := j.verifyServingPeer(ctx); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		claims, err := j.readReleasableClaims(ctx)
		if err != nil || len(claims) != 2 {
			return errors.Join(err, errCorootClickHouseCutover)
		}
		return nil
	})
}

func (j corootClickHouseCutoverJournal) verifyEvictableOriginal(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	current, err := readCorootClickHouseSources(ctx, j.client, j.disks...)
	expected := r.Stage.Before
	expected.Members[1-r.Stage.Ordinal] = r.servingPeer()
	if err != nil || current != expected {
		return errors.Join(err, errCorootClickHouseShutdown)
	}
	budget, err := readCorootClickHouseBudget(ctx, j.client, current)
	if err != nil || budget != r.Stage.Budget {
		return errors.Join(err, errCorootClickHouseBudget)
	}
	used, err := readCorootClickHouseUsedBytes(ctx, j.client, current.Members[r.Stage.Ordinal], current.Controller, current.Revision)
	if err != nil || used >= r.Stage.FreeBytes {
		return errors.Join(err, errCorootClickHouseCopySpace)
	}
	if err := j.verifyStageCopyHeadroom(ctx, disks); err != nil {
		return err
	}
	if err := j.verifyProviderAttached(ctx, current.Members[r.Stage.Ordinal].Node); err != nil {
		return err
	}
	return j.verifyServingPeer(ctx)
}

// The caller keeps a durable stop intent and proves the API fences and serving
// peer before using either phase. The live request uses the Pod read after the
// dry-run, so the eviction is conditional on the actual process still running.
func requestCorootClickHouseEviction(ctx context.Context, c client, source string, member corootClickHouseSource, dry bool) error {
	if c.context != "admin@prod" {
		return errCorootClickHouseShutdown
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	pod, err := c.get(ctx, "pod", corootClickHouseNamespace, member.Pod.Name, false)
	if err != nil {
		return err
	}
	eviction, err := corootClickHouseEviction(pod, member)
	if err != nil {
		return err
	}
	if dry {
		valueObject(eviction, "deleteOptions")["dryRun"] = []any{"All"}
	}
	body, err := json.Marshal(eviction)
	if err != nil {
		return err
	}
	path := "/api/v1/namespaces/" + corootClickHouseNamespace + "/pods/" + member.Pod.Name + "/eviction"
	_, err = c.kubectl(ctx, body, "create", "--raw="+path, "--filename=/dev/stdin")
	return err
}

func waitCorootClickHouseCleanShutdown(ctx context.Context, c client, member corootClickHouseSource, requestedAt time.Time,
	peerHealthy func(context.Context) error) error {
	if c.context != "admin@prod" || requestedAt.IsZero() || peerHealthy == nil {
		return errCorootClickHouseShutdown
	}
	return waitReadyWithin(ctx, time.Duration(corootClickHouseGraceSeconds+30)*time.Second, func(ctx context.Context) error {
		if err := peerHealthy(ctx); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		pod, err := c.get(ctx, "pod", corootClickHouseNamespace, member.Pod.Name, true)
		if err != nil {
			return err
		}
		finalizers, _ := value(pod, "metadata", "finalizers").([]any)
		if !corootClickHousePodMatchesMember(pod, member) || len(finalizers) != 1 || finalizers[0] != corootClickHouseCopyFinalizer {
			return errors.Join(errReadinessTerminal, errCorootClickHouseShutdown)
		}
		return proveCorootClickHouseCleanShutdown(pod, member, requestedAt, time.Now())
	})
}

func releaseCleanCorootClickHouseShutdown(ctx context.Context, c client, source string, member corootClickHouseSource, requestedAt time.Time) error {
	if c.context != "admin@prod" {
		return errCorootClickHouseShutdown
	}
	pod, err := c.get(ctx, "pod", corootClickHouseNamespace, member.Pod.Name, true)
	if err != nil || pod == nil {
		return err
	}
	if err := proveCorootClickHouseCleanShutdown(pod, member, requestedAt, time.Now()); err != nil {
		return err
	}
	if value(pod, "metadata", "finalizers") == nil {
		return nil
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	return c.patch(ctx, "pod", corootClickHouseNamespace, pod,
		object{"op": "test", "path": "/metadata/finalizers", "value": []any{corootClickHouseCopyFinalizer}},
		object{"op": "remove", "path": "/metadata/finalizers"})
}
