package main

import (
	"context"
	"errors"
	"reflect"
)

var errCorootApplicationCopy = errors.New("the isolated Coroot application copy is unverified")

// Read the actual copy Pod and policy while the holder is still running.
// The caller binds the receipt to the peer and storage graph before releasing
// either claim. Pod exit by itself cannot authorize a destination rebind.
func readCorootApplicationCopyIsolation(ctx context.Context, c client, stage corootApplicationStageRecord,
	run, source string, podID, policyID benchmarkResource) (object, recoveryCiliumDatapath, error) {
	var zero recoveryCiliumDatapath
	if c.context != "admin@prod" || !commandContextActive(ctx) ||
		!stageResourceMatches(podID, corootApplicationCopyPodPrefix+run, corootApplicationNamespace) ||
		!stageResourceMatches(policyID, corootApplicationCopyIsolation.Prefix+run, corootApplicationNamespace) ||
		podID.UID == policyID.UID {
		return nil, zero, errCorootApplicationCopy
	}
	desired, err := corootApplicationCopyPod(stage, run, source)
	if err != nil {
		return nil, zero, err
	}
	member := stage.Before.Members[stage.Ordinal]
	pod, err := c.get(ctx, "pod", podID.Namespace, podID.Name, false)
	if err != nil || benchmarkIdentity(pod) != podID {
		return nil, zero, errors.Join(err, errCorootApplicationCopy)
	}
	topology, err := c.expectedCopyPodTopology(ctx, pod, desired, member.Node.Name)
	if err != nil || !matchStorageCopyVolumePod(pod, pod, topology, corootApplicationNamespace, corootApplicationCopyOwner) {
		return nil, zero, errors.Join(err, errCorootApplicationCopy)
	}
	want := corootApplicationCopyIsolation.denyPolicy(run, source, corootApplicationCopyOwner)
	policy, err := c.get(ctx, "ciliumnetworkpolicy.cilium.io", policyID.Namespace, policyID.Name, false)
	if err != nil || benchmarkIdentity(policy) != policyID ||
		!recoveredNativeObject(policy, "cilium.io/v2", "CiliumNetworkPolicy", corootApplicationNamespace) ||
		value(policy, "metadata", "ownerReferences") != nil ||
		!reflect.DeepEqual(value(policy, "metadata", "annotations"), value(want, "metadata", "annotations")) ||
		!reflect.DeepEqual(value(policy, "spec"), value(want, "spec")) {
		return nil, zero, errors.Join(err, errCorootApplicationCopy)
	}
	isolation, err := corootApplicationCopyIsolation.observe(ctx, c, pod, policy, run, member.Node.Name)
	if err != nil {
		return nil, zero, err
	}
	return pod, isolation, nil
}
