package main

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
	"time"
)

var errCNPGStreamingRecoveryStage = errors.New("the held PostgreSQL copy or replay stage did not match its journal and verified V2 storage")

func (j cnpgStreamingRecoveryJournal) stagePod(ctx context.Context, expected object, key string) (object, error) {
	recorded := j.record.Resources[key]
	expectedSpec := maps.Clone(valueObject(expected, "spec"))
	if len(expectedSpec) == 0 {
		return nil, errCNPGStreamingRecoveryStage
	}
	expectedSpec["nodeName"] = j.record.Node
	pod, err := j.c.get(ctx, "pods", recorded.Namespace, recorded.Name, false)
	if err != nil || !recoveredNativeObject(pod, "v1", "Pod", j.record.Cluster.Namespace) ||
		benchmarkIdentity(pod) != recorded || text(pod, "metadata", "annotations", cnpgStreamingRecoveryOwner) != j.record.Run+":"+j.record.Source ||
		text(pod, "metadata", "labels", cnpgStreamingRunLabel) != j.record.Run || !reflect.DeepEqual(value(pod, "spec"), expectedSpec) ||
		text(pod, "spec", "nodeName") != j.record.Node || text(pod, "status", "phase") != "Running" {
		return nil, errors.Join(err, errCNPGStreamingRecoveryStage)
	}
	return pod, nil
}

func (j cnpgStreamingRecoveryJournal) stageStorage(ctx context.Context, pod object, claimKey string, disks []cnpgRecoveryDiskBinding) (benchmarkResource, benchmarkResource, error) {
	var none benchmarkResource
	recorded := j.record.Resources[claimKey]
	claim, err := j.c.get(ctx, "persistentvolumeclaim", recorded.Namespace, recorded.Name, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", j.record.Cluster.Namespace) || benchmarkIdentity(claim) != recorded ||
		text(claim, "metadata", "annotations", cnpgStreamingRecoveryOwner) != j.record.Run+":"+j.record.Source ||
		value(claim, "spec", "dataSource") != nil || value(claim, "spec", "dataSourceRef") != nil ||
		text(claim, "spec", "resources", "requests", "storage") != "5Gi" ||
		text(claim, "status", "capacity", "storage") != "5Gi" || text(claim, "status", "phase") != "Bound" {
		return none, none, errors.Join(err, errCNPGStreamingRecoveryStage)
	}
	pods, err := j.c.list(ctx, "pod", recorded.Namespace)
	if err != nil || !onlyCNPGStandbyUsesClaim(pods, pod, recorded.Name, recorded.Namespace) {
		return none, none, errors.Join(err, errCNPGStreamingRecoveryStage)
	}
	return readQualifiedV2Attachment(ctx, j.c, claim, j.record.Node, recorded.Namespace, "5Gi", "5368709120", disks, errCNPGStreamingRecoveryStage)
}

func (j cnpgStreamingRecoveryJournal) waitForDetachedV2Stage(ctx context.Context, key string) error {
	claimID, pvID, volumeID := j.record.Resources[key], j.record.Resources[key+"-pv"], j.record.Resources[key+"-longhorn"]
	return waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		claim, claimErr := j.c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, false)
		pv, pvErr := j.c.get(ctx, "persistentvolume", "", pvID.Name, false)
		volume, volumeErr := j.c.get(ctx, "volumes.longhorn.io", "longhorn-system", volumeID.Name, false)
		pods, podErr := j.c.list(ctx, "pods", claimID.Namespace)
		if err := errors.Join(claimErr, pvErr, volumeErr, podErr); err != nil {
			return err
		}
		if !j.matchesRetainedV2Stage(key, claim, pv, volume) {
			return errCNPGStreamingRecoveryStage
		}
		for _, pod := range pods {
			if podReferencesClaim(pod, claimID.Name) {
				return errCNPGStreamingRecoveryStage
			}
		}
		return nil
	})
}

func (j cnpgStreamingRecoveryJournal) matchesRetainedV2Stage(key string, claim, pv, volume object) bool {
	claimID, pvID, volumeID := j.record.Resources[key], j.record.Resources[key+"-pv"], j.record.Resources[key+"-longhorn"]
	return recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", j.record.Cluster.Namespace) &&
		benchmarkIdentity(claim) == claimID && text(claim, "metadata", "annotations", cnpgStreamingRecoveryOwner) == j.record.Run+":"+j.record.Source &&
		text(claim, "status", "phase") == "Bound" && text(claim, "spec", "volumeName") == pvID.Name &&
		text(claim, "spec", "storageClassName") == "longhorn-v2" && text(claim, "status", "capacity", "storage") == "5Gi" &&
		recoveredNativeObject(pv, "v1", "PersistentVolume", "") && benchmarkIdentity(pv) == pvID &&
		text(pv, "status", "phase") == "Bound" && text(pv, "spec", "persistentVolumeReclaimPolicy") == "Retain" &&
		text(pv, "spec", "claimRef", "uid") == claimID.UID && text(pv, "spec", "claimRef", "name") == claimID.Name &&
		text(pv, "spec", "claimRef", "namespace") == claimID.Namespace &&
		text(pv, "spec", "csi", "driver") == "driver.longhorn.io" && text(pv, "spec", "csi", "volumeHandle") == volumeID.Name &&
		recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") && benchmarkIdentity(volume) == volumeID &&
		text(volume, "spec", "dataEngine") == "v2" && text(volume, "spec", "size") == "5368709120" &&
		value(volume, "spec", "numberOfReplicas") == float64(3) && verifyBenchmarkDetachedBackendState(volume) == nil
}

func (j *cnpgStreamingRecoveryJournal) setStageGate(ctx context.Context, before, state, phase string) error {
	recorded := j.record.Resources["gate"]
	readGate := func(expected string) (object, error) {
		gate, err := j.c.get(ctx, "configmap", recorded.Namespace, recorded.Name, false)
		if err != nil || !recoveredNativeObject(gate, "v1", "ConfigMap", j.record.Cluster.Namespace) ||
			benchmarkIdentity(gate) != recorded || text(gate, "metadata", "annotations", cnpgStreamingRecoveryOwner) != j.record.Run+":"+j.record.Source ||
			len(valueObject(gate, "data")) != 1 || text(gate, "data", "state") != expected {
			return nil, errors.Join(err, errCNPGStreamingRecoveryStage)
		}
		return gate, nil
	}
	next := j.record
	next.Phase = phase + "-requested"
	if err := j.replace(ctx, next); err != nil {
		return err
	}
	gate, err := readGate(before)
	if err != nil {
		return err
	}
	if err := sourceCurrent(ctx, j.c.run, j.record.Source); err != nil {
		return err
	}
	writeErr := j.c.patch(ctx, "configmap", recorded.Namespace, gate,
		object{"op": "test", "path": "/data/state", "value": before},
		object{"op": "replace", "path": "/data/state", "value": state})
	if _, err := readGate(state); err != nil {
		return errors.Join(writeErr, err)
	}
	next.Phase = phase
	return j.replace(ctx, next)
}

func (j cnpgStreamingRecoveryJournal) stageLog(ctx context.Context, stage string, lines ...string) error {
	pod := j.record.Resources[stage]
	current, err := j.c.get(ctx, "pods", pod.Namespace, pod.Name, false)
	if err != nil || benchmarkIdentity(current) != pod || value(current, "metadata", "deletionTimestamp") != nil {
		return errors.Join(err, errCNPGStreamingRecoveryStage)
	}
	raw, err := j.c.kubectl(ctx, nil, "logs", pod.Name, "--namespace="+pod.Namespace, "--container=postgres", "--limit-bytes=4096")
	if err != nil || strings.TrimSpace(string(raw)) != strings.Join(lines, "\n") {
		return errors.Join(err, errCNPGStreamingRecoveryStage)
	}
	return nil
}
