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
	return readProviderMetadataGraph(ctx, c, namespace, claimName, nil)
}

func readProviderMetadataGraph(ctx context.Context, c client, namespace, claimName string, historicalJob func(object) bool) (absentProviderMetadataGraph, error) {
	var graph absentProviderMetadataGraph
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
	graph.podSpecs, err = readAbsentProviderConsumers(ctx, c, namespace, historicalJob)
	return graph, err
}

func readAbsentProviderConsumers(ctx context.Context, c client, namespace string, historicalJob func(object) bool) ([]object, error) {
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
			if workload.kind == "jobs" && historicalJob != nil && historicalJob(resource) {
				continue
			}
			specs = append(specs, spec)
		}
	}
	return specs, nil
}

func verifyReplacementSnapshotArchive(ctx context.Context, c client) error {
	_, err := readReplacementSnapshotArchive(ctx, c)
	return err
}

func readReplacementSnapshotArchive(ctx context.Context, c client) (object, error) {
	const namespace = "openbao"
	const archive = "vault-snapshots-recovery-v2"
	cron, err := c.get(ctx, "cronjob", namespace, "vault-snapshot", false)
	if err != nil || !recoveredNativeObject(cron, "batch/v1", "CronJob", namespace) ||
		value(cron, "spec", "suspend") == true ||
		!snapshotWritesToArchive(valueObject(cron, "spec", "jobTemplate", "spec", "template"), archive) {
		return nil, errAbsentProviderMetadata
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", namespace, archive, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", namespace) ||
		text(claim, "spec", "storageClassName") != "longhorn-v2" || text(claim, "status", "phase") != "Bound" {
		return nil, errAbsentProviderMetadata
	}
	pv, err := c.get(ctx, "persistentvolume", "", text(claim, "spec", "volumeName"), false)
	if err != nil || !recoveredNativeObject(pv, "v1", "PersistentVolume", "") ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "storageClassName") != "longhorn-v2" ||
		text(pv, "spec", "claimRef", "namespace") != namespace ||
		text(pv, "spec", "claimRef", "name") != archive || text(pv, "spec", "claimRef", "uid") != text(claim, "metadata", "uid") ||
		text(pv, "spec", "csi", "driver") != "driver.longhorn.io" || text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
		return nil, errAbsentProviderMetadata
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", text(pv, "spec", "csi", "volumeHandle"), false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "spec", "dataEngine") != "v2" ||
		text(volume, "status", "kubernetesStatus", "pvcName") != archive ||
		text(volume, "status", "kubernetesStatus", "pvName") != text(pv, "metadata", "name") ||
		text(volume, "status", "kubernetesStatus", "namespace") != namespace {
		return nil, errAbsentProviderMetadata
	}
	// A job that predates any part of the current binding could have written
	// to a predecessor using the same Kubernetes names.
	var boundAfter time.Time
	for _, resource := range []object{claim, pv, volume} {
		created, err := time.Parse(time.RFC3339, text(resource, "metadata", "creationTimestamp"))
		if err != nil {
			return nil, errAbsentProviderMetadata
		}
		if created.After(boundAfter) {
			boundAfter = created
		}
	}
	jobs, err := c.list(ctx, "jobs", namespace)
	if err != nil || !recoveredStorageInventory(jobs, "batch/v1", "Job", namespace) {
		return nil, errAbsentProviderMetadata
	}
	now := time.Now()
	for _, job := range jobs {
		if completedReplacementSnapshot(job, cron, archive, boundAfter, now) {
			return cron, nil
		}
	}
	return nil, errAbsentProviderMetadata
}

func snapshotCronOwnsJob(job, cron object) bool {
	owners, _ := value(job, "metadata", "ownerReferences").([]any)
	if !recoveredNativeObject(job, "batch/v1", "Job", text(cron, "metadata", "namespace")) || len(owners) != 1 {
		return false
	}
	owner, _ := owners[0].(object)
	return text(owner, "apiVersion") == "batch/v1" && text(owner, "kind") == "CronJob" &&
		text(owner, "name") == text(cron, "metadata", "name") && text(owner, "uid") == text(cron, "metadata", "uid") &&
		value(owner, "controller") == true
}

func completedReplacementSnapshot(job, cron object, archive string, boundAfter, now time.Time) bool {
	if !snapshotCronOwnsJob(job, cron) {
		return false
	}
	status := valueObject(job, "status")
	succeeded, _ := value(status, "succeeded").(float64)
	if succeeded < 1 || !conditionsTrue(status, "Complete") || conditionsTrue(status, "Failed") ||
		!snapshotWritesToArchive(valueObject(job, "spec", "template"), archive) {
		return false
	}
	created, createErr := time.Parse(time.RFC3339, text(job, "metadata", "creationTimestamp"))
	completed, completeErr := time.Parse(time.RFC3339, text(status, "completionTime"))
	return createErr == nil && completeErr == nil && !created.Before(boundAfter) && completed.After(boundAfter) &&
		!completed.Before(created) && !completed.After(now) && now.Sub(completed) <= 36*time.Hour
}

func snapshotWritesToArchive(template object, archive string) bool {
	volumes, _ := value(template, "spec", "volumes").([]any)
	for _, raw := range volumes {
		volume, _ := raw.(object)
		if text(volume, "name") != "snapshots" || text(volume, "persistentVolumeClaim", "claimName") != archive ||
			value(volume, "persistentVolumeClaim", "readOnly") == true {
			continue
		}
		initContainers, _ := value(template, "spec", "initContainers").([]any)
		for _, rawContainer := range initContainers {
			container, _ := rawContainer.(object)
			if text(container, "name") != "snapshot" {
				continue
			}
			mounts, _ := value(container, "volumeMounts").([]any)
			for _, rawMount := range mounts {
				mount, _ := rawMount.(object)
				if text(mount, "name") == "snapshots" && text(mount, "mountPath") == "/snapshots" && value(mount, "readOnly") != true {
					return true
				}
			}
		}
	}
	return false
}
