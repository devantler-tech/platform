package main

import (
	"context"
	"errors"
	"strings"
)

const openBaoAuditRestoreNamespacePrefix = "openbao-audit-restore-"

func openBaoAuditReplayScopeClear(namespaces, pvs, restores, transfers []object) bool {
	return replayScopeClear(openBaoAuditRestoreNamespacePrefix, openBaoAuditRestoreOwner, namespaces, pvs, restores, transfers)
}

func replayScopeClear(prefix, ownerLabel string, namespaces, pvs, restores, transfers []object) bool {
	for _, ns := range namespaces {
		if strings.HasPrefix(text(ns, "metadata", "name"), prefix) ||
			text(ns, "metadata", "labels", ownerLabel) != "" {
			return false
		}
	}
	for _, pv := range pvs {
		if strings.HasPrefix(text(pv, "spec", "claimRef", "namespace"), prefix) {
			return false
		}
	}
	for _, restore := range restores {
		if oldOpenBaoAuditRestoreFinished(text(restore, "status", "phase")) {
			continue
		}
		if strings.HasPrefix(text(restore, "metadata", "name"), prefix) ||
			text(restore, "metadata", "labels", ownerLabel) != "" {
			return false
		}
		for _, raw := range valueObject(restore, "spec", "namespaceMapping") {
			if target, ok := raw.(string); ok && strings.HasPrefix(target, prefix) {
				return false
			}
		}
	}
	for _, transfer := range transfers {
		if oldOpenBaoAuditRestoreFinished(text(transfer, "status", "phase")) {
			continue
		}
		if strings.HasPrefix(text(transfer, "spec", "pod", "namespace"), prefix) ||
			strings.HasPrefix(text(transfer, "metadata", "labels", "velero.io/restore-name"), prefix) {
			return false
		}
	}
	return true
}

func oldOpenBaoAuditRestoreFinished(phase string) bool {
	switch phase {
	case "Completed", "PartiallyFailed", "Failed", "FailedValidation", "Canceled":
		return true
	}
	return false
}

func (c client) verifyOpenBaoAuditReplayScopeClear(ctx context.Context) error {
	return c.verifyReplayScopeClear(ctx, openBaoAuditRestoreNamespacePrefix, openBaoAuditRestoreOwner)
}

func (c client) verifyReplayScopeClear(ctx context.Context, prefix, ownerLabel string) error {
	var resources [4][]object
	for i, scope := range [...]struct {
		resource, api, kind, namespace string
	}{
		{"namespaces", "v1", "Namespace", ""},
		{"persistentvolumes", "v1", "PersistentVolume", ""},
		{"restores.velero.io", "velero.io/v1", "Restore", "velero"},
		{"podvolumerestores.velero.io", "velero.io/v1", "PodVolumeRestore", "velero"},
	} {
		items, err := c.list(ctx, scope.resource, scope.namespace)
		if err != nil || items == nil || !recoveredStorageInventory(items, scope.api, scope.kind, scope.namespace) {
			return errors.New("the replay allocation inventory is incomplete")
		}
		resources[i] = items
	}
	if !replayScopeClear(prefix, ownerLabel, resources[0], resources[1], resources[2], resources[3]) {
		return errors.New("a prior replay scope or its backing storage still exists")
	}
	return nil
}
