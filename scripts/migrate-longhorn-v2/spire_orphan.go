package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	spireOrphanNamespace = "kube-system"
	spireOrphanClaim     = "spire-data-spire-server-0"
	observeSPIREOrphan   = "observe-orphaned-spire-storage"
	retireSPIREOrphan    = "retire-orphaned-spire-storage"
)

var errSPIREOrphan = errors.New("the inactive SPIRE storage record is unverified")

type spireOrphanGraph struct {
	cilium, server, claim, pv object
	pods, attachments         []object
}

type spireOrphanBinding struct {
	Cilium, Claim, PV benchmarkResource
	Handle            string
}

func authorizeSPIREOrphan(getenv func(string) string, operation string) (string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	if getenv("LONGHORN_V2_OPERATION") != operation || getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return "", errSPIREOrphan
	}
	switch operation {
	case observeSPIREOrphan:
		return "", authorizeWorkflow(getenv, operation)
	case retireSPIREOrphan:
		digest, ok := strings.CutPrefix(raw, operation+":")
		if !ok || !retentionDigest.MatchString(digest) {
			return "", errSPIREOrphan
		}
		return digest, authorizeWorkflow(getenv, raw)
	default:
		return "", errSPIREOrphan
	}
}

func bindSPIREOrphan(g spireOrphanGraph) (spireOrphanBinding, error) {
	var none spireOrphanBinding
	if !spireStorageInactive(g.cilium, g.server) {
		return none, errSPIREOrphan
	}
	specs := make([]object, 0, len(g.pods))
	for _, pod := range g.pods {
		specs = append(specs, valueObject(pod, "spec"))
	}
	binding, _, err := bindAbsentProviderMetadata(absentSPIREMetadata, absentProviderMetadataGraph{
		claim: g.claim, pvs: []object{g.pv}, attachments: g.attachments, podSpecs: specs,
	})
	if err != nil {
		return none, errSPIREOrphan
	}
	return spireOrphanBinding{
		Cilium: benchmarkIdentity(g.cilium), PV: binding.PV, Handle: binding.Handle, Claim: binding.Claim,
	}, nil
}

func spireStorageInactive(release, server object) bool {
	generation, known := nativeObservationUint(value(release, "metadata", "generation"))
	observed, observedKnown := nativeObservationUint(value(release, "status", "observedGeneration"))
	return recoveredNativeObject(release, "helm.toolkit.fluxcd.io/v2", "HelmRelease", spireOrphanNamespace) &&
		text(release, "metadata", "name") == "cilium" && known && observedKnown && generation != 0 && generation == observed &&
		ready(valueObject(release, "status")) && value(release, "spec", "suspend") != true &&
		value(release, "spec", "values", "authentication", "enabled") == false &&
		value(release, "spec", "values", "authentication", "mutual", "spire", "enabled") == false && server == nil
}

func readSPIREOrphan(ctx context.Context, c client) (spireOrphanGraph, error) {
	var graph spireOrphanGraph
	var err error
	graph.cilium, err = c.get(ctx, "helmreleases.helm.toolkit.fluxcd.io", spireOrphanNamespace, "cilium", false)
	if err != nil {
		return graph, err
	}
	graph.server, err = c.get(ctx, "statefulset", spireOrphanNamespace, "spire-server", true)
	if err != nil {
		return graph, err
	}
	graph.claim, err = c.get(ctx, "persistentvolumeclaim", spireOrphanNamespace, spireOrphanClaim, true)
	if err != nil {
		return graph, err
	}
	pvs, err := c.list(ctx, "persistentvolumes", "")
	if err != nil {
		return graph, err
	}
	for _, pv := range pvs {
		if text(pv, "spec", "claimRef", "namespace") == spireOrphanNamespace &&
			text(pv, "spec", "claimRef", "name") == spireOrphanClaim {
			if graph.pv != nil {
				return graph, errSPIREOrphan
			}
			graph.pv = pv
		}
	}
	graph.pods, err = c.list(ctx, "pods", spireOrphanNamespace)
	if err != nil {
		return graph, err
	}
	graph.attachments, err = c.list(ctx, "volumeattachments.storage.k8s.io", "")
	return graph, err
}

func runSPIREOrphan(ctx context.Context, c client, transport http.RoundTripper, token, source, operation, confirmation string) (string, bool, error) {
	if c.context != "admin@prod" || !commandContextActive(ctx) {
		return "", false, errSPIREOrphan
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return "", false, err
	}
	first, err := readSPIREOrphan(ctx, c)
	if err != nil {
		return "", false, err
	}
	binding, err := bindSPIREOrphan(first)
	if err != nil {
		return "", false, err
	}
	raw, err := json.Marshal(binding)
	if err != nil {
		return "", false, err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	if operation != observeSPIREOrphan && (operation != retireSPIREOrphan || confirmation != digest) {
		return "", false, errSPIREOrphan
	}
	if _, err := readOpenBaoProviderVolume(ctx, transport, token, binding.Handle); !errors.Is(err, errProviderVolumeNotFound) {
		return "", false, errSPIREOrphan
	}
	current, err := readSPIREOrphan(ctx, c)
	if err != nil {
		return "", false, err
	}
	rebound, err := bindSPIREOrphan(current)
	if err != nil || rebound != binding || (first.claim == nil) != (current.claim == nil) {
		return "", false, errSPIREOrphan
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return "", false, err
	}
	if operation == observeSPIREOrphan || current.claim == nil {
		return digest, current.claim == nil, nil
	}
	path := "/api/v1/namespaces/" + spireOrphanNamespace + "/persistentvolumeclaims/" + spireOrphanClaim
	if err := c.deleteObservedWithOptions(ctx, source, path, current.claim, "Foreground", true); err != nil {
		return "", false, err
	}
	claimAfterDryRun, err := c.get(ctx, "persistentvolumeclaim", spireOrphanNamespace, spireOrphanClaim, false)
	if err != nil || benchmarkIdentity(claimAfterDryRun) != binding.Claim || text(claimAfterDryRun, "metadata", "deletionTimestamp") != "" ||
		text(claimAfterDryRun, "metadata", "resourceVersion") != text(current.claim, "metadata", "resourceVersion") {
		return "", false, errSPIREOrphan
	}
	if err := c.deleteObserved(ctx, source, path, claimAfterDryRun); err != nil {
		return "", false, err
	}
	if err := waitReadyWithin(ctx, time.Minute, func(ctx context.Context) error {
		graph, readErr := readSPIREOrphan(ctx, c)
		after, bindErr := bindSPIREOrphan(graph)
		if readErr != nil || bindErr != nil || after != binding || graph.claim != nil {
			return errSPIREOrphan
		}
		return nil
	}); err != nil {
		return "", false, err
	}
	if _, err := readOpenBaoProviderVolume(ctx, transport, token, binding.Handle); !errors.Is(err, errProviderVolumeNotFound) {
		return "", false, errSPIREOrphan
	}
	return digest, true, nil
}
