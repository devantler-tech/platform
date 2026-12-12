package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

type openBaoAuditReplayAsset struct {
	role, resource string
	manifest       object
}

func (j *openBaoAuditReplayJournal) restoreAuditSnapshot(ctx context.Context, c client, plan openBaoAuditReplayPlan) (openBaoAuditRestoration, error) {
	var zero openBaoAuditRestoration
	snapshot := plan.Source.Snapshot
	backupRun, exact := strings.CutPrefix(snapshot.Backup.Name, "openbao-audit-"+snapshot.Pod.Name+"-")
	if !exact || !validCanonicalRunID(backupRun) {
		return zero, errOpenBaoAuditArchive
	}
	witness, err := c.readOpenBaoAuditReplaySource(ctx, snapshot.Pod.Name, backupRun, time.Now().UTC())
	if err != nil || witness != plan.Source {
		return zero, errOpenBaoAuditArchive
	}
	currentRuntime, err := captureNativeRestoreVelero(ctx, c, j.record.Source)
	if err != nil || currentRuntime != plan.Runtime {
		return zero, errOpenBaoAuditArchive
	}
	size := text(plan.Assets.claim, "spec", "resources", "requests", "storage")
	activation := temporaryV2Activation{c: c, source: j.record.Source, owner: j.record.Run, pools: c.inventoryPools}
	currentStorage, err := activation.recoveryClaimStorage(ctx, size)
	if err != nil || !recoveryJSONEqual(currentStorage, plan.Storage) {
		return zero, errOpenBaoAuditArchive
	}
	if err := j.proveReaderAdmission(ctx, c, plan.Policy); err != nil {
		return zero, err
	}
	if err := j.createAsset(ctx, c, openBaoAuditReplayAsset{"restore", "restores.velero.io", plan.Assets.restore}); err != nil {
		return zero, err
	}
	restore, claim := j.record.Assets["restore"], j.record.Assets["restore-claim"]
	var proved openBaoAuditRestoration
	err = waitReadyWithin(ctx, 75*time.Minute, func(ctx context.Context) error {
		record, err := c.get(ctx, "restores.velero.io", restore.Namespace, restore.Name, false)
		if err != nil || !openBaoAuditRestoreMatches(record, plan.Assets.restore, restore) {
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		}
		phase := text(record, "status", "phase")
		allocated, err := j.observeRestoreAllocation(ctx, c, plan.Assets, j.record.Source)
		if oldOpenBaoAuditRestoreFinished(phase) && cleanVeleroResult(record) != nil {
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive, err)
		}
		if err != nil {
			return err
		}
		if phase != "Completed" || !allocated {
			return errOpenBaoAuditArchive
		}
		reader := j.record.Assets["restore-reader"]
		read, err := c.get(ctx, "pod", restore.Name, reader.Name, false)
		if err != nil {
			return errOpenBaoAuditArchive
		}
		if text(read, "status", "phase") == "Failed" || text(read, "status", "phase") == "Succeeded" {
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		}
		proved, err = readOpenBaoAuditCompletedRestore(ctx, c, j.record.Run, plan, restore, reader, claim)
		if err == nil && (proved.PV != j.record.Assets["restored-pv"] || proved.Volume != j.record.Assets["restored-volume"]) {
			return errors.Join(errReadinessTerminal, errOpenBaoAuditArchive)
		}
		return err
	})
	if err != nil {
		return zero, err
	}
	return proved, nil
}

func (j *openBaoAuditReplayJournal) installRestoreAssets(ctx context.Context, c client, plan openBaoAuditReplayPlan) error {
	if j.record.Evidence != plan.Source || j.record.Executor != plan.Executor || j.record.HelperDigest != plan.Runtime.Digest {
		return errOpenBaoAuditArchive
	}
	policy := openBaoAuditReplayAsset{"policy", keeperPolicyKind, plan.Policy}
	if err := j.createAsset(ctx, c, policy); err != nil {
		return err
	}
	namespace := text(plan.Assets.namespace, "metadata", "name")
	binding := benchmarkDenyBinding(namespace, j.record.Assets["policy"].UID)
	valueObject(binding, "metadata")["labels"] = value(plan.Binding, "metadata", "labels")
	for _, asset := range []openBaoAuditReplayAsset{
		{"binding", keeperBindingKind, binding},
		{"namespace", "namespace", plan.Assets.namespace},
		{"network", "ciliumnetworkpolicies.cilium.io", plan.Assets.network},
	} {
		if err := j.createAsset(ctx, c, asset); err != nil {
			return err
		}
	}
	if err := j.proveReaderAdmission(ctx, c, policy.manifest); err != nil {
		return err
	}
	for _, asset := range []openBaoAuditReplayAsset{
		{"restore-claim", "persistentvolumeclaim", plan.Assets.claim},
		{"modifiers", "configmap", plan.Assets.modifiers},
	} {
		if err := j.createAsset(ctx, c, asset); err != nil {
			return err
		}
	}
	return nil
}

func (j *openBaoAuditReplayJournal) createAsset(ctx context.Context, c client, asset openBaoAuditReplayAsset) error {
	name, ns := text(asset.manifest, "metadata", "name"), text(asset.manifest, "metadata", "namespace")
	prior, err := c.get(ctx, asset.resource, ns, name, true)
	if err != nil || prior != nil {
		return errOpenBaoAuditArchive
	}
	if err := j.reserveAsset(ctx, c, asset.role); err != nil {
		return err
	}
	created, err := c.create(ctx, j.record.Source, asset.manifest)
	if err != nil {
		return errOpenBaoAuditArchive
	}
	id := benchmarkIdentity(created)
	current, err := c.get(ctx, asset.resource, ns, name, false)
	if err != nil || !c.matchesOpenBaoAuditReplayAsset(ctx, current, asset.manifest, id) {
		return errOpenBaoAuditArchive
	}
	return j.recordAsset(ctx, c, asset.role, id)
}

func (c client) matchesOpenBaoAuditReplayAsset(ctx context.Context, current, desired object, id benchmarkResource) bool {
	if text(desired, "kind") == "Pod" {
		var err error
		desired, err = c.expectedCopyPodTopology(ctx, current, desired, text(current, "spec", "nodeName"))
		if err != nil || text(current, "spec", "serviceAccountName") != "default" {
			return false
		}
	}
	return openBaoAuditReplayAssetMatches(current, desired, id)
}

func openBaoAuditReplayAssetMatches(current, desired object, id benchmarkResource) bool {
	api, kind := text(desired, "apiVersion"), text(desired, "kind")
	if !recoveredNativeObject(current, api, kind, id.Namespace) || !nativeRestoreUID(id.UID) ||
		benchmarkIdentity(current) != id || id.Name != text(desired, "metadata", "name") || id.Namespace != text(desired, "metadata", "namespace") ||
		!reflect.DeepEqual(value(current, "metadata", "ownerReferences"), value(desired, "metadata", "ownerReferences")) {
		return false
	}
	for key, expected := range valueObject(desired, "metadata", "labels") {
		if value(current, "metadata", "labels", key) != expected {
			return false
		}
	}
	switch kind {
	case "ConfigMap":
		return value(current, "immutable") == true && value(desired, "immutable") == true && value(current, "binaryData") == nil &&
			reflect.DeepEqual(value(current, "data"), value(desired, "data"))
	case "Namespace":
		return text(current, "status", "phase") == "Active"
	case "Restore":
		return openBaoAuditRestoreMatches(current, desired, id)
	case "Pod":
		return matchStorageCopyVolumePodShape(current, desired, id.Namespace, openBaoAuditRestoreOwner) &&
			reflect.DeepEqual(value(current, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector"))
	default:
		return reflect.DeepEqual(value(current, "spec"), value(desired, "spec"))
	}
}

func (j openBaoAuditReplayJournal) proveReaderAdmission(ctx context.Context, c client, policy object) error {
	name := text(policy, "metadata", "name")
	receipt := benchmarkFenceReceipt{PolicyUID: j.record.Assets["policy"].UID, BindingUID: j.record.Assets["binding"].UID}
	probe := func(ctx context.Context, api *http.Client, endpoint *url.URL) error {
		approved, err := openBaoAuditComparePod(j.record.Run)
		if err != nil {
			return err
		}
		path := "/api/v1/namespaces/" + name + "/pods"
		code, raw, err := benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", approved)
		var pod object
		if err != nil || code != http.StatusCreated || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &pod) != nil ||
			!matchStorageCopyVolumePodShape(pod, approved, name, openBaoAuditRestoreOwner) ||
			!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(approved, "spec", "nodeSelector")) {
			return errOpenBaoAuditArchive
		}
		value(approved, "spec", "containers").([]any)[0].(object)["command"] = []any{"/bin/false"}
		code, raw, err = benchmarkAdmissionRequest(ctx, api, endpoint, path, http.MethodPost, "application/json", approved)
		if err != nil || !benchmarkDenialMatches(code, raw, "", "pods", openBaoAuditCompareName, name, name, openBaoAuditRestoreDenied) {
			return errOpenBaoAuditArchive
		}
		return nil
	}
	return waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
		return proveReferenceFenceOnServingAPIs(ctx, c, j.record.Source, "", policy, receipt, probe)
	})
}
