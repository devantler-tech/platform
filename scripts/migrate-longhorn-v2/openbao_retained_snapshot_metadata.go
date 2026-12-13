package main

import (
	"context"
	"errors"
	"net/http"
)

const retainedOpenBaoSnapshotClaim = "vault-snapshots-recovery"

var errRetainedOpenBaoSnapshot = errors.New("the retained OpenBao snapshot disk and metadata are unverified")

func retainedOpenBaoSnapshotBackend(volume object, binding absentProviderMetadataBinding, bytes uint64) bool {
	if binding.Claim.Name != retainedOpenBaoSnapshotClaim || binding.Claim.Namespace != openBaoNamespace || bytes == 0 || bytes%(1<<30) != 0 {
		return false
	}
	disk := openBaoProviderDisk{PVC: binding.Claim, PV: binding.PV, ProviderHandle: binding.Handle, Bytes: bytes}
	return openBaoProviderVolumeDetached([]object{volume}, disk)
}

func readRetainedOpenBaoSnapshotMetadata(ctx context.Context, c client, transport http.RoundTripper, token, source string) (absentProviderMetadataBinding, uint64, error) {
	var zero absentProviderMetadataBinding
	if c.context != "admin@prod" || token == "" || !commandContextActive(ctx) || sourceCurrent(ctx, c.run, source) != nil {
		return zero, 0, errRetainedOpenBaoSnapshot
	}
	first, firstBytes, firstBound, err := readDetachedOpenBaoSnapshot(ctx, c, transport, token)
	if err != nil {
		return zero, 0, err
	}
	latest, latestBytes, latestBound, err := readDetachedOpenBaoSnapshot(ctx, c, transport, token)
	if err != nil || latest != first || latestBytes != firstBytes || latestBound != firstBound ||
		sourceCurrent(ctx, c.run, source) != nil {
		return zero, 0, errRetainedOpenBaoSnapshot
	}
	return latest, latestBytes, nil
}

func readDetachedOpenBaoSnapshot(ctx context.Context, c client, transport http.RoundTripper, token string) (absentProviderMetadataBinding, uint64, bool, error) {
	var zero absentProviderMetadataBinding
	if err := verifyReplacementSnapshotArchive(ctx, c); err != nil {
		return zero, 0, false, errRetainedOpenBaoSnapshot
	}
	graph, err := readProviderMetadataGraph(ctx, c, openBaoNamespace, retainedOpenBaoSnapshotClaim)
	if err != nil {
		return zero, 0, false, err
	}
	binding, pv, err := bindProviderMetadata(openBaoNamespace, retainedOpenBaoSnapshotClaim, graph)
	if err != nil {
		return zero, 0, false, errRetainedOpenBaoSnapshot
	}
	bytes := providerVolumeBytes(text(pv, "spec", "capacity", "storage"))
	volume, err := readOpenBaoProviderVolume(ctx, transport, token, binding.Handle)
	if err != nil || !retainedOpenBaoSnapshotBackend(volume, binding, bytes) {
		return zero, 0, false, errRetainedOpenBaoSnapshot
	}
	return binding, bytes, graph.claim != nil, nil
}
