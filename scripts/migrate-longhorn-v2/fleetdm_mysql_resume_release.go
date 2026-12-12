package main

import (
	"context"
	"errors"
	"strings"
)

var errFleetDMResumeRelease = errors.New("the authenticated Platform artifact is not current on the FleetDM production roots")
var errStorageMigrationRelease = errors.New("the authenticated artifact is not current on the production storage roots")

const (
	fleetDMFluxNamespace  = "flux-system"
	fleetDMFluxSourceKind = "ocirepositories.source.toolkit.fluxcd.io"
	fleetDMFluxRootKind   = "kustomizations.kustomize.toolkit.fluxcd.io"
)

func validFleetDMAppliedDigest(raw string) bool {
	hex, hasPrefix := strings.CutPrefix(raw, "sha256:")
	return hasPrefix && retentionDigest.MatchString(hex)
}

func (c client) verifyFleetDMResumeRelease(ctx context.Context, digest string) error {
	if c.verifyStorageMigrationRelease(ctx, digest) != nil {
		return errFleetDMResumeRelease
	}
	return nil
}

// The workflow verifies the digest's signed build provenance before passing
// it in. Confirm the native artifact and serving roots still use that digest.
func (c client) verifyStorageMigrationRelease(ctx context.Context, digest string) error {
	if c.context != "admin@prod" || !validFleetDMAppliedDigest(digest) {
		return errStorageMigrationRelease
	}
	revision := "latest@" + digest
	source, err := c.get(ctx, fleetDMFluxSourceKind, fleetDMFluxNamespace, fleetDMFluxNamespace, false)
	if err != nil || !fleetDMFluxSourceMatches(source, revision) {
		return errStorageMigrationRelease
	}
	roots := []struct{ name, path string }{
		{"flux-system", "./clusters/prod"}, {"bootstrap", "clusters/prod/bootstrap"},
		{"infrastructure-controllers", "providers/hetzner/infrastructure/controllers"},
		{"infrastructure", "providers/hetzner/infrastructure"},
		{"apps-platform-health", "providers/hetzner/health"},
		{"infrastructure-tests", "providers/hetzner/infrastructure/tests"},
	}
	for _, spec := range roots {
		root, err := c.get(ctx, fleetDMFluxRootKind, fleetDMFluxNamespace, spec.name, false)
		sourceNS := text(root, "spec", "sourceRef", "namespace")
		if err != nil || !recoveredNativeObject(root, "kustomize.toolkit.fluxcd.io/v1", "Kustomization", fleetDMFluxNamespace) ||
			text(root, "metadata", "name") != spec.name || text(root, "spec", "path") != spec.path ||
			!falseOrAbsent(value(root, "spec", "suspend")) || text(root, "spec", "sourceRef", "kind") != "OCIRepository" ||
			text(root, "spec", "sourceRef", "name") != fleetDMFluxNamespace ||
			(sourceNS != "" && sourceNS != fleetDMFluxNamespace) ||
			text(root, "status", "lastAppliedRevision") != revision || text(root, "status", "lastAttemptedRevision") != revision ||
			!fleetDMFluxCurrentCondition(root, "Ready") {
			return errStorageMigrationRelease
		}
	}
	after, err := c.get(ctx, fleetDMFluxSourceKind, fleetDMFluxNamespace, fleetDMFluxNamespace, false)
	if err != nil || benchmarkIdentity(after) != benchmarkIdentity(source) ||
		value(after, "metadata", "generation") != value(source, "metadata", "generation") ||
		!fleetDMFluxSourceMatches(after, revision) {
		return errStorageMigrationRelease
	}
	return nil
}

func fleetDMFluxSourceMatches(source object, revision string) bool {
	return recoveredNativeObject(source, "source.toolkit.fluxcd.io/v1", "OCIRepository", fleetDMFluxNamespace) &&
		text(source, "metadata", "name") == fleetDMFluxNamespace && falseOrAbsent(value(source, "spec", "suspend")) &&
		text(source, "spec", "url") == "oci://ghcr.io/devantler-tech/platform/manifests" &&
		text(source, "spec", "verify", "provider") == "cosign" &&
		text(source, "status", "artifact", "revision") == revision &&
		fleetDMFluxCurrentCondition(source, "Ready") && fleetDMFluxCurrentCondition(source, "SourceVerified")
}

func fleetDMFluxCurrentCondition(o object, kind string) bool {
	generation, valid := nativeObservationUint(value(o, "metadata", "generation"))
	observed, validObserved := nativeObservationUint(value(o, "status", "observedGeneration"))
	if !valid || generation == 0 || !validObserved || observed != generation {
		return false
	}
	conditions, _ := value(o, "status", "conditions").([]any)
	found := false
	for _, raw := range conditions {
		condition, _ := raw.(object)
		if text(condition, "type") != kind {
			continue
		}
		observed, valid := nativeObservationUint(value(condition, "observedGeneration"))
		if found || !valid || observed != generation || text(condition, "status") != "True" {
			return false
		}
		found = true
	}
	return found
}
