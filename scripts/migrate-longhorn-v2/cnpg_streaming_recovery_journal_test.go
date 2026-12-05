package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestStreamingRecoveryJournalRequiresAValidStandbyReplayBarrier(t *testing.T) {
	record := cnpgStreamingRecoveryRecord{Version: 1, Run: "123", Source: strings.Repeat("a", 40), Node: "prod-worker-1",
		Database: "substrate-db", Phase: "qualified",
		Cluster:  benchmarkResource{Name: "substrate-db", Namespace: "ate-system", UID: "d827f800-8471-40c6-815a-7e59617ee620"},
		Standby:  benchmarkResource{UID: "a4f66240-e801-4624-a98a-af06d7fbfb2f"},
		SourcePV: benchmarkResource{UID: "7860ea13-bc1d-4e4c-9a12-ed34c67dbbed"},
		SourceLH: benchmarkResource{UID: "fc234cb1-e992-4d08-9eb3-06c0882afc90"},
		Barrier:  postgresState{SystemID: "12345", Timeline: "3", InRecovery: true, ReplayLSN: "invalid"},
	}
	c := client{context: "admin@prod", run: func(context.Context, []byte, string, ...string) ([]byte, error) {
		t.Fatal("an unverifiable replay barrier reached the API")
		return nil, nil
	}}
	if _, err := newCNPGStreamingRecoveryJournal(t.Context(), c, record); !errors.Is(err, errCNPGStreamingRecoveryJournal) {
		t.Fatalf("invalid replay barrier returned %v", err)
	}
}

func TestStreamingRecoveryJournalKeepsAnUncertainCreateFencedOnRetry(t *testing.T) {
	record := cnpgStreamingRecoveryRecord{Version: 1, Run: "123", Source: strings.Repeat("a", 40), Node: "prod-worker-1",
		Database: "substrate-db", Phase: "qualified", Cluster: benchmarkResource{Name: "substrate-db", Namespace: "ate-system"}}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	cm := object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": "lh-cnpg-stream-substrate-db", "namespace": "longhorn-system", "resourceVersion": "17",
			"uid": "fc234cb1-e992-4d08-9eb3-06c0882afc90", "annotations": object{cnpgStreamingRecoveryOwner: record.Run + ":" + record.Source}},
		"data": object{"record": string(raw)}}
	const key = "backup"
	uncertain := errors.New("the response for the create was lost")
	creates := 0
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			return []byte(record.Source + "\trefs/heads/main\n"), nil
		}
		switch args[2] {
		case "get":
			return json.Marshal(cm)
		case "patch":
			var changes []object
			if json.Unmarshal(data, &changes) != nil || len(changes) != 4 ||
				text(changes[0], "path") != "/metadata/uid" || text(changes[0], "value") != text(cm, "metadata", "uid") ||
				text(changes[1], "path") != "/metadata/resourceVersion" || text(changes[1], "value") != text(cm, "metadata", "resourceVersion") ||
				text(changes[2], "op") != "test" || text(changes[2], "value") != text(cm, "data", "record") ||
				text(changes[3], "op") != "replace" || text(changes[3], "path") != "/data/record" {
				t.Fatal("the journal changed without testing its exact prior state")
			}
			valueObject(cm, "data")["record"] = text(changes[3], "value")
			valueObject(cm, "metadata")["resourceVersion"] = "18"
			return nil, nil
		case "create":
			var persisted cnpgStreamingRecoveryRecord
			if json.Unmarshal([]byte(text(cm, "data", "record")), &persisted) != nil || persisted.PendingResource != key {
				t.Fatal("the asset was created before recording the intent")
			}
			creates++
			return nil, uncertain
		default:
			t.Fatalf("unexpected API operation %q", args[2])
			return nil, nil
		}
	}}
	journal := cnpgStreamingRecoveryJournal{c: c, identity: benchmarkIdentity(cm), record: record}
	claim := object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{"name": "lh-cnpg-stream-123-backup", "namespace": "ate-system",
			"annotations": object{cnpgStreamingRecoveryOwner: record.Run + ":" + record.Source}}}
	if _, err := journal.create(t.Context(), key, claim); !errors.Is(err, uncertain) {
		t.Fatalf("uncertain creation returned %v", err)
	}
	if _, err := journal.create(t.Context(), key, claim); !errors.Is(err, errCNPGStreamingRecoveryJournal) || creates != 1 {
		t.Fatalf("retry attempted an unsafe creation, got %v and %d creates", err, creates)
	}
}

func TestStreamingRecoveryRetainsTheExactDetachedBackup(t *testing.T) {
	const key = "backup"
	const ns = "ate-system"
	const owner = "123:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	claimID := benchmarkResource{Name: "lh-cnpg-stream-123-backup", Namespace: ns, UID: "d827f800-8471-40c6-815a-7e59617ee620"}
	pvID := benchmarkResource{Name: "pvc-" + claimID.UID, UID: "a4f66240-e801-4624-a98a-af06d7fbfb2f"}
	volumeID := benchmarkResource{Name: pvID.Name, Namespace: "longhorn-system", UID: "7860ea13-bc1d-4e4c-9a12-ed34c67dbbed"}
	meta := func(id benchmarkResource) object {
		return object{"name": id.Name, "namespace": id.Namespace, "uid": id.UID, "resourceVersion": "23"}
	}
	journal := cnpgStreamingRecoveryJournal{record: cnpgStreamingRecoveryRecord{
		Run: "123", Source: strings.Repeat("a", 40), Cluster: benchmarkResource{Namespace: ns},
		Resources: map[string]benchmarkResource{key: claimID, key + "-pv": pvID, key + "-longhorn": volumeID},
	}}
	claim := object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": meta(claimID),
		"spec":   object{"volumeName": pvID.Name, "storageClassName": "longhorn-v2"},
		"status": object{"phase": "Bound", "capacity": object{"storage": "5Gi"}}}
	valueObject(claim, "metadata")["annotations"] = object{cnpgStreamingRecoveryOwner: owner}
	pv := object{"apiVersion": "v1", "kind": "PersistentVolume", "metadata": meta(pvID), "status": object{"phase": "Bound"},
		"spec": object{"persistentVolumeReclaimPolicy": "Retain", "claimRef": object{"name": claimID.Name, "namespace": ns, "uid": claimID.UID},
			"csi": object{"driver": "driver.longhorn.io", "volumeHandle": volumeID.Name}}}
	volume := object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume", "metadata": meta(volumeID),
		"spec": object{"dataEngine": "v2", "size": "5368709120", "numberOfReplicas": float64(3)}, "status": object{"state": "detached"}}

	if !journal.matchesRetainedV2Stage(key, claim, pv, volume) {
		t.Fatal("the exact retained backup did not match")
	}
	valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete"
	if journal.matchesRetainedV2Stage(key, claim, pv, volume) {
		t.Fatal("the backup could be discarded by its changed reclaim policy")
	}
	valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = "Retain"
	valueObject(pv, "spec", "claimRef")["uid"] = "a7860ea1-bc1d-4e4c-9a12-ed34c67dbbed"
	if journal.matchesRetainedV2Stage(key, claim, pv, volume) {
		t.Fatal("the backup accepted a different claim")
	}
}
