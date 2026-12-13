package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
)

const retainedOpenBaoSnapshotClaim = "vault-snapshots-recovery"

var errRetainedOpenBaoSnapshot = errors.New("the retained OpenBao snapshot disk and metadata are unverified")

type retainedOpenBaoSnapshotMetadata struct {
	Binding          absentProviderMetadataBinding
	Bytes            uint64
	FluxRevision     string
	ClaimBound       bool
	TerminalJobCount int
	TerminalJobUIDs  string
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
	cron, err := readReplacementSnapshotArchive(ctx, c)
	if err != nil {
		return zero, errRetainedOpenBaoSnapshot
	}
	var terminalJobs []string
	graph, err := readProviderMetadataGraph(ctx, c, openBaoNamespace, retainedOpenBaoSnapshotClaim, func(job object) bool {
		if !terminalRetainedSnapshotJob(job, cron) {
			return false
		}
		terminalJobs = append(terminalJobs, text(job, "metadata", "uid"))
		return true
	})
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
	slices.Sort(terminalJobs)
	if len(slices.Compact(terminalJobs)) != len(terminalJobs) {
		return zero, errRetainedOpenBaoSnapshot
	}
	return retainedOpenBaoSnapshotMetadata{
		Binding: binding, Bytes: bytes, FluxRevision: revision, ClaimBound: graph.claim != nil,
		TerminalJobCount: len(terminalJobs), TerminalJobUIDs: strings.Join(terminalJobs, ","),
	}, nil
}

// Keep the Job records. The observer separately checks all Pod consumers, and
// only historical Jobs from the verified V2 writer's CronJob can be ignored.
func terminalRetainedSnapshotJob(job, cron object) bool {
	controller := text(job, "spec", "managedBy")
	if !snapshotCronOwnsJob(job, cron) || (controller != "" && controller != "kubernetes.io/job-controller") ||
		!podReferencesClaim(valueObject(job, "spec", "template"), retainedOpenBaoSnapshotClaim) {
		return false
	}
	status := valueObject(job, "status")
	if !conditionsTrue(status, "Failed") || conditionsTrue(status, "Complete") {
		return false
	}
	for _, field := range []string{"active", "ready", "terminating"} {
		if count := value(status, field); count != nil && count != float64(0) {
			return false
		}
	}
	return true
}
