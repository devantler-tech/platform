package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestUnstartedStreamingCleanupBindsOnlyPreCopyJournal(t *testing.T) {
	const ns = "ate-system"
	const run = "1234"
	const journalUID = "d827f800-8471-40c6-815a-7e59617ee620"
	source := strings.Repeat("a", 40)
	prior := cnpgUnstartedConfirmation{database: "substrate-db", run: run, source: source}
	const prefix = "lh-cnpg-stream-" + run
	for _, test := range []struct {
		name string
		edit func(*cnpgStreamingRecoveryRecord)
		want bool
	}{
		{name: "before copy", want: true},
		{name: "uncertain create", edit: func(r *cnpgStreamingRecoveryRecord) { r.PendingResource = "copy-pod" }},
		{name: "copy released without its Pod", edit: func(r *cnpgStreamingRecoveryRecord) { r.Phase = "copy-released" }},
		{name: "another Pod recorded as the copy", edit: func(r *cnpgStreamingRecoveryRecord) { r.Resources["copy-pod"] = r.Standby }},
		{name: "copy only waited", edit: recordWaitingCopy, want: true},
		{name: "copy only waited, volume recorded", want: true, edit: func(r *cnpgStreamingRecoveryRecord) {
			recordWaitingCopy(r)
			recordCopyVolume(r)
		}},
		{name: "copy about to be released", want: true, edit: func(r *cnpgStreamingRecoveryRecord) {
			recordWaitingCopy(r)
			recordCopyVolume(r)
			r.Phase = "copy-released-requested"
		}},
		{name: "copy released without its volume", edit: func(r *cnpgStreamingRecoveryRecord) {
			recordWaitingCopy(r)
			r.Phase = "copy-released"
		}},
		{name: "copy released, then failed", want: true, edit: func(r *cnpgStreamingRecoveryRecord) {
			recordWaitingCopy(r)
			recordCopyVolume(r)
			r.Phase = "copy-released"
		}},
		{name: "copy ended well", want: true, edit: func(r *cnpgStreamingRecoveryRecord) {
			recordWaitingCopy(r)
			recordCopyVolume(r)
			r.Phase = "copy-closed"
		}},
		{name: "copy verified", want: true, edit: func(r *cnpgStreamingRecoveryRecord) {
			recordWaitingCopy(r)
			recordCopyVolume(r)
			r.Phase = "copy-verified"
		}},
		{name: "second claim made, not used", want: true, edit: func(r *cnpgStreamingRecoveryRecord) {
			recordWaitingCopy(r)
			recordCopyVolume(r)
			recordReplay(r)
			delete(r.Resources, "replay-pod")
			delete(r.Resources, "replay-pv")
			delete(r.Resources, "replay-longhorn")
			r.Phase = "copy-verified"
		}},
		{name: "replay only waited", want: true, edit: func(r *cnpgStreamingRecoveryRecord) {
			recordWaitingCopy(r)
			recordCopyVolume(r)
			recordReplay(r)
			delete(r.Resources, "replay-pv")
			delete(r.Resources, "replay-longhorn")
			r.Phase = "copy-verified"
		}},
		{name: "replay failed", want: true, edit: recordFailedReplay},
		{name: "replay released without its volume", edit: func(r *cnpgStreamingRecoveryRecord) {
			recordFailedReplay(r)
			delete(r.Resources, "replay-pv")
			delete(r.Resources, "replay-longhorn")
		}},
		{name: "another volume recorded for the replay", edit: func(r *cnpgStreamingRecoveryRecord) {
			recordFailedReplay(r)
			r.Resources["replay-pv"] = r.Resources["backup-pv"]
		}},
		{name: "replay verified, not finished", want: true, edit: func(r *cnpgStreamingRecoveryRecord) {
			recordFailedReplay(r)
			r.Phase = "replay-verified"
		}},
		{name: "complete proof", edit: func(r *cnpgStreamingRecoveryRecord) {
			recordFailedReplay(r)
			r.Phase = "verified-retained"
		}},
		{name: "volume without a copy", edit: recordCopyVolume},
		{name: "another volume recorded", edit: func(r *cnpgStreamingRecoveryRecord) {
			recordWaitingCopy(r)
			recordCopyVolume(r)
			r.Resources["backup-pv"] = r.SourcePV
		}},
		{name: "changed scope", edit: func(r *cnpgStreamingRecoveryRecord) { r.Cluster.Namespace = "kagent" }},
		{name: "unexpected object", edit: func(r *cnpgStreamingRecoveryRecord) { r.Resources["backup"] = r.SourcePV }},
		{name: "duplicate identity", edit: func(r *cnpgStreamingRecoveryRecord) {
			id := r.Resources["gate"]
			id.UID = r.Resources["backup"].UID
			r.Resources["gate"] = id
		}},
		{name: "missing receipt", edit: func(r *cnpgStreamingRecoveryRecord) { delete(r.Resources, "admission-binding") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := cnpgStreamingRecoveryRecord{
				Version: 1, Run: run, Source: source, Node: "prod-worker-1", Database: prior.database, Phase: "qualified",
				Cluster:  benchmarkResource{Name: prior.database, Namespace: ns, UID: "ec25c49e-8b10-4787-8fd1-35a396313cb0"},
				Standby:  benchmarkResource{Name: "substrate-db-3", Namespace: ns, UID: "a4f66240-e801-4624-a98a-af06d7fbfb2e"},
				SourcePV: benchmarkResource{Name: "pvc-e2d6d851-db5c-4c14-b42f-206b4db7da17", UID: "87de57c1-3a7b-4bdd-8979-0f38e1811baa"},
				SourceLH: benchmarkResource{Name: "pvc-e2d6d851-db5c-4c14-b42f-206b4db7da17", Namespace: "longhorn-system", UID: "7860ea13-bc1d-4e4c-9a12-ed34c67dbbed"},
				Barrier:  postgresState{SystemID: "12345", Timeline: "3", InRecovery: true, ReplayLSN: "0/1234"},
				Resources: map[string]benchmarkResource{
					"backup":            {Name: prefix + "-backup", Namespace: ns, UID: "fc234cb1-e992-4d08-9eb3-06c0882afc90"},
					"gate":              {Name: prefix + "-gate", Namespace: ns, UID: "8610ac21-5601-443b-ae64-b9993a889c42"},
					"source-policy":     {Name: prefix + "-stream-source", Namespace: ns, UID: "0d152f42-78ce-47f3-93ca-19d73a7637a0"},
					"copy-policy":       {Name: prefix + "-copy", Namespace: ns, UID: "a0b01bae-b05c-49dd-82f7-fb0e021d6087"},
					"copy-isolation":    {Name: prefix + "-copy-isolation", Namespace: ns, UID: "5eda124b-ea84-46fa-af29-5c0cca577443"},
					"admission-binding": {Name: "lh-cnpg-stream-pod-" + run, UID: "dafcee64-1efa-4ee7-81dc-f12d4551c95d"},
					"admission-policy":  {Name: "lh-cnpg-stream-pod-" + run, UID: "1ff427ab-4e79-41ca-9661-fcd1366ed376"},
				},
			}
			if test.edit != nil {
				test.edit(&record)
			}
			data, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			cm := object{"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": object{"name": "lh-cnpg-stream-substrate-db", "namespace": "longhorn-system", "uid": journalUID, "resourceVersion": "17",
					"annotations": object{cnpgStreamingRecoveryOwner: run + ":" + source}},
				"data": object{"record": string(data)}}
			confirmation := prior
			confirmation.journalDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(journalUID+"\n"+string(data))))
			if _, err := bindCNPGUnstartedRecovery(cm, confirmation); (err == nil) != test.want {
				t.Fatalf("journal admission = %v, want accepted %t", err, test.want)
			}
			if test.want {
				record.Node = "prod-worker-2"
				changed, err := json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				valueObject(cm, "data")["record"] = string(changed)
				if _, err := bindCNPGUnstartedRecovery(cm, confirmation); err == nil {
					t.Fatal("accepted valid journal contents other than the confirmed checkpoint")
				}
				valueObject(cm, "data")["record"] = string(data)
				valueObject(cm, "metadata")["uid"] = "925229c5-f78a-4cf3-9e45-c219d51bb26a"
				if _, err := bindCNPGUnstartedRecovery(cm, confirmation); err == nil {
					t.Fatal("accepted a replacement journal with identical contents")
				}
			}
		})
	}
}

const waitingCopyUID = "6a5f2f4e-0b1c-4f7e-9f0d-3f1f8f9d2b11"

func recordWaitingCopy(r *cnpgStreamingRecoveryRecord) {
	r.Resources["copy-pod"] = benchmarkResource{Name: "lh-cnpg-stream-" + r.Run + "-copy", Namespace: r.Cluster.Namespace, UID: waitingCopyUID}
}

func recordCopyVolume(r *cnpgStreamingRecoveryRecord) {
	handle := "pvc-" + r.Resources["backup"].UID
	r.Resources["backup-pv"] = benchmarkResource{Name: handle, UID: "2c0c8a56-6d5c-4c57-8f1e-7a2f0c9b3d21"}
	r.Resources["backup-longhorn"] = benchmarkResource{Name: handle, Namespace: "longhorn-system", UID: "91d3b7de-58f4-4d6a-b0c3-5b8e2d7f6a31"}
}

func recordReplay(r *cnpgStreamingRecoveryRecord) {
	const claimUID = "3b8a9a53-7f0b-4b57-9d0c-5a8f0a1e6c42"
	namespace, name := r.Cluster.Namespace, "lh-cnpg-stream-"+r.Run+"-replay"
	r.Resources["replay"] = benchmarkResource{Name: name, Namespace: namespace, UID: claimUID}
	r.Resources["replay-pod"] = benchmarkResource{Name: name, Namespace: namespace, UID: "c7a5f0de-2f64-4a1c-8a3e-0f6b1d9e7a53"}
	r.Resources["replay-policy"] = benchmarkResource{Name: "lh-cnpg-stream-isolation-" + r.Run, Namespace: namespace, UID: "d8b6e1cf-3075-4b2d-9b4f-107c2eaf8b64"}
	r.Resources["replay-pv"] = benchmarkResource{Name: "pvc-" + claimUID, UID: "e9c7f2d0-4186-4c3e-8c50-218d3fb09c75"}
	r.Resources["replay-longhorn"] = benchmarkResource{Name: "pvc-" + claimUID, Namespace: "longhorn-system", UID: "fad803e1-5297-4d4f-9d61-329e40c1ad86"}
}

func recordFailedReplay(r *cnpgStreamingRecoveryRecord) {
	recordWaitingCopy(r)
	recordCopyVolume(r)
	recordReplay(r)
	r.Phase = "replay-released"
}

// Every phase of the flow must have an answer: a phase without gates can only be cleaned
// up after another change of this tool, and until then it blocks every further run.
func TestStreamingCleanupKnowsEveryPhaseThatARunCanStopIn(t *testing.T) {
	run := cnpgStreamingRecoveryRecord{Run: "1234", Source: strings.Repeat("a", 40)}
	for _, phase := range []string{"qualified", "copy-released-requested", "copy-released", "copy-closed-requested", "copy-closed", "copy-verified",
		"replay-released-requested", "replay-released", "replay-closed-requested", "replay-closed", "replay-verified"} {
		run.Phase = phase
		if len(cnpgStoppedGates(run)) == 0 {
			t.Errorf("no clean-up for phase %s", phase)
		}
	}
	for _, phase := range []string{"", "verified-retained", "unknown"} {
		run.Phase = phase
		if len(cnpgStoppedGates(run)) != 0 {
			t.Errorf("phase %q must be refused", phase)
		}
	}
}

func TestUnstartedStreamingCleanupKeepsTheVolumeOfAWaitingCopy(t *testing.T) {
	const ns, prefix, claimUID = "ate-system", "lh-cnpg-stream-1234", "fc234cb1-e992-4d08-9eb3-06c0882afc90"
	const handle = "pvc-" + claimUID
	source := strings.Repeat("a", 40)
	type live struct{ pod, claim, pv, volume, gate, attachment object }
	opened := func(l *live) { valueObject(l.gate, "data")["state"] = "1234:" + source }
	// As left behind by a copy Pod that no server had room for.
	unplaced := func(l *live) {
		valueObject(l.pod, "status")["phase"] = "Pending"
		valueObject(l.claim, "status")["phase"] = "Pending"
		delete(valueObject(l.claim, "metadata", "annotations"), "volume.kubernetes.io/selected-node")
		delete(valueObject(l.claim, "spec"), "volumeName")
		l.pv, l.volume = nil, nil
	}
	for _, test := range []struct {
		name     string
		edit     func(*live)
		want     bool
		released bool
	}{
		{name: "ended while waiting", edit: func(*live) {}, want: true},
		{name: "failed after its release", edit: opened, want: true, released: true},
		{name: "released, but the gate is closed", edit: func(*live) {}, released: true},
		{name: "released and still running", released: true, edit: func(l *live) {
			opened(l)
			valueObject(l.pod, "status")["phase"] = "Running"
		}},
		{name: "released and succeeded", released: true, want: true, edit: func(l *live) {
			opened(l)
			valueObject(l.pod, "status")["phase"] = "Succeeded"
		}},
		{name: "no server took the copy Pod", want: true, edit: unplaced},
		{name: "no server took the copy Pod, which is removed", want: true, edit: func(l *live) { unplaced(l); l.pod = nil }},
		{name: "no server took the copy Pod, all is removed", want: true, edit: func(l *live) { unplaced(l); l.pod, l.claim = nil, nil }},
		{name: "a server just took the copy Pod", edit: func(l *live) {
			unplaced(l)
			valueObject(l.pod, "spec")["nodeName"] = "prod-worker-2"
		}},
		{name: "a server is chosen for the claim", edit: func(l *live) {
			unplaced(l)
			valueObject(l.claim, "metadata", "annotations")["volume.kubernetes.io/selected-node"] = "prod-worker-2"
		}},
		{name: "the claim lost its volume", edit: func(l *live) { l.pv, l.volume = nil, nil }},
		{name: "only the storage volume is left", edit: func(l *live) {
			volume := l.volume
			unplaced(l)
			l.volume = volume
		}},
		{name: "released without a volume", edit: func(l *live) { unplaced(l); opened(l) }, released: true},
		{name: "copy Pod and claim already removed", want: true, edit: func(l *live) { l.pod, l.claim = nil, nil }},
		{name: "removal held by the fence", want: true, edit: func(l *live) {
			valueObject(l.pod, "metadata")["deletionTimestamp"] = "2026-12-29T08:50:45Z"
			valueObject(l.pod, "metadata")["finalizers"] = []any{"foregroundDeletion"}
		}},
		{name: "removal held by something else", edit: func(l *live) {
			valueObject(l.pod, "metadata")["deletionTimestamp"] = "2026-12-29T08:50:45Z"
			valueObject(l.pod, "metadata")["finalizers"] = []any{"foregroundDeletion", "example.com/other"}
		}},
		{name: "copy Pod still runs", edit: func(l *live) { valueObject(l.pod, "status")["phase"] = "Running" }},
		{name: "copy Pod succeeded", edit: func(l *live) { valueObject(l.pod, "status")["phase"] = "Succeeded" }},
		{name: "copy Pod was made again", edit: func(l *live) { valueObject(l.pod, "metadata")["uid"] = claimUID }},
		{name: "gate opened", edit: opened},
		{name: "volume would go with its claim", edit: func(l *live) { valueObject(l.pv, "spec")["persistentVolumeReclaimPolicy"] = "Delete" }},
		{name: "volume of another claim", edit: func(l *live) { valueObject(l.pv, "spec", "claimRef")["uid"] = waitingCopyUID }},
		{name: "claim uses another volume", edit: func(l *live) { valueObject(l.claim, "spec")["volumeName"] = "pvc-" + waitingCopyUID }},
		{name: "volume still attached", edit: func(l *live) { valueObject(l.volume, "status")["state"] = "attached" }},
		{name: "attachment remains", edit: func(l *live) {
			l.attachment = object{"spec": object{"source": object{"persistentVolumeName": handle}}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			meta := func(name, namespace, uid string) object {
				return object{"name": name, "namespace": namespace, "uid": uid, "resourceVersion": "18",
					"annotations": object{cnpgStreamingRecoveryOwner: "1234:" + source, "volume.kubernetes.io/selected-node": "prod-worker-1"}}
			}
			l := live{
				pod: object{"apiVersion": "v1", "kind": "Pod", "metadata": meta(prefix+"-copy", ns, waitingCopyUID), "status": object{"phase": "Failed"},
					"spec": object{"volumes": []any{object{"persistentVolumeClaim": object{"claimName": prefix + "-backup"}}}}},
				claim: object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": meta(prefix+"-backup", ns, claimUID),
					"spec": object{"storageClassName": "longhorn-v2", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
						"volumeName": handle, "resources": object{"requests": object{"storage": "5Gi"}}},
					"status": object{"phase": "Bound"}},
				pv: object{"apiVersion": "v1", "kind": "PersistentVolume", "metadata": object{"name": handle, "uid": "2c0c8a56-6d5c-4c57-8f1e-7a2f0c9b3d21", "resourceVersion": "9"},
					"spec": object{"persistentVolumeReclaimPolicy": "Retain", "storageClassName": "longhorn-v2",
						"csi":      object{"driver": "driver.longhorn.io", "volumeHandle": handle},
						"claimRef": object{"name": prefix + "-backup", "namespace": ns, "uid": claimUID}}},
				volume: object{"apiVersion": "longhorn.io/v1beta2", "kind": "Volume",
					"metadata": object{"name": handle, "namespace": "longhorn-system", "uid": "91d3b7de-58f4-4d6a-b0c3-5b8e2d7f6a31", "resourceVersion": "9"},
					"spec":     object{"dataEngine": "v2", "size": "5368709120"}, "status": object{"state": "detached"}},
				gate: object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta(prefix+"-gate", ns, "8610ac21-5601-443b-ae64-b9993a889c42"),
					"data": object{"state": "hold"}},
			}
			test.edit(&l)
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || len(args) < 5 || args[2] != "get" {
					t.Fatalf("the check wrote something: %q %q", program, args)
				}
				found := map[string]object{"pods": l.pod, "persistentvolumeclaims": l.claim, "persistentvolume": l.pv, "volumes.longhorn.io": l.volume,
					"configmaps": l.gate, "volumeattachments.storage.k8s.io": l.attachment}[args[3]]
				if args[4] == "--output=json" {
					items := []object{}
					if found != nil {
						items = append(items, found)
					}
					return json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": items})
				}
				if found == nil {
					return nil, nil
				}
				return json.Marshal(found)
			}}
			journal := cnpgStreamingRecoveryJournal{c: c, record: cnpgStreamingRecoveryRecord{Run: "1234", Source: source, Phase: "qualified",
				Cluster: benchmarkResource{Namespace: ns}, Resources: map[string]benchmarkResource{
					"backup": {Name: prefix + "-backup", Namespace: ns, UID: claimUID},
					"gate":   {Name: prefix + "-gate", Namespace: ns, UID: "8610ac21-5601-443b-ae64-b9993a889c42"},
				}}}
			recordWaitingCopy(&journal.record)
			if test.released {
				recordCopyVolume(&journal.record)
				journal.record.Phase = "copy-released"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			var err error
			for _, asset := range cnpgUnstartedAssets(journal.record) {
				if slices.Contains([]string{"copy-pod", "backup", "gate"}, asset.key) {
					_, assetErr := journal.readUnstartedAsset(ctx, asset)
					err = errors.Join(err, assetErr)
				}
			}
			err = errors.Join(err, journal.verifyUnstartedStorage(ctx), journal.waitForUnstartedVolumeDetached(ctx, "backup"))
			if (err == nil) != test.want {
				t.Fatalf("clean-up check returned %v, want accepted %t", err, test.want)
			}
		})
	}
}

func TestStreamingPodsAreRemovedPastTheirFence(t *testing.T) {
	const path = "/api/v1/namespaces/kagent/pods/lh-cnpg-stream-1234-copy"
	source := strings.Repeat("a", 40)
	record := cnpgStreamingRecoveryRecord{Version: 1, Run: "1234", Source: source, Database: "kagent-db", Phase: "copy-verified",
		Cluster: benchmarkResource{Name: "kagent-db", Namespace: "kagent"}, Resources: map[string]benchmarkResource{}}
	recordWaitingCopy(&record)
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	owner := object{cnpgStreamingRecoveryOwner: "1234:" + source}
	cm := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": object{"name": "lh-cnpg-stream-kagent-db", "namespace": "longhorn-system",
		"uid": "d827f800-8471-40c6-815a-7e59617ee620", "resourceVersion": "17", "annotations": owner}, "data": object{"record": string(encoded)}}
	for _, test := range []struct {
		name, want string
		held       bool
	}{
		{name: "after a verified copy", want: "delete"},
		{name: "after a copy that only waited", want: "delete"},
		{name: "after a removal its fence held", want: "patch", held: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			meta := object{"name": "lh-cnpg-stream-1234-copy", "namespace": "kagent", "uid": waitingCopyUID, "resourceVersion": "5", "annotations": owner}
			if test.held {
				meta["deletionTimestamp"], meta["finalizers"] = "2026-12-29T08:50:45Z", []any{"foregroundDeletion"}
			}
			pod := object{"apiVersion": "v1", "kind": "Pod", "metadata": meta, "status": object{"phase": "Succeeded"}}
			writes, gone := []string{}, false
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(source + "\trefs/heads/main\n"), nil
				}
				switch args[2] {
				case "get":
					if args[3] == "configmap" {
						return json.Marshal(cm)
					}
					if gone {
						return nil, nil
					}
					return json.Marshal(pod)
				case "delete":
					var options object
					if json.Unmarshal(data, &options) != nil || text(options, "propagationPolicy") != "Background" ||
						text(options, "preconditions", "uid") != waitingCopyUID || !slices.Contains(args, "--raw="+path) {
						t.Fatalf("the fence would hold this removal: %s %q", data, args)
					}
				case "patch":
					var changes []object
					if json.Unmarshal(data, &changes) != nil || !strings.Contains(string(data), waitingCopyUID) ||
						text(changes[len(changes)-1], "op") != "remove" || text(changes[len(changes)-1], "path") != "/metadata/finalizers" {
						t.Fatalf("unexpected change: %s", data)
					}
				default:
					t.Fatalf("unexpected call: %q", args)
				}
				writes, gone = append(writes, args[2]), true
				return nil, nil
			}}
			if strings.HasPrefix(test.name, "after a verified") {
				journal := cnpgStreamingRecoveryJournal{c: c, identity: benchmarkIdentity(cm), record: record}
				err = journal.retireStageAsset(t.Context(), "copy-pod", "pod", "/api/v1", "pods")
			} else {
				err = c.removeUnstartedCopy(t.Context(), source, path, pod)
			}
			if err != nil || !slices.Equal(writes, []string{test.want}) {
				t.Fatalf("removal = %v, writes %v, want one %s", err, writes, test.want)
			}
		})
	}
}

func TestUnstartedStreamingCleanupRemovesTheWaitingCopyFirst(t *testing.T) {
	record := cnpgStreamingRecoveryRecord{Run: "1234", Resources: map[string]benchmarkResource{}}
	before := cnpgUnstartedAssets(record)
	recordWaitingCopy(&record)
	assets := cnpgUnstartedAssets(record)
	if assets[0].key != "copy-pod" || !slices.Equal(assets[1:], before) {
		t.Fatalf("removal order = %v", assets)
	}
	recordReplay(&record)
	order := []string{}
	for _, asset := range cnpgUnstartedAssets(record) {
		order = append(order, asset.key)
	}
	want := []string{"replay-pod", "copy-pod", "replay-policy", "replay", "backup", "source-policy", "copy-policy", "copy-isolation", "gate", "admission-binding", "admission-policy"}
	if !slices.Equal(order, want) {
		t.Fatalf("removal order = %v", order)
	}
}

func TestUnstartedStreamingCleanupRefusesAnyStorageConsumer(t *testing.T) {
	const namespace = "ate-system"
	const claimName = "lh-cnpg-stream-1234-backup"
	const claimUID = "fc234cb1-e992-4d08-9eb3-06c0882afc90"
	handle := "pvc-" + claimUID
	for _, test := range []struct {
		name, resource string
		asset          object
	}{
		{name: "unknown pod mounting the claim", resource: "pods",
			asset: object{"spec": object{"volumes": []any{object{"persistentVolumeClaim": object{"claimName": claimName}}}}}},
		{name: "different PV referring to the claim name", resource: "persistentvolumes",
			asset: object{"spec": object{"claimRef": object{"namespace": namespace, "name": claimName}}}},
		{name: "Longhorn volume after an incomplete claim write", resource: "volumes.longhorn.io",
			asset: object{"metadata": object{"uid": claimUID, "resourceVersion": "23"}}},
		{name: "attachment surviving after claim removal", resource: "volumeattachments.storage.k8s.io",
			asset: object{"spec": object{"source": object{"persistentVolumeName": handle}}}},
		{name: "no consumer or backing volume"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || len(args) < 5 || args[2] != "get" {
					t.Fatalf("storage verification invoked a mutation: %q %q", program, args)
				}
				if args[4] != "--output=json" {
					if !slices.Contains(args, "--ignore-not-found") {
						t.Fatal("an optional resource read did not allow an absent resource")
					}
					if args[3] == test.resource {
						return json.Marshal(test.asset)
					}
					return nil, nil
				}
				items := []object{}
				if args[3] == test.resource {
					items = append(items, test.asset)
				}
				return json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": items})
			}}
			journal := cnpgStreamingRecoveryJournal{c: c, record: cnpgStreamingRecoveryRecord{
				Run: "1234", Resources: map[string]benchmarkResource{"backup": {Name: claimName, UID: claimUID, Namespace: namespace}},
			}}
			if err := journal.verifyUnstartedStorage(t.Context()); (err != nil) != (test.resource != "") {
				t.Fatalf("storage verification returned %v", err)
			}
		})
	}
}

func TestUnstartedStreamingCleanupAcceptsOnlyTheRecordedSource(t *testing.T) {
	const other = "5f0c1f0e-3f5b-4c0e-9d59-0f6a3c1f7d11"
	for _, test := range []struct {
		name string
		edit func(*cnpgStreamSource)
		want bool
	}{
		{name: "unchanged", edit: func(*cnpgStreamSource) {}, want: true},
		{name: "the Pod was replaced", want: true, edit: func(b *cnpgStreamSource) {
			b.Member.UID, b.Endpoint, b.State.ReplayLSN = other, "10.0.0.99", "2/200"
			b.Process.Image = strings.Replace(b.Process.Image, "@sha256:", "-newer@sha256:", 1)
		}},
		{name: "another member", edit: func(b *cnpgStreamSource) { b.Member.Name += "0" }},
		{name: "another namespace", edit: func(b *cnpgStreamSource) { b.Member.Namespace += "-other" }},
		{name: "the volume was replaced", edit: func(b *cnpgStreamSource) { b.PV.UID = other }},
		{name: "the Longhorn volume was replaced", edit: func(b *cnpgStreamSource) { b.Volume.UID = other }},
		{name: "the cluster was replaced", edit: func(b *cnpgStreamSource) { b.Cluster.UID = other }},
		{name: "another database system", edit: func(b *cnpgStreamSource) { b.State.SystemID += "1" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			live := cnpgStreamingRecoverySourceFixture(t)
			record := cnpgStreamingRecoveryRecord{Cluster: live.Cluster, Standby: live.Member, SourcePV: live.PV,
				SourceLH: live.Volume, Barrier: live.State}
			test.edit(&live)
			if got := sameUnstartedSource(live, record); got != test.want {
				t.Fatalf("source accepted %t, want %t", got, test.want)
			}
		})
	}
}

func TestUnstartedStreamingCleanupAcceptsOnlyTheRecordedFence(t *testing.T) {
	const actor = "workflow-admin"
	const policyUID = "1ff427ab-4e79-41ca-9661-fcd1366ed376"
	const bindingUID = "dafcee64-1efa-4ee7-81dc-f12d4551c95d"
	for _, test := range []struct {
		name string
		edit func(policy, binding object)
		want bool
	}{
		{name: "unchanged since it was made", edit: func(_, _ object) {}, want: true},
		{name: "the policy was edited", edit: func(policy, _ object) { valueObject(policy, "metadata")["generation"] = 2 }},
		{name: "the binding was edited", edit: func(_, binding object) { valueObject(binding, "metadata")["generation"] = 2 }},
		{name: "the policy has no generation", edit: func(policy, _ object) { delete(valueObject(policy, "metadata"), "generation") }},
		{name: "the policy was made again", edit: func(policy, _ object) { valueObject(policy, "metadata")["uid"] = bindingUID }},
		{name: "the binding was made again", edit: func(_, binding object) { valueObject(binding, "metadata")["uid"] = policyUID }},
		{name: "the policy is being deleted", edit: func(policy, _ object) {
			valueObject(policy, "metadata")["deletionTimestamp"] = "2026-12-28T10:00:00Z"
		}},
		{name: "the binding no longer denies", edit: func(_, binding object) {
			valueObject(binding, "spec")["validationActions"] = []any{"Audit"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := cnpgStreamingRecoverySourceFixture(t)
			original.State.ReplayLSN = "2/100"
			record := cnpgStreamingRecoveryRecord{
				Run: "1234", Source: strings.Repeat("a", 40), Node: "prod-worker-1",
				Database: original.Cluster.Name, Cluster: original.Cluster, Barrier: original.State,
			}
			assets, err := renderCNPGStreamingRecoveryAssets(original, record.Run, record.Source, record.Node)
			if err != nil {
				t.Fatal(err)
			}
			policy, err := cnpgStreamingRecoveryFence(record, assets, actor)
			if err != nil {
				t.Fatal(err)
			}
			name := text(policy, "metadata", "name")
			meta := valueObject(policy, "metadata")
			meta["uid"], meta["resourceVersion"], meta["generation"] = policyUID, "13", 1
			binding := benchmarkDenyBinding(name, policyUID)
			meta = valueObject(binding, "metadata")
			meta["uid"], meta["resourceVersion"], meta["generation"] = bindingUID, "14", 1
			record.Resources = map[string]benchmarkResource{
				"backup":            {Name: text(assets.BackupClaim, "metadata", "name"), Namespace: original.Cluster.Namespace, UID: original.Claim.UID},
				"admission-policy":  benchmarkIdentity(policy),
				"admission-binding": benchmarkIdentity(binding),
			}
			test.edit(policy, binding)
			journal := cnpgStreamingRecoveryJournal{record: record, c: client{
				context: "admin@prod",
				run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
					if data != nil || program != "kubectl" || len(args) < 5 {
						t.Fatalf("unexpected command: %s %v", program, args)
					}
					switch args[2] {
					case "get":
						switch args[3] {
						case keeperPolicyKind:
							return json.Marshal(policy)
						case keeperBindingKind:
							return json.Marshal(binding)
						}
						if slices.Contains(args, "--ignore-not-found") {
							return nil, nil
						}
						return json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": []object{}})
					}
					t.Fatalf("unexpected Kubernetes request: %v", args)
					return nil, nil
				},
			}}
			if err := journal.verifyUnstartedBackupFence(t.Context()); (err == nil) != test.want {
				t.Fatalf("fence verification returned %v, want accepted %t", err, test.want)
			}
		})
	}
}

func TestUnstartedStreamingCleanupRevalidatesTheObservedClaim(t *testing.T) {
	const ns = "ate-system"
	const id = "fc234cb1-e992-4d08-9eb3-06c0882afc90"
	const name = "lh-cnpg-stream-1234-backup"
	source := strings.Repeat("a", 40)
	for _, test := range []struct {
		name string
		edit func(object)
		want bool
	}{
		{name: "held unbound claim", want: true},
		{name: "replaced claim", edit: func(o object) {
			valueObject(o, "metadata")["uid"] = "ec25c49e-8b10-4787-8fd1-35a396313cb0"
		}},
		{name: "scheduler has selected a node", edit: func(o object) {
			valueObject(o, "metadata", "annotations")["volume.kubernetes.io/selected-node"] = "prod-worker-1"
		}},
		{name: "PV is bound", edit: func(o object) { valueObject(o, "spec")["volumeName"] = "pvc-" + id }},
	} {
		t.Run(test.name, func(t *testing.T) {
			asset := object{
				"apiVersion": "v1", "kind": "PersistentVolumeClaim",
				"metadata": object{"name": name, "namespace": ns, "uid": id, "resourceVersion": "18",
					"annotations": object{cnpgStreamingRecoveryOwner: "1234:" + source}},
				"spec": object{"storageClassName": "longhorn-v2", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"},
					"resources": object{"requests": object{"storage": "5Gi"}}},
				"status": object{"phase": "Pending"},
			}
			if test.edit != nil {
				test.edit(asset)
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || len(args) < 5 || args[2] != "get" || args[3] != "persistentvolumeclaims" || args[4] != name {
					t.Fatalf("claim verification invoked an unexpected call: %q %q", program, args)
				}
				return json.Marshal(asset)
			}}
			journal := cnpgStreamingRecoveryJournal{c: c, record: cnpgStreamingRecoveryRecord{Run: "1234", Source: source, Phase: "qualified",
				Cluster: benchmarkResource{Namespace: ns}, Resources: map[string]benchmarkResource{"backup": {Name: name, UID: id, Namespace: ns}}}}
			actual, err := journal.readUnstartedAsset(t.Context(), cnpgUnstartedAssets(journal.record)[0])
			if (actual != nil && err == nil) != test.want {
				t.Fatalf("claim verification returned %v, want accepted %t", err, test.want)
			}
		})
	}
}

func TestUnstartedStreamingCleanupAcceptsOnlyTheOriginalAdmissionBindingOwner(t *testing.T) {
	const policyUID = "1ff427ab-4e79-41ca-9661-fcd1366ed376"
	const bindingUID = "dafcee64-1efa-4ee7-81dc-f12d4551c95d"
	const name = "lh-cnpg-stream-pod-1234"
	source := strings.Repeat("a", 40)
	for _, test := range []struct {
		name, ownerUID string
		want           bool
	}{
		{name: "exact parent", ownerUID: policyUID, want: true},
		{name: "different parent", ownerUID: "fc234cb1-e992-4d08-9eb3-06c0882afc90"},
		{name: "missing parent"},
	} {
		t.Run(test.name, func(t *testing.T) {
			binding := benchmarkDenyBinding(name, test.ownerUID)
			metadata := valueObject(binding, "metadata")
			metadata["uid"], metadata["resourceVersion"] = bindingUID, "19"
			metadata["annotations"] = object{cnpgStreamingRecoveryOwner: "1234:" + source}
			if test.ownerUID == "" {
				delete(metadata, "ownerReferences")
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || len(args) < 5 || args[2] != "get" || args[4] != name {
					t.Fatalf("binding verification invoked an unexpected call: %q %q", program, args)
				}
				return json.Marshal(binding)
			}}
			journal := cnpgStreamingRecoveryJournal{c: c, record: cnpgStreamingRecoveryRecord{Run: "1234", Source: source,
				Cluster: benchmarkResource{Namespace: "ate-system"}, Resources: map[string]benchmarkResource{
					"admission-binding": {Name: name, UID: bindingUID},
					"admission-policy":  {Name: name, UID: policyUID},
				}}}
			for _, asset := range cnpgUnstartedAssets(journal.record) {
				if asset.key == "admission-binding" {
					actual, err := journal.readUnstartedAsset(t.Context(), asset)
					if (actual != nil && err == nil) != test.want {
						t.Fatalf("binding verification returned %v, want accepted %t", err, test.want)
					}
				}
			}
		})
	}
}

func TestUnstartedStreamingCleanupAuthenticatesOriginalDispatch(t *testing.T) {
	const runtime = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const dispatch = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, test := range []struct {
		name, recorded, actual string
		want                   bool
	}{
		{name: "legacy journal", actual: runtime, want: true},
		{name: "rebound journal", recorded: dispatch, actual: dispatch, want: true},
		{name: "wrong dispatch provenance", recorded: dispatch, actual: runtime},
		{name: "malformed alternate source", recorded: "main", actual: runtime},
		{name: "redundant alternate source", recorded: runtime, actual: runtime},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := cnpgStreamingRecoveryRecord{Run: "1234", Source: runtime, DispatchSource: test.recorded}
			reader := client{run: func(_ context.Context, payload []byte, program string, args ...string) ([]byte, error) {
				if payload != nil || program != "gh" || len(args) != 2 || args[0] != "api" ||
					args[1] != "repos/devantler-tech/platform/actions/runs/1234" {
					t.Fatalf("unexpected run observation: %s %v", program, args)
				}
				return json.Marshal(finishedMigrationRun{ID: 1234, Status: "completed", Conclusion: "failure",
					Source: test.actual, Branch: "main", Event: "workflow_dispatch", Attempt: 1,
					Path: ".github/workflows/prepare-longhorn-v2-node.yaml"})
			}}
			err := verifyUnstartedCNPGRecoveryRun(context.Background(), reader, record)
			if (err == nil) != test.want {
				t.Fatalf("unexpected dispatch outcome: %v", err)
			}
		})
	}
}
