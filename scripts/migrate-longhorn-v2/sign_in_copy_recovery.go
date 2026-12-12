package main

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"time"
)

func (r signInCopyRecord) verifiedCopyResources() bool {
	name := text(signInCopyFence(r.Run, r.Source, ""), "metadata", "name")
	volume := "pvc-" + r.Target.UID
	return stageResourceMatches(r.Policy, name, "") && stageResourceMatches(r.Binding, name, "") &&
		stageResourceMatches(r.Target, signInCopyTarget, signInCopyNamespace) &&
		stageResourceMatches(r.PV, volume, "") && stageResourceMatches(r.Volume, volume, "longhorn-system") &&
		stageResourceMatches(r.Gate, "lh-sign-in-gate-"+r.Run, signInCopyNamespace) &&
		stageResourceMatches(r.Pod, "lh-sign-in-copy-"+r.Run, signInCopyNamespace) &&
		stageResourceMatches(r.Isolation, signInCopyIsolation.Prefix+r.Run, signInCopyNamespace)
}

func (j signInCopyJournal) bindRecoveryInputs(ctx context.Context, requested *signInCopyRecord) error {
	r := j.record
	target := retentionTarget{namespace: signInCopyNamespace, claim: signInCopyOriginal, digest: requested.Confirmation}
	pv, err := j.c.observeRetainedSource(ctx, target)
	if err != nil || benchmarkIdentity(pv) != r.Original || text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
		return errors.Join(err, errSignInCopySource)
	}
	requested.Original = benchmarkIdentity(pv)
	cron, err := j.c.get(ctx, "cronjob", signInCopyNamespace, signInCopyNamespace, false)
	if err != nil || !recoveredNativeObject(cron, "batch/v1", "CronJob", signInCopyNamespace) ||
		value(cron, "spec", "suspend") != true {
		return errors.Join(err, errSignInCopyQuiescence)
	}
	requested.Generation, err = signInCopyGeneration(cron)
	if err != nil {
		return err
	}
	return nil
}

func (j *signInCopyJournal) resumeVerifiedCopy(ctx context.Context, requested signInCopyRecord) error {
	r := j.record
	if !r.verifiedCopyResources() {
		return errSignInCopyJournal
	}
	if err := j.bindRecoveryInputs(ctx, &requested); err != nil {
		return err
	}
	if err := observeSignInCopyQuiescenceExcept(ctx, j.c, r.Pod); err != nil {
		return err
	}
	executor, err := corootKeeperFenceUser(ctx, j.c)
	if err != nil {
		return err
	}
	roster, err := observeBenchmarkAPIServers(ctx, j.c)
	if err != nil {
		return err
	}
	if err := j.adoptAttempt(ctx, requested); err != nil {
		return err
	}
	fence := signInCopyFence(r.Run, r.Source, executor)
	if r.Phase == "copy-verified" {
		if _, err := j.proveCopyFence(ctx, fence, nil, roster); err != nil {
			return err
		}
	}
	return j.finishCopy(ctx, fence, roster)
}

func retryableSignInCopyPhase(phase string) bool {
	return slices.Contains([]string{
		"target-create-requested", "target-create-requested-confirmed",
		"isolation-create-requested", "isolation-create-requested-confirmed",
		"gate-create-requested", "gate-create-requested-confirmed",
		"pod-create-requested", "pod-create-requested-confirmed",
		"isolation-and-storage-verified", "gate-release-requested", "copy-restart-requested", "target-reused",
	}, phase)
}

func (j *signInCopyJournal) prepareCopyRetry(ctx context.Context, requested signInCopyRecord) error {
	if !retryableSignInCopyPhase(j.record.Phase) {
		return errSignInCopyJournal
	}
	if err := j.bindRecoveryInputs(ctx, &requested); err != nil {
		return err
	}
	recovered, err := j.inspectCopyRetryAssets(ctx)
	if err != nil {
		return err
	}
	if err := observeSignInCopyQuiescenceExcept(ctx, j.c, recovered.Pod); err != nil {
		return err
	}
	executor, err := corootKeeperFenceUser(ctx, j.c)
	if err != nil {
		return err
	}
	roster, err := observeBenchmarkAPIServers(ctx, j.c)
	if err != nil {
		return err
	}
	if err := j.adoptAttempt(ctx, requested); err != nil {
		return err
	}
	fence := signInCopyFence(j.record.Run, j.record.Source, executor)
	if _, err := j.proveCopyFence(ctx, fence, nil, roster); err != nil {
		return err
	}
	if err := j.advance(ctx, "copy-restart-requested", func(r *signInCopyRecord) {
		r.Target, r.Pod, r.Gate, r.Isolation = recovered.Target, recovered.Pod, recovered.Gate, recovered.Isolation
	}); err != nil {
		return err
	}
	if err := j.removeInterruptedCopyAssets(ctx); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		return j.verifyRestartDetached(ctx)
	}); err != nil {
		return err
	}
	phase := "target-reused"
	if j.record.Target == (benchmarkResource{}) {
		phase = "fence-installed"
	}
	return j.advance(ctx, phase, func(r *signInCopyRecord) {
		r.Pod, r.Gate, r.Isolation = benchmarkResource{}, benchmarkResource{}, benchmarkResource{}
	})
}

func (j signInCopyJournal) inspectCopyRetryAssets(ctx context.Context) (signInCopyRecord, error) {
	r := j.record
	target, err := j.c.get(ctx, "persistentvolumeclaim", signInCopyNamespace, signInCopyTarget, true)
	if err != nil {
		return r, err
	}
	if target == nil {
		if r.Target != (benchmarkResource{}) || r.PV != (benchmarkResource{}) || r.Volume != (benchmarkResource{}) ||
			r.Phase != "target-create-requested" && r.Phase != "copy-restart-requested" {
			return r, errSignInCopyJournal
		}
	} else {
		id := benchmarkIdentity(target)
		if !matchesSignInCopyClaim(target, signInCopyClaim(r.Run, r.Source)) ||
			r.Target == (benchmarkResource{}) && r.Phase != "target-create-requested" ||
			r.Target != (benchmarkResource{}) && r.Target != id {
			return r, errSignInCopyJournal
		}
		r.Target = id
	}
	pod := signInCopyPod(r.Run, r.Source, r.Node, r.Generation)
	for _, step := range []struct {
		kind, phase string
		spec        object
		id          *benchmarkResource
	}{
		{"ciliumnetworkpolicies.cilium.io", "isolation-create-requested", signInCopyIsolation.denyPolicy(r.Run, r.Source, signInCopyOwner), &r.Isolation},
		{"configmap", "gate-create-requested", signInCopyGate(r.Run, r.Source), &r.Gate},
		{"pod", "pod-create-requested", pod, &r.Pod},
	} {
		seen, err := j.c.get(ctx, step.kind, signInCopyNamespace, text(step.spec, "metadata", "name"), true)
		if err != nil {
			return r, err
		}
		if seen == nil {
			continue
		}
		id := benchmarkIdentity(seen)
		ownedDeletion := *step.id == id && r.Phase == "copy-restart-requested" &&
			value(seen, "metadata", "deletionTimestamp") != nil &&
			text(seen, "apiVersion") == text(step.spec, "apiVersion") && text(seen, "kind") == text(step.spec, "kind")
		if (*step.id != (benchmarkResource{}) && *step.id != id) ||
			(*step.id == (benchmarkResource{}) && r.Phase != step.phase) ||
			!stageResourceMatches(id, text(step.spec, "metadata", "name"), signInCopyNamespace) ||
			text(seen, "metadata", "annotations", signInCopyOwner) != r.Run+":"+r.Source ||
			(!ownedDeletion && !j.matchesCopyRetryAsset(ctx, seen, step.spec)) {
			return r, errSignInCopyJournal
		}
		*step.id = id
	}
	return r, nil
}

func (j signInCopyJournal) matchesCopyRetryAsset(ctx context.Context, actual, desired object) bool {
	if text(actual, "kind") != text(desired, "kind") || text(actual, "apiVersion") != text(desired, "apiVersion") {
		return false
	}
	switch text(desired, "kind") {
	case "Pod":
		expected, err := j.c.expectedCopyPodTopology(ctx, actual, desired, j.record.Node)
		return err == nil && matchStorageCopyVolumePodShape(actual, expected, signInCopyNamespace, signInCopyOwner)
	case "ConfigMap":
		state := text(actual, "data", "state")
		return len(valueObject(actual, "data")) == 1 && (state == "hold" ||
			state == j.record.Run+":"+j.record.Source &&
				(j.record.Phase == "gate-release-requested" || j.record.Phase == "copy-restart-requested"))
	default:
		return reflect.DeepEqual(value(actual, "spec"), value(desired, "spec"))
	}
}

func (j signInCopyJournal) removeInterruptedCopyAssets(ctx context.Context) error {
	const root = "/api/v1/namespaces/" + signInCopyNamespace + "/"
	for _, step := range []struct {
		resource, api, kind, path string
		id                        benchmarkResource
	}{
		{"pod", "v1", "Pod", root + "pods/", j.record.Pod},
		{"configmap", "v1", "ConfigMap", root + "configmaps/", j.record.Gate},
		{"ciliumnetworkpolicies.cilium.io", "cilium.io/v2", "CiliumNetworkPolicy",
			"/apis/cilium.io/v2/namespaces/" + signInCopyNamespace + "/ciliumnetworkpolicies/", j.record.Isolation},
	} {
		if step.id == (benchmarkResource{}) {
			continue
		}
		if err := j.clearCopyAsset(ctx, step.resource, step.api, step.kind, step.path, step.id); err != nil {
			return err
		}
	}
	return nil
}

func (j signInCopyJournal) verifyRestartDetached(ctx context.Context) error {
	original, err := observeSignInCopySource(ctx, j.c, j.record.Confirmation)
	if err != nil || original != j.record.Original {
		return errors.Join(err, errSignInCopySource)
	}
	if err := observeSignInCopyQuiescence(ctx, j.c); err != nil {
		return err
	}
	target, err := j.c.get(ctx, "persistentvolumeclaim", signInCopyNamespace, signInCopyTarget, true)
	if err != nil || benchmarkIdentity(target) != j.record.Target {
		return errors.Join(err, errSignInTransfer)
	}
	if target == nil {
		return nil
	}
	if !matchesSignInCopyClaim(target, signInCopyClaim(j.record.Run, j.record.Source)) {
		return errSignInTransfer
	}
	if text(target, "status", "phase") == "Pending" && text(target, "spec", "volumeName") == "" &&
		j.record.PV == (benchmarkResource{}) && j.record.Volume == (benchmarkResource{}) {
		return nil
	}
	return j.proveDetachedTarget(ctx, target)
}
