package main

import (
	"context"
	"reflect"
)

func (j *openBaoAuditReplayJournal) recoverPendingAsset(ctx context.Context, c client, source string) error {
	record := j.record
	if record.Pending == "" {
		return nil
	}
	helper := "docker.io/velero/velero@sha256:" + record.HelperDigest
	assets, err := openBaoAuditRestoreAssets(record.Run, record.Evidence.Snapshot, helper)
	if err != nil {
		return err
	}
	asset, err := openBaoAuditPendingAsset(record, assets, helper)
	if err != nil {
		return err
	}
	name, ns := text(asset.manifest, "metadata", "name"), text(asset.manifest, "metadata", "namespace")
	current, err := c.get(ctx, asset.resource, ns, name, true)
	if err != nil || current == nil {
		return err
	}
	if ns == openBaoAuditRestoreNamespacePrefix+record.Run {
		owned, err := c.get(ctx, "namespace", "", ns, false)
		if err != nil || !openBaoAuditReplayAssetMatches(owned, assets.namespace, record.Assets["namespace"]) {
			return errOpenBaoAuditArchive
		}
	}
	id := benchmarkIdentity(current)
	desired := asset.manifest
	if asset.role == "comparator" {
		nodeName := text(current, "spec", "nodeName")
		var node object
		if nodeName != "" {
			node, err = c.get(ctx, "node", "", nodeName, false)
			if err != nil {
				return err
			}
		}
		desired, err = copyPodDesiredTopology(current, desired, node, nodeName)
		if err != nil || !reflect.DeepEqual(value(current, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) ||
			text(current, "spec", "serviceAccountName") != "default" {
			return errOpenBaoAuditArchive
		}
	}
	if !openBaoAuditReplayAssetMatches(current, desired, id) {
		return errOpenBaoAuditArchive
	}
	return j.recordAssetFrom(ctx, c, asset.role, id, source)
}

func openBaoAuditPendingAsset(record openBaoAuditReplayRecord, assets openBaoAuditRecoveryAssets, helper string) (openBaoAuditReplayAsset, error) {
	asset := openBaoAuditReplayAsset{role: record.Pending}
	var err error
	switch record.Pending {
	case "policy":
		asset.resource = keeperPolicyKind
		asset.manifest, _, err = openBaoAuditRestoreFence(record.Run, record.Evidence.Snapshot, helper, record.Executor)
	case "binding":
		asset.resource = keeperBindingKind
		namespace := text(assets.namespace, "metadata", "name")
		asset.manifest = benchmarkDenyBinding(namespace, record.Assets["policy"].UID)
		valueObject(asset.manifest, "metadata")["labels"] = object{openBaoAuditRestoreOwner: record.Run}
	case "namespace":
		asset.resource, asset.manifest = "namespace", assets.namespace
	case "network":
		asset.resource, asset.manifest = "ciliumnetworkpolicies.cilium.io", assets.network
	case "restore-claim":
		asset.resource, asset.manifest = "persistentvolumeclaim", assets.claim
	case "modifiers":
		asset.resource, asset.manifest = "configmap", assets.modifiers
	case "restore":
		asset.resource, asset.manifest = "restores.velero.io", assets.restore
	case "original-claim":
		asset.resource = "persistentvolumeclaim"
		asset.manifest, err = openBaoAuditOriginalClaimAsset(record.Run, record.Evidence.Original)
	case "comparator":
		if !record.OriginalRebind || record.OriginalReturned {
			return openBaoAuditReplayAsset{}, errOpenBaoAuditArchive
		}
		asset.resource = "pod"
		asset.manifest, err = openBaoAuditComparePod(record.Run)
	default:
		return openBaoAuditReplayAsset{}, errOpenBaoAuditArchive
	}
	return asset, err
}
