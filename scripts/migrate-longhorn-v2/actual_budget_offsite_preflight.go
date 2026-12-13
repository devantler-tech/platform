package main

import (
	"context"
	"errors"
	"strings"
)

type actualBudgetOffsiteReplayPlan struct {
	Source   actualBudgetOffsiteObservation
	Runtime  nativeRestoreVeleroEpoch
	Storage  cnpgStorageEnvironment
	Executor string
	Assets   filesystemReplayManifests
	Policy   object
}

func authorizeActualBudgetOffsiteReplay(getenv func(string) string) (string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	digest, exact := strings.CutPrefix(raw, actualBudgetOffsiteReplayOperation+":")
	if !exact || !retentionDigest.MatchString(digest) || getenv("LONGHORN_V2_OPERATION") != actualBudgetOffsiteReplayOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return "", errActualBudgetOffsiteSource
	}
	return digest, authorizeWorkflow(getenv, raw)
}

func prepareActualBudgetOffsiteReplay(ctx context.Context, c client, run, source, confirmation string) (actualBudgetOffsiteReplayPlan, error) {
	var zero actualBudgetOffsiteReplayPlan
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !retentionDigest.MatchString(confirmation) {
		return zero, errActualBudgetOffsiteSource
	}
	witness, digest, err := c.observeActualBudgetOffsiteReplay(ctx, source)
	if err != nil || digest != confirmation {
		return zero, errors.Join(err, errActualBudgetOffsiteSource)
	}
	velero, err := captureNativeRestoreVelero(ctx, c, source)
	if err != nil {
		return zero, err
	}
	helper := "docker.io/velero/velero@sha256:" + velero.Digest
	assets, err := actualBudgetOffsiteReplayAssets(run, witness.Archived, witness.Backup, helper)
	if err != nil {
		return zero, err
	}
	executor, err := corootKeeperFenceUser(ctx, c)
	if err != nil {
		return zero, err
	}
	policy, err := actualBudgetOffsiteReplayFence(run, witness.Archived, witness.Backup, helper, executor)
	if err != nil {
		return zero, err
	}
	if err := verifyActualBudgetRestoreClass(ctx, c); err != nil {
		return zero, err
	}
	if err := c.verifyActualBudgetOffsiteReplayScopeClear(ctx); err != nil {
		return zero, err
	}
	size := text(assets.claim, "spec", "resources", "requests", "storage")
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := activation.recoveryClaimStorage(ctx, size)
	if err != nil {
		return zero, err
	}
	return actualBudgetOffsiteReplayPlan{
		Source: witness, Runtime: velero, Storage: storage, Executor: executor, Assets: assets, Policy: policy,
	}, nil
}

func (c client) verifyActualBudgetOffsiteReplayScopeClear(ctx context.Context) error {
	inScope := func(name string) bool { return strings.HasPrefix(name, actualBudgetReplayNamespacePrefix) }
	byName := func(o object) bool {
		return inScope(text(o, "metadata", "name")) || text(o, "metadata", "labels", actualBudgetReplayOwner) != ""
	}
	for _, scope := range [...]struct {
		resource, api, kind, namespace string
		matches                        func(object) bool
	}{
		{"namespaces", "v1", "Namespace", "", byName},
		{"persistentvolumes", "v1", "PersistentVolume", "", func(o object) bool {
			return inScope(text(o, "spec", "claimRef", "namespace"))
		}},
		{"configmaps", "v1", "ConfigMap", "velero", byName},
		{"validatingadmissionpolicies.admissionregistration.k8s.io", "admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicy", "", byName},
		{"validatingadmissionpolicybindings.admissionregistration.k8s.io", "admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicyBinding", "", byName},
		{"restores.velero.io", "velero.io/v1", "Restore", "velero", func(o object) bool {
			if byName(o) {
				return true
			}
			for _, target := range valueObject(o, "spec", "namespaceMapping") {
				namespace, _ := target.(string)
				if inScope(namespace) {
					return true
				}
			}
			return false
		}},
		{"podvolumerestores.velero.io", "velero.io/v1", "PodVolumeRestore", "velero", func(o object) bool {
			return inScope(text(o, "spec", "pod", "namespace")) || inScope(text(o, "metadata", "labels", "velero.io/restore-name"))
		}},
	} {
		objects, err := c.list(ctx, scope.resource, scope.namespace)
		if err != nil || !recoveredStorageInventory(objects, scope.api, scope.kind, scope.namespace) {
			return errors.Join(err, errActualBudgetOffsiteSource)
		}
		for _, current := range objects {
			if scope.matches(current) {
				return errors.New("an Actual Budget archive replay scope already has assets")
			}
		}
	}
	return nil
}
