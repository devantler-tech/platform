package main

import (
	"context"
	"errors"
	"net/http"
)

const retainedOpenBaoSnapshotClaim = "vault-snapshots-recovery"

var errRetainedOpenBaoSnapshot = errors.New("the retained OpenBao snapshot disk and metadata are unverified")

type retainedOpenBaoSnapshotMetadata struct {
	Binding      absentProviderMetadataBinding
	Bytes        uint64
	FluxRevision string
	ClaimBound   bool
}

func retainedOpenBaoSnapshotBackend(volume object, binding absentProviderMetadataBinding, bytes uint64) bool {
	if binding.Claim.Name != retainedOpenBaoSnapshotClaim || binding.Claim.Namespace != openBaoNamespace || bytes == 0 || bytes%(1<<30) != 0 {
		return false
	}
	disk := openBaoProviderDisk{PVC: binding.Claim, PV: binding.PV, ProviderHandle: binding.Handle, Bytes: bytes}
	return openBaoProviderVolumeDetached([]object{volume}, disk)
}

func readRetainedOpenBaoSnapshotMetadata(ctx context.Context, c client, transport http.RoundTripper, token, source string) (retainedOpenBaoSnapshotMetadata, error) {
	var zero retainedOpenBaoSnapshotMetadata
	if c.context != "admin@prod" || token == "" || !commandContextActive(ctx) || sourceCurrent(ctx, c.run, source) != nil {
		return zero, errRetainedOpenBaoSnapshot
	}
	first, err := readDetachedOpenBaoSnapshot(ctx, c, transport, token)
	if err != nil {
		return zero, err
	}
	latest, err := readDetachedOpenBaoSnapshot(ctx, c, transport, token)
	if err != nil || latest != first || sourceCurrent(ctx, c.run, source) != nil {
		return zero, errRetainedOpenBaoSnapshot
	}
	return latest, nil
}

func readDetachedOpenBaoSnapshot(ctx context.Context, c client, transport http.RoundTripper, token string) (retainedOpenBaoSnapshotMetadata, error) {
	var zero retainedOpenBaoSnapshotMetadata
	if err := verifyReplacementSnapshotArchive(ctx, c); err != nil {
		return zero, errRetainedOpenBaoSnapshot
	}
	graph, err := readProviderMetadataGraph(ctx, c, openBaoNamespace, retainedOpenBaoSnapshotClaim)
	if err != nil {
		return zero, err
	}
	binding, pv, err := bindProviderMetadata(openBaoNamespace, retainedOpenBaoSnapshotClaim, graph)
	if err != nil {
		return zero, errRetainedOpenBaoSnapshot
	}
	revision, err := readRetainedSnapshotFlux(ctx, c, graph.claim, pv)
	if err != nil {
		return zero, err
	}
	bytes := providerVolumeBytes(text(pv, "spec", "capacity", "storage"))
	volume, err := readOpenBaoProviderVolume(ctx, transport, token, binding.Handle)
	if err != nil || !retainedOpenBaoSnapshotBackend(volume, binding, bytes) {
		return zero, errRetainedOpenBaoSnapshot
	}
	return retainedOpenBaoSnapshotMetadata{Binding: binding, Bytes: bytes, FluxRevision: revision, ClaimBound: graph.claim != nil}, nil
}
