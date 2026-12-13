package main

import (
	"context"
	"errors"
	"strings"
)

type corootPrometheusReplayPlan struct {
	Source   corootPrometheusReplayObservation
	Runtime  nativeRestoreVeleroEpoch
	Storage  cnpgStorageEnvironment
	Executor string
	Assets   filesystemReplayManifests
	Policy   object
}

func prepareCorootPrometheusReplay(ctx context.Context, c client, run, source, confirmation string) (corootPrometheusReplayPlan, error) {
	var zero corootPrometheusReplayPlan
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !retentionDigest.MatchString(confirmation) {
		return zero, errCorootPrometheusOffsiteArchive
	}
	witness, digest, err := c.observeCorootPrometheusReplay(ctx, source)
	if err != nil || digest != confirmation {
		return zero, errors.Join(err, errCorootPrometheusOffsiteArchive)
	}
	velero, err := captureNativeRestoreVelero(ctx, c, source)
	if err != nil {
		return zero, err
	}
	helper := "docker.io/velero/velero@sha256:" + velero.Digest
	assets, err := corootPrometheusOffsiteAssets(run, witness.Archive, helper)
	if err != nil {
		return zero, err
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return zero, err
	}
	policy, err := corootPrometheusReplayFence(run, witness.Archive, helper, executor)
	if err != nil {
		return zero, err
	}
	if err := verifyActualBudgetRestoreClass(ctx, c); err != nil {
		return zero, err
	}
	if err := c.verifyCorootPrometheusReplayScopeClear(ctx); err != nil {
		return zero, err
	}
	size := text(assets.claim, "spec", "resources", "requests", "storage")
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := activation.recoveryClaimStorage(ctx, size)
	if err != nil {
		return zero, err
	}
	return corootPrometheusReplayPlan{Source: witness, Runtime: velero, Storage: storage, Executor: executor,
		Assets: assets, Policy: policy}, nil
}

func (c client) verifyCorootPrometheusReplayScopeClear(ctx context.Context) error {
	return c.verifyCorootPrometheusReplayScopeAfterRetirement(ctx, "")
}

func (c client) verifyCorootPrometheusReplayScopeAfterRetirement(ctx context.Context, currentRun string) error {
	for _, scope := range [...]struct {
		resource, api, kind, namespace string
		matches                        func(object) bool
	}{
		{"namespaces", "v1", "Namespace", "", func(o object) bool {
			return strings.HasPrefix(text(o, "metadata", "name"), corootPrometheusReplayPrefix)
		}},
		{"persistentvolumes", "v1", "PersistentVolume", "", func(o object) bool {
			return strings.HasPrefix(text(o, "spec", "claimRef", "namespace"), corootPrometheusReplayPrefix)
		}},
		{"restores.velero.io", "velero.io/v1", "Restore", "velero", func(o object) bool {
			if cleanVeleroResult(o) == nil {
				return false
			}
			if strings.HasPrefix(text(o, "metadata", "name"), corootPrometheusReplayPrefix) {
				return true
			}
			for _, target := range valueObject(o, "spec", "namespaceMapping") {
				if namespace, ok := target.(string); ok && strings.HasPrefix(namespace, corootPrometheusReplayPrefix) {
					return true
				}
			}
			return false
		}},
		{"podvolumerestores.velero.io", "velero.io/v1", "PodVolumeRestore", "velero", func(o object) bool {
			if cleanVeleroResult(o) == nil {
				return false
			}
			return strings.HasPrefix(text(o, "spec", "pod", "namespace"), corootPrometheusReplayPrefix) ||
				strings.HasPrefix(text(o, "metadata", "labels", "velero.io/restore-name"), corootPrometheusReplayPrefix)
		}},
		{"configmaps", "v1", "ConfigMap", "velero", func(o object) bool {
			return strings.HasPrefix(text(o, "metadata", "name"), corootPrometheusReplayPrefix)
		}},
		{"validatingadmissionpolicies.admissionregistration.k8s.io", benchmarkAdmissionAPI, "ValidatingAdmissionPolicy", "", func(o object) bool {
			return strings.HasPrefix(text(o, "metadata", "name"), corootPrometheusReplayPrefix)
		}},
		{"validatingadmissionpolicybindings.admissionregistration.k8s.io", benchmarkAdmissionAPI, "ValidatingAdmissionPolicyBinding", "", func(o object) bool {
			return strings.HasPrefix(text(o, "metadata", "name"), corootPrometheusReplayPrefix) ||
				strings.HasPrefix(text(o, "spec", "policyName"), corootPrometheusReplayPrefix)
		}},
	} {
		items, err := c.list(ctx, scope.resource, scope.namespace)
		if err != nil || items == nil || !recoveredStorageInventory(items, scope.api, scope.kind, scope.namespace) {
			return errors.Join(err, errCorootPrometheusOffsiteArchive)
		}
		for _, item := range items {
			restoreReceipt := scope.kind == "Restore" || scope.kind == "PodVolumeRestore"
			retainedRestoreReceipt := restoreReceipt && (cleanVeleroResult(item) == nil ||
				c.retiredCorootPrometheusReplayReceipt(ctx, item, scope.kind, currentRun))
			if retainedRestoreReceipt {
				continue
			}
			if scope.matches(item) || text(item, "metadata", "labels", corootPrometheusReplayOwner) != "" {
				return errCorootPrometheusOffsiteArchive
			}
		}
	}
	return nil
}
