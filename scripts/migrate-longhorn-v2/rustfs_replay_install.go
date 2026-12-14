package main

import (
	"context"
	"fmt"
	"reflect"
)

type rustFSReplayAsset struct {
	role, resource string
	manifest       object
}

func (j *rustFSReplayJournal) install(ctx context.Context, c client, plan rustFSReplayPlan) error {
	if j.record.Observation != plan.Source || j.record.Executor != plan.Executor ||
		j.record.HelperDigest != plan.Runtime.Digest {
		return errRustFSReplayScope
	}
	if err := j.create(ctx, c, rustFSReplayAsset{"policy", keeperPolicyKind, plan.Policy}); err != nil {
		return err
	}
	namespace := rustFSReplayNamespacePrefix + j.record.Run
	binding := benchmarkDenyBinding(namespace, j.record.resource("policy").UID)
	valueObject(binding, "metadata")["labels"] = value(plan.Binding, "metadata", "labels")
	for _, asset := range []rustFSReplayAsset{
		{"binding", keeperBindingKind, binding},
		{"namespace", "namespace", plan.Assets.namespace},
		{"network", "ciliumnetworkpolicies.cilium.io", plan.Assets.network},
	} {
		if err := j.create(ctx, c, asset); err != nil {
			return err
		}
	}
	if err := j.proveAdmission(ctx, c, plan); err != nil {
		return err
	}
	for _, asset := range []rustFSReplayAsset{
		{"claim", "persistentvolumeclaim", plan.Assets.claim},
		{"modifiers", "configmap", plan.Assets.modifiers},
	} {
		if err := j.create(ctx, c, asset); err != nil {
			return err
		}
	}
	return nil
}

func (j rustFSReplayJournal) proveAdmission(ctx context.Context, c client, plan rustFSReplayPlan) error {
	if _, err := j.readback(ctx, c); err != nil {
		return err
	}
	namespace := j.record.resource("namespace")
	liveNamespace, err := c.get(ctx, "namespace", "", namespace.Name, false)
	if err != nil || !c.matchesRustFSReplayAsset(ctx, liveNamespace, plan.Assets.namespace, namespace, j.record.Run) {
		return errRustFSReplayScope
	}
	network := j.record.resource("network")
	liveNetwork, err := c.get(ctx, "ciliumnetworkpolicies.cilium.io", network.Namespace, network.Name, false)
	if err != nil || !c.matchesRustFSReplayAsset(ctx, liveNetwork, plan.Assets.network, network, j.record.Run) {
		return errRustFSReplayScope
	}
	return proveRustFSReplayAdmission(ctx, c, j.record.Run, j.record.Source, plan, benchmarkFenceReceipt{
		PolicyUID: j.record.resource("policy").UID, BindingUID: j.record.resource("binding").UID,
	})
}

func (j *rustFSReplayJournal) create(ctx context.Context, c client, asset rustFSReplayAsset) error {
	name, namespace := text(asset.manifest, "metadata", "name"), text(asset.manifest, "metadata", "namespace")
	before, err := c.get(ctx, asset.resource, namespace, name, true)
	if err != nil || before != nil {
		return fmt.Errorf("%s already exists or could not be enumerated: %w", asset.role, errRustFSReplayScope)
	}
	if err := j.reserve(ctx, c, asset.role); err != nil {
		return fmt.Errorf("reserve %s: %w", asset.role, err)
	}
	created, err := c.create(ctx, j.record.Source, asset.manifest)
	if err != nil {
		// Native client errors can contain the object being created. Preserve the
		// intent for recovery without returning generated credentials.
		return fmt.Errorf("create %s: %w", asset.role, errRustFSReplayScope)
	}
	id := benchmarkIdentity(created)
	after, err := c.get(ctx, asset.resource, namespace, name, false)
	if err != nil || !c.matchesRustFSReplayAsset(ctx, after, asset.manifest, id, j.record.Run) {
		return fmt.Errorf("verify %s: %w", asset.role, errRustFSReplayScope)
	}
	return j.add(ctx, c, asset.role, id)
}

func (c client) matchesRustFSReplayAsset(ctx context.Context, current, desired object, id benchmarkResource, run string) bool {
	switch text(desired, "kind") {
	case "Restore":
		return rustFSReplayRestoreMatches(current, desired, run, id)
	case "Secret":
		_, err := rustFSReplayCredentials(current, run, id)
		return err == nil && reflect.DeepEqual(value(current, "data"), value(desired, "data"))
	case "Pod":
		node := text(current, "spec", "nodeName")
		expected, err := c.expectedCopyPodTopology(ctx, current, desired, node)
		return err == nil && benchmarkIdentity(current) == id &&
			recoveredNativeObject(current, "v1", "Pod", id.Namespace) &&
			id.Name == text(desired, "metadata", "name") && id.Namespace == text(desired, "metadata", "namespace") &&
			text(current, "spec", "serviceAccountName") == "default" &&
			value(current, "metadata", "ownerReferences") == nil &&
			matchStorageCopyVolumePodShape(current, expected, id.Namespace, rustFSReplayOwner) &&
			reflect.DeepEqual(value(current, "spec", "nodeSelector"), value(expected, "spec", "nodeSelector"))
	default:
		return openBaoAuditReplayAssetMatches(current, desired, id)
	}
}
