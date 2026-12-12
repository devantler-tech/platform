package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRustFSCopyResumeRecordsTheExistingPostShutdownPod(t *testing.T) {
	for _, trial := range []string{"owned", "other consumer", "deleting", "wrong binding"} {
		t.Run(trial, func(t *testing.T) {
			deployment, r, pod := rustFSUnreceiptedCopyFixture(t)
			r.AttemptRun, r.AttemptSource = "12345678908", strings.Repeat("a", 40)
			nodeName := r.Stage.Node
			node := rustFSObject("v1", "Node", "", nodeName, 25, nil, nil)
			valueObject(node, "metadata")["labels"] = object{"kubernetes.io/hostname": nodeName, "topology.kubernetes.io/zone": "zone-a"}
			valueObject(pod, "spec")["nodeName"] = nodeName
			valueObject(pod, "metadata", "labels")["topology.kubernetes.io/zone"] = "zone-a"
			pod["status"] = object{"phase": "Succeeded"}
			consumers := []object{pod}
			switch trial {
			case "other consumer":
				consumers = append(consumers, rustFSServingFixture().pods[0])
			case "deleting":
				valueObject(pod, "metadata")["deletionTimestamp"] = "2026-01-02T03:04:05Z"
			case "wrong binding":
				valueObject(pod, "metadata", "labels")["topology.kubernetes.io/zone"] = "zone-b"
			}
			release := rustFSServingFixture().release
			annotations := rustFSCopyAnnotations(release, r.Run, r.Source)
			annotations[fluxReconcileAnnotation] = "disabled"
			valueObject(release, "metadata")["annotations"] = annotations
			valueObject(release, "spec")["suspend"] = true
			var err error
			r.ReleaseSpec, err = rustFSReleaseSpecDigest(release)
			if err != nil {
				t.Fatal(err)
			}
			stage, err := r.Stage.object()
			if err != nil {
				t.Fatal(err)
			}
			valueObject(stage, "metadata")["uid"], valueObject(stage, "metadata")["resourceVersion"] = r.StageID.UID, "41"
			policy, err := rustFSCopyConsumerFence(r)
			if err != nil {
				t.Fatal(err)
			}
			fence := text(policy, "metadata", "name")
			binding := benchmarkDenyBinding(fence, r.ConsumerFence.PolicyUID)
			valueObject(policy, "metadata")["uid"], valueObject(policy, "metadata")["resourceVersion"] = r.ConsumerFence.PolicyUID, "42"
			valueObject(binding, "metadata")["uid"], valueObject(binding, "metadata")["resourceVersion"] = r.ConsumerFence.BindingUID, "43"
			pvPolicy := rustFSVolumeAliasFence(r)
			pvFence := text(pvPolicy, "metadata", "name")
			pvBinding := benchmarkDenyBinding(pvFence, r.PVFence.PolicyUID)
			valueObject(pvPolicy, "metadata")["uid"], valueObject(pvPolicy, "metadata")["resourceVersion"] = r.PVFence.PolicyUID, "44"
			valueObject(pvBinding, "metadata")["uid"], valueObject(pvBinding, "metadata")["resourceVersion"] = r.PVFence.BindingUID, "45"
			record, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			journal := rustFSObject("v1", "ConfigMap", "longhorn-system", rustFSCopyJournalName, 30, nil, nil)
			valueObject(journal, "metadata")["annotations"] = object{rustFSCopyOwner: r.Run + ":" + r.Source}
			journal["data"] = object{"record": string(record)}
			reads := map[string]object{
				"get helmrelease " + rustFSRelease + " --output=json --namespace=ate-system":                            release,
				"get configmap " + rustFSStageRecordName + " --output=json --namespace=longhorn-system":                 stage,
				"get deployment " + rustFSWorkload + " --output=json --namespace=ate-system":                            deployment,
				"get " + reclaimPolicyKind + " " + fence + " --output=json":                                             policy,
				"get " + reclaimBindingKind + " " + fence + " --output=json":                                            binding,
				"get pod " + text(pod, "metadata", "name") + " --output=json --namespace=ate-system --ignore-not-found": pod,
				"get node " + nodeName + " --output=json":                                                               node,
				"get pods --output=json --namespace=ate-system":                                                         {"items": consumers},
				"get configmap " + rustFSCopyJournalName + " --output=json --namespace=longhorn-system":                 journal,
			}
			reads["get "+reclaimPolicyKind+" "+pvFence+" --output=json"] = pvPolicy
			reads["get "+reclaimBindingKind+" "+pvFence+" --output=json"] = pvBinding
			writes := 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(r.AttemptSource + "\trefs/heads/main\n"), nil
				}
				cmd := strings.Join(args[2:], " ")
				if trial == "deleting" && data == nil && cmd == "get service rustfs --output=json --namespace=ate-system" {
					return nil, errRustFSCopy // The retry must establish the Service hold before proceeding.
				}
				if o, ok := reads[cmd]; ok && data == nil {
					return json.Marshal(o)
				}
				if !strings.HasPrefix(cmd, "patch configmap "+rustFSCopyJournalName+" ") {
					t.Fatalf("resume must never create another copy or recheck detachment: %s %s", program, cmd)
				}
				writes++
				var ops []object
				if json.Unmarshal(data, &ops) != nil || len(ops) != 4 ||
					text(ops[2], "op") != "test" || text(ops[2], "value") != string(record) {
					t.Fatalf("resume must compare the original journal: %s", data)
				}
				raw := text(ops[3], "value")
				var actual rustFSCopyRecord
				wanted := r
				wanted.Copy = benchmarkIdentity(pod)
				if json.Unmarshal([]byte(raw), &actual) != nil || actual != wanted {
					t.Fatalf("only the Pod UID receipt may advance: %s", raw)
				}
				valueObject(journal, "data")["record"] = raw
				return nil, nil
			}}
			err = c.rustFSCopyDataStep(t.Context(), journal, r)
			if trial == "owned" {
				if err != nil || writes != 1 {
					t.Fatalf("the existing copy gets one receipt: writes=%d error=%v", writes, err)
				}
			} else if err == nil || writes != 0 {
				t.Fatalf("unsafe copy was adopted: writes=%d error=%v", writes, err)
			}
		})
	}
}

func TestRustFSOriginalRestoreHandlesAnUnreceiptedCopy(t *testing.T) {
	tests := []struct {
		name        string
		change      func(*rustFSCopyRecord, object)
		wantDeletes int
		refused     bool
	}{
		{name: "lost create response", wantDeletes: 1},
		{name: "lost delete response", change: func(_ *rustFSCopyRecord, pod object) {
			valueObject(pod, "metadata")["deletionTimestamp"] = "2026-01-02T03:04:05Z"
		}},
		{name: "different owner", refused: true, change: func(_ *rustFSCopyRecord, pod object) {
			valueObject(pod, "metadata", "annotations")[rustFSCopyOwner] = "foreign"
		}},
		{name: "different node selector", refused: true, change: func(_ *rustFSCopyRecord, pod object) {
			valueObject(pod, "spec", "nodeSelector")["kubernetes.io/hostname"] = "another-node"
		}},
		{name: "different UID after receipt", refused: true, change: func(r *rustFSCopyRecord, pod object) {
			r.Copy = benchmarkIdentity(pod)
			r.Copy.UID = rustFSFixtureUID(28)
		}},
		{name: "before copy intent", refused: true, change: func(r *rustFSCopyRecord, _ object) {
			r.Phase = "source-stopped"
		}},
		{name: "predates writer exit", refused: true, change: func(r *rustFSCopyRecord, pod object) {
			valueObject(pod, "metadata")["creationTimestamp"] = time.Unix(r.Exited-1, 0).UTC().Format(time.RFC3339)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, r, pod := rustFSUnreceiptedCopyFixture(t)
			r.Restore.Requested = true
			if tt.change != nil {
				tt.change(&r, pod)
			}
			name := text(pod, "metadata", "name")
			deletes, reads := 0, 0
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(r.AttemptSource + "\trefs/heads/main\n"), nil
				}
				switch strings.Join(args[2:], " ") {
				case "get pod " + name + " --output=json --namespace=ate-system --ignore-not-found",
					"get pod " + name + " --output=json --namespace=ate-system":
					reads++
					if deletes != 0 || reads > 1 && value(pod, "metadata", "deletionTimestamp") != nil {
						return nil, nil
					}
					return json.Marshal(pod)
				case "delete --raw=/api/v1/namespaces/ate-system/pods/" + name + " --filename=/dev/stdin":
					deletes++
					var options object
					if json.Unmarshal(data, &options) != nil ||
						text(options, "preconditions", "uid") != text(pod, "metadata", "uid") ||
						text(options, "preconditions", "resourceVersion") != text(pod, "metadata", "resourceVersion") {
						t.Fatalf("the deletion must target the observed copy Pod: %s", data)
					}
					return nil, nil
				default:
					t.Fatalf("unexpected %s command: %v", program, args)
					return nil, nil
				}
			}}
			err := c.stopRustFSCopyForOriginalRestore(t.Context(), r)
			if (err != nil) != tt.refused || deletes != tt.wantDeletes {
				t.Fatalf("refused=%t, deletions=%d, error=%v", tt.refused, deletes, err)
			}
		})
	}
}

func TestRustFSEarlyRestoreRecoversOnlyAnIntendedMarker(t *testing.T) {
	for _, phase := range []string{"qualified", "marker-requested"} {
		t.Run(phase, func(t *testing.T) {
			_, r, _ := rustFSUnreceiptedCopyFixture(t)
			r.Phase, r.Marker = phase, benchmarkResource{}
			r.MarkerTime, r.StopRequested, r.Exited = 0, 0, 0
			r.ShutdownFence, r.ConsumerFence, r.PVFence = benchmarkFenceReceipt{}, benchmarkFenceReceipt{}, benchmarkFenceReceipt{}
			r.HelmFence = benchmarkFenceReceipt{}
			pod, err := rustFSMutationMarkerPod(r.Stage, r.Original, r.Run, r.Source)
			if err != nil {
				t.Fatal(err)
			}
			metadata := valueObject(pod, "metadata")
			metadata["uid"], metadata["resourceVersion"] = rustFSFixtureUID(16), "38"
			metadata["creationTimestamp"] = r.Original.StartedAt
			name := text(pod, "metadata", "name")
			deleted := false
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(r.AttemptSource + "\trefs/heads/main\n"), nil
				}
				switch strings.Join(args[2:], " ") {
				case "get pod " + name + " --output=json --namespace=ate-system --ignore-not-found",
					"get pod " + name + " --output=json --namespace=ate-system":
					if deleted {
						return nil, nil
					}
					return json.Marshal(pod)
				case "delete --raw=/api/v1/namespaces/ate-system/pods/" + name + " --filename=/dev/stdin":
					var options object
					if json.Unmarshal(data, &options) != nil ||
						text(options, "preconditions", "uid") != text(pod, "metadata", "uid") {
						t.Fatalf("the deletion must require the observed marker UID: %s", data)
					}
					deleted = true
					return nil, nil
				default:
					t.Fatalf("unexpected %s command: %v", program, args)
					return nil, nil
				}
			}}
			err = c.removeRustFSEarlyMarker(t.Context(), r)
			wanted := phase == "marker-requested"
			if deleted != wanted || (err == nil) != wanted {
				t.Fatalf("marker request=%t, deleted=%t, error=%v", wanted, deleted, err)
			}
		})
	}
}

func rustFSUnreceiptedCopyFixture(t *testing.T) (object, rustFSCopyRecord, object) {
	t.Helper()
	deployment, r := rustFSActivationFixture(t)
	r.Phase, r.Digest, r.Copy = "copy-requested", "", benchmarkResource{}
	pod, err := rustFSCopyPod(r.Stage, r.Run, r.Source)
	if err != nil {
		t.Fatal(err)
	}
	metadata := valueObject(pod, "metadata")
	metadata["uid"], metadata["resourceVersion"] = rustFSFixtureUID(17), "38"
	metadata["creationTimestamp"] = time.Unix(r.Exited+1, 0).UTC().Format(time.RFC3339)
	return deployment, r, pod
}
