package main

import (
	"context"
	"errors"
	"net/http"
	"time"
)

func observeAbsentProviderMetadata(ctx context.Context, c client, transport http.RoundTripper, token, source, target string) (absentProviderMetadataBinding, error) {
	var zero absentProviderMetadataBinding
	if c.context != "admin@prod" || !commandContextActive(ctx) || sourceCurrent(ctx, c.run, source) != nil {
		return zero, errAbsentProviderMetadata
	}
	first, err := readAbsentProviderMetadataGraph(ctx, c, target)
	if err != nil {
		return zero, err
	}
	binding, _, err := bindAbsentProviderMetadata(target, first)
	if err != nil {
		return zero, err
	}
	if _, err := readOpenBaoProviderVolume(ctx, transport, token, binding.Handle); !errors.Is(err, errProviderVolumeNotFound) {
		return zero, errAbsentProviderMetadata
	}
	latest, err := readAbsentProviderMetadataGraph(ctx, c, target)
	if err != nil {
		return zero, err
	}
	current, _, err := bindAbsentProviderMetadata(target, latest)
	if err != nil || current != binding || (first.claim == nil) != (latest.claim == nil) ||
		sourceCurrent(ctx, c.run, source) != nil {
		return zero, errAbsentProviderMetadata
	}
	return binding, nil
}

func readAbsentProviderMetadataGraph(ctx context.Context, c client, target string) (absentProviderMetadataGraph, error) {
	var graph absentProviderMetadataGraph
	namespace, claimName := absentProviderMetadataTarget(target)
	if namespace == "" {
		return graph, errAbsentProviderMetadata
	}
	switch target {
	case absentSPIREMetadata:
		cilium, err := c.get(ctx, "helmreleases.helm.toolkit.fluxcd.io", namespace, "cilium", false)
		if err != nil {
			return graph, err
		}
		server, err := c.get(ctx, "statefulset", namespace, "spire-server", true)
		if err != nil || !spireStorageInactive(cilium, server) {
			return graph, errAbsentProviderMetadata
		}
	case absentOpenBaoMetadata:
		if err := verifyReplacementSnapshotArchive(ctx, c); err != nil {
			return graph, err
		}
	}
	var err error
	graph.claim, err = c.get(ctx, "persistentvolumeclaim", namespace, claimName, true)
	if err != nil {
		return graph, err
	}
	graph.pvs, err = c.list(ctx, "persistentvolumes", "")
	if err != nil {
		return graph, err
	}
	graph.attachments, err = c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return graph, err
	}
	graph.podSpecs, err = readAbsentProviderConsumers(ctx, c, namespace)
	return graph, err
}

func readAbsentProviderConsumers(ctx context.Context, c client, namespace string) ([]object, error) {
	var specs []object
	for _, workload := range []struct {
		kind string
		path []string
	}{
		{"pods", []string{"spec"}},
		{"statefulsets", []string{"spec", "template", "spec"}},
		{"deployments", []string{"spec", "template", "spec"}},
		{"daemonsets", []string{"spec", "template", "spec"}},
		{"replicasets", []string{"spec", "template", "spec"}},
		{"replicationcontrollers", []string{"spec", "template", "spec"}},
		{"jobs", []string{"spec", "template", "spec"}},
		{"cronjobs", []string{"spec", "jobTemplate", "spec", "template", "spec"}},
	} {
		objects, err := c.list(ctx, workload.kind, namespace)
		if err != nil {
			return nil, err
		}
		for _, resource := range objects {
			spec, _ := value(resource, workload.path...).(object)
			if spec == nil || text(resource, "metadata", "namespace") != namespace {
				return nil, errAbsentProviderMetadata
			}
			specs = append(specs, spec)
		}
	}
	return specs, nil
}

func verifyReplacementSnapshotArchive(ctx context.Context, c client) error {
	const namespace = "openbao"
	const archive = "vault-snapshots-recovery-v2"
	cron, err := c.get(ctx, "cronjob", namespace, "vault-snapshot", false)
	if err != nil || !recoveredNativeObject(cron, "batch/v1", "CronJob", namespace) ||
		value(cron, "spec", "suspend") == true ||
		!podReferencesClaim(valueObject(cron, "spec", "jobTemplate", "spec", "template"), archive) {
		return errAbsentProviderMetadata
	}
	completed, err := time.Parse(time.RFC3339, text(cron, "status", "lastSuccessfulTime"))
	age := time.Since(completed)
	if err != nil || age < 0 || age > 36*time.Hour {
		return errAbsentProviderMetadata
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", namespace, archive, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", namespace) ||
		text(claim, "spec", "storageClassName") != "longhorn-v2" || text(claim, "status", "phase") != "Bound" {
		return errAbsentProviderMetadata
	}
	pv, err := c.get(ctx, "persistentvolume", "", text(claim, "spec", "volumeName"), false)
	if err != nil || !recoveredNativeObject(pv, "v1", "PersistentVolume", "") ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "storageClassName") != "longhorn-v2" ||
		text(pv, "spec", "claimRef", "namespace") != namespace ||
		text(pv, "spec", "claimRef", "name") != archive || text(pv, "spec", "claimRef", "uid") != text(claim, "metadata", "uid") ||
		text(pv, "spec", "csi", "driver") != "driver.longhorn.io" || text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
		return errAbsentProviderMetadata
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", text(pv, "spec", "csi", "volumeHandle"), false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "spec", "dataEngine") != "v2" ||
		text(volume, "status", "kubernetesStatus", "pvcName") != archive ||
		text(volume, "status", "kubernetesStatus", "pvName") != text(pv, "metadata", "name") ||
		text(volume, "status", "kubernetesStatus", "namespace") != namespace {
		return errAbsentProviderMetadata
	}
	return nil
}
