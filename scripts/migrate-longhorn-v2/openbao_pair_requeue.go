package main

import "context"

// Removing an admission fence does not notify the StatefulSet controller.
// Requeue the original controller without modifying its template or the other
// members. The rebound data claim's UID identifies the cutover across retries.
func (j openBaoPairJournal) requeueMissingOpenBaoMember(ctx context.Context, token string) error {
	r := j.record
	if j.client.context != "admin@prod" || r.Phase != openBaoPairResuming || !r.valid() {
		return errOpenBaoProviderStorage
	}
	member := r.Plan.Input.Member
	pod, err := j.client.get(ctx, "pod", openBaoNamespace, member, true)
	if err != nil || pod != nil {
		return err
	}
	for _, kind := range []string{keeperBindingKind, keeperPolicyKind} {
		remaining, err := j.client.get(ctx, kind, "", r.FenceAssets[0].Name, true)
		if err != nil || remaining != nil {
			return errOpenBaoProviderStorage
		}
	}
	pair, err := j.readRebindPair(ctx, token)
	if err != nil || verifyOpenBaoReboundPair(member, pair, r.Successors) != nil {
		// The controller may have already created the Pod between reads. The
		// caller still verifies both serving mounts and Raft before returning.
		pod, retryErr := j.client.get(ctx, "pod", openBaoNamespace, member, true)
		if retryErr == nil && pod != nil {
			return nil
		}
		return errOpenBaoProviderStorage
	}
	set, err := j.client.get(ctx, "statefulset", openBaoNamespace, r.Plan.Original.StatefulSet.Name, false)
	if err != nil {
		return err
	}
	patch, err := openBaoReboundControllerPatch(set, r)
	if err != nil || patch == nil {
		return err
	}
	if _, err := j.read(ctx); err != nil {
		return err
	}
	if err := sourceCurrent(ctx, j.client.run, j.mutationSource()); err != nil {
		return err
	}
	return j.client.patch(ctx, "statefulset", openBaoNamespace, set, patch)
}

func openBaoReboundControllerPatch(set object, r openBaoPairRecord) (object, error) {
	const key = "storage.platform.devantler.tech/openbao-rebind-data-claim"
	claimUID := r.Successors[0].UID
	if !recoveredNativeObject(set, "apps/v1", "StatefulSet", openBaoNamespace) ||
		benchmarkIdentity(set) != r.Plan.Original.StatefulSet || value(set, "spec", "replicas") != float64(3) ||
		!isolationUID.MatchString(claimUID) {
		return nil, errOpenBaoProviderStorage
	}
	prior := text(set, "metadata", "annotations", key)
	if prior == claimUID {
		return nil, nil
	}
	if prior != "" && !isolationUID.MatchString(prior) {
		return nil, errOpenBaoProviderStorage
	}
	if value(set, "metadata", "annotations") == nil {
		return object{"op": "add", "path": "/metadata/annotations", "value": object{key: claimUID}}, nil
	}
	return object{"op": "add", "path": "/metadata/annotations/storage.platform.devantler.tech~1openbao-rebind-data-claim", "value": claimUID}, nil
}
