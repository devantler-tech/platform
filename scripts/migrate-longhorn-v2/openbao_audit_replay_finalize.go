package main

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

func (j *openBaoAuditReplayJournal) finalizeAuditReplay(ctx context.Context, c client, plan openBaoAuditReplayPlan) error {
	if !j.record.ScratchRetired || j.record.Finalized || j.record.Evidence != plan.Source {
		return errOpenBaoAuditArchive
	}
	snapshot := j.record.Evidence.Snapshot
	restoreID := j.record.Assets["restore"]
	restore, err := c.get(ctx, "restores.velero.io", restoreID.Namespace, restoreID.Name, false)
	if err != nil || !openBaoAuditRestoreMatches(restore, plan.Assets.restore, restoreID) || cleanVeleroResult(restore) != nil {
		return errOpenBaoAuditArchive
	}
	// Retain the successful Velero Restore and PodVolumeRestore as evidence.
	// Their completed reconciliation no longer needs the source modifier.
	modifierID := j.record.Assets["modifiers"]
	modifier, err := c.get(ctx, "configmap", modifierID.Namespace, modifierID.Name, false)
	if err != nil || !openBaoAuditReplayAssetMatches(modifier, plan.Assets.modifiers, modifierID) {
		return errOpenBaoAuditArchive
	}
	if err := c.deleteObserved(ctx, j.record.Source, "/api/v1/namespaces/velero/configmaps/"+modifierID.Name, modifier); err != nil {
		return err
	}
	namespaceID := j.record.Assets["namespace"]
	observed, err := readEmptyOpenBaoAuditNamespace(ctx, c, j.record.Run, "", namespaceID, j.record.Assets["network"], plan.Assets.namespace)
	if err != nil {
		return err
	}
	if err := c.deleteObserved(ctx, j.record.Source, "/api/v1/namespaces/"+namespaceID.Name, observed); err != nil {
		return err
	}
	if err := waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
		namespace, err := c.get(ctx, "namespace", "", namespaceID.Name, true)
		if err != nil || namespace != nil {
			return errOpenBaoAuditArchive
		}
		return nil
	}); err != nil {
		return err
	}
	if err := removeAuditReplayAdmission(ctx, c, j.record, plan.Policy, j.record.Source, false); err != nil {
		return err
	}
	original, err := c.readOpenBaoAuditOriginal(ctx, snapshot.Pod.Name)
	if err != nil || original != plan.Source.Original || c.verifyOpenBaoAuditReplayScopeClear(ctx) != nil {
		return errOpenBaoAuditArchive
	}
	next := j.record
	next.Finalized = true
	return j.save(ctx, c, next)
}

func readEmptyOpenBaoAuditNamespace(ctx context.Context, c client, run, earlierRun string, id, expectedNetwork benchmarkResource, desired object) (object, error) {
	open, err := c.get(ctx, "namespace", "", id.Name, false)
	if err != nil || !openBaoAuditReplayAssetMatches(open, desired, id) {
		return nil, errOpenBaoAuditArchive
	}
	roster, err := observeBenchmarkAPIServers(ctx, c)
	if err != nil || verifyBenchmarkProviderEndpoints(ctx, os.Getenv("HCLOUD_TOKEN"), roster) != nil {
		return nil, errOpenBaoAuditArchive
	}
	var first []namespaceinventory.Binding
	for index, peer := range roster {
		direct, endpoint, err := namespaceinventory.LoadBenchmarkAdmissionClient(os.Getenv, peer.ExternalIP, earlierRun)
		if err != nil {
			return nil, err
		}
		inventory, err := namespaceinventory.ObserveOpenBaoAuditReplay(ctx, direct, endpoint, run, id.UID)
		direct.CloseIdleConnections()
		bindings := inventory.Bindings()
		if err != nil || !knownOpenBaoAuditNamespaceContents(bindings, expectedNetwork) || index != 0 && !slices.Equal(first, bindings) {
			return nil, errOpenBaoAuditArchive
		}
		first = bindings
	}
	if err := rebindBenchmarkAPIServers(ctx, c, roster); err != nil {
		return nil, err
	}
	last, err := c.get(ctx, "namespace", "", id.Name, false)
	if err != nil || !openBaoAuditReplayAssetMatches(last, desired, id) ||
		text(last, "metadata", "resourceVersion") != text(open, "metadata", "resourceVersion") {
		return nil, errOpenBaoAuditArchive
	}
	return last, nil
}

func knownOpenBaoAuditNamespaceContents(bindings []namespaceinventory.Binding, network benchmarkResource) bool {
	owned := false
	for _, item := range bindings {
		if item.Namespace != network.Namespace {
			return false
		}
		switch item.Resource {
		case "events", "events.events.k8s.io":
			if item.Kind != "Event" {
				return false
			}
		case "serviceaccounts":
			if item.Kind != "ServiceAccount" || item.Name != "default" {
				return false
			}
		case "configmaps":
			if item.Kind != "ConfigMap" || item.Name != "kube-root-ca.crt" {
				return false
			}
		case "ciliumnetworkpolicies.cilium.io":
			if owned || item.Kind != "CiliumNetworkPolicy" || item.Name != network.Name || item.UID != network.UID {
				return false
			}
			owned = true
		default:
			return false
		}
	}
	return owned == (network.UID != "")
}

func removeAuditReplayAdmission(ctx context.Context, c client, record openBaoAuditReplayRecord, desired object, currentSource string, recovery bool) error {
	name := text(desired, "metadata", "name")
	policyID, bindingID := record.Assets["policy"], record.Assets["binding"]
	policy, err := c.get(ctx, keeperPolicyKind, "", name, recovery)
	if err != nil || policy != nil && (benchmarkIdentity(policy) != policyID || !matchesOwnedBenchmarkPolicy(policy, desired, policyID.UID)) {
		return errOpenBaoAuditArchive
	}
	binding, err := c.get(ctx, keeperBindingKind, "", name, recovery)
	if err != nil || !recovery && (policy == nil || binding == nil) {
		return errOpenBaoAuditArchive
	}
	if binding != nil {
		expected := benchmarkDenyBinding(name, policyID.UID)
		if policyID.UID == "" || benchmarkIdentity(binding) != bindingID ||
			!recoveredNativeObject(binding, benchmarkAdmissionAPI, "ValidatingAdmissionPolicyBinding", "") ||
			!reflect.DeepEqual(value(binding, "spec"), value(expected, "spec")) ||
			!reflect.DeepEqual(value(binding, "metadata", "ownerReferences"), value(expected, "metadata", "ownerReferences")) {
			return errOpenBaoAuditArchive
		}
	}
	bindings, err := c.list(ctx, keeperBindingKind, "")
	if err != nil || !recoveredStorageInventory(bindings, benchmarkAdmissionAPI, "ValidatingAdmissionPolicyBinding", "") {
		return errOpenBaoAuditArchive
	}
	for _, candidate := range bindings {
		if text(candidate, "spec", "policyName") == name && (binding == nil || benchmarkIdentity(candidate) != bindingID) {
			return errOpenBaoAuditArchive
		}
	}
	for _, asset := range []struct {
		kind string
		obj  object
	}{{keeperBindingKind, binding}, {keeperPolicyKind, policy}} {
		if asset.obj == nil {
			continue
		}
		name := text(asset.obj, "metadata", "name")
		resource, _, _ := strings.Cut(asset.kind, ".")
		path := keeperPolicyAPI + resource + "/" + name
		if err := c.deleteObserved(ctx, currentSource, path, asset.obj); err != nil {
			return err
		}
		if err := waitReadyWithin(ctx, 60*time.Second, func(ctx context.Context) error {
			observed, err := c.get(ctx, asset.kind, "", name, true)
			if err != nil || observed != nil {
				return errors.Join(errOpenBaoAuditArchive, err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
