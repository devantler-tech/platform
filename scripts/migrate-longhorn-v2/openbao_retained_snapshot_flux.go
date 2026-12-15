package main

import (
	"context"
	"strings"
)

const (
	retainedSnapshotFluxNamespace = "flux-system"
	retainedSnapshotFluxOwner     = "infrastructure"
	retainedSnapshotFluxKind      = "kustomize.toolkit.fluxcd.io/v1"
)

func readRetainedSnapshotFlux(ctx context.Context, c client, claim, pv object) (string, error) {
	source, err := c.get(ctx, "ocirepositories.source.toolkit.fluxcd.io", retainedSnapshotFluxNamespace, retainedSnapshotFluxNamespace, false)
	if err != nil {
		return "", err
	}
	layers, err := c.list(ctx, "kustomizations.kustomize.toolkit.fluxcd.io", "*")
	if err != nil {
		return "", err
	}
	return verifyRetainedSnapshotFlux(source, layers, claim, pv)
}

func verifyRetainedSnapshotFlux(source object, layers []object, claim, pv object) (string, error) {
	revision := text(source, "status", "artifact", "revision")
	digest, ok := strings.CutPrefix(revision, "latest@sha256:")
	if !ok || !retentionDigest.MatchString(digest) ||
		!recoveredNativeObject(source, "source.toolkit.fluxcd.io/v1", "OCIRepository", retainedSnapshotFluxNamespace) ||
		text(source, "metadata", "name") != retainedSnapshotFluxNamespace ||
		text(source, "spec", "verify", "provider") != "cosign" ||
		!retainedSnapshotFluxReady(source, "Ready", "SourceVerified") {
		return "", errRetainedOpenBaoSnapshot
	}
	if claim != nil && (text(claim, "metadata", "labels", "kustomize.toolkit.fluxcd.io/name") != retainedSnapshotFluxOwner ||
		text(claim, "metadata", "labels", "kustomize.toolkit.fluxcd.io/namespace") != retainedSnapshotFluxNamespace) {
		return "", errRetainedOpenBaoSnapshot
	}
	for _, resource := range []object{claim, pv} {
		refs, _ := value(resource, "metadata", "ownerReferences").([]any)
		if len(refs) != 0 || text(resource, "metadata", "annotations", "meta.helm.sh/release-name") != "" ||
			text(resource, "metadata", "annotations", "meta.helm.sh/release-namespace") != "" {
			return "", errRetainedOpenBaoSnapshot
		}
	}
	claimID := openBaoNamespace + "_" + retainedOpenBaoSnapshotClaim + "__PersistentVolumeClaim"
	pvID := "_" + text(pv, "metadata", "name") + "__PersistentVolume"
	ownerSeen := false
	for _, layer := range layers {
		namespace, name := text(layer, "metadata", "namespace"), text(layer, "metadata", "name")
		entries, ok := value(layer, "status", "inventory", "entries").([]any)
		if !ok || namespace == "" || !recoveredNativeObject(layer, retainedSnapshotFluxKind, "Kustomization", namespace) {
			return "", errRetainedOpenBaoSnapshot
		}
		for _, raw := range entries {
			entry, _ := raw.(object)
			id := text(entry, "id")
			if id == "" || id == claimID || id == pvID {
				return "", errRetainedOpenBaoSnapshot
			}
		}
		if namespace != retainedSnapshotFluxNamespace || name != retainedSnapshotFluxOwner {
			continue
		}
		sourceNamespace := text(layer, "spec", "sourceRef", "namespace")
		if ownerSeen || text(layer, "spec", "sourceRef", "kind") != "OCIRepository" ||
			text(layer, "spec", "sourceRef", "name") != retainedSnapshotFluxNamespace ||
			(sourceNamespace != "" && sourceNamespace != namespace) ||
			text(layer, "status", "lastAppliedRevision") != revision || text(layer, "status", "lastAttemptedRevision") != revision ||
			!retainedSnapshotFluxReady(layer, "Ready") {
			return "", errRetainedOpenBaoSnapshot
		}
		ownerSeen = true
	}
	if !ownerSeen {
		return "", errRetainedOpenBaoSnapshot
	}
	return revision, nil
}

func retainedSnapshotFluxReady(resource object, required ...string) bool {
	generation, known := nativeObservationUint(value(resource, "metadata", "generation"))
	if !known || generation == 0 || value(resource, "status", "observedGeneration") != float64(generation) ||
		value(resource, "spec", "suspend") == true {
		return false
	}
	conditions, _ := value(resource, "status", "conditions").([]any)
	seen := map[string]bool{}
	for _, raw := range conditions {
		condition, _ := raw.(object)
		kind, status := text(condition, "type"), text(condition, "status")
		if kind == "Reconciling" && status == "True" {
			return false
		}
		if _, duplicate := seen[kind]; kind == "" || duplicate {
			return false
		}
		seen[kind] = status == "True" && value(condition, "observedGeneration") == float64(generation)
	}
	for _, kind := range required {
		if !seen[kind] {
			return false
		}
	}
	return true
}
