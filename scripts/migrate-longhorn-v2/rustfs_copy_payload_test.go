package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func rustFSDetachedCopyFixture() rustFSStageRecord {
	record := rustFSStageFixture()
	record.Claim = benchmarkResource{Name: rustFSTarget, Namespace: rustFSNamespace, UID: rustFSFixtureUID(11)}
	record.Probe = benchmarkResource{Name: record.probeName(), Namespace: rustFSNamespace, UID: rustFSFixtureUID(12)}
	record.ProbeRun = record.AttemptRun
	volume := "pvc-" + record.Claim.UID
	record.PV = benchmarkResource{Name: volume, UID: rustFSFixtureUID(13)}
	record.Volume = benchmarkResource{Name: volume, Namespace: "longhorn-system", UID: rustFSFixtureUID(14)}
	record.Detached = true
	return record
}

func TestRustFSCopyBindsOnlyRetainedV1AndQualifiedV2(t *testing.T) {
	record := rustFSDetachedCopyFixture()
	run := "12345678907"
	source := strings.Repeat("c", 40)
	pod, err := rustFSCopyPod(record, run, source)
	if err != nil {
		t.Fatal(err)
	}
	staging := rustFSStageProbe(record)
	if !reflect.DeepEqual(value(pod, "spec", "affinity"), value(staging, "spec", "affinity")) {
		t.Fatal("the copy must declare the same admission preference as the staging Pod")
	}
	volumes := value(pod, "spec", "volumes").([]any)
	containers := value(pod, "spec", "containers").([]any)
	runner := containers[0].(object)
	mounts := value(runner, "volumeMounts").([]any)
	if len(volumes) != 2 || len(containers) != 1 || len(mounts) != 2 ||
		text(volumes[0].(object), "name") != "source" || text(mounts[0].(object), "name") != "source" ||
		text(volumes[1].(object), "name") != "destination" || text(mounts[1].(object), "name") != "destination" ||
		text(volumes[0].(object), "persistentVolumeClaim", "claimName") != record.Original.Name ||
		value(volumes[0].(object), "persistentVolumeClaim", "readOnly") != true ||
		value(mounts[0].(object), "readOnly") != true || text(mounts[0].(object), "mountPath") != "/source" ||
		text(volumes[1].(object), "persistentVolumeClaim", "claimName") != record.Claim.Name ||
		text(mounts[1].(object), "mountPath") != "/destination" ||
		text(runner, "image") != fleetDMMySQLImage || text(runner, "terminationMessagePath") != "/dev/termination-log" ||
		text(runner, "terminationMessagePolicy") != "File" || value(runner, "securityContext", "allowPrivilegeEscalation") != false ||
		value(runner, "securityContext", "readOnlyRootFilesystem") != true ||
		value(pod, "spec", "securityContext", "runAsUser") != float64(10001) ||
		value(pod, "spec", "securityContext", "fsGroup") != nil ||
		value(pod, "spec", "automountServiceAccountToken") != false ||
		text(pod, "spec", "nodeSelector", "kubernetes.io/hostname") != record.Node {
		t.Fatal("the isolated rootless Pod must mount only its exact retained source and qualified destination")
	}
	record.Detached = false
	if _, err := rustFSCopyPod(record, run, source); err == nil {
		t.Fatal("an unqualified or still attached V2 stage cannot be copied to")
	}
}

func TestRustFSCopyReadbackUsesTheBoundTerminationMessage(t *testing.T) {
	digest := strings.Repeat("a", 64)
	receipt := "RUSTFS_COPY=VERIFIED checksum=" + digest + "\n"
	for _, trial := range []string{"exact copy", "other Pod UID", "changed policy", "missing receipt", "failed copy", "restarted copy"} {
		t.Run(trial, func(t *testing.T) {
			_, r, pod := rustFSUnreceiptedCopyFixture(t)
			desired, err := rustFSCopyPod(r.Stage, r.Run, r.Source)
			if err != nil {
				t.Fatal(err)
			}
			owner := benchmarkIdentity(pod)
			valueObject(pod, "spec")["nodeName"] = r.Stage.Node
			valueObject(pod, "metadata", "labels")["topology.kubernetes.io/zone"] = "zone-a"
			node := rustFSObject("v1", "Node", "", r.Stage.Node, 25, nil, nil)
			valueObject(node, "metadata")["labels"] = object{
				"kubernetes.io/hostname": r.Stage.Node, "topology.kubernetes.io/zone": "zone-a",
			}
			terminated := object{"exitCode": float64(0), "message": receipt}
			status := object{"name": "copy", "imageID": fleetDMMySQLImage, "restartCount": float64(0),
				"state": object{"terminated": terminated}}
			pod["status"] = object{"phase": "Succeeded", "containerStatuses": []any{status}}
			switch trial {
			case "other Pod UID":
				valueObject(pod, "metadata")["uid"] = rustFSFixtureUID(29)
			case "changed policy":
				value(pod, "spec", "containers").([]any)[0].(object)["terminationMessagePolicy"] = "FallbackToLogsOnError"
			case "missing receipt":
				delete(terminated, "message")
			case "failed copy":
				terminated["exitCode"] = float64(1)
			case "restarted copy":
				status["restartCount"] = float64(1)
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if program != "kubectl" || data != nil {
					t.Fatalf("unexpected command: %s %v", program, args)
				}
				switch strings.Join(args[2:], " ") {
				case "get pod " + owner.Name + " --output=json --namespace=ate-system":
					return json.Marshal(pod)
				case "get node " + r.Stage.Node + " --output=json":
					return json.Marshal(node)
				default:
					t.Fatalf("readback must not need Pod logs or make a write: %v", args)
					return nil, nil
				}
			}}
			_, output, err := c.awaitRustFSCopyWorkload(t.Context(), desired, owner, "copy", time.Second)
			if trial == "exact copy" {
				if err != nil || output != receipt {
					t.Fatalf("output %q, error %v", output, err)
				}
			} else if err == nil || output != "" {
				t.Fatalf("accepted unsafe receipt %q, error %v", output, err)
			}
		})
	}
}

func TestRustFSCopyDigestRequiresOneFinalReceipt(t *testing.T) {
	digest := strings.Repeat("a", 64)
	receipt := "RUSTFS_COPY=VERIFIED checksum=" + digest
	diagnostic := "tar: bucket/file: time stamp is in the future"
	tests := []struct {
		name string
		log  string
		want string
	}{
		{"plain receipt", receipt + "\n", digest},
		{"diagnostic before receipt", diagnostic + "\n" + receipt + "\n", digest},
		{"duplicate receipts", receipt + "\n" + receipt + "\n", ""},
		{"malformed preceding receipt", "RUSTFS_COPY=VERIFIED checksum=wrong\n" + receipt + "\n", ""},
		{"diagnostic after receipt", receipt + "\n" + diagnostic + "\n", ""},
		{"diagnostic only", diagnostic + "\n", ""},
	}
	for _, trial := range tests {
		t.Run(trial.name, func(t *testing.T) {
			got, err := rustFSCopyDigest(trial.log)
			if got != trial.want || (err == nil) != (trial.want != "") {
				t.Fatalf("digest = %q, error = %v, want %q", got, err, trial.want)
			}
		})
	}
}
