package main

import (
	"context"
	"errors"
	"reflect"
	"time"
)

func (j *corootClickHouseCutoverJournal) retireVerifiedCopy(ctx context.Context) error {
	r := j.record
	if j.client.context != "admin@prod" || r.Phase != "copy-verified" {
		return errCorootClickHouseCutover
	}
	if err := j.proveFences(ctx); err != nil {
		return err
	}
	if err := j.verifyServingPeer(ctx); err != nil {
		return err
	}
	assets, err := r.copyAssets()
	if err != nil {
		return err
	}
	if err := j.retireCopyPod(ctx, assets.Pod); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		if err := j.verifyServingPeer(ctx); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		claims, err := j.readReleasableClaims(ctx)
		if err != nil || len(claims) != 2 {
			return errors.Join(err, errCorootClickHouseCutover)
		}
		return nil
	}); err != nil {
		return err
	}
	gate, err := j.client.get(ctx, "configmap", corootClickHouseNamespace, r.CopyGate.Name, true)
	if err != nil {
		return err
	}
	if gate != nil {
		if benchmarkIdentity(gate) != r.CopyGate ||
			!matchesCorootClickHouseCopyGate(gate, assets.Gate, r.Run+":"+r.Source) {
			return errCorootClickHouseCutover
		}
		if err := removeScratch(ctx, j.client, r.AttemptSource, "configmap", corootClickHouseNamespace,
			"/api/v1/namespaces/"+corootClickHouseNamespace+"/configmaps/"+r.CopyGate.Name, gate); err != nil {
			return err
		}
	}
	policy, err := j.client.get(ctx, "ciliumnetworkpolicy.cilium.io", corootClickHouseNamespace, r.CopyIsolation.Name, true)
	if err != nil {
		return err
	}
	if policy != nil {
		if benchmarkIdentity(policy) != r.CopyIsolation ||
			!recoveredNativeObject(policy, "cilium.io/v2", "CiliumNetworkPolicy", corootClickHouseNamespace) ||
			!reflect.DeepEqual(value(policy, "metadata", "annotations"), value(assets.Isolation, "metadata", "annotations")) ||
			!reflect.DeepEqual(value(policy, "spec"), value(assets.Isolation, "spec")) {
			return errCorootClickHouseCutover
		}
		if err := removeScratch(ctx, j.client, r.AttemptSource, "ciliumnetworkpolicy.cilium.io", corootClickHouseNamespace,
			"/apis/cilium.io/v2/namespaces/"+corootClickHouseNamespace+"/ciliumnetworkpolicies/"+r.CopyIsolation.Name, policy); err != nil {
			return err
		}
	}
	r.Phase = "copied-volumes-detached"
	return j.advance(ctx, r)
}

func (j corootClickHouseCutoverJournal) retireCopyPod(ctx context.Context, desired object) error {
	r := j.record
	name := text(desired, "metadata", "name")
	pod, err := j.client.get(ctx, "pod", corootClickHouseNamespace, name, true)
	if err != nil || pod == nil {
		return err
	}
	if benchmarkIdentity(pod) != r.CopyPod ||
		text(pod, "metadata", "annotations", corootClickHouseCopyOwner) != r.Run+":"+r.Source {
		return errCorootClickHouseCutover
	}
	return removeScratch(ctx, j.client, r.AttemptSource, "pod", corootClickHouseNamespace,
		"/api/v1/namespaces/"+corootClickHouseNamespace+"/pods/"+name, pod)
}
