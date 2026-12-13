package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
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
	return readEmptyReplayNamespace(ctx, c, run, earlierRun, id, expectedNetwork, desired, namespaceinventory.ObserveOpenBaoAuditReplay)
}

func readEmptyReplayNamespace(ctx context.Context, c client, run, earlierRun string, id, expectedNetwork benchmarkResource, desired object,
	observe func(context.Context, *http.Client, *url.URL, string, string) (namespaceinventory.Inventory, error)) (object, error) {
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
		inventory, err := observe(ctx, direct, endpoint, run, id.UID)
		direct.CloseIdleConnections()
		bindings := inventory.Bindings()
		if err != nil || !knownOpenBaoAuditNamespaceContents(bindings, expectedNetwork) || index != 0 && !slices.Equal(first, bindings) {
			return nil, errOpenBaoAuditArchive
		}
		first = bindings
	}
	for _, item := range first {
		if expected, ok := openBaoAuditNamespaceDefaultFor(item); ok {
			current, err := c.get(ctx, item.Resource, id.Name, item.Name, false)
			if err != nil || !expected.matches(current, item, id) {
				return nil, errOpenBaoAuditArchive
			}
		}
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
		if _, ok := openBaoAuditNamespaceDefaultFor(item); ok {
			continue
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

type openBaoAuditNamespaceDefault struct {
	api, policy, rule string
}

func openBaoAuditNamespaceDefaultFor(item namespaceinventory.Binding) (openBaoAuditNamespaceDefault, bool) {
	switch {
	case item.Resource == "limitranges" && item.Kind == "LimitRange" && item.Name == "default-limitrange":
		return openBaoAuditNamespaceDefault{"v1", "add-default-limitrange", "generate-limitrange"}, true
	case item.Resource == "resourcequotas" && item.Kind == "ResourceQuota" && item.Name == "default-resourcequota":
		return openBaoAuditNamespaceDefault{"v1", "add-ns-quota", "generate-resourcequota"}, true
	case item.Resource == "networkpolicies.networking.k8s.io" && item.Kind == "NetworkPolicy" && item.Name == "default-deny":
		return openBaoAuditNamespaceDefault{"networking.k8s.io/v1", "add-default-deny", "generate-default-deny-networkpolicy"}, true
	case item.Resource == "ciliumnetworkpolicies.cilium.io" && item.Kind == "CiliumNetworkPolicy":
		switch item.Name {
		case "default-deny", "allow-dns", "allow-cnpg-operator":
			return openBaoAuditNamespaceDefault{"cilium.io/v2", "add-default-deny", "generate-" + item.Name}, true
		}
	}
	return openBaoAuditNamespaceDefault{}, false
}

func (d openBaoAuditNamespaceDefault) matches(current object, item namespaceinventory.Binding, namespace benchmarkResource) bool {
	if item.Namespace != namespace.Name || !recoveredNativeObject(current, d.api, item.Kind, namespace.Name) ||
		benchmarkIdentity(current) != (benchmarkResource{Name: item.Name, Namespace: item.Namespace, UID: item.UID}) ||
		!absentOrEmptyArray(value(current, "metadata", "ownerReferences")) {
		return false
	}
	labels := valueObject(current, "metadata", "labels")
	policy, expectedPolicy := labels["generate.kyverno.io/policy-name"], d.policy
	// Either default policy may generate the single LimitRange.
	if item.Kind == "LimitRange" && policy == "add-ns-quota" {
		expectedPolicy = "add-ns-quota"
	}
	return labels["app.kubernetes.io/managed-by"] == "kyverno" && policy == expectedPolicy &&
		labels["generate.kyverno.io/rule-name"] == d.rule && labels["generate.kyverno.io/trigger-uid"] == namespace.UID &&
		labels["generate.kyverno.io/trigger-kind"] == "Namespace" && labels["generate.kyverno.io/trigger-version"] == "v1" &&
		labels["generate.kyverno.io/policy-namespace"] == "" && labels["generate.kyverno.io/trigger-group"] == "" &&
		labels["generate.kyverno.io/trigger-namespace"] == ""
}

func removeAuditReplayAdmission(ctx context.Context, c client, record openBaoAuditReplayRecord, desired object, currentSource string, recovery bool) error {
	return removeReplayAdmission(ctx, c, desired, currentSource, record.Assets["policy"], record.Assets["binding"], recovery)
}

func removeReplayAdmission(ctx context.Context, c client, desired object, currentSource string, policyID, bindingID benchmarkResource, recovery bool) error {
	name := text(desired, "metadata", "name")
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
