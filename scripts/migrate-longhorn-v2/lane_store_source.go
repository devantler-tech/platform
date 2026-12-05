package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type laneStoreSource struct {
	Deployment, ReplicaSet, Pod, Claim, PV, Volume benchmarkResource
	Node, Revision, Writer, Reader                 string
}

func observeLaneStore(ctx context.Context, c client) (laneStoreSource, string, error) {
	before, err := readLaneStoreSource(ctx, c)
	if err != nil {
		return laneStoreSource{}, "", err
	}
	after, err := readLaneStoreSource(ctx, c)
	if err != nil || after != before {
		return laneStoreSource{}, "", errors.Join(err, errLaneStoreBackup)
	}
	payload, err := json.Marshal(before)
	if err != nil {
		return laneStoreSource{}, "", err
	}
	return before, fmt.Sprintf("%x", sha256.Sum256(payload)), nil
}

func readLaneStoreSource(ctx context.Context, c client) (laneStoreSource, error) {
	deploy, err := c.get(ctx, "deployment", laneStoreNamespace, laneStoreName, false)
	generation, generationOK := nativeObservationUint(value(deploy, "metadata", "generation"))
	observed, observedOK := nativeObservationUint(value(deploy, "status", "observedGeneration"))
	if err != nil || !recoveredNativeObject(deploy, "apps/v1", "Deployment", laneStoreNamespace) ||
		!generationOK || !observedOK || generation == 0 || generation != observed ||
		value(deploy, "spec", "replicas") != float64(1) ||
		value(deploy, "status", "readyReplicas") != float64(1) ||
		value(deploy, "status", "updatedReplicas") != float64(1) ||
		text(deploy, "spec", "strategy", "type") != "Recreate" {
		return laneStoreSource{}, errors.Join(err, errLaneStoreBackup)
	}
	revision := text(deploy, "metadata", "annotations", "deployment.kubernetes.io/revision")
	pod, err := readLaneStorePod(ctx, c)
	if err != nil {
		return laneStoreSource{}, err
	}
	owners, _ := value(pod, "metadata", "ownerReferences").([]any)
	if revision == "" || replicaSetOwner(pod) == "" || len(owners) != 1 {
		return laneStoreSource{}, errLaneStoreBackup
	}
	ref, _ := owners[0].(object)
	replicaSet, err := c.get(ctx, "replicaset", laneStoreNamespace, text(ref, "name"), false)
	if err != nil || !recoveredNativeObject(replicaSet, "apps/v1", "ReplicaSet", laneStoreNamespace) ||
		!cnpgOperatorOwner(pod, "ReplicaSet", replicaSet) || !cnpgOperatorOwner(replicaSet, "Deployment", deploy) ||
		text(replicaSet, "metadata", "annotations", "deployment.kubernetes.io/revision") != revision {
		return laneStoreSource{}, errors.Join(err, errLaneStoreBackup)
	}
	source := laneStoreSource{Deployment: benchmarkIdentity(deploy), ReplicaSet: benchmarkIdentity(replicaSet),
		Pod: benchmarkIdentity(pod), Node: text(pod, "spec", "nodeName"), Revision: revision}
	if err := source.bindProcesses(pod); err != nil {
		return laneStoreSource{}, err
	}
	if err := source.bindStorage(ctx, c); err != nil {
		return laneStoreSource{}, err
	}
	return source, nil
}

func readLaneStorePod(ctx context.Context, c client) (object, error) {
	pods, err := c.list(ctx, "pods", laneStoreNamespace)
	if err != nil {
		return nil, err
	}
	var serving object
	for _, pod := range pods {
		phase := text(pod, "status", "phase")
		if phase == "Succeeded" || phase == "Failed" {
			continue
		}
		lane := text(pod, "metadata", "labels", "app.kubernetes.io/name") == laneStoreName
		if !lane && !podReferencesClaim(pod, laneStoreName) {
			continue
		}
		if serving != nil || !lane || !strings.HasPrefix(text(pod, "metadata", "name"), laneStoreName+"-") ||
			!recoveredNativeObject(pod, "v1", "Pod", laneStoreNamespace) || phase != "Running" || !ready(valueObject(pod, "status")) ||
			!kubeName.MatchString(text(pod, "spec", "nodeName")) || !laneStoreBackupMount(pod) {
			return nil, errLaneStoreBackup
		}
		serving = pod
	}
	if serving == nil {
		return nil, errLaneStoreBackup
	}
	return serving, nil
}

func laneStoreBackupMount(pod object) bool {
	volumes, ok := value(pod, "spec", "volumes").([]any)
	if !ok {
		return false
	}
	count := 0
	for _, raw := range volumes {
		volume, ok := raw.(object)
		if !ok || value(volume, "hostPath") != nil || value(volume, "ephemeral") != nil {
			return false
		}
		if value(volume, "persistentVolumeClaim") == nil {
			// Fail closed if the Pod gains another data source. Velero
			// skips the credential and scratch volumes in this workload.
			if value(volume, "emptyDir") == nil && value(volume, "secret") == nil {
				return false
			}
			continue
		}
		if text(volume, "name") != "data" || text(volume, "persistentVolumeClaim", "claimName") != laneStoreName ||
			!falseOrAbsent(value(volume, "persistentVolumeClaim", "readOnly")) {
			return false
		}
		count++
	}
	return count == 1
}

func (s *laneStoreSource) bindProcesses(pod object) error {
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 2 {
		return errLaneStoreBackup
	}
	for _, raw := range statuses {
		status, _ := raw.(object)
		id := text(status, "containerID")
		if !strings.HasPrefix(id, "containerd://") || value(status, "ready") != true ||
			text(status, "state", "running", "startedAt") == "" {
			return errLaneStoreBackup
		}
		switch text(status, "name") {
		case "webdav":
			s.Writer = id
		case "reader":
			s.Reader = id
		}
	}
	if s.Writer == "" || s.Reader == "" || s.Writer == s.Reader {
		return errLaneStoreBackup
	}
	return nil
}

func (s *laneStoreSource) bindStorage(ctx context.Context, c client) error {
	claim, err := c.get(ctx, "persistentvolumeclaim", laneStoreNamespace, laneStoreName, false)
	if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", laneStoreNamespace) ||
		text(claim, "status", "phase") != "Bound" || text(claim, "status", "capacity", "storage") != laneStoreSize ||
		text(claim, "spec", "storageClassName") != laneStoreV1Class || !providerRWOFilesystem(claim) ||
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") == "true" {
		return errors.Join(err, errLaneStoreBackup)
	}
	s.Claim = benchmarkIdentity(claim)
	name := text(claim, "spec", "volumeName")
	if name != "pvc-"+s.Claim.UID {
		return errLaneStoreBackup
	}
	pv, err := c.get(ctx, "persistentvolume", "", name, false)
	if err != nil || !retainedPVBinding(pv, benchmarkIdentity(pv), s.Claim, laneStoreNamespace, laneStoreV1Class, "driver.longhorn.io", name) ||
		text(pv, "status", "phase") != "Bound" || text(pv, "spec", "capacity", "storage") != laneStoreSize {
		return errors.Join(err, errLaneStoreBackup)
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", name, false)
	if err != nil || !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "spec", "dataEngine") != "v1" || text(volume, "status", "state") != "attached" ||
		text(volume, "status", "robustness") != "healthy" || text(volume, "status", "currentNodeID") != s.Node {
		return errors.Join(err, errLaneStoreBackup)
	}
	s.PV, s.Volume = benchmarkIdentity(pv), benchmarkIdentity(volume)
	return nil
}
